// Package authctxtest provides principal builders and thread-safe in-memory AdminAuditor fakes for unit tests.
package authctxtest

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var (
	_ authctx.AdminAuditor             = (*FakeAdminAuditor)(nil)
	_ authctx.AdminAuditor             = (*FakeTxAdminAuditor)(nil)
	_ authctx.TxAdminAuditor           = (*FakeTxAdminAuditor)(nil)
	_ authctx.StaffAuditCommitObserver = (*FakeTxAdminAuditor)(nil)
	_ authctx.DurableAdminAuditor      = (*FakeTxAdminAuditor)(nil)
)

// FailureRecord captures a best-effort failure audit notification recorded by FakeTxAdminAuditor.
type FailureRecord struct {
	// Input is the cloned AdminAuditInput passed to RecordStaffAuditFailureBestEffort.
	Input authctx.AdminAuditInput
	// Cause is the underlying error passed to RecordStaffAuditFailureBestEffort.
	Cause error
	// CauseMessage holds Cause.Error() when Cause is non-nil, or empty otherwise.
	CauseMessage string
}

// FakeAdminAuditor is a thread-safe in-memory fake implementing only authctx.AdminAuditor.
// It intentionally does not implement authctx.TxAdminAuditor so tests can exercise legacy
// non-transactional audit fallback paths cleanly.
type FakeAdminAuditor struct {
	mu sync.Mutex

	// ScopeErr causes WithAdminAuditScope to fail immediately before invoking fn when non-nil.
	ScopeErr error
	// RequireReason enforces authctx.RequireAuditReason validation on AdminAuditInput.Reason before invoking fn.
	RequireReason bool
	// ReceiptID optionally fixes the EventID stamped onto the AdminAuditReceipt attached to ctx.
	// When zero, a fresh UUIDv7 is generated per call.
	ReceiptID uuid.UUID

	scopeInputs []authctx.AdminAuditInput
}

// FakeTxAdminAuditor is a thread-safe in-memory fake implementing authctx.AdminAuditor,
// authctx.TxAdminAuditor, and authctx.StaffAuditCommitObserver.
type FakeTxAdminAuditor struct {
	mu sync.Mutex

	// ScopeErr causes WithAdminAuditScope to fail immediately before invoking fn when non-nil.
	ScopeErr error
	// TxErr causes RecordStaffAuditGlobalTx to fail when non-nil.
	TxErr error
	// NotDurable marks receipts produced by WithAdminAuditScope and RecordStaffAuditGlobalTx as non-durable (Durable=false).
	// When false, generated receipts default to Durable=true.
	NotDurable bool
	// RequireReason enforces authctx.RequireAuditReason validation on AdminAuditInput.Reason in scope and tx methods.
	RequireReason bool
	// ReceiptID optionally fixes the EventID stamped onto generated AdminAuditReceipt values.
	// When zero, a fresh UUIDv7 is generated per call.
	ReceiptID uuid.UUID
	// OnFailure optionally runs outside the internal mutex after RecordStaffAuditFailureBestEffort records a failure.
	OnFailure func(ctx context.Context, in authctx.AdminAuditInput, cause error)

	scopeInputs []authctx.AdminAuditInput
	txInputs    []authctx.AdminAuditInput
	failures    []FailureRecord
	committed   []authctx.AdminAuditReceipt
}

// Customer builds a PlaneCustomer AuthContext with CredentialSession.
// When userID is zero, a fresh UUIDv7 is generated automatically.
func Customer(userID, teamID uuid.UUID, perms ...authctx.Permission) authctx.AuthContext {
	if userID == uuid.Nil() {
		userID = uuid.NewV7()
	}
	return authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        userID,
		TeamID:         teamID,
		Permissions:    slices.Clone(perms),
	}
}

// Staff builds a PlaneStaff AuthContext with CredentialStaffSession.
// When staffID is zero, a fresh UUIDv7 is generated automatically.
// When role is empty, it defaults to string(authctx.StaffReadOnly).
func Staff(staffID uuid.UUID, role string, perms ...authctx.Permission) authctx.AuthContext {
	if staffID == uuid.Nil() {
		staffID = uuid.NewV7()
	}
	if role == "" {
		role = string(authctx.StaffReadOnly)
	}
	return authctx.AuthContext{
		Plane:          authctx.PlaneStaff,
		CredentialKind: authctx.CredentialStaffSession,
		ActorID:        staffID,
		StaffRole:      role,
		Permissions:    slices.Clone(perms),
	}
}

// Machine builds a PlaneMachine AuthContext with the provided CredentialKind.
// When actorID is zero, a fresh UUIDv7 is generated automatically.
// When kind is empty, it defaults to authctx.CredentialPAT.
func Machine(actorID, teamID uuid.UUID, kind authctx.CredentialKind, perms ...authctx.Permission) authctx.AuthContext {
	if actorID == uuid.Nil() {
		actorID = uuid.NewV7()
	}
	if kind == "" {
		kind = authctx.CredentialPAT
	}
	return authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: kind,
		ActorID:        actorID,
		TeamID:         teamID,
		Permissions:    slices.Clone(perms),
	}
}

