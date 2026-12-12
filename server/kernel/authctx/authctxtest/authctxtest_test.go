package authctxtest_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestPrincipalAndContextBuilders(t *testing.T) {
	t.Parallel()

	teamID := uuid.NewV7()
	userID := uuid.NewV7()
	staffID := uuid.NewV7()
	machineID := uuid.NewV7()

	// Customer auto-generates nil ActorID and preserves nil/explicit TeamID + permissions.
	custAuto := authctxtest.Customer(uuid.Nil(), uuid.Nil(), authctx.SelfRead)
	if custAuto.Plane != authctx.PlaneCustomer || custAuto.CredentialKind != authctx.CredentialSession {
		t.Fatalf("unexpected Customer plane/kind: %+v", custAuto)
	}
	if custAuto.ActorID == uuid.Nil() || custAuto.TeamID != uuid.Nil() {
		t.Fatalf("unexpected Customer IDs: actor=%s team=%s", custAuto.ActorID, custAuto.TeamID)
	}
	if !slices.Equal(custAuto.Permissions, []authctx.Permission{authctx.SelfRead}) {
		t.Fatalf("unexpected Customer perms: %v", custAuto.Permissions)
	}

	custCtx := authctxtest.WithCustomer(t.Context(), userID, teamID, "iam:team:read")
	gotCust, ok := authctx.FromContext(custCtx)
	if !ok || gotCust.ActorID != userID || gotCust.TeamID != teamID || gotCust.Plane != authctx.PlaneCustomer {
		t.Fatalf("WithCustomer round-trip mismatch: ok=%v ac=%+v", ok, gotCust)
	}
	if err := authctx.Authorize(custCtx, "iam:team:read"); err != nil {
		t.Fatalf("expected Customer ctx to authorize granted perm: %v", err)
	}

	// Staff auto-generates nil ActorID and defaults empty role to string(authctx.StaffReadOnly).
	staffDefault := authctxtest.Staff(uuid.Nil(), "")
	if staffDefault.Plane != authctx.PlaneStaff || staffDefault.CredentialKind != authctx.CredentialStaffSession {
		t.Fatalf("unexpected Staff plane/kind: %+v", staffDefault)
	}
	if staffDefault.ActorID == uuid.Nil() || staffDefault.StaffRole != string(authctx.StaffReadOnly) {
		t.Fatalf("unexpected Staff defaults: actor=%s role=%q", staffDefault.ActorID, staffDefault.StaffRole)
	}
	if len(staffDefault.Permissions) != 0 {
		t.Fatalf("expected no default staff perms when omitted, got %v", staffDefault.Permissions)
	}

	staffCtx := authctxtest.WithStaff(t.Context(), staffID, "SUPERADMIN", authctx.StaffReadOnly, authctx.StaffWrite)
	gotStaff, ok := authctx.FromContext(staffCtx)
	if !ok || gotStaff.ActorID != staffID || gotStaff.StaffRole != "SUPERADMIN" {
		t.Fatalf("WithStaff round-trip mismatch: ok=%v ac=%+v", ok, gotStaff)
	}
	if err := authctx.Authorize(staffCtx, authctx.StaffWrite); err != nil {
		t.Fatalf("expected Staff ctx to authorize StaffWrite: %v", err)
	}

	// Machine auto-generates nil ActorID and defaults empty CredentialKind to CredentialPAT.
	machDefault := authctxtest.Machine(uuid.Nil(), uuid.Nil(), "", authctx.SelfRead)
	if machDefault.Plane != authctx.PlaneMachine || machDefault.CredentialKind != authctx.CredentialPAT || machDefault.ActorID == uuid.Nil() {
		t.Fatalf("unexpected Machine defaults: %+v", machDefault)
	}

	machCtx := authctxtest.WithMachine(t.Context(), machineID, teamID, authctx.CredentialTeamAPIKey, "iam:team:read")
	gotMach, ok := authctx.FromContext(machCtx)
	if !ok || gotMach.ActorID != machineID || gotMach.TeamID != teamID || gotMach.CredentialKind != authctx.CredentialTeamAPIKey {
		t.Fatalf("WithMachine round-trip mismatch: ok=%v ac=%+v", ok, gotMach)
	}
	if err := authctx.AuthorizeTeam(machCtx, true, "iam:team:read"); err != nil {
		t.Fatalf("expected Machine ctx to pass machine-allowed route: %v", err)
	}
	_ = apperrtest.RequireCode(t, authctx.AuthorizeTeam(machCtx, false, "iam:team:read"), authctx.CodeCustomerOnly)
}

