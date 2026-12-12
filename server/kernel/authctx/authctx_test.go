package authctx_test

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

type recordingTxTransactor struct {
	*dbtest.FakeTransactor
	globalAttempts int
	committed      int
	rolledBack     int
	retryOnceErr   error
}

func (r *recordingTxTransactor) WithinGlobalTx(
	ctx context.Context,
	opts *db.TxOptions,
	fn func(context.Context, db.GlobalTx) error,
) error {
	for {
		r.globalAttempts++
		err := r.FakeTransactor.WithinGlobalTx(ctx, opts, fn)
		if err != nil {
			r.rolledBack++
			if r.retryOnceErr != nil && errors.Is(err, r.retryOnceErr) {
				r.retryOnceErr = nil
				continue
			}
			return err
		}
		r.committed++
		return nil
	}
}

func TestAuthorizeUnifiedStaffAndFailClosed(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	// Empty permission fails closed.
	_ = apperrtest.RequireCode(t, authctx.Authorize(ctx, ""), authctx.CodeMissingRoutePermission)

	// No magic bypasses for "public", "authenticated", or "iam:self:read".
	_ = apperrtest.RequireCode(t, authctx.Authorize(ctx, authctx.Public), authctx.CodeUnauthenticated)
	_ = apperrtest.RequireCode(t, authctx.Authorize(ctx, "authenticated"), authctx.CodeUnauthenticated)
	_ = apperrtest.RequireCode(t, authctx.Authorize(ctx, authctx.SelfRead), authctx.CodeUnauthenticated)

	// Staff without StaffReadOnly permission MUST fail closed on StaffReadOnly (no magic bypass!).
	staffNoPermsCtx := authctxtest.WithStaff(ctx, uuid.Nil(), "SUPPORT")
	_ = apperrtest.RequireCode(t, authctx.Authorize(staffNoPermsCtx, authctx.StaffReadOnly), authctx.CodeForbidden)
	_ = apperrtest.RequireCode(t, authctx.Authorize(staffNoPermsCtx, authctx.StaffWrite), authctx.CodeForbidden)
	_ = apperrtest.RequireCode(t, authctx.Authorize(staffNoPermsCtx, "staff:iam:write"), authctx.CodeForbidden)
	_ = apperrtest.RequireCode(t, authctx.Authorize(staffNoPermsCtx, "iam:team:read"), authctx.CodeWrongPlane)

	// Staff with empty required permission passes AuthorizeStaff (session-only admin endpoints like GetStaffMe).
	if err := authctx.AuthorizeStaff(staffNoPermsCtx, ""); err != nil {
		t.Fatalf("expected AuthorizeStaff(ctx, \"\") to succeed for authenticated staff: %v", err)
	}
	_ = apperrtest.RequireCode(t, authctx.AuthorizeStaff(ctx, ""), authctx.CodeUnauthenticated)

	// Staff with explicit StaffReadOnly, StaffWrite, and domain staff permissions pass both Authorize and AuthorizeStaff.
	staffWithPermsCtx := authctxtest.WithStaff(ctx, uuid.Nil(), "SUPERADMIN", authctx.StaffReadOnly, authctx.StaffWrite, "staff:iam:write")
	for _, perm := range []authctx.Permission{authctx.StaffReadOnly, authctx.StaffWrite, "staff:iam:write"} {
		if err := authctx.Authorize(staffWithPermsCtx, perm); err != nil {
			t.Fatalf("expected Authorize(staff, %q) to succeed: %v", perm, err)
		}
		if err := authctx.AuthorizeStaff(staffWithPermsCtx, perm); err != nil {
			t.Fatalf("expected AuthorizeStaff(staff, %q) to succeed: %v", perm, err)
		}
	}
	_ = apperrtest.RequireCode(t, authctx.Authorize(staffWithPermsCtx, "staff:other:write"), authctx.CodeForbidden)
	_ = apperrtest.RequireCode(t, authctx.AuthorizeStaff(staffWithPermsCtx, "staff:"), authctx.CodeForbidden)
	_ = apperrtest.RequireCode(t, authctx.AuthorizeStaff(staffWithPermsCtx, "iam:team:read"), authctx.CodeForbidden)

	// Customer cannot invoke staff:* permissions even if mistakenly present.
	custWithStaffPermCtx := authctxtest.WithCustomer(ctx, uuid.Nil(), uuid.NewV7(), authctx.StaffReadOnly, authctx.StaffWrite)
	_ = apperrtest.RequireCode(t, authctx.Authorize(custWithStaffPermCtx, authctx.StaffReadOnly), authctx.CodeStaffOnly)
	_ = apperrtest.RequireCode(t, authctx.Authorize(custWithStaffPermCtx, authctx.StaffWrite), authctx.CodeStaffOnly)
}