// WithCustomer attaches a Customer AuthContext built by Customer onto ctx.
func WithCustomer(ctx context.Context, userID, teamID uuid.UUID, perms ...authctx.Permission) context.Context {
	return authctx.WithContext(ctx, Customer(userID, teamID, perms...))
}

// WithStaff attaches a Staff AuthContext built by Staff onto ctx.
func WithStaff(ctx context.Context, staffID uuid.UUID, role string, perms ...authctx.Permission) context.Context {
	return authctx.WithContext(ctx, Staff(staffID, role, perms...))
}

// WithMachine attaches a Machine AuthContext built by Machine onto ctx.
func WithMachine(ctx context.Context, actorID, teamID uuid.UUID, kind authctx.CredentialKind, perms ...authctx.Permission) context.Context {
	return authctx.WithContext(ctx, Machine(actorID, teamID, kind, perms...))
}

// WithAdminAuditScope records in, attaches a generated AdminAuditReceipt onto ctx, and invokes fn.
func (f *FakeAdminAuditor) WithAdminAuditScope(
	ctx context.Context,
	in authctx.AdminAuditInput,
	fn func(context.Context) error,
) error {
	if fn == nil {
		return apperr.New(apperr.KindInternal, authctx.CodeInvalidAuditScope, "audit scope callback is required")
	}

	f.mu.Lock()
	scopeErr := f.ScopeErr
	requireReason := f.RequireReason
	receiptID := f.ReceiptID
	if requireReason {
		if _, err := authctx.RequireAuditReason(in.Reason); err != nil {
			f.mu.Unlock()
			return err
		}
	}
	f.scopeInputs = append(f.scopeInputs, cloneAuditInput(in))
	f.mu.Unlock()

	if scopeErr != nil {
		return scopeErr
	}

	scopedCtx := authctx.WithAdminAuditReceipt(ctx, buildReceipt(ctx, in.Action, receiptID, true))
	return fn(scopedCtx)
}

// ScopeCalls returns the number of recorded WithAdminAuditScope invocations.
func (f *FakeAdminAuditor) ScopeCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.scopeInputs)
}

// Inputs returns a defensive copy of all AdminAuditInput values recorded by WithAdminAuditScope.
func (f *FakeAdminAuditor) Inputs() []authctx.AdminAuditInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return cloneAuditInputs(f.scopeInputs)
}

// Reset clears all recorded scope invocations while preserving configured options.
func (f *FakeAdminAuditor) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scopeInputs = nil
}

// WithAdminAuditScope records in, attaches a generated AdminAuditReceipt onto ctx, and invokes fn.
func (f *FakeTxAdminAuditor) WithAdminAuditScope(
	ctx context.Context,
	in authctx.AdminAuditInput,
	fn func(context.Context) error,
) error {
	if fn == nil {
		return apperr.New(apperr.KindInternal, authctx.CodeInvalidAuditScope, "audit scope callback is required")
	}

	f.mu.Lock()
	scopeErr := f.ScopeErr
	requireReason := f.RequireReason
	notDurable := f.NotDurable
	receiptID := f.ReceiptID
	if requireReason {
		if _, err := authctx.RequireAuditReason(in.Reason); err != nil {
			f.mu.Unlock()
			return err
		}
	}
	f.scopeInputs = append(f.scopeInputs, cloneAuditInput(in))
	f.mu.Unlock()

	if scopeErr != nil {
		return scopeErr
	}

	scopedCtx := authctx.WithAdminAuditReceipt(ctx, buildReceipt(ctx, in.Action, receiptID, !notDurable))
	return fn(scopedCtx)
}

// RecordStaffAuditGlobalTx records in and returns a generated AdminAuditReceipt (or TxErr when configured).
func (f *FakeTxAdminAuditor) RecordStaffAuditGlobalTx(
	ctx context.Context,
	_ db.GlobalTx,
	in authctx.AdminAuditInput,
) (authctx.AdminAuditReceipt, error) {
	f.mu.Lock()
	txErr := f.TxErr
	requireReason := f.RequireReason
	notDurable := f.NotDurable
	receiptID := f.ReceiptID
	if requireReason {
		if _, err := authctx.RequireAuditReason(in.Reason); err != nil {
			f.mu.Unlock()
			return authctx.AdminAuditReceipt{}, err
		}
	}
	f.txInputs = append(f.txInputs, cloneAuditInput(in))
	f.mu.Unlock()

	if txErr != nil {
		return authctx.AdminAuditReceipt{}, txErr
	}

	return buildReceipt(ctx, in.Action, receiptID, !notDurable), nil
}

// RecordStaffAuditFailureBestEffort captures a failed staff operation notification and invokes OnFailure when set.
func (f *FakeTxAdminAuditor) RecordStaffAuditFailureBestEffort(
	ctx context.Context,
	in authctx.AdminAuditInput,
	cause error,
) {
	cloned := cloneAuditInput(in)
	rec := FailureRecord{
		Input: cloned,
		Cause: cause,
	}
	if cause != nil {
		rec.CauseMessage = cause.Error()
	}

	f.mu.Lock()
	f.failures = append(f.failures, rec)
	onFailure := f.OnFailure
	f.mu.Unlock()

	if onFailure != nil {
		onFailure(ctx, cloneAuditInput(cloned), cause)
	}
}