func TestFakeAdminAuditorIsLegacyOnlyAndRecordsCalls(t *testing.T) {
	t.Parallel()

	aud := &authctxtest.FakeAdminAuditor{}
	if _, ok := any(aud).(authctx.TxAdminAuditor); ok {
		t.Fatal("FakeAdminAuditor must NOT implement authctx.TxAdminAuditor")
	}
	if _, ok := any(aud).(authctx.StaffAuditCommitObserver); ok {
		t.Fatal("FakeAdminAuditor must NOT implement authctx.StaffAuditCommitObserver")
	}
	if _, ok := any(aud).(authctx.DurableAdminAuditor); ok {
		t.Fatal("FakeAdminAuditor must NOT implement authctx.DurableAdminAuditor")
	}

	staffID := uuid.NewV7()
	staffCtx := authctxtest.WithStaff(t.Context(), staffID, "ADMIN", authctx.StaffWrite)
	teamID := uuid.NewV7()
	meta := map[string]any{"k": "v1"}
	in := authctx.AdminAuditInput{
		TargetTeamID: &teamID,
		Action:       "iam.staff.team.update",
		TargetType:   "TEAM",
		TargetID:     teamID.String(),
		Reason:       "ticket #10",
		Metadata:     meta,
	}

	// Nil callback fails closed.
	_ = apperrtest.RequireError(t, aud.WithAdminAuditScope(staffCtx, in, nil), apperr.KindInternal, authctx.CodeInvalidAuditScope)

	// Happy path attaches receipt and defensively clones input.
	fixedID := uuid.NewV7()
	aud.ReceiptID = fixedID
	var gotReceipt authctx.AdminAuditReceipt
	if err := aud.WithAdminAuditScope(staffCtx, in, func(scopedCtx context.Context) error {
		var ok bool
		gotReceipt, ok = authctx.AdminAuditReceiptFromContext(scopedCtx)
		if !ok {
			t.Fatal("expected AdminAuditReceipt in scoped context")
		}
		return nil
	}); err != nil {
		t.Fatalf("WithAdminAuditScope failed: %v", err)
	}
	if gotReceipt.EventID != fixedID || gotReceipt.StaffID != staffID || gotReceipt.Action != in.Action || !gotReceipt.Durable {
		t.Fatalf("unexpected receipt: %+v", gotReceipt)
	}

	// Mutating caller metadata after call must not alter recorded snapshot.
	meta["k"] = "mutated"
	if aud.ScopeCalls() != 1 {
		t.Fatalf("ScopeCalls = %d, want 1", aud.ScopeCalls())
	}
	inputs := aud.Inputs()
	if len(inputs) != 1 || inputs[0].Metadata["k"] != "v1" {
		t.Fatalf("recorded input not cloned defensively: %+v", inputs)
	}

	// RequireReason enforces RequireAuditReason before recording or invoking fn.
	aud.RequireReason = true
	badIn := in
	badIn.Reason = "no"
	_ = apperrtest.RequireError(t, aud.WithAdminAuditScope(staffCtx, badIn, func(context.Context) error {
		t.Fatal("fn must not run on invalid reason")
		return nil
	}), apperr.KindInvalidInput, authctx.CodeInvalidAuditReason)
	if aud.ScopeCalls() != 1 {
		t.Fatalf("invalid reason must not increment ScopeCalls, got %d", aud.ScopeCalls())
	}

	// ScopeErr fails before invoking fn while recording the attempted call.
	boom := errors.New("scope denied")
	aud.ScopeErr = boom
	if err := aud.WithAdminAuditScope(staffCtx, in, func(context.Context) error {
		t.Fatal("fn must not run when ScopeErr is set")
		return nil
	}); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if aud.ScopeCalls() != 2 {
		t.Fatalf("ScopeCalls = %d, want 2", aud.ScopeCalls())
	}

	// Reset clears recorded history but keeps configured options.
	aud.Reset()
	if aud.ScopeCalls() != 0 || len(aud.Inputs()) != 0 {
		t.Fatalf("expected empty state after Reset, calls=%d inputs=%v", aud.ScopeCalls(), aud.Inputs())
	}
	if !aud.RequireReason || !errors.Is(aud.ScopeErr, boom) {
		t.Fatal("Reset must preserve configured options")
	}
}