func TestAuthorizeAccountAndTeamMachineVsHumanPlanes(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	if !authctx.IsMachinePlane(authctx.PlaneMachine) {
		t.Fatal("expected IsMachinePlane(PlaneMachine) == true")
	}
	if authctx.IsMachinePlane(authctx.PlaneCustomer) || authctx.IsMachinePlane(authctx.PlaneStaff) || authctx.IsMachinePlane(authctx.PlaneAnonymous) {
		t.Fatal("expected only PlaneMachine to satisfy IsMachinePlane")
	}

	custNoTeamCtx := authctxtest.WithCustomer(ctx, uuid.Nil(), uuid.Nil(), authctx.SelfRead)
	custNoPermCtx := authctxtest.WithCustomer(ctx, uuid.Nil(), uuid.Nil())
	patSelfReadCtx := authctxtest.WithMachine(ctx, uuid.Nil(), uuid.Nil(), authctx.CredentialPAT, authctx.SelfRead)
	apiKeyTeamCtx := authctxtest.WithMachine(ctx, uuid.Nil(), uuid.NewV7(), authctx.CredentialTeamAPIKey, "iam:team:read")
	custTeamCtx := authctxtest.WithCustomer(ctx, uuid.Nil(), uuid.NewV7(), "iam:team:read", "iam:team:delete")
	staffCtx := authctxtest.WithStaff(ctx, uuid.Nil(), "SUPPORT", authctx.StaffReadOnly)

	// AuthorizeAccount: session-only (allowMachine=false, perm="")
	if err := authctx.AuthorizeAccount(custNoPermCtx, false, ""); err != nil {
		t.Fatalf("expected customer session without TeamID to pass account session-only check: %v", err)
	}
	_ = apperrtest.RequireCode(t, authctx.AuthorizeAccount(patSelfReadCtx, false, ""), authctx.CodeCustomerOnly)
	_ = apperrtest.RequireCode(t, authctx.AuthorizeAccount(staffCtx, false, ""), authctx.CodeWrongPlane)
	_ = apperrtest.RequireCode(t, authctx.AuthorizeAccount(ctx, false, ""), authctx.CodeUnauthenticated)

	// AuthorizeAccount: machine-allowed (allowMachine=true, perm=SelfRead) enforces permission uniformly (no Customer bypass!).
	if err := authctx.AuthorizeAccount(custNoTeamCtx, true, authctx.SelfRead); err != nil {
		t.Fatalf("expected customer session with SelfRead perm to pass: %v", err)
	}
	_ = apperrtest.RequireCode(t, authctx.AuthorizeAccount(custNoPermCtx, true, authctx.SelfRead), authctx.CodeForbidden)
	if err := authctx.AuthorizeAccount(patSelfReadCtx, true, authctx.SelfRead); err != nil {
		t.Fatalf("expected PAT with SelfRead perm to pass: %v", err)
	}
	_ = apperrtest.RequireCode(t, authctx.AuthorizeAccount(apiKeyTeamCtx, true, authctx.SelfRead), authctx.CodeForbidden)

	// AuthorizeTeam: human-only vs machine-allowed
	if err := authctx.AuthorizeTeam(custTeamCtx, false, "iam:team:delete"); err != nil {
		t.Fatalf("expected customer session to pass human-only team route: %v", err)
	}
	_ = apperrtest.RequireCode(t, authctx.AuthorizeTeam(apiKeyTeamCtx, false, "iam:team:read"), authctx.CodeCustomerOnly)
	if err := authctx.AuthorizeTeam(apiKeyTeamCtx, true, "iam:team:read"); err != nil {
		t.Fatalf("expected team API key to pass machine-allowed team route: %v", err)
	}
	_ = apperrtest.RequireCode(t, authctx.AuthorizeTeam(custNoTeamCtx, true, "iam:team:read"), authctx.CodeTeamRequired)
	_ = apperrtest.RequireCode(t, authctx.AuthorizeTeam(custTeamCtx, true, ""), authctx.CodeMissingRoutePermission)
	_ = apperrtest.RequireCode(t, authctx.AuthorizeTeam(custTeamCtx, true, "iam:team:write"), authctx.CodeForbidden)

	// Suspended team lifeline: permitted lifeline permissions pass while non-lifeline permissions fail with auth.team_suspended.
	suspendedAC := authctxtest.Customer(uuid.Nil(), uuid.NewV7(), "iam:team:read", "resource:lifeline")
	suspendedAC.CredentialID = "sess_susp"
	suspendedAC.TeamStatus = "ACTIVE"
	suspendedAC.TeamSuspended = true
	suspendedCtx := authctx.WithContext(ctx, suspendedAC)
	if err := authctx.Authorize(suspendedCtx, "iam:team:read"); err != nil {
		t.Fatalf("expected suspended team lifeline permission to succeed: %v", err)
	}
	if err := authctx.AuthorizeTeam(suspendedCtx, false, "resource:lifeline"); err != nil {
		t.Fatalf("expected suspended team lifeline permission to succeed: %v", err)
	}
	_ = apperrtest.RequireCode(t, authctx.Authorize(suspendedCtx, "iam:team:write"), authctx.CodeTeamSuspended)

	// DefaultAdminAuditor enforces PlaneStaff and 4-char reason.
	auditor := authctx.NewDefaultAdminAuditor()
	if err := auditor.WithAdminAuditScope(custTeamCtx, authctx.AdminAuditInput{
		Action: "iam.staff.team.suspend", TargetType: "TEAM", TargetID: "t1", Reason: "valid reason",
	}, func(context.Context) error { return nil }); err == nil {
		t.Fatal("expected non-staff ctx to be rejected by DefaultAdminAuditor")
	}
	if err := auditor.WithAdminAuditScope(staffCtx, authctx.AdminAuditInput{
		Action: "iam.staff.team.suspend", TargetType: "TEAM", TargetID: "t1", Reason: "no",
	}, func(context.Context) error { return nil }); err == nil {
		t.Fatal("expected short reason to be rejected by DefaultAdminAuditor")
	}
	var (
		receipt   authctx.AdminAuditReceipt
		receiptOK bool
	)
	if err := auditor.WithAdminAuditScope(staffCtx, authctx.AdminAuditInput{
		Action: "iam.staff.team.suspend", TargetType: "TEAM", TargetID: "t1", Reason: "chargeback hold",
	}, func(scopedCtx context.Context) error {
		receipt, receiptOK = authctx.AdminAuditReceiptFromContext(scopedCtx)
		return nil
	}); err != nil || !receiptOK || receipt.Durable {
		t.Fatalf("expected DefaultAdminAuditor to succeed with Durable=false receipt: err=%v receiptOK=%v durable=%v", err, receiptOK, receipt.Durable)
	}
}

