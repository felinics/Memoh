package pairing

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/connectcommand"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	// ConnectStatusPending indicates an unredeemed, unexpired connect token.
	ConnectStatusPending = store.EnrollmentStatusPending
	// ConnectStatusRedeemed indicates a connect token exchanged for a workspace credential.
	ConnectStatusRedeemed = store.EnrollmentStatusRedeemed
	// ConnectStatusExpired indicates an expired connect token.
	ConnectStatusExpired = store.EnrollmentStatusExpired

	credentialTokenPrefix = "mc_wk_"
	enrollmentTokenPrefix = "mc_enr_"
	maxConnectNameRunes   = 120

	issueConnectIPLimit      int64 = 30
	issueConnectTenantLimit  int64 = 60
	connectRateWindow              = 10 * time.Minute
	redeemConnectIPLimit     int64 = 30
	redeemConnectTenantLimit int64 = 60

	bucketIssueConnectIP      = "ws_connect_issue_ip"
	bucketIssueConnectTenant  = "ws_connect_issue_tenant"
	bucketRedeemConnectIP     = "ws_connect_redeem_ip"
	bucketRedeemConnectTenant = "ws_connect_redeem_tenant"
)

// IssuedConnectToken carries a newly issued one-time enrollment token alongside
// secret-free native installer and setup commands.
type IssuedConnectToken struct {
	ID                uuid.UUID
	Token             string
	ServerOrigin      string
	Command           string
	ExpiresAt         time.Time
	Name              string
	OwnerScope        domain.OwnerScope
	PowerShellCommand string
}

// AgentConnectGuide carries secret-free install-and-setup guidance returned to agent sessions.
type AgentConnectGuide struct {
	ServerOrigin      string
	Command           string
	PowerShellCommand string
	Name              string
}

type preparedConnectCommand struct {
	name    string
	origin  string
	command string
	windows string
}

// ConnectStatus summarizes the lifecycle state of an enrollment token.
type ConnectStatus struct {
	ID            uuid.UUID
	Status        string
	ExpiresAt     time.Time
	WorkspaceID   uuid.UUID
	WorkspaceName string
	OwnerScope    domain.OwnerScope
}

// RedeemedConnectToken carries the newly registered workspace and one-time machine credential.
type RedeemedConnectToken struct {
	WorkspaceID     public.WorkspaceID
	WorkspaceName   string
	TenantID        uuid.UUID
	CredentialToken string
	OwnerScope      domain.OwnerScope
}

// CreateConnectToken issues a short-lived single-use enrollment token alongside
// secret-free native installer and setup commands for an authenticated tenant caller.
func (s *Service) CreateConnectToken(ctx context.Context, tenant uuid.UUID, rawName, rawWorkdir, rawOrigin string, scope domain.OwnerScope) (IssuedConnectToken, error) {
	caller, err := shared.Caller(ctx, tenant)
	if err != nil {
		return IssuedConnectToken{}, err
	}
	requiredPerm, err := shared.RequireCreateScope(ctx, caller, scope)
	if err != nil {
		return IssuedConnectToken{}, err
	}
	if scope == "" {
		scope = domain.OwnerScopeUser
	}
	return s.issueConnectToken(ctx, tenant, caller, scope, requiredPerm, rawName, rawWorkdir, rawOrigin, true)
}

