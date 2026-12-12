package authctx

import (
	"context"
	"maps"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	// CodeInvalidAuditReason is returned when an audited staff operation lacks a valid reason.
	CodeInvalidAuditReason = "auth.invalid_audit_reason"
	// CodeInvalidAuditScope is returned when an audited scope callback or dependency is missing.
	CodeInvalidAuditScope = "auth.invalid_audit_scope"

	minAuditReasonLen       = 4
	auditMetaCredentialKind = "credential_kind" // #nosec G101 -- Audit metadata key name, not secret material.
	auditMetaCredentialID   = "credential_id"   // #nosec G101 -- Audit metadata key name, not secret material.
	auditMetaOwnerUserID    = "owner_user_id"
	auditMetaIsBreakGlass   = "is_break_glass"
	auditMetaActOnBehalfOf  = "act_on_behalf_of"
)

var (
	_ TxAdminAuditor      = defaultAdminAuditor{}
	_ DurableAdminAuditor = defaultAdminAuditor{}

	// staffProvenanceKeys lists the metadata keys owned exclusively by EnrichStaffAuditMetadata.
	staffProvenanceKeys = [...]string{
		auditMetaCredentialKind,
		auditMetaCredentialID,
		auditMetaIsBreakGlass,
		auditMetaActOnBehalfOf,
	}
)

// AdminAuditInput describes a high-sensitivity staff read/export or staff mutation requiring fail-closed auditing.
type AdminAuditInput struct {
	// TargetTeamID optionally identifies the customer team affected by the staff action.
	TargetTeamID *uuid.UUID
	// ImpersonatorStaffID optionally identifies an impersonating staff operator.
	ImpersonatorStaffID *uuid.UUID
	// Action is the stable dot-separated audit event name.
	Action string
	// TargetType identifies the entity category being read or mutated.
	TargetType string
	// TargetID identifies the specific target entity or wildcard scope.
	TargetID string
	// Reason is the staff operator justification (at least 4 non-whitespace runes).
	Reason string
	// Metadata holds optional structured audit context.
	Metadata map[string]any
}

// AdminAuditReceipt confirms a staff audit event was validated (and durably persisted when Durable is true)
// for the scoped operation.
type AdminAuditReceipt struct {
	// EventID uniquely identifies the staff audit record.
	EventID uuid.UUID
	// StaffID identifies the authenticated staff actor.
	StaffID uuid.UUID
	// Action is the canonical action recorded for the event.
	Action string
	// OccurredAt is the UTC timestamp when the audit scope was recorded.
	OccurredAt time.Time
	// Durable reports whether the audit event is backed by a persistent audit store.
	// It is true only when recorded by a durable audit implementation and false on defaultAdminAuditor.
	Durable bool
}

// AdminAuditor enforces staff-plane authorization and reason validation (and durable persistence when backed by an audit overlay)
// before high-sensitivity staff reads/exports or staff mutations execute.
type AdminAuditor interface {
	// WithAdminAuditScope validates authorization and justification, records an audit event, and invokes fn with the scoped context.
	WithAdminAuditScope(ctx context.Context, in AdminAuditInput, fn func(context.Context) error) error
}

// TxAdminAuditor extends AdminAuditor with same-transaction staff audit persistence so
// database mutations and their staff audit records commit or roll back atomically.
type TxAdminAuditor interface {
	AdminAuditor
	// RecordStaffAuditGlobalTx validates and records a succeeded staff audit event inside tx.
	RecordStaffAuditGlobalTx(ctx context.Context, tx db.GlobalTx, in AdminAuditInput) (AdminAuditReceipt, error)
	// RecordStaffAuditFailureBestEffort records a failed staff operation attempt outside a rolled-back transaction.
	RecordStaffAuditFailureBestEffort(ctx context.Context, in AdminAuditInput, cause error)
}

// StaffAuditCommitObserver is an optional hook implemented by TxAdminAuditor providers to emit committed
// success metrics and WideEvent receipt attributes strictly once after the enclosing transaction commits,
// preventing duplicate counts across PostgreSQL 40001/40P01 commit retries or rolled-back attempts.
type StaffAuditCommitObserver interface {
	// RecordStaffAuditCommitted records post-commit observability for a durably committed staff audit receipt.
	RecordStaffAuditCommitted(ctx context.Context, receipt AdminAuditReceipt)
}