func TestAuditTextAndReasonPreFlightHygiene(t *testing.T) {
	t.Parallel()

	invalidUTF8 := string([]byte{'a', 'b', 'c', 'd', 0xff, 0xfe})

	// RequireAuditReason rejects NUL bytes and malformed UTF-8 before Postgres sees them.
	for _, bad := range []string{"valid\x00reason", "\x00\x00\x00\x00", invalidUTF8, "a\x00"} {
		_, err := authctx.RequireAuditReason(bad)
		ae := apperrtest.RequireError(t, err, apperr.KindInvalidInput, authctx.CodeInvalidAuditReason)
		if ae.Message != "reason contains invalid characters" {
			t.Fatalf("RequireAuditReason(%q) Message = %q, want %q", bad, ae.Message, "reason contains invalid characters")
		}
	}

	// Valid Unicode audit reasons pass.
	if got, err := authctx.RequireAuditReason("  合规审查处理  "); err != nil || got != "合规审查处理" {
		t.Fatalf("RequireAuditReason(valid unicode) = (%q, %v)", got, err)
	}

	// ValidateAuditText allows empty/clean text and rejects NUL/malformed UTF-8.
	if err := authctx.ValidateAuditText("target_id", ""); err != nil {
		t.Fatalf("ValidateAuditText empty unexpected error: %v", err)
	}
	if err := authctx.ValidateAuditText("target_id", "clean-value"); err != nil {
		t.Fatalf("ValidateAuditText clean unexpected error: %v", err)
	}
	_ = apperrtest.RequireCode(t, authctx.ValidateAuditText("target_id", "id\x00bad"), authctx.CodeInvalidAuditReason)
	_ = apperrtest.RequireCode(t, authctx.ValidateAuditText("", invalidUTF8), authctx.CodeInvalidAuditReason)

	// DefaultAdminAuditor rejects NUL/invalid UTF-8 in Action, TargetType, TargetID, and Reason without running fn.
	staffCtx := authctxtest.WithStaff(t.Context(), uuid.Nil(), "SUPERADMIN", authctx.StaffReadOnly, authctx.StaffWrite)
	auditor := authctx.NewDefaultAdminAuditor()
	for _, tc := range []struct {
		name string
		in   authctx.AdminAuditInput
	}{
		{name: "action_nul", in: authctx.AdminAuditInput{Action: "iam.staff\x00.act", TargetType: "TEAM", TargetID: "t1", Reason: "valid reason"}},
		{name: "target_type_utf8", in: authctx.AdminAuditInput{Action: "iam.staff.act", TargetType: invalidUTF8, TargetID: "t1", Reason: "valid reason"}},
		{name: "target_id_nul", in: authctx.AdminAuditInput{Action: "iam.staff.act", TargetType: "TEAM", TargetID: "t1\x00", Reason: "valid reason"}},
		{name: "reason_nul", in: authctx.AdminAuditInput{Action: "iam.staff.act", TargetType: "TEAM", TargetID: "t1", Reason: "valid\x00reason"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ran bool
			err := auditor.WithAdminAuditScope(staffCtx, tc.in, func(context.Context) error {
				ran = true
				return nil
			})
			_ = apperrtest.RequireCode(t, err, authctx.CodeInvalidAuditReason)
			if ran {
				t.Fatal("callback must not run when audit pre-flight validation fails")
			}
		})
	}
}