func TestFakeTxAdminAuditorContractsAndLifecycle(t *testing.T) {
	t.Parallel()

	staffID := uuid.NewV7()
	staffCtx := authctxtest.WithStaff(t.Context(), staffID, "ADMIN", authctx.StaffWrite)
	validIn := authctx.AdminAuditInput{
		Action:     "iam.staff.setting.update",
		TargetType: "SETTING",
		TargetID:   "setting-1",
		Reason:     "ticket #42",
	}

	aud := &authctxtest.FakeTxAdminAuditor{RequireReason: true}
	txw := dbtest.NewFakeTransactor()

	// 1. Atomic happy path records TxInput and post-commit receipt once.
	fixedID := uuid.NewV7()
	aud.ReceiptID = fixedID
	if err := authctx.WithinAuditedGlobalTx(staffCtx, aud, txw, validIn, func(context.Context, db.GlobalTx) error {
		return nil
	}); err != nil {
		t.Fatalf("WithinAuditedGlobalTx failed: %v", err)
	}
	if aud.TxCalls() != 1 || aud.CommitCalls() != 1 || aud.FailureCalls() != 0 || aud.ScopeCalls() != 0 {
		t.Fatalf("unexpected counts: scope=%d tx=%d fail=%d commit=%d",
			aud.ScopeCalls(), aud.TxCalls(), aud.FailureCalls(), aud.CommitCalls())
	}
	if !slices.Equal(aud.Committed(), []uuid.UUID{fixedID}) {
		t.Fatalf("Committed = %v, want [%s]", aud.Committed(), fixedID)
	}
	receipts := aud.CommittedReceipts()
	if len(receipts) != 1 || !receipts[0].Durable || receipts[0].StaffID != staffID || receipts[0].Action != validIn.Action {
		t.Fatalf("unexpected committed receipts: %+v", receipts)
	}
	if txInputs := aud.TxInputs(); len(txInputs) != 1 || txInputs[0].Action != validIn.Action {
		t.Fatalf("unexpected TxInputs: %+v", txInputs)
	}

	// 2. NotDurable sets Durable=false on receipts and DurableAuditor()=false.
	if !authctx.IsDurableAdminAuditor(aud) {
		t.Fatal("expected FakeTxAdminAuditor to report DurableAuditor()=true by default")
	}
	aud.NotDurable = true
	if authctx.IsDurableAdminAuditor(aud) {
		t.Fatal("expected FakeTxAdminAuditor{NotDurable: true} to report DurableAuditor()=false")
	}
	aud.ReceiptID = uuid.Nil()
	rec, err := aud.RecordStaffAuditGlobalTx(staffCtx, dbtest.FakeGlobalTx(), validIn)
	if err != nil {
		t.Fatalf("RecordStaffAuditGlobalTx(NotDurable) failed: %v", err)
	}
	if rec.EventID == uuid.Nil() || rec.Durable {
		t.Fatalf("expected non-nil EventID and Durable=false, got %+v", rec)
	}
	aud.NotDurable = false

	// 3. RequireReason rejects invalid reason in both Scope and GlobalTx paths.
	badIn := validIn
	badIn.Reason = "x"
	_, err = aud.RecordStaffAuditGlobalTx(staffCtx, dbtest.FakeGlobalTx(), badIn)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, authctx.CodeInvalidAuditReason)
	err = aud.WithAdminAuditScope(staffCtx, badIn, func(context.Context) error { return nil })
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, authctx.CodeInvalidAuditReason)

	// 4. TxErr fails RecordStaffAuditGlobalTx and skips post-commit observer.
	txBoom := errors.New("audit insert failed")
	aud.TxErr = txBoom
	if err := authctx.WithinAuditedGlobalTx(staffCtx, aud, txw, validIn, func(context.Context, db.GlobalTx) error {
		return nil
	}); !errors.Is(err, txBoom) {
		t.Fatalf("err = %v, want txBoom", err)
	}
	if aud.CommitCalls() != 1 || aud.FailureCalls() != 0 {
		t.Fatalf("TxErr must skip commit and best-effort failure: commit=%d fail=%d", aud.CommitCalls(), aud.FailureCalls())
	}
	aud.TxErr = nil

	// 5. Business error triggers RecordStaffAuditFailureBestEffort and OnFailure callback.
	bizBoom := apperr.New(apperr.KindConflict, "test.conflict", "conflict")
	var onFailureCalled bool
	aud.OnFailure = func(_ context.Context, gotIn authctx.AdminAuditInput, gotErr error) {
		onFailureCalled = gotIn.Action == validIn.Action && errors.Is(gotErr, bizBoom)
	}
	if err := authctx.WithinAuditedGlobalTx(staffCtx, aud, txw, validIn, func(context.Context, db.GlobalTx) error {
		return bizBoom
	}); !errors.Is(err, bizBoom) {
		t.Fatalf("err = %v, want bizBoom", err)
	}
	if !onFailureCalled || aud.FailureCalls() != 1 {
		t.Fatalf("expected failure capture: onFailure=%v failCalls=%d", onFailureCalled, aud.FailureCalls())
	}
	failRecs := aud.FailureRecords()
	if len(failRecs) != 1 || !errors.Is(failRecs[0].Cause, bizBoom) || failRecs[0].CauseMessage != bizBoom.Error() {
		t.Fatalf("unexpected FailureRecords: %+v", failRecs)
	}
	if failInputs := aud.FailureInputs(); len(failInputs) != 1 || failInputs[0].Action != validIn.Action {
		t.Fatalf("unexpected FailureInputs: %+v", failInputs)
	}

	// 6. Direct WithAdminAuditScope path records ScopeInputs and respects ScopeErr.
	if err := aud.WithAdminAuditScope(staffCtx, validIn, func(scopedCtx context.Context) error {
		r, ok := authctx.AdminAuditReceiptFromContext(scopedCtx)
		if !ok || !r.Durable {
			t.Fatalf("expected durable receipt in scopedCtx, got ok=%v r=%+v", ok, r)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithAdminAuditScope failed: %v", err)
	}
	if aud.ScopeCalls() != 1 || len(aud.ScopeInputs()) != 1 {
		t.Fatalf("unexpected scope state: calls=%d inputs=%+v", aud.ScopeCalls(), aud.ScopeInputs())
	}
	scopeBoom := errors.New("scope err")
	aud.ScopeErr = scopeBoom
	if err := aud.WithAdminAuditScope(staffCtx, validIn, func(context.Context) error {
		t.Fatal("fn must not execute when ScopeErr is set")
		return nil
	}); !errors.Is(err, scopeBoom) {
		t.Fatalf("err = %v, want scopeBoom", err)
	}
	aud.ScopeErr = nil

	// 7. Reset clears all captured history cleanly.
	aud.Reset()
	if aud.ScopeCalls() != 0 || aud.TxCalls() != 0 || aud.FailureCalls() != 0 || aud.CommitCalls() != 0 {
		t.Fatalf("expected zero counts after Reset: scope=%d tx=%d fail=%d commit=%d",
			aud.ScopeCalls(), aud.TxCalls(), aud.FailureCalls(), aud.CommitCalls())
	}
	if len(aud.ScopeInputs()) != 0 || len(aud.TxInputs()) != 0 || len(aud.FailureInputs()) != 0 ||
		len(aud.FailureRecords()) != 0 || len(aud.Committed()) != 0 || len(aud.CommittedReceipts()) != 0 {
		t.Fatal("expected all snapshots empty after Reset")
	}
}

func TestFakeAuditorsConcurrentRaceSafety(t *testing.T) {
	t.Parallel()

	staffCtx := authctxtest.WithStaff(t.Context(), uuid.NewV7(), "ADMIN", authctx.StaffWrite)
	in := authctx.AdminAuditInput{
		Action:     "iam.staff.parallel.check",
		TargetType: "ITEM",
		TargetID:   "item-1",
		Reason:     "parallel race test",
	}

	legacy := &authctxtest.FakeAdminAuditor{RequireReason: true}
	txAud := &authctxtest.FakeTxAdminAuditor{RequireReason: true}

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			_ = legacy.WithAdminAuditScope(staffCtx, in, func(context.Context) error { return nil })
			_ = legacy.ScopeCalls()
			_ = legacy.Inputs()

			_ = txAud.WithAdminAuditScope(staffCtx, in, func(context.Context) error { return nil })
			rec, _ := txAud.RecordStaffAuditGlobalTx(staffCtx, dbtest.FakeGlobalTx(), in)
			txAud.RecordStaffAuditCommitted(staffCtx, rec)
			txAud.RecordStaffAuditFailureBestEffort(staffCtx, in, errors.New("concurrent err"))
			_ = txAud.ScopeCalls()
			_ = txAud.TxCalls()
			_ = txAud.FailureCalls()
			_ = txAud.CommitCalls()
			_ = txAud.TxInputs()
			_ = txAud.FailureRecords()
			_ = txAud.Committed()
		}()
	}
	wg.Wait()

	if legacy.ScopeCalls() != workers {
		t.Fatalf("legacy.ScopeCalls = %d, want %d", legacy.ScopeCalls(), workers)
	}
	if txAud.ScopeCalls() != workers || txAud.TxCalls() != workers || txAud.FailureCalls() != workers || txAud.CommitCalls() != workers {
		t.Fatalf("txAud counts mismatch: scope=%d tx=%d fail=%d commit=%d",
			txAud.ScopeCalls(), txAud.TxCalls(), txAud.FailureCalls(), txAud.CommitCalls())
	}
}