// DurableAdminAuditor is an optional capability interface implemented by AdminAuditor providers
// backed by a persistent staff audit store.
type DurableAdminAuditor interface {
	// DurableAuditor reports whether this auditor durably persists staff audit events.
	DurableAuditor() bool
}

// TeamAuditActor describes the resolved acting principal for a team-visible audit event.
type TeamAuditActor struct {
	// ActorType is "customer" for interactive customer sessions (and fallback calls without AuthContext)
	// and "machine" for PlaneMachine credentials (PAT or team API key).
	ActorType string
	// ActorID is the acting user UUID for customer sessions or the machine credential UUID
	// (team API key ID or PAT ID, falling back to AuthContext.ActorID when CredentialID is empty)
	// for machine principals.
	ActorID uuid.UUID
	// CredentialKind records the machine credential mechanism ("team_api_key" or "pat") when ActorType is "machine".
	CredentialKind CredentialKind
	// OwnerUserID records the owning user UUID when a user-owned machine credential (such as a PAT)
	// acted on behalf of a user and ActorID carries the credential UUID.
	OwnerUserID uuid.UUID
}

type (
	adminAuditReceiptKey struct{}
	defaultAdminAuditor  struct{}
)

// NewDefaultAdminAuditor returns a stateless AdminAuditor (also implementing TxAdminAuditor with Durable=false)
// for self-hosted deployments without a persistent staff audit table.
// It enforces PlaneStaff identity, valid target metadata, and RequireAuditReason before invoking fn.
func NewDefaultAdminAuditor() AdminAuditor {
	return defaultAdminAuditor{}
}

// IsDurableAdminAuditor reports whether auditor implements DurableAdminAuditor and
// confirms that staff audit events are durably persisted.
func IsDurableAdminAuditor(auditor AdminAuditor) bool {
	if auditor == nil {
		return false
	}
	durable, ok := auditor.(DurableAdminAuditor)
	return ok && durable.DurableAuditor()
}

// ResolveTeamAuditActor resolves the canonical team audit actor from ctx, distinguishing
// PlaneMachine credentials (team API keys and PATs) from interactive customer sessions.
// When ctx carries no AuthContext, it falls back to ("customer", fallbackActorID).
func ResolveTeamAuditActor(ctx context.Context, fallbackActorID uuid.UUID) TeamAuditActor {
	ac, ok := FromContext(ctx)
	if !ok {
		return TeamAuditActor{
			ActorType: string(PlaneCustomer),
			ActorID:   fallbackActorID,
		}
	}
	if IsMachinePlane(ac.Plane) || ac.CredentialKind == CredentialTeamAPIKey || ac.CredentialKind == CredentialPAT {
		actorID := parseOptionalAuditUUID(ac.CredentialID)
		if actorID == uuid.Nil() {
			actorID = ac.ActorID
		}
		if actorID == uuid.Nil() {
			actorID = fallbackActorID
		}
		var ownerUserID uuid.UUID
		if ac.CredentialKind == CredentialPAT && ac.ActorID != uuid.Nil() && ac.ActorID != actorID {
			ownerUserID = ac.ActorID
		}
		return TeamAuditActor{
			ActorType:      string(PlaneMachine),
			ActorID:        actorID,
			CredentialKind: ac.CredentialKind,
			OwnerUserID:    ownerUserID,
		}
	}
	actorID := fallbackActorID
	if actorID == uuid.Nil() {
		actorID = ac.ActorID
	}
	return TeamAuditActor{
		ActorType: string(PlaneCustomer),
		ActorID:   actorID,
	}
}

// EnrichTeamAuditMetadata returns a shallow copy of metadata annotated with machine credential
// provenance ("credential_kind" and, for user-owned credentials like PATs, "owner_user_id")
// when actor is a machine principal. For non-machine actors it returns metadata unchanged.
func EnrichTeamAuditMetadata(
	metadata map[string]any,
	actor TeamAuditActor,
	formatOwnerUser func(uuid.UUID) string,
) map[string]any {
	if actor.ActorType != string(PlaneMachine) {
		return metadata
	}
	hasKind := actor.CredentialKind != ""
	ownerFormatted := ""
	if actor.OwnerUserID != uuid.Nil() {
		if formatOwnerUser != nil {
			ownerFormatted = strings.TrimSpace(formatOwnerUser(actor.OwnerUserID))
		} else {
			ownerFormatted = actor.OwnerUserID.String()
		}
	}
	if !hasKind && ownerFormatted == "" {
		return metadata
	}
	out := make(map[string]any, len(metadata)+2)
	maps.Copy(out, metadata)
	if hasKind {
		if _, exists := out[auditMetaCredentialKind]; !exists {
			out[auditMetaCredentialKind] = string(actor.CredentialKind)
		}
	}
	if ownerFormatted != "" {
		if _, exists := out[auditMetaOwnerUserID]; !exists {
			out[auditMetaOwnerUserID] = ownerFormatted
		}
	}
	return out
}