func TestDefaultAdminAuditorTxContractAndDurableFlag(t *testing.T) {
	t.Parallel()

	auditor := authctx.NewDefaultAdminAuditor()
	txAud, ok := auditor.(authctx.TxAdminAuditor)
	if !ok {
		t.Fatal("expected NewDefaultAdminAuditor() to implement TxAdminAuditor")
	}

	staffID := uuid.NewV7()
	staffCtx := authctxtest.WithStaff(t.Context(), staffID, "OPS")
	custCtx := authctxtest.WithCustomer(t.Context(), uuid.Nil(), uuid.Nil())

	validIn := authctx.AdminAuditInput{
		Action:     "ops.flag.upsert",
		TargetType: "FLAG",
		TargetID:   "flag.a",
		Reason:     "ticket #101",
	}

	// Non-staff, missing targets, short reason, and NUL bytes all fail closed.
	_, err := txAud.RecordStaffAuditGlobalTx(custCtx, db.GlobalTx{}, validIn)
	_ = apperrtest.RequireCode(t, err, authctx.CodeStaffOnly)

	_, err = txAud.RecordStaffAuditGlobalTx(staffCtx, db.GlobalTx{}, authctx.AdminAuditInput{
		Action: "", TargetType: "FLAG", TargetID: "flag.a", Reason: "ticket #101",
	})
	_ = apperrtest.RequireCode(t, err, authctx.CodeInvalidAuditReason)

	_, err = txAud.RecordStaffAuditGlobalTx(staffCtx, db.GlobalTx{}, authctx.AdminAuditInput{
		Action: "ops.flag.upsert", TargetType: "FLAG", TargetID: "flag.a", Reason: "no",
	})
	_ = apperrtest.RequireCode(t, err, authctx.CodeInvalidAuditReason)

	_, err = txAud.RecordStaffAuditGlobalTx(staffCtx, db.GlobalTx{}, authctx.AdminAuditInput{
		Action: "ops.flag.upsert", TargetType: "FLAG", TargetID: "flag\x00a", Reason: "ticket #101",
	})
	_ = apperrtest.RequireCode(t, err, authctx.CodeInvalidAuditReason)

	receipt, err := txAud.RecordStaffAuditGlobalTx(staffCtx, db.GlobalTx{}, validIn)
	if err != nil {
		t.Fatalf("RecordStaffAuditGlobalTx unexpected error: %v", err)
	}
	if receipt.EventID == uuid.Nil() || receipt.StaffID != staffID || receipt.Action != validIn.Action || receipt.Durable {
		t.Fatalf("unexpected default TxAdminAuditor receipt: %+v", receipt)
	}

	// Failure best-effort on defaultAdminAuditor is a safe no-op.
	txAud.RecordStaffAuditFailureBestEffort(staffCtx, validIn, errors.New("boom"))
}