// BuildAgentConnectGuide verifies live tenant membership and workspace:use permission
// and returns secret-free native installer and setup commands without creating an enrollment.
func (s *Service) BuildAgentConnectGuide(ctx context.Context, tenant, actorID uuid.UUID, rawName, rawWorkdir string) (AgentConnectGuide, error) {
	if tenant == uuid.Nil() || actorID == uuid.Nil() {
		return AgentConnectGuide{}, shared.Forbidden()
	}
	name, err := normalizeOptionalWorkspaceName(rawName)
	if err != nil {
		return AgentConnectGuide{}, err
	}
	workdir, err := normalizeOptionalWorkdir(rawWorkdir)
	if err != nil {
		return AgentConnectGuide{}, err
	}
	origin, err := s.resolveConnectOrigin("")
	if err != nil {
		return AgentConnectGuide{}, err
	}
	caller := domain.Caller{MemberID: actorID, Session: true}
	err = s.AccessTx(ctx, tenant, func(rCtx context.Context, r db.Tx) error {
		return s.CheckMember(rCtx, r, tenant, caller)
	})
	if err != nil {
		return AgentConnectGuide{}, err
	}
	target, err := s.resolveInstallTarget(ctx)
	if err != nil {
		return AgentConnectGuide{}, err
	}
	command, err := FormatOneLineConnectCommand(target, origin, workdir, domain.OwnerScopeUser)
	if err != nil {
		return AgentConnectGuide{}, err
	}
	windows, err := powerShellCommand(target, origin, workdir, domain.OwnerScopeUser)
	if err != nil {
		return AgentConnectGuide{}, err
	}
	return AgentConnectGuide{
		ServerOrigin:      origin,
		Command:           command,
		PowerShellCommand: windows,
		Name:              name,
	}, nil
}