// EnrichStaffAuditMetadata returns a shallow copy of metadata annotated with staff credential
// provenance ("credential_kind", "credential_id" for machine credentials, "is_break_glass" when true,
// and non-empty "act_on_behalf_of"). These provenance keys are authoritative: values derived from
// ac always overwrite caller-supplied entries, and caller-supplied entries for provenance keys that
// ac does not assert are removed, so callers cannot mask the acting credential in the audit trail.
// The input map is never mutated; it is returned as-is only when it carries no provenance keys and
// ac asserts none.
func EnrichStaffAuditMetadata(ac AuthContext, metadata map[string]any) map[string]any {
	kind := strings.TrimSpace(string(ac.CredentialKind))
	credID := ""
	if IsStaffMachineCredential(ac.CredentialKind) {
		credID = strings.TrimSpace(ac.CredentialID)
	}
	onBehalfOf := strings.TrimSpace(ac.ActOnBehalfOf)
	if kind == "" && credID == "" && !ac.IsBreakGlass && onBehalfOf == "" && !hasStaffProvenanceKey(metadata) {
		return metadata
	}
	out := make(map[string]any, len(metadata)+4)
	maps.Copy(out, metadata)
	for _, key := range staffProvenanceKeys {
		delete(out, key)
	}
	if kind != "" {
		out[auditMetaCredentialKind] = kind
	}
	if credID != "" {
		out[auditMetaCredentialID] = credID
	}
	if ac.IsBreakGlass {
		out[auditMetaIsBreakGlass] = true
	}
	if onBehalfOf != "" {
		out[auditMetaActOnBehalfOf] = onBehalfOf
	}
	return out
}

// hasStaffProvenanceKey reports whether metadata carries any key reserved for staff provenance.
func hasStaffProvenanceKey(metadata map[string]any) bool {
	for _, key := range staffProvenanceKeys {
		if _, exists := metadata[key]; exists {
			return true
		}
	}
	return false
}

func parseOptionalAuditUUID(raw string) uuid.UUID {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return uuid.Nil()
	}
	parsed, err := uuid.Parse(trimmed)
	if err != nil {
		return uuid.Nil()
	}
	return parsed
}

// WithAdminAuditReceipt attaches an AdminAuditReceipt onto ctx.
func WithAdminAuditReceipt(ctx context.Context, receipt AdminAuditReceipt) context.Context {
	return context.WithValue(ctx, adminAuditReceiptKey{}, receipt)
}

// AdminAuditReceiptFromContext retrieves the AdminAuditReceipt from ctx if present.
func AdminAuditReceiptFromContext(ctx context.Context) (AdminAuditReceipt, bool) {
	if ctx == nil {
		return AdminAuditReceipt{}, false
	}
	r, ok := ctx.Value(adminAuditReceiptKey{}).(AdminAuditReceipt)
	return r, ok && r.EventID != uuid.Nil()
}

// ValidateAuditText rejects NUL bytes or malformed UTF-8 in audit text fields.
func ValidateAuditText(field, value string) error {
	if strings.ContainsRune(value, 0) || !utf8.ValidString(value) {
		name := strings.TrimSpace(field)
		if name == "" {
			name = "audit_text"
		}
		return apperr.FieldError(
			CodeInvalidAuditReason,
			name+" contains invalid characters",
			name,
			apperr.ViolationInvalidCharacters,
			"must not contain NUL bytes or invalid UTF-8",
		)
	}
	return nil
}