func TestWithinAuditedGlobalTxAtomicityPreValidationAndFallback(t *testing.T) {
	t.Parallel()

	staffCtx := authctxtest.WithStaff(t.Context(), uuid.Nil(), "OPS")
	custCtx := authctxtest.WithCustomer(t.Context(), uuid.Nil(), uuid.Nil())
	validIn := authctx.AdminAuditInput{
		Action:     "iam.staff.config.update",
		TargetType: "CONFIG",
		TargetID:   "global",
		Reason:     "ticket #200",
	}

	// 1. Missing callback, auditor, or writer fail closed without touching DB.
	txw := &recordingTxTransactor{FakeTransactor: dbtest.NewFakeTransactor()}
	aud := &authctxtest.FakeTxAdminAuditor{}
	_ = apperrtest.RequireCode(t, authctx.WithinAuditedGlobalTx(staffCtx, aud, txw, validIn, nil), authctx.CodeInvalidAuditScope)
	_ = apperrtest.RequireCode(t, authctx.WithinAuditedGlobalTx(staffCtx, nil, txw, validIn, func(context.Context, db.GlobalTx) error { return nil }), authctx.CodeInvalidAuditScope)
	_ = apperrtest.RequireCode(t, authctx.WithinAuditedGlobalTx(staffCtx, aud, nil, validIn, func(context.Context, db.GlobalTx) error { return nil }), authctx.CodeInvalidAuditScope)
	if txw.globalAttempts != 0 {
		t.Fatalf("expected 0 DB tx attempts on nil dependencies, got %d", txw.globalAttempts)
	}

	// 2. Pre-validation rejects unauthenticated, non-staff, short reason, and NUL text BEFORE opening a DB transaction.
	_ = apperrtest.RequireError(t, authctx.WithinAuditedGlobalTx(t.Context(), aud, txw, validIn, func(context.Context, db.GlobalTx) error {
		t.Fatal("fn must not execute without auth context")
		return nil
	}), apperr.KindUnauthenticated, authctx.CodeUnauthenticated)
	_ = apperrtest.RequireCode(t, authctx.WithinAuditedGlobalTx(custCtx, aud, txw, validIn, func(context.Context, db.GlobalTx) error {
		t.Fatal("fn must not execute for non-staff")
		return nil
	}), authctx.CodeStaffOnly)
	_ = apperrtest.RequireCode(t, authctx.WithinAuditedGlobalTx(staffCtx, aud, txw, authctx.AdminAuditInput{
		Action: "a", TargetType: "T", TargetID: "1", Reason: "bad",
	}, func(context.Context, db.GlobalTx) error {
		t.Fatal("fn must not execute on short reason")
		return nil
	}), authctx.CodeInvalidAuditReason)
	_ = apperrtest.RequireCode(t, authctx.WithinAuditedGlobalTx(staffCtx, aud, txw, authctx.AdminAuditInput{
		Action: "a\x00b", TargetType: "T", TargetID: "1", Reason: "valid reason",
	}, func(context.Context, db.GlobalTx) error {
		t.Fatal("fn must not execute on NUL action")
		return nil
	}), authctx.CodeInvalidAuditReason)
	if txw.globalAttempts != 0 || aud.TxCalls() != 0 || aud.FailureCalls() != 0 {
		t.Fatalf("expected zero tx/audit calls after preflight failures, got tx=%d record=%d fail=%d",
			txw.globalAttempts, aud.TxCalls(), aud.FailureCalls())
	}

	// 3. Happy path commits fn + RecordStaffAuditGlobalTx inside one GlobalTx.
	var fnRan bool
	if err := authctx.WithinAuditedGlobalTx(staffCtx, aud, txw, validIn, func(context.Context, db.GlobalTx) error {
		fnRan = true
		return nil
	}); err != nil {
		t.Fatalf("WithinAuditedGlobalTx happy path failed: %v", err)
	}
	if !fnRan || txw.committed != 1 || txw.rolledBack != 0 || aud.TxCalls() != 1 || aud.FailureCalls() != 0 {
		t.Fatalf("unexpected happy path counts: fnRan=%v committed=%d rolledBack=%d record=%d fail=%d",
			fnRan, txw.committed, txw.rolledBack, aud.TxCalls(), aud.FailureCalls())
	}

	// 4. Audit insert failure rolls back the entire tx and does NOT call best-effort failure logging.
	auditBoom := errors.New("audit insert failed")
	aud.TxErr = auditBoom
	err := authctx.WithinAuditedGlobalTx(staffCtx, aud, txw, validIn, func(context.Context, db.GlobalTx) error {
		return nil
	})
	if !errors.Is(err, auditBoom) {
		t.Fatalf("expected auditBoom, got %v", err)
	}
	if txw.rolledBack != 1 || aud.FailureCalls() != 0 {
		t.Fatalf("expected rollback without failure logging on audit insert error: rolledBack=%d fail=%d",
			txw.rolledBack, aud.FailureCalls())
	}
	aud.TxErr = nil

	// 5. Business error in fn rolls back tx and calls RecordStaffAuditFailureBestEffort outside the tx.
	var (
		inTx        bool
		failureInTx bool
	)
	aud.OnFailure = func(_ context.Context, _ authctx.AdminAuditInput, _ error) {
		failureInTx = inTx
	}
	bizBoom := apperr.New(apperr.KindConflict, "test.conflict", "conflict")
	err = authctx.WithinAuditedGlobalTx(staffCtx, aud, txw, validIn, func(context.Context, db.GlobalTx) error {
		inTx = true
		defer func() { inTx = false }()
		return bizBoom
	})
	if !errors.Is(err, bizBoom) {
		t.Fatalf("expected bizBoom, got %v", err)
	}
	failRecs := aud.FailureRecords()
	if txw.rolledBack != 2 || len(failRecs) != 1 || !errors.Is(failRecs[0].Cause, bizBoom) || failureInTx {
		t.Fatalf("unexpected failure best-effort state: rolledBack=%d failRecs=%+v inTx=%v",
			txw.rolledBack, failRecs, failureInTx)
	}

	// 6. Retryable failure followed by successful attempt resets failure tracking (zero bogus failure log).
	retryErr := errors.New("serialization retry")
	txw.retryOnceErr = retryErr
	attempt := 0
	if err := authctx.WithinAuditedGlobalTx(staffCtx, aud, txw, validIn, func(context.Context, db.GlobalTx) error {
		attempt++
		if attempt == 1 {
			return retryErr
		}
		return nil
	}); err != nil {
		t.Fatalf("expected retry recovery to succeed, got %v", err)
	}
	if attempt != 2 || aud.FailureCalls() != 1 {
		t.Fatalf("expected 2 attempts and unchanged failureCalls=1, got attempt=%d failCalls=%d", attempt, aud.FailureCalls())
	}

	// 7. Non-TxAdminAuditor falls back to WithAdminAuditScope wrapping WithinGlobalTx.
	legacyAud := &authctxtest.FakeAdminAuditor{}
	legacyTxw := dbtest.NewFakeTransactor()
	var legacyReceiptOK bool
	if err := authctx.WithinAuditedGlobalTx(staffCtx, legacyAud, legacyTxw, validIn, func(txCtx context.Context, _ db.GlobalTx) error {
		_, legacyReceiptOK = authctx.AdminAuditReceiptFromContext(txCtx)
		return nil
	}); err != nil {
		t.Fatalf("legacy fallback WithinAuditedGlobalTx failed: %v", err)
	}
	if legacyAud.ScopeCalls() != 1 || legacyTxw.GlobalCalls != 1 || !legacyReceiptOK {
		t.Fatalf("unexpected legacy fallback state: scope=%d global=%d receipt=%v",
			legacyAud.ScopeCalls(), legacyTxw.GlobalCalls, legacyReceiptOK)
	}
}