func (s *Service) issueConnectToken(
	ctx context.Context,
	tenant uuid.UUID,
	caller domain.Caller,
	scope domain.OwnerScope,
	requiredPerm authctx.Permission,
	rawName, rawWorkdir, rawOrigin string,
	rateLimit bool,
) (IssuedConnectToken, error) {
	if !iampub.ValidEnvironment(s.environment) {
		return IssuedConnectToken{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace connect environment is not configured")
	}
	name, err := normalizeOptionalWorkspaceName(rawName)
	if err != nil {
		return IssuedConnectToken{}, err
	}
	workdir, err := normalizeOptionalWorkdir(rawWorkdir)
	if err != nil {
		return IssuedConnectToken{}, err
	}
	origin, err := s.resolveConnectOrigin(rawOrigin)
	if err != nil {
		return IssuedConnectToken{}, err
	}
	if rateLimit {
		if limitErr := s.limitIssuance(ctx, tenant); limitErr != nil {
			return IssuedConnectToken{}, limitErr
		}
	}
	// Resolve and verify installer metadata before minting a one-time enrollment token.
	target, err := s.resolveInstallTarget(ctx)
	if err != nil {
		return IssuedConnectToken{}, err
	}
	prepared, err := formatConnectCommands(target, name, origin, workdir, scope)
	if err != nil {
		return IssuedConnectToken{}, err
	}
	token, prefix, digest, err := crypto.GenerateStructuredToken(enrollmentTokenPrefix+s.environment, 0)
	if err != nil {
		return IssuedConnectToken{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate connect token")
	}
	candidate := s.newEnrollmentCandidate(tenant, caller.MemberID, scope, prefix, prepared.name)
	var created store.Enrollment
	err = s.MemberPermissionTx(ctx, tenant, caller, requiredPerm, func(txCtx context.Context, tx db.Tx) error {
		var createErr error
		created, createErr = s.Store.CreateEnrollment(txCtx, tx, candidate, digest[:])
		return createErr
	})
	if err != nil {
		return IssuedConnectToken{}, err
	}
	return newIssuedConnectToken(created, token, prepared), nil
}

func (s *Service) newEnrollmentCandidate(tenant, actorID uuid.UUID, scope domain.OwnerScope, prefix, displayName string) store.Enrollment {
	return store.Enrollment{
		ID:               domain.NewEnrollmentID().UUID(),
		TenantID:         tenant,
		TokenPrefix:      prefix,
		Environment:      s.environment,
		DisplayName:      displayName,
		OwnerScope:       scope,
		CreatedByActorID: actorID,
	}
}

func newIssuedConnectToken(created store.Enrollment, token string, prepared preparedConnectCommand) IssuedConnectToken {
	return IssuedConnectToken{
		ID:                created.ID,
		Token:             token,
		ServerOrigin:      prepared.origin,
		Command:           prepared.command,
		PowerShellCommand: prepared.windows,
		ExpiresAt:         created.ExpiresAt,
		Name:              created.DisplayName,
		OwnerScope:        created.OwnerScope,
	}
}

func formatConnectCommands(target clientdist.InstallTarget, name, origin, workdir string, scope domain.OwnerScope) (preparedConnectCommand, error) {
	command, err := FormatOneLineConnectCommand(target, origin, workdir, scope)
	if err != nil {
		return preparedConnectCommand{}, err
	}
	windows, err := powerShellCommand(target, origin, workdir, scope)
	if err != nil {
		return preparedConnectCommand{}, err
	}
	return preparedConnectCommand{name: name, origin: origin, command: command, windows: windows}, nil
}

// GetConnectStatus returns the live status of an enrollment token for a tenant member.
func (s *Service) GetConnectStatus(ctx context.Context, tenant, enrollmentID uuid.UUID) (ConnectStatus, error) {
	caller, err := shared.Caller(ctx, tenant)
	if err != nil {
		return ConnectStatus{}, err
	}
	if enrollmentID == uuid.Nil() {
		return ConnectStatus{}, fieldInvalid("enrollment_id", apperr.ViolationRequired, "enrollment_id is required")
	}
	var record store.Enrollment
	err = s.AccessTx(ctx, tenant, func(rCtx context.Context, r db.Tx) error {
		if memberErr := s.CheckMember(rCtx, r, tenant, caller); memberErr != nil {
			return memberErr
		}
		var getErr error
		record, getErr = s.Store.GetEnrollment(rCtx, r, tenant, enrollmentID)
		if getErr != nil {
			return getErr
		}
		if record.OwnerScope == domain.OwnerScopeUser && (caller.TenantKey || record.CreatedByActorID != caller.MemberID) {
			return public.ErrNotFound()
		}
		if record.WorkspaceID != uuid.Nil() {
			ws, e := s.VisibleRegistrationTx(rCtx, r, tenant, public.WorkspaceIDFromUUID(record.WorkspaceID), caller)
			if e != nil {
				return e
			}
			record.OwnerScope = ws.OwnerScope
		}
		return nil
	})
	if err != nil {
		return ConnectStatus{}, err
	}
	return ConnectStatus{
		ID:            record.ID,
		Status:        record.Status,
		ExpiresAt:     record.ExpiresAt,
		WorkspaceID:   record.WorkspaceID,
		WorkspaceName: record.WorkspaceName,
		OwnerScope:    record.OwnerScope,
	}, nil
}

// RedeemConnectToken exchanges a single-use enrollment token for a newly registered
// workspace and one-time machine credential token.
func (s *Service) RedeemConnectToken(ctx context.Context, rawToken, rawName string) (RedeemedConnectToken, error) {
	return s.RedeemScoped(ctx, rawToken, rawName, domain.OwnerScopeUser)
}

// RedeemScoped compares the requested scope before consuming the token.
func (s *Service) RedeemScoped(ctx context.Context, rawToken, rawName string, scope domain.OwnerScope) (RedeemedConnectToken, error) {
	found, err := s.lookupPendingEnrollment(ctx, rawToken)
	if err != nil {
		return RedeemedConnectToken{}, err
	}
	if found.OwnerScope != scope {
		return RedeemedConnectToken{}, invalidConnectToken()
	}
	return s.commitEnrollmentRedemption(ctx, found, sanitizeFallbackName(rawName))
}

func (s *Service) lookupPendingEnrollment(ctx context.Context, rawToken string) (store.Enrollment, error) {
	if err := rejectIdentified(ctx); err != nil {
		return store.Enrollment{}, err
	}
	if !iampub.ValidEnvironment(s.environment) {
		return store.Enrollment{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace connect environment is not configured")
	}
	ip := iampub.RateIPKey(authctx.ClientMetaFromContext(ctx).ClientIP)
	if err := s.allowRate(ctx, bucketRedeemConnectIP, ip, redeemConnectIPLimit); err != nil {
		return store.Enrollment{}, err
	}
	token := strings.TrimSpace(rawToken)
	prefix, ok := crypto.VerifyStructuredTokenCRC32(token)
	if !ok || prefix != enrollmentTokenPrefix+s.environment {
		return store.Enrollment{}, invalidConnectToken()
	}
	if s.globalRead == nil || s.Store == nil {
		return store.Enrollment{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace connect lookup is not configured")
	}
	digest := crypto.SHA256Sum(token)
	var found store.Enrollment
	err := s.globalRead.WithinGlobalRead(ctx, nil, func(readCtx context.Context, r db.GlobalReader) error {
		var findErr error
		found, findErr = s.Store.FindEnrollmentByDigest(readCtx, r, digest[:])
		return findErr
	})
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Kind == apperr.KindNotFound {
			return store.Enrollment{}, invalidConnectToken()
		}
		return store.Enrollment{}, apperr.Wrap(err, apperr.KindDependency, public.CodeStoreFailed, "workspace connect lookup unavailable").WithRetryable(true)
	}
	if rateErr := s.allowRate(ctx, bucketRedeemConnectTenant, found.TenantID.String(), redeemConnectTenantLimit); rateErr != nil {
		return store.Enrollment{}, rateErr
	}
	if !s.activeTenant(ctx, found.TenantID) {
		return store.Enrollment{}, invalidConnectToken()
	}
	if found.Status != store.EnrollmentStatusPending || found.Environment != s.environment {
		return store.Enrollment{}, invalidConnectToken()
	}
	return found, nil
}

func (s *Service) commitEnrollmentRedemption(ctx context.Context, found store.Enrollment, fallbackName string) (RedeemedConnectToken, error) {
	credToken, credPrefix, credDigest, err := crypto.GenerateStructuredToken(credentialTokenPrefix+s.environment, 0)
	if err != nil {
		return RedeemedConnectToken{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate machine credential")
	}
	now := s.Now().UTC()
	var result RedeemedConnectToken
	err = s.WriteTx(ctx, found.TenantID, func(txCtx context.Context, tx db.Tx) error {
		locked, lockErr := s.lockRedeemable(txCtx, tx, found)
		if lockErr != nil {
			return lockErr
		}
		displayName := resolveRedeemDisplayName(locked, fallbackName)
		candidate, regErr := domain.NewRegistration(locked.TenantID, displayName, locked.OwnerScope, locked.CreatedByActorID, now)
		if regErr != nil {
			return regErr
		}
		ws, wsErr := s.Store.InsertWorkspace(txCtx, tx, candidate)
		if wsErr != nil {
			return wsErr
		}
		cred := domain.WorkspaceCredential{
			ID:          domain.NewCredentialID(),
			TenantID:    locked.TenantID,
			WorkspaceID: ws.ID,
			TokenPrefix: credPrefix,
			Environment: s.environment,
			CreatedBy:   locked.CreatedByActorID,
			CreatedAt:   now,
		}
		if _, credErr := s.Store.InsertCredential(txCtx, tx, cred, credDigest[:]); credErr != nil {
			return credErr
		}
		if _, redeemErr := s.Store.RedeemEnrollment(txCtx, tx, locked.TenantID, locked.ID, ws.ID.UUID()); redeemErr != nil {
			return invalidConnectToken()
		}
		result = RedeemedConnectToken{
			WorkspaceID:     ws.ID,
			WorkspaceName:   ws.Name,
			TenantID:        locked.TenantID,
			CredentialToken: credToken,
			OwnerScope:      ws.OwnerScope,
		}
		return nil
	})
	if err != nil {
		return RedeemedConnectToken{}, err
	}
	return result, nil
}

func resolveRedeemDisplayName(locked store.Enrollment, fallbackName string) string {
	if locked.DisplayName != "" {
		return locked.DisplayName
	}
	if fallbackName != "" {
		return fallbackName
	}
	return "workspace-" + locked.ID.String()[:8]
}

// FormatOneLineConnectCommand builds the secret-free POSIX native installer and setup command.
// The one-time enrollment code is never accepted by or embedded in this command.
func FormatOneLineConnectCommand(target clientdist.InstallTarget, origin, workdir string, scope domain.OwnerScope) (string, error) {
	return connectcommand.FormatPOSIX(target, origin, workdir, scope == domain.OwnerScopeTenant)
}

func powerShellCommand(target clientdist.InstallTarget, origin, workdir string, scope domain.OwnerScope) (string, error) {
	return connectcommand.FormatPowerShell(target, origin, workdir, scope == domain.OwnerScopeTenant)
}

func (s *Service) resolveConnectOrigin(rawOrigin string) (string, error) {
	candidate := strings.TrimSpace(rawOrigin)
	if candidate == "" {
		candidate = strings.TrimSpace(s.publicBaseURL)
	}
	if candidate == "" {
		return "", fieldInvalid("server_origin", apperr.ViolationRequired, "server_origin is required")
	}
	normalized, ok := normalizeConnectOrigin(candidate)
	if !ok {
		return "", fieldInvalid("server_origin", apperr.ViolationInvalidFormat, "server_origin must use HTTPS or local loopback HTTP")
	}
	return normalized, nil
}

func normalizeConnectOrigin(raw string) (string, bool) {
	return connectcommand.NormalizeOrigin(raw)
}

func normalizeOptionalWorkspaceName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if utf8.RuneCountInString(trimmed) > maxConnectNameRunes || connectcommand.HasDisallowedControl(trimmed) || connectcommand.ContainsSecretMarker(trimmed) {
		return "", fieldInvalid("name", apperr.ViolationInvalidFormat, "workspace name is invalid")
	}
	return trimmed, nil
}

func normalizeOptionalWorkdir(raw string) (string, error) {
	trimmed, err := connectcommand.ValidateWorkdir(raw)
	if err != nil {
		return "", fieldInvalid("workdir", apperr.ViolationInvalidFormat, "workdir is invalid")
	}
	return trimmed, nil
}

func sanitizeFallbackName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || connectcommand.HasDisallowedControl(trimmed) || connectcommand.ContainsSecretMarker(trimmed) {
		return ""
	}
	if utf8.RuneCountInString(trimmed) <= maxConnectNameRunes {
		return trimmed
	}
	runes := []rune(trimmed)
	return string(runes[:maxConnectNameRunes])
}

func invalidConnectToken() error {
	return apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid or expired connect token")
}

func (s *Service) lockRedeemable(txCtx context.Context, tx db.Tx, found store.Enrollment) (store.Enrollment, error) {
	requiredPerm := public.PermUse
	if found.OwnerScope == domain.OwnerScopeTenant {
		requiredPerm = public.PermManage
	}
	creator := domain.Caller{MemberID: found.CreatedByActorID}
	if memberErr := s.LockMemberPermission(txCtx, tx, found.TenantID, creator, public.PermUse); memberErr != nil {
		return store.Enrollment{}, invalidConnectToken()
	}
	locked, lockErr := s.Store.LockEnrollmentForRedeem(txCtx, tx, found.TenantID, found.ID)
	if lockErr != nil {
		return store.Enrollment{}, invalidConnectToken()
	}
	if locked.Status != store.EnrollmentStatusPending || locked.Environment != s.environment ||
		locked.OwnerScope != found.OwnerScope || locked.CreatedByActorID != found.CreatedByActorID {
		return store.Enrollment{}, invalidConnectToken()
	}
	if s.CheckMember(txCtx, tx, found.TenantID, creator) != nil || (requiredPerm == public.PermManage && s.CheckMemberPermission(txCtx, tx, found.TenantID, creator, requiredPerm) != nil) {
		return store.Enrollment{}, invalidConnectToken()
	}
	return locked, nil
}