// RequireAuditReason validates that a staff justification contains valid UTF-8 free of NUL bytes
// and at least 4 non-whitespace runes.
func RequireAuditReason(reason string) (string, error) {
	trimmed := strings.TrimSpace(reason)
	if err := ValidateAuditText("reason", trimmed); err != nil {
		return "", err
	}
	if utf8.RuneCountInString(trimmed) < minAuditReasonLen {
		return "", apperr.FieldErrorWithParams(
			CodeInvalidAuditReason,
			"reason must be at least 4 characters",
			"reason",
			apperr.ViolationMinLength,
			"must be at least 4 characters",
			map[string]string{"min": strconv.Itoa(minAuditReasonLen)},
		)
	}
	return trimmed, nil
}

// WithinAuditedGlobalTx executes fn and persists the staff audit event inside a single global transaction
// when auditor implements TxAdminAuditor, ensuring mutations and staff audit records commit or roll back atomically.
// When auditor does not implement TxAdminAuditor, it falls back to auditor.WithAdminAuditScope wrapping writer.WithinGlobalTx.
func WithinAuditedGlobalTx(
	ctx context.Context,
	auditor AdminAuditor,
	writer db.GlobalTransactor,
	in AdminAuditInput,
	fn func(context.Context, db.GlobalTx) error,
) error {
	return WithinAuditedGlobalTxWithOpts(ctx, auditor, writer, nil, in, fn)
}

// WithinAuditedGlobalTxWithOpts executes fn and persists the staff audit event inside a single global transaction
// configured with opts (for example &db.TxOptions{IsoLevel: db.IsoSerializable}) when auditor implements TxAdminAuditor,
// ensuring mutations and staff audit records commit or roll back atomically.
// When auditor does not implement TxAdminAuditor, it falls back to auditor.WithAdminAuditScope wrapping writer.WithinGlobalTx with opts.
func WithinAuditedGlobalTxWithOpts(
	ctx context.Context,
	auditor AdminAuditor,
	writer db.GlobalTransactor,
	opts *db.TxOptions,
	in AdminAuditInput,
	fn func(context.Context, db.GlobalTx) error,
) error {
	if err := checkAuditedTxDeps(auditor, writer == nil, fn == nil); err != nil {
		return err
	}
	txAud, ok := auditor.(TxAdminAuditor)
	if !ok {
		return auditor.WithAdminAuditScope(ctx, in, func(scopedCtx context.Context) error {
			return writer.WithinGlobalTx(scopedCtx, opts, fn)
		})
	}
	if _, _, err := validateStaffAuditInput(ctx, in); err != nil {
		return err
	}
	return runAuditedGlobalTx(ctx, txAud, writer, opts, in, fn)
}

// WithinAuditedTeamTx executes fn inside a team-scoped RLS block and persists the staff audit event inside the same
// outer global transaction when auditor implements TxAdminAuditor, committing or rolling back both atomically.
// When auditor does not implement TxAdminAuditor, it falls back to auditor.WithAdminAuditScope wrapping writer.WithinTeamTx.
func WithinAuditedTeamTx(
	ctx context.Context,
	auditor AdminAuditor,
	writer db.Transactor,
	teamID uuid.UUID,
	in AdminAuditInput,
	fn func(context.Context, db.Tx) error,
) error {
	if err := checkAuditedTxDeps(auditor, writer == nil, fn == nil); err != nil {
		return err
	}
	txAud, ok := auditor.(TxAdminAuditor)
	if !ok {
		if teamID == uuid.Nil() {
			return db.ErrInvalidTeamID
		}
		return auditor.WithAdminAuditScope(ctx, in, func(scopedCtx context.Context) error {
			return writer.WithinTeamTx(scopedCtx, teamID, nil, fn)
		})
	}
	if _, _, err := validateStaffAuditInput(ctx, in); err != nil {
		return err
	}
	if teamID == uuid.Nil() {
		return db.ErrInvalidTeamID
	}
	return runAuditedGlobalTx(ctx, txAud, writer, nil, in, func(txCtx context.Context, g db.GlobalTx) error {
		return db.WithTeamScope(txCtx, g, teamID, fn)
	})
}

func (defaultAdminAuditor) WithAdminAuditScope(ctx context.Context, in AdminAuditInput, fn func(context.Context) error) error {
	if fn == nil {
		return apperr.New(apperr.KindInternal, CodeInvalidAuditScope, "audit scope callback is required")
	}
	ac, action, err := validateStaffAuditInput(ctx, in)
	if err != nil {
		return err
	}
	scopedCtx := WithAdminAuditReceipt(ctx, AdminAuditReceipt{
		EventID:    uuid.NewV7(),
		StaffID:    ac.ActorID,
		Action:     action,
		OccurredAt: time.Now().UTC(),
		Durable:    false,
	})
	return fn(scopedCtx)
}