func TestWithinAuditedTeamTxAtomicityPreValidationAndFallback(t *testing.T) {
	t.Parallel()

	staffCtx := authctxtest.WithStaff(t.Context(), uuid.Nil(), "OPS")
	teamID := uuid.NewV7()
	validIn := authctx.AdminAuditInput{
		TargetTeamID: &teamID,
		Action:       "iam.staff.team.suspend",
		TargetType:   "TEAM",
		TargetID:     teamID.String(),
		Reason:       "ticket #300",
	}

	txw := &recordingTxTransactor{FakeTransactor: dbtest.NewFakeTransactor()}
	aud := &authctxtest.FakeTxAdminAuditor{}

	// 1. Pre-validation rejects missing deps, bad audit input, and nil teamID before opening any tx.
	_ = apperrtest.RequireCode(t, authctx.WithinAuditedTeamTx(staffCtx, aud, txw, teamID, validIn, nil), authctx.CodeInvalidAuditScope)
	_ = apperrtest.RequireCode(t, authctx.WithinAuditedTeamTx(staffCtx, nil, txw, teamID, validIn, func(context.Context, db.Tx) error { return nil }), authctx.CodeInvalidAuditScope)
	_ = apperrtest.RequireCode(t, authctx.WithinAuditedTeamTx(staffCtx, aud, nil, teamID, validIn, func(context.Context, db.Tx) error { return nil }), authctx.CodeInvalidAuditScope)
	_ = apperrtest.RequireCode(t, authctx.WithinAuditedTeamTx(staffCtx, aud, txw, teamID, authctx.AdminAuditInput{
		Action: "a", TargetType: "TEAM", TargetID: "t1", Reason: "no",
	}, func(context.Context, db.Tx) error { return nil }), authctx.CodeInvalidAuditReason)
	if err := authctx.WithinAuditedTeamTx(staffCtx, aud, txw, uuid.Nil(), validIn, func(context.Context, db.Tx) error {
		t.Fatal("fn must not execute for nil teamID")
		return nil
	}); !errors.Is(err, db.ErrInvalidTeamID) {
		t.Fatalf("nil teamID err = %v, want db.ErrInvalidTeamID", err)
	}
	if txw.globalAttempts != 0 || len(txw.WriteCalls) != 0 {
		t.Fatalf("expected 0 DB tx calls on preflight errors, got global=%d team=%d", txw.globalAttempts, len(txw.WriteCalls))
	}

	// 2. Happy path opens ONE outer GlobalTx, runs team-scoped callback, and records staff audit in the same GlobalTx.
	var teamFnRan bool
	if err := authctx.WithinAuditedTeamTx(staffCtx, aud, txw, teamID, validIn, func(context.Context, db.Tx) error {
		teamFnRan = true
		return nil
	}); err != nil {
		t.Fatalf("WithinAuditedTeamTx happy path failed: %v", err)
	}
	if !teamFnRan || txw.committed != 1 || len(txw.WriteCalls) != 0 || aud.TxCalls() != 1 || aud.FailureCalls() != 0 {
		t.Fatalf("unexpected team tx happy path state: ran=%v committed=%d writeCalls=%d record=%d fail=%d",
			teamFnRan, txw.committed, len(txw.WriteCalls), aud.TxCalls(), aud.FailureCalls())
	}

	// 3. Audit insert failure rolls back the outer GlobalTx without calling best-effort failure logger.
	auditBoom := errors.New("audit table write denied")
	aud.TxErr = auditBoom
	if err := authctx.WithinAuditedTeamTx(staffCtx, aud, txw, teamID, validIn, func(context.Context, db.Tx) error {
		return nil
	}); !errors.Is(err, auditBoom) {
		t.Fatalf("expected auditBoom, got %v", err)
	}
	if txw.rolledBack != 1 || aud.FailureCalls() != 0 {
		t.Fatalf("expected rollback without failure logging on audit error: rolledBack=%d fail=%d", txw.rolledBack, aud.FailureCalls())
	}
	aud.TxErr = nil

	// 4. Team mutation error rolls back outer tx and triggers best-effort failure audit outside the tx.
	bizErr := errors.New("team already suspended")
	if err := authctx.WithinAuditedTeamTx(staffCtx, aud, txw, teamID, validIn, func(context.Context, db.Tx) error {
		return bizErr
	}); !errors.Is(err, bizErr) {
		t.Fatalf("expected bizErr, got %v", err)
	}
	teamFailRecs := aud.FailureRecords()
	if txw.rolledBack != 2 || len(teamFailRecs) != 1 || !errors.Is(teamFailRecs[0].Cause, bizErr) {
		t.Fatalf("unexpected team tx failure state: rolledBack=%d failRecs=%+v", txw.rolledBack, teamFailRecs)
	}

	// 5. Non-TxAdminAuditor fallback rejects nil teamID before audit scope and delegates to WithinTeamTx on valid teamID.
	legacyAud := &authctxtest.FakeAdminAuditor{}
	legacyTxw := dbtest.NewFakeTransactor()
	if err := authctx.WithinAuditedTeamTx(staffCtx, legacyAud, legacyTxw, uuid.Nil(), validIn, func(context.Context, db.Tx) error {
		return nil
	}); !errors.Is(err, db.ErrInvalidTeamID) || legacyAud.ScopeCalls() != 0 {
		t.Fatalf("expected ErrInvalidTeamID before legacy scope, got err=%v scopeCalls=%d", err, legacyAud.ScopeCalls())
	}
	if err := authctx.WithinAuditedTeamTx(staffCtx, legacyAud, legacyTxw, teamID, validIn, func(context.Context, db.Tx) error {
		return nil
	}); err != nil {
		t.Fatalf("legacy WithinAuditedTeamTx fallback failed: %v", err)
	}
	if legacyAud.ScopeCalls() != 1 || len(legacyTxw.WriteCalls) != 1 || legacyTxw.WriteCalls[0].TeamID != teamID {
		t.Fatalf("unexpected legacy team fallback state: scope=%d writeCalls=%+v", legacyAud.ScopeCalls(), legacyTxw.WriteCalls)
	}
}