// RecordStaffAuditCommitted records a post-commit staff audit receipt notification.
func (f *FakeTxAdminAuditor) RecordStaffAuditCommitted(_ context.Context, receipt authctx.AdminAuditReceipt) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.committed = append(f.committed, receipt)
}

// DurableAuditor implements authctx.DurableAdminAuditor, reporting !f.NotDurable.
func (f *FakeTxAdminAuditor) DurableAuditor() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.NotDurable
}

// ScopeCalls returns the number of recorded WithAdminAuditScope invocations.
func (f *FakeTxAdminAuditor) ScopeCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.scopeInputs)
}

// TxCalls returns the number of recorded RecordStaffAuditGlobalTx invocations.
func (f *FakeTxAdminAuditor) TxCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.txInputs)
}

// FailureCalls returns the number of recorded RecordStaffAuditFailureBestEffort invocations.
func (f *FakeTxAdminAuditor) FailureCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.failures)
}

// CommitCalls returns the number of recorded RecordStaffAuditCommitted invocations.
func (f *FakeTxAdminAuditor) CommitCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.committed)
}

// ScopeInputs returns a defensive copy of all AdminAuditInput values recorded by WithAdminAuditScope.
func (f *FakeTxAdminAuditor) ScopeInputs() []authctx.AdminAuditInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return cloneAuditInputs(f.scopeInputs)
}

// TxInputs returns a defensive copy of all AdminAuditInput values recorded by RecordStaffAuditGlobalTx.
func (f *FakeTxAdminAuditor) TxInputs() []authctx.AdminAuditInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return cloneAuditInputs(f.txInputs)
}

// FailureInputs returns a defensive copy of all AdminAuditInput values recorded by RecordStaffAuditFailureBestEffort.
func (f *FakeTxAdminAuditor) FailureInputs() []authctx.AdminAuditInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.failures) == 0 {
		return nil
	}
	out := make([]authctx.AdminAuditInput, len(f.failures))
	for i, rec := range f.failures {
		out[i] = cloneAuditInput(rec.Input)
	}
	return out
}

// FailureRecords returns a defensive copy of all failure records captured by RecordStaffAuditFailureBestEffort.
func (f *FakeTxAdminAuditor) FailureRecords() []FailureRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.failures) == 0 {
		return nil
	}
	out := make([]FailureRecord, len(f.failures))
	for i, rec := range f.failures {
		out[i] = FailureRecord{
			Input:        cloneAuditInput(rec.Input),
			Cause:        rec.Cause,
			CauseMessage: rec.CauseMessage,
		}
	}
	return out
}

// Committed returns the EventID values of all receipts recorded by RecordStaffAuditCommitted in order.
func (f *FakeTxAdminAuditor) Committed() []uuid.UUID {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.committed) == 0 {
		return nil
	}
	out := make([]uuid.UUID, len(f.committed))
	for i, rec := range f.committed {
		out[i] = rec.EventID
	}
	return out
}

// CommittedReceipts returns a defensive copy of all receipts recorded by RecordStaffAuditCommitted.
func (f *FakeTxAdminAuditor) CommittedReceipts() []authctx.AdminAuditReceipt {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.committed)
}

// Reset clears all recorded scope, transaction, failure, and commit history while preserving configured options.
func (f *FakeTxAdminAuditor) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scopeInputs = nil
	f.txInputs = nil
	f.failures = nil
	f.committed = nil
}

func buildReceipt(ctx context.Context, action string, receiptID uuid.UUID, durable bool) authctx.AdminAuditReceipt {
	eventID := receiptID
	if eventID == uuid.Nil() {
		eventID = uuid.NewV7()
	}
	ac, _ := authctx.FromContext(ctx)
	return authctx.AdminAuditReceipt{
		EventID:    eventID,
		StaffID:    ac.ActorID,
		Action:     action,
		OccurredAt: time.Now().UTC(),
		Durable:    durable,
	}
}

func cloneAuditInput(in authctx.AdminAuditInput) authctx.AdminAuditInput {
	out := in
	if in.TargetTeamID != nil {
		id := *in.TargetTeamID
		out.TargetTeamID = &id
	}
	if in.ImpersonatorStaffID != nil {
		id := *in.ImpersonatorStaffID
		out.ImpersonatorStaffID = &id
	}
	if in.Metadata != nil {
		out.Metadata = maps.Clone(in.Metadata)
	}
	return out
}

func cloneAuditInputs(src []authctx.AdminAuditInput) []authctx.AdminAuditInput {
	if len(src) == 0 {
		return nil
	}
	out := make([]authctx.AdminAuditInput, len(src))
	for i, in := range src {
		out[i] = cloneAuditInput(in)
	}
	return out
}