func (defaultAdminAuditor) RecordStaffAuditGlobalTx(ctx context.Context, _ db.GlobalTx, in AdminAuditInput) (AdminAuditReceipt, error) {
	ac, action, err := validateStaffAuditInput(ctx, in)
	if err != nil {
		return AdminAuditReceipt{}, err
	}
	return AdminAuditReceipt{
		EventID:    uuid.NewV7(),
		StaffID:    ac.ActorID,
		Action:     action,
		OccurredAt: time.Now().UTC(),
		Durable:    false,
	}, nil
}

func (defaultAdminAuditor) RecordStaffAuditFailureBestEffort(context.Context, AdminAuditInput, error) {
}

func (defaultAdminAuditor) DurableAuditor() bool {
	return false
}

func checkAuditedTxDeps(auditor AdminAuditor, writerNil, fnNil bool) error {
	if fnNil {
		return apperr.New(apperr.KindInternal, CodeInvalidAuditScope, "audit scope callback is required")
	}
	if auditor == nil {
		return apperr.New(apperr.KindInternal, CodeInvalidAuditScope, "staff auditor is not configured")
	}
	if writerNil {
		return apperr.New(apperr.KindDependency, CodeInvalidAuditScope, "database transactor is not configured")
	}
	return nil
}

func runAuditedGlobalTx(
	ctx context.Context,
	txAud TxAdminAuditor,
	writer db.GlobalTransactor,
	opts *db.TxOptions,
	in AdminAuditInput,
	fn func(context.Context, db.GlobalTx) error,
) error {
	var (
		fnFailed bool
		fnErr    error
		receipt  AdminAuditReceipt
	)
	txErr := writer.WithinGlobalTx(ctx, opts, func(txCtx context.Context, g db.GlobalTx) error {
		fnFailed = false
		fnErr = nil
		receipt = AdminAuditReceipt{}
		if err := fn(txCtx, g); err != nil {
			fnFailed = true
			fnErr = err
			return err
		}
		rec, auditErr := txAud.RecordStaffAuditGlobalTx(txCtx, g, in)
		if auditErr != nil {
			return auditErr
		}
		receipt = rec
		return nil
	})
	if txErr != nil {
		if fnFailed && fnErr != nil {
			txAud.RecordStaffAuditFailureBestEffort(ctx, in, fnErr)
		}
		return txErr
	}
	if obs, ok := txAud.(StaffAuditCommitObserver); ok {
		obs.RecordStaffAuditCommitted(ctx, receipt)
	}
	return nil
}

func validateStaffAuditInput(ctx context.Context, in AdminAuditInput) (AuthContext, string, error) {
	ac, ok := FromContext(ctx)
	if !ok {
		return AuthContext{}, "", apperr.New(apperr.KindUnauthenticated, CodeUnauthenticated, "authentication required")
	}
	if ac.Plane != PlaneStaff || ac.ActorID == uuid.Nil() {
		return AuthContext{}, "", apperr.New(apperr.KindPermissionDenied, CodeStaffOnly, "staff identity required")
	}
	action := strings.TrimSpace(in.Action)
	targetType := strings.TrimSpace(in.TargetType)
	targetID := strings.TrimSpace(in.TargetID)
	v := apperr.NewValidator(CodeInvalidAuditReason, "action, target_type, and target_id are required")
	if action == "" {
		v.Add("action", apperr.ViolationRequired, "action is required")
	}
	if targetType == "" {
		v.Add("target_type", apperr.ViolationRequired, "target_type is required")
	}
	if targetID == "" {
		v.Add("target_id", apperr.ViolationRequired, "target_id is required")
	}
	if err := v.Err(); err != nil {
		return AuthContext{}, "", err
	}
	if err := ValidateAuditText("action", action); err != nil {
		return AuthContext{}, "", err
	}
	if err := ValidateAuditText("target_type", targetType); err != nil {
		return AuthContext{}, "", err
	}
	if err := ValidateAuditText("target_id", targetID); err != nil {
		return AuthContext{}, "", err
	}
	if _, err := RequireAuditReason(in.Reason); err != nil {
		return AuthContext{}, "", err
	}
	return ac, action, nil
}