func TestRequireStaffEnforcesPlaneAndNonNilActor(t *testing.T) {
	t.Parallel()

	_, err := authctx.RequireStaff(t.Context())
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeUnauthenticated)

	custCtx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), uuid.NewV7())
	_, err = authctx.RequireStaff(custCtx)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeStaffRequired)

	nilActorStaff := authctx.WithContext(t.Context(), authctx.AuthContext{Plane: authctx.PlaneStaff})
	_, err = authctx.RequireStaff(nilActorStaff)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeStaffRequired)

	staffID := uuid.NewV7()
	staffCtx := authctxtest.WithStaff(t.Context(), staffID, "OPS", authctx.StaffReadOnly)
	ac, err := authctx.RequireStaff(staffCtx)
	if err != nil || ac.ActorID != staffID || ac.Plane != authctx.PlaneStaff {
		t.Fatalf("RequireStaff valid staff = (%+v, %v), want actor=%s", ac, err, staffID)
	}
}

func TestRequireInteractiveStaffSessionEnforcesSessionAndBreakGlassPolicy(t *testing.T) {
	t.Parallel()

	staffID := uuid.NewV7()

	_, err := authctx.RequireInteractiveStaffSession(t.Context(), false)
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeUnauthenticated)

	patCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneStaff,
		CredentialKind: authctx.CredentialStaffPAT,
		CredentialID:   uuid.NewV7().String(),
		ActorID:        staffID,
		StaffRole:      "OPS",
		Permissions:    []authctx.Permission{authctx.StaffReadOnly},
	})
	if !authctx.IsStaffMachineCredential(authctx.CredentialStaffPAT) ||
		!authctx.IsStaffMachineCredential(authctx.CredentialStaffServiceKey) ||
		authctx.IsStaffMachineCredential(authctx.CredentialStaffSession) {
		t.Fatalf("unexpected IsStaffMachineCredential classification")
	}
	_, err = authctx.RequireInteractiveStaffSession(patCtx, false)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeInteractiveStaffSessionRequired)

	skCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneStaff,
		CredentialKind: authctx.CredentialStaffServiceKey,
		CredentialID:   staffID.String(),
		ActorID:        staffID,
		StaffRole:      "SERVICE_KEY",
		Permissions:    []authctx.Permission{authctx.StaffReadOnly},
	})
	_, err = authctx.RequireInteractiveStaffSession(skCtx, true)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeInteractiveStaffSessionRequired)

	bgCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneStaff,
		CredentialKind: authctx.CredentialStaffSession,
		ActorID:        staffID,
		StaffRole:      "SUPERADMIN",
		IsBreakGlass:   true,
		Permissions:    []authctx.Permission{authctx.StaffReadOnly},
	})
	_, err = authctx.RequireInteractiveStaffSession(bgCtx, false)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeBreakGlassForbidden)

	bgAllowed, err := authctx.RequireInteractiveStaffSession(bgCtx, true)
	if err != nil || !bgAllowed.IsBreakGlass {
		t.Fatalf("RequireInteractiveStaffSession(allowBreakGlass=true) = (%+v, %v)", bgAllowed, err)
	}

	interactiveCtx := authctxtest.WithStaff(t.Context(), staffID, "OPS", authctx.StaffReadOnly)
	ac, err := authctx.RequireInteractiveStaffSession(interactiveCtx, false)
	if err != nil || ac.ActorID != staffID {
		t.Fatalf("RequireInteractiveStaffSession valid session = (%+v, %v)", ac, err)
	}
}

