package domain_test

import (
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func TestInvitationWaitlistEmailChangeAndTickets(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)

	// Invitation invariants
	inv, err := domain.NewInvitation(public.NewTenantInvitationID(), public.NewTenantID(), "Bob@Example.com", public.RoleMember, public.NewUserID(), time.Hour, now)
	if err != nil {
		t.Fatalf("NewInvitation failed: %v", err)
	}
	if !inv.IsEligible("bob@example.com", now.Add(time.Minute)) {
		t.Fatal("expected invitation to be eligible")
	}
	if inv.IsEligible("other@example.com", now.Add(time.Minute)) {
		t.Fatal("expected wrong email to be ineligible")
	}
	if got := inv.EffectiveStatus(now.Add(time.Minute)); got != public.TenantInvitationPending {
		t.Fatalf("EffectiveStatus(before expiry) = %s, want PENDING", got)
	}
	if got := inv.EffectiveStatus(now.Add(time.Hour)); got != public.TenantInvitationExpired {
		t.Fatalf("EffectiveStatus(at expiry) = %s, want EXPIRED", got)
	}
	_ = apperrtest.RequireError(t, inv.Accept(public.NewUserID(), "bob@example.com", now.Add(2*time.Hour)), apperr.KindNotFound, public.CodeTenantInvitationNotFound)
	if acceptErr := inv.Accept(public.NewUserID(), "bob@example.com", now.Add(10*time.Minute)); acceptErr != nil {
		t.Fatalf("Accept failed: %v", acceptErr)
	}
	if got := inv.EffectiveStatus(now.Add(2 * time.Hour)); got != public.TenantInvitationAccepted {
		t.Fatalf("EffectiveStatus(accepted past expiry) = %s, want ACCEPTED", got)
	}

	// EmailChange invariants
	uid := public.NewUserID()
	ec, err := domain.NewEmailChange(uuid.NewV4(), uid, "old@example.com", "new@example.com", 20*time.Minute, now)
	if err != nil {
		t.Fatalf("NewEmailChange failed: %v", err)
	}
	_ = apperrtest.RequireError(t, ec.Complete("old@example.com", false, now.Add(time.Minute)), apperr.KindUnauthenticated, public.CodeEmailChangeInvalid)
	if ec.Record.Attempts != 1 {
		t.Fatalf("expected Attempts=1 after failed confirm, got %d", ec.Record.Attempts)
	}
	if completeErr := ec.Complete("old@example.com", true, now.Add(2*time.Minute)); completeErr != nil {
		t.Fatalf("Complete failed: %v", completeErr)
	}
	if ec.Record.Status != domain.EmailChangeStatusCompleted {
		t.Fatalf("unexpected email change status: %s", ec.Record.Status)
	}
	ec2, err := domain.NewEmailChange(uuid.NewV4(), uid, "old@example.com", "new2@example.com", 20*time.Minute, now)
	if err != nil {
		t.Fatalf("NewEmailChange(cancel) failed: %v", err)
	}
	if canceled, cancelErr := ec2.Cancel(now.Add(time.Minute)); cancelErr != nil || !canceled || ec2.Record.Status != domain.EmailChangeStatusCanceled {
		t.Fatalf("Cancel failed: canceled=%v err=%v status=%s", canceled, cancelErr, ec2.Record.Status)
	}

	// DeviceAuthorization RFC 8628 slow-down
	code, err := domain.NormalizeUserCode("bcdf-ghjk")
	if err != nil || code != "BCDFGHJK" {
		t.Fatalf("NormalizeUserCode = %q, %v", code, err)
	}
	dev, err := domain.NewDeviceAuthorization(uuid.NewV7(), []byte{1, 2, 3}, code, "Laptop", []string{string(authctx.SelfRead)}, nil, 5, 10*time.Minute, now)
	if err != nil {
		t.Fatalf("NewDeviceAuthorization failed: %v", err)
	}
	p1 := dev.Poll(now)
	if p1.Action != domain.PollActionPending {
		t.Fatalf("first poll = %+v, want pending", p1)
	}
	p2 := dev.Poll(now.Add(time.Second))
	if p2.Action != domain.PollActionSlowDown || p2.IntervalDelta != 5 || dev.Record.Interval != 10 {
		t.Fatalf("fast poll = %+v interval=%d, want slow_down +5", p2, dev.Record.Interval)
	}
	if approveErr := dev.Approve(uid, nil, now.Add(15*time.Second)); approveErr != nil {
		t.Fatalf("Approve failed: %v", approveErr)
	}
	p3 := dev.Poll(now.Add(16 * time.Second))
	if p3.Action != domain.PollActionApproved || p3.Err != nil {
		t.Fatalf("approved poll = %+v, want approved", p3)
	}
	if consumeErr := dev.Consume(now.Add(16 * time.Second)); consumeErr != nil {
		t.Fatalf("Consume failed: %v", consumeErr)
	}
	p4 := dev.Poll(now.Add(27 * time.Second))
	_ = apperrtest.RequireError(t, p4.Err, apperr.KindPrecondition, public.CodeDeviceAlreadyConsumed)

	// Credential rotation grace & revocation
	var keyInput public.CreateTenantAPIKeyInput
	keyInput.Name = "ci-key"
	keyInput.Scopes = []string{string(public.PermTenantRead)}
	tenantKey, err := domain.NewTenantAPIKey(uuid.NewV7(), public.NewTenantID(), uid, "mc_tk_live_abc", public.EnvLive, keyInput, []authctx.Permission{public.PermTenantRead}, now)
	if err != nil {
		t.Fatalf("NewTenantAPIKey failed: %v", err)
	}
	if tenantKey.Record.Environment != public.EnvLive {
		t.Fatalf("NewTenantAPIKey environment = %q, want %q", tenantKey.Record.Environment, public.EnvLive)
	}
	_, err = domain.NewTenantAPIKey(uuid.NewV7(), public.NewTenantID(), uid, "mc_tk_live_abc", "INVALID!", keyInput, []authctx.Permission{public.PermTenantRead}, now)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	grace, err := domain.ComputeRotationGrace(nil, 5*time.Minute, 24*time.Hour, now)
	if err != nil {
		t.Fatalf("ComputeRotationGrace failed: %v", err)
	}
	succ, err := tenantKey.Rotate(uuid.NewV7(), "mc_tk_live_def", grace, now)
	if err != nil || succ.Record.RotatedFromID == nil || *succ.Record.RotatedFromID != tenantKey.Record.ID {
		t.Fatalf("Rotate failed: succ=%+v err=%v", succ, err)
	}
	// Already rotated predecessor cannot rotate again.
	_, err = tenantKey.Rotate(uuid.NewV7(), "mc_tk_live_ghi", grace, now)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeKeyNotRotatable)

	// OTPChallenge and MFAChallenge
	otp, err := domain.NewOTPChallenge(uuid.NewV4(), "a@b.com", "LOGIN", []byte{9}, 2, 10*time.Minute, "en-US", now)
	if err != nil {
		t.Fatalf("NewOTPChallenge failed: %v", err)
	}
	_ = apperrtest.RequireError(t, otp.RecordVerification("LOGIN", "a@b.com", false, now.Add(time.Minute)), apperr.KindUnauthenticated, public.CodeOTPInvalid)
	if otpErr := otp.RecordVerification("LOGIN", "a@b.com", true, now.Add(2*time.Minute)); otpErr != nil {
		t.Fatalf("OTP verify failed: %v", otpErr)
	}
	_ = apperrtest.RequireError(t, otp.RecordVerification("LOGIN", "a@b.com", true, now.Add(3*time.Minute)), apperr.KindUnauthenticated, public.CodeOTPInvalid)

	mfa := domain.RehydrateMFAChallenge(domain.MFAChallengeRecord{
		ChallengeID: uuid.NewV4(), UserID: uid, IssuedAt: now, ExpiresAt: now.Add(5 * time.Minute), MaxAttempts: domain.DefaultMFAMaxAttempts,
	})
	// Unified strong-factor check + credentials revocation watermark: pure-Passkey or TOTP accounts can complete MFA challenges.
	if usableErr := mfa.ValidateUsable(true, nil, now.Add(time.Minute)); usableErr != nil {
		t.Fatalf("ValidateUsable(hasStrongFactor=true) failed: %v", usableErr)
	}
	revokedBefore := now.Add(-time.Second)
	if usableErr := mfa.ValidateUsable(true, &revokedBefore, now.Add(time.Minute)); usableErr != nil {
		t.Fatalf("ValidateUsable(revokedBefore) failed: %v", usableErr)
	}
	revokedAtIssue := now
	_ = apperrtest.RequireError(t, mfa.ValidateUsable(true, &revokedAtIssue, now.Add(time.Minute)), apperr.KindUnauthenticated, public.CodeMFAExpired)
	revokedAfter := now.Add(time.Second)
	_ = apperrtest.RequireError(t, mfa.ValidateUsable(true, &revokedAfter, now.Add(time.Minute)), apperr.KindUnauthenticated, public.CodeMFAExpired)
	_ = apperrtest.RequireError(t, mfa.ValidateUsable(false, nil, now.Add(time.Minute)), apperr.KindUnauthenticated, public.CodeMFAExpired)
	verifiedBefore := now.Add(-time.Hour)
	if totpErr := mfa.ValidateTOTPUsable(&verifiedBefore); totpErr != nil {
		t.Fatalf("ValidateTOTPUsable(before) failed: %v", totpErr)
	}
	verifiedAfter := now.Add(time.Second)
	_ = apperrtest.RequireError(t, mfa.ValidateTOTPUsable(&verifiedAfter), apperr.KindUnauthenticated, public.CodeMFAInvalid)

	// Environment enforcement: test credentials are rejected when live is required.
	_ = apperrtest.RequireError(t, domain.ValidateAllowedEnvironment("test", "live"), apperr.KindInvalidInput, public.CodeInvalidInput)
	if envErr := domain.ValidateAllowedEnvironment("live", "live"); envErr != nil {
		t.Fatalf("ValidateAllowedEnvironment(live, live) failed: %v", envErr)
	}
	testPAT, _, _, err := crypto.GenerateStructuredToken("mc_pat_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := domain.MachineCredentialEnvironment(testPAT); got != "test" {
		t.Fatalf("MachineCredentialEnvironment = %q, want test", got)
	}
}
