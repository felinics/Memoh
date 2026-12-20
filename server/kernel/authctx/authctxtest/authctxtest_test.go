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

	tenantID := uuid.NewV7()
	userID := uuid.NewV7()
	staffID := uuid.NewV7()
	machineID := uuid.NewV7()

	// Customer auto-generates nil ActorID and preserves nil/explicit TenantID + permissions.
	custAuto := authctxtest.Customer(uuid.Nil(), uuid.Nil(), authctx.SelfRead)
	if custAuto.Plane != authctx.PlaneCustomer || custAuto.CredentialKind != authctx.CredentialSession {
		t.Fatalf("unexpected Customer plane/kind: %+v", custAuto)
	}
	if custAuto.ActorID == uuid.Nil() || custAuto.TenantID != uuid.Nil() {
		t.Fatalf("unexpected Customer IDs: actor=%s tenant=%s", custAuto.ActorID, custAuto.TenantID)
	}
	if !slices.Equal(custAuto.Permissions, []authctx.Permission{authctx.SelfRead}) {
		t.Fatalf("unexpected Customer perms: %v", custAuto.Permissions)
	}

	custCtx := authctxtest.WithCustomer(t.Context(), userID, tenantID, "iam:tenant:read")
	gotCust, ok := authctx.FromContext(custCtx)
	if !ok || gotCust.ActorID != userID || gotCust.TenantID != tenantID || gotCust.Plane != authctx.PlaneCustomer {
		t.Fatalf("WithCustomer round-trip mismatch: ok=%v ac=%+v", ok, gotCust)
	}
	if err := authctx.Authorize(custCtx, "iam:tenant:read"); err != nil {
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

	machCtx := authctxtest.WithMachine(t.Context(), machineID, tenantID, authctx.CredentialTenantAPIKey, "iam:tenant:read")
	gotMach, ok := authctx.FromContext(machCtx)
	if !ok || gotMach.ActorID != machineID || gotMach.TenantID != tenantID || gotMach.CredentialKind != authctx.CredentialTenantAPIKey {
		t.Fatalf("WithMachine round-trip mismatch: ok=%v ac=%+v", ok, gotMach)
	}
	if err := authctx.AuthorizeTenant(machCtx, true, "iam:tenant:read"); err != nil {
		t.Fatalf("expected Machine ctx to pass machine-allowed route: %v", err)
	}
	_ = apperrtest.RequireCode(t, authctx.AuthorizeTenant(machCtx, false, "iam:tenant:read"), authctx.CodeCustomerOnly)
}

func TestFakeAdminAuditorContractsAndLifecycle(t *testing.T) {
	t.Parallel()

	staffID := uuid.NewV7()
	staffCtx := authctxtest.WithStaff(t.Context(), staffID, "ADMIN", authctx.StaffWrite)
	tenantID := uuid.NewV7()
	meta := map[string]any{"k": "v1"}
	validIn := authctx.AdminAuditInput{
		TargetTenantID: &tenantID,
		Action:         "iam.staff.setting.update",
		TargetType:     "SETTING",
		TargetID:       "setting-1",
		Reason:         "ticket #42",
		Metadata:       meta,
	}

	aud := &authctxtest.FakeAdminAuditor{RequireReason: true}
	txw := dbtest.NewFakeTransactor()

	// 1. Atomic happy path records TxInput defensively and post-commit receipt once.
	fixedID := uuid.NewV7()
	aud.ReceiptID = fixedID
	if err := authctx.WithinAuditedGlobalTx(staffCtx, aud, txw, validIn, func(context.Context, db.GlobalTx) error {
		return nil
	}); err != nil {
		t.Fatalf("WithinAuditedGlobalTx failed: %v", err)
	}
	meta["k"] = "mutated"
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
	if txInputs := aud.TxInputs(); len(txInputs) != 1 || txInputs[0].Action != validIn.Action || txInputs[0].Metadata["k"] != "v1" {
		t.Fatalf("unexpected TxInputs (must clone defensively): %+v", txInputs)
	}

	// 2. NotDurable sets Durable=false on generated receipts.
	aud.NotDurable = true
	aud.ReceiptID = uuid.Nil()
	rec, err := aud.RecordStaffAuditGlobalTx(staffCtx, dbtest.FakeGlobalTx(), validIn)
	if err != nil {
		t.Fatalf("RecordStaffAuditGlobalTx(NotDurable) failed: %v", err)
	}
	if rec.EventID == uuid.Nil() || rec.Durable {
		t.Fatalf("expected non-nil EventID and Durable=false, got %+v", rec)
	}
	aud.NotDurable = false

	// 3. Nil callback fails closed; RequireReason rejects invalid reason in both Scope and GlobalTx paths.
	_ = apperrtest.RequireError(t, aud.WithAdminAuditScope(staffCtx, validIn, nil), apperr.KindInternal, authctx.CodeInvalidAuditScope)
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

	// 7. Reset clears all captured history cleanly while preserving configured options.
	aud.Reset()
	if aud.ScopeCalls() != 0 || aud.TxCalls() != 0 || aud.FailureCalls() != 0 || aud.CommitCalls() != 0 {
		t.Fatalf("expected zero counts after Reset: scope=%d tx=%d fail=%d commit=%d",
			aud.ScopeCalls(), aud.TxCalls(), aud.FailureCalls(), aud.CommitCalls())
	}
	if len(aud.ScopeInputs()) != 0 || len(aud.TxInputs()) != 0 || len(aud.FailureInputs()) != 0 ||
		len(aud.FailureRecords()) != 0 || len(aud.Committed()) != 0 || len(aud.CommittedReceipts()) != 0 {
		t.Fatal("expected all snapshots empty after Reset")
	}
	if !aud.RequireReason {
		t.Fatal("Reset must preserve configured options")
	}
}

func TestFakeAdminAuditorConcurrentRaceSafety(t *testing.T) {
	t.Parallel()

	staffCtx := authctxtest.WithStaff(t.Context(), uuid.NewV7(), "ADMIN", authctx.StaffWrite)
	in := authctx.AdminAuditInput{
		Action:     "iam.staff.parallel.check",
		TargetType: "ITEM",
		TargetID:   "item-1",
		Reason:     "parallel race test",
	}

	aud := &authctxtest.FakeAdminAuditor{RequireReason: true}

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			_ = aud.WithAdminAuditScope(staffCtx, in, func(context.Context) error { return nil })
			rec, _ := aud.RecordStaffAuditGlobalTx(staffCtx, dbtest.FakeGlobalTx(), in)
			aud.RecordStaffAuditCommitted(staffCtx, rec)
			aud.RecordStaffAuditFailureBestEffort(staffCtx, in, errors.New("concurrent err"))
			_ = aud.ScopeCalls()
			_ = aud.TxCalls()
			_ = aud.FailureCalls()
			_ = aud.CommitCalls()
			_ = aud.ScopeInputs()
			_ = aud.TxInputs()
			_ = aud.FailureRecords()
			_ = aud.Committed()
		}()
	}
	wg.Wait()

	if aud.ScopeCalls() != workers || aud.TxCalls() != workers || aud.FailureCalls() != workers || aud.CommitCalls() != workers {
		t.Fatalf("aud counts mismatch: scope=%d tx=%d fail=%d commit=%d",
			aud.ScopeCalls(), aud.TxCalls(), aud.FailureCalls(), aud.CommitCalls())
	}
}