func TestRequireCustomerActor(t *testing.T) {
	t.Parallel()

	userID := uuid.NewV7()
	teamID := uuid.NewV7()

	_, err := authctx.RequireCustomerActor(t.Context())
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeUnauthenticated)

	sessCtx := authctxtest.WithCustomer(t.Context(), userID, teamID)
	ac, err := authctx.RequireCustomerActor(sessCtx)
	if err != nil || !ac.IsCustomerActor() || ac.ActorID != userID {
		t.Fatalf("RequireCustomerActor(session) = (%+v, %v)", ac, err)
	}

	patCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialPAT,
		ActorID:        userID,
		TeamID:         teamID,
	})
	ac, err = authctx.RequireCustomerActor(patCtx)
	if err != nil || !ac.IsCustomerActor() || ac.ActorID != userID {
		t.Fatalf("RequireCustomerActor(PAT) = (%+v, %v)", ac, err)
	}

	teamKeyCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialTeamAPIKey,
		ActorID:        uuid.NewV7(),
		TeamID:         teamID,
	})
	_, err = authctx.RequireCustomerActor(teamKeyCtx)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeCustomerOnly)

	staffCtx := authctxtest.WithStaff(t.Context(), uuid.NewV7(), "OPS")
	_, err = authctx.RequireCustomerActor(staffCtx)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeCustomerOnly)

	nilActorPAT := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialPAT,
	})
	_, err = authctx.RequireCustomerActor(nilActorPAT)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeCustomerOnly)

	mismatchedCustomerTeamKey := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialTeamAPIKey,
		ActorID:        userID,
		TeamID:         teamID,
	})
	_, err = authctx.RequireCustomerActor(mismatchedCustomerTeamKey)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeCustomerOnly)
}
