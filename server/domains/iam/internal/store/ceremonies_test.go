package store_test

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	kredis "github.com/felinics/memoh/v2/server/kernel/redis"
)

func TestCeremonyStore_OAuthStateNamespaceAndWrongBrowserProtection(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	eph := kredis.NewEphemeralStore(nil, kredis.WithEphemeralClock(func() time.Time { return now }))
	cs := store.NewCeremonyStore(eph, func() time.Time { return now })
	ctx := t.Context()

	stateDigest := crypto.SHA256Sum("state-tok")
	goodBinding := crypto.SHA256Sum("good-browser")
	badBinding := crypto.SHA256Sum("attacker-browser")

	st := ports.OAuthState{
		ID:                   uuid.NewV4(),
		Plane:                "CUSTOMER",
		Provider:             "google",
		Intent:               "LOGIN",
		StateSHA256:          stateDigest[:],
		BrowserBindingSHA256: goodBinding[:],
		Verifier:             "pkce-v",
		Nonce:                "nonce-n",
		SignupInviteCode:     "mc_sinv_demo",
		ReturnTo:             "/app",
		Locale:               "en-US",
		ExpiresAt:            now.Add(10 * time.Minute),
	}
	if err := cs.SaveOAuthState(ctx, st, 10*time.Minute); err != nil {
		t.Fatalf("SaveOAuthState: %v", err)
	}

	// Wrong plane cannot read or consume customer state.
	_, err := cs.ConsumeOAuthState(ctx, "STAFF", "google", stateDigest[:], goodBinding[:])
	_ = apperrtest.RequireCode(t, err, public.CodeOAuthInvalidState)

	// Wrong browser binding is rejected WITHOUT burning the victim's state.
	_, err = cs.ConsumeOAuthState(ctx, "CUSTOMER", "google", stateDigest[:], badBinding[:])
	_ = apperrtest.RequireCode(t, err, public.CodeOAuthInvalidState)

	// Legitimate browser still consumes state successfully and receives SignupInviteCode.
	got, err := cs.ConsumeOAuthState(ctx, "CUSTOMER", "google", stateDigest[:], goodBinding[:])
	if err != nil {
		t.Fatalf("ConsumeOAuthState legitimate: %v", err)
	}
	if got.SignupInviteCode != "mc_sinv_demo" || got.Verifier != "pkce-v" {
		t.Fatalf("unexpected consumed OAuthState: %+v", got)
	}

	// Replay after consumption fails.
	_, err = cs.ConsumeOAuthState(ctx, "CUSTOMER", "google", stateDigest[:], goodBinding[:])
	_ = apperrtest.RequireCode(t, err, public.CodeOAuthInvalidState)
}

func TestCeremonyStore_MFAAttemptCapAndSingleUseConcurrency(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	eph := kredis.NewEphemeralStore(nil, kredis.WithEphemeralClock(func() time.Time { return now }))
	cs := store.NewCeremonyStore(eph, func() time.Time { return now })
	ctx := t.Context()

	uid := public.NewUserID()
	digest := crypto.SHA256Sum("mfa-ticket-1")
	rec := domain.MFAChallengeRecord{
		ChallengeID:   uuid.NewV4(),
		UserID:        uid,
		PrimaryMethod: "PASSWORD",
		MaxAttempts:   domain.DefaultMFAMaxAttempts,
		IssuedAt:      now,
		ExpiresAt:     now.Add(5 * time.Minute),
		PendingOAuthLink: &domain.PendingOAuthLinkRecord{
			UserID:        uid,
			Provider:      "google",
			Subject:       "sub-1",
			ProviderEmail: "a@example.com",
			EmailVerified: true,
		},
	}
	if err := cs.SaveMFAChallenge(ctx, digest[:], rec, 5*time.Minute); err != nil {
		t.Fatalf("SaveMFAChallenge: %v", err)
	}

	// First 5 attempts are allowed; 6th exceeds cap and deletes the ticket immediately.
	for i := int64(1); i <= 5; i++ {
		n, err := cs.RecordMFAAttempt(ctx, digest[:], domain.DefaultMFAMaxAttempts, 5*time.Minute)
		if err != nil || n != i {
			t.Fatalf("attempt %d = (%d, %v), want (%d, nil)", i, n, err, i)
		}
	}
	_, err := cs.RecordMFAAttempt(ctx, digest[:], domain.DefaultMFAMaxAttempts, 5*time.Minute)
	_ = apperrtest.RequireCode(t, err, public.CodeMFAExpired)
	_, err = cs.GetMFAChallenge(ctx, digest[:])
	_ = apperrtest.RequireCode(t, err, public.CodeMFAExpired)

	// Concurrent ConsumeMFAChallenge must allow strictly 1 winner.
	digest2 := crypto.SHA256Sum("mfa-ticket-concurrent")
	if err := cs.SaveMFAChallenge(ctx, digest2[:], rec, 5*time.Minute); err != nil {
		t.Fatalf("SaveMFAChallenge #2: %v", err)
	}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			got, cErr := cs.ConsumeMFAChallenge(ctx, digest2[:])
			if cErr == nil && got.ChallengeID == rec.ChallengeID && got.PendingOAuthLink != nil {
				winners.Add(1)
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("concurrent ConsumeMFAChallenge winners = %d, want 1", winners.Load())
	}
}

func TestCeremonyStore_WebAuthnChallengeBindingProtection(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	eph := kredis.NewEphemeralStore(nil, kredis.WithEphemeralClock(func() time.Time { return now }))
	cs := store.NewCeremonyStore(eph, func() time.Time { return now })
	ctx := t.Context()

	cid := uuid.NewV4()
	uid := uuid.NewV7()
	sid := uuid.NewV7()
	otherSID := uuid.NewV7()
	mfaID := uuid.NewV4()
	otherUID := uuid.NewV7()

	ch := ports.WebAuthnChallenge{
		ID:             cid,
		Purpose:        "MFA",
		UserID:         &uid,
		MFAChallengeID: &mfaID,
		SessionJSON:    []byte(`{"challenge":"abc"}`),
		CreatedAt:      now,
		ExpiresAt:      now.Add(5 * time.Minute),
	}
	if err := cs.SaveWebAuthnChallenge(ctx, ch, 5*time.Minute); err != nil {
		t.Fatalf("SaveWebAuthnChallenge: %v", err)
	}

	// Wrong user or wrong purpose must fail WITHOUT deleting the challenge.
	_, err := cs.ConsumeWebAuthnChallenge(ctx, cid, "MFA", &otherUID, nil, &mfaID)
	_ = apperrtest.RequireCode(t, err, public.CodePasskeyInvalid)
	_, err = cs.ConsumeWebAuthnChallenge(ctx, cid, "STEP_UP", &uid, nil, &mfaID)
	_ = apperrtest.RequireCode(t, err, public.CodePasskeyInvalid)

	// Matching binding consumes once.
	got, err := cs.ConsumeWebAuthnChallenge(ctx, cid, "MFA", &uid, nil, &mfaID)
	if err != nil || string(got.SessionJSON) != `{"challenge":"abc"}` {
		t.Fatalf("ConsumeWebAuthnChallenge = (%+v, %v)", got, err)
	}
	_, err = cs.ConsumeWebAuthnChallenge(ctx, cid, "MFA", &uid, nil, &mfaID)
	_ = apperrtest.RequireCode(t, err, public.CodePasskeyInvalid)

	// Session-bound challenge rejects another session of the SAME user without burning the challenge.
	regID := uuid.NewV4()
	if saveErr := cs.SaveWebAuthnChallenge(ctx, ports.WebAuthnChallenge{
		ID:          regID,
		Purpose:     "REGISTER",
		UserID:      &uid,
		SessionID:   &sid,
		SessionJSON: []byte(`{"challenge":"reg"}`),
		CreatedAt:   now,
		ExpiresAt:   now.Add(5 * time.Minute),
	}, 5*time.Minute); saveErr != nil {
		t.Fatalf("SaveWebAuthnChallenge(session-bound): %v", saveErr)
	}
	_, err = cs.ConsumeWebAuthnChallenge(ctx, regID, "REGISTER", &uid, &otherSID, nil)
	_ = apperrtest.RequireCode(t, err, public.CodePasskeyInvalid)
	_, err = cs.ConsumeWebAuthnChallenge(ctx, regID, "REGISTER", &uid, nil, nil)
	_ = apperrtest.RequireCode(t, err, public.CodePasskeyInvalid)
	gotReg, err := cs.ConsumeWebAuthnChallenge(ctx, regID, "REGISTER", &uid, &sid, nil)
	if err != nil || string(gotReg.SessionJSON) != `{"challenge":"reg"}` {
		t.Fatalf("ConsumeWebAuthnChallenge(matching session) = (%+v, %v)", gotReg, err)
	}
	_, err = cs.ConsumeWebAuthnChallenge(ctx, regID, "REGISTER", &uid, &sid, nil)
	_ = apperrtest.RequireCode(t, err, public.CodePasskeyInvalid)
}

func TestCeremonyStore_SignupTicketPeekAtomicConsumeAndDelete(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	eph := kredis.NewEphemeralStore(nil, kredis.WithEphemeralClock(func() time.Time { return now }))
	cs := store.NewCeremonyStore(eph, func() time.Time { return now })
	ctx := t.Context()

	digest := crypto.SHA256Sum("signup-ticket-1")
	rec := domain.SignupTicketRecord{
		TicketID:              uuid.NewV7(),
		EmailNormalized:       "newuser@example.com",
		AuthMethod:            "OAUTH",
		SuggestedDisplayName:  "New User",
		TenantInvitationToken: "mc_tinv_secret",
		SignupInviteCode:      "mc_sinv_secret",
		Locale:                "en-US",
		ReturnTo:              "/settings",
		IssuedAt:              now,
		ExpiresAt:             now.Add(15 * time.Minute),
		PendingOAuth: &domain.PendingOAuthSignupRecord{
			Provider:      "google",
			Subject:       "sub-signup-1",
			ProviderEmail: "newuser@example.com",
			EmailVerified: true,
		},
	}
	if err := cs.SaveSignupTicket(ctx, digest[:], rec, 15*time.Minute); err != nil {
		t.Fatalf("SaveSignupTicket: %v", err)
	}

	// Non-destructive peek may be called repeatedly without consuming the ticket.
	for range 2 {
		got, err := cs.GetSignupTicket(ctx, digest[:])
		if err != nil {
			t.Fatalf("GetSignupTicket: %v", err)
		}
		if got.EmailNormalized != rec.EmailNormalized || got.PendingOAuth == nil || got.PendingOAuth.Subject != "sub-signup-1" {
			t.Fatalf("unexpected peeked signup ticket: %+v", got)
		}
	}

	// Delete removes the ticket idempotently.
	if err := cs.DeleteSignupTicket(ctx, digest[:]); err != nil {
		t.Fatalf("DeleteSignupTicket: %v", err)
	}
	if err := cs.DeleteSignupTicket(ctx, digest[:]); err != nil {
		t.Fatalf("idempotent DeleteSignupTicket: %v", err)
	}
	_, err := cs.GetSignupTicket(ctx, digest[:])
	_ = apperrtest.RequireCode(t, err, public.CodeSignupTicketInvalid)

	// Expired ticket is rejected on peek and consume.
	expiredDigest := crypto.SHA256Sum("signup-ticket-expired")
	expiredRec := rec
	expiredRec.ExpiresAt = now.Add(-time.Second)
	if saveErr := cs.SaveSignupTicket(ctx, expiredDigest[:], expiredRec, time.Minute); saveErr != nil {
		t.Fatalf("SaveSignupTicket expired: %v", saveErr)
	}
	_, err = cs.GetSignupTicket(ctx, expiredDigest[:])
	_ = apperrtest.RequireCode(t, err, public.CodeSignupTicketInvalid)
	_, err = cs.ConsumeSignupTicket(ctx, expiredDigest[:])
	_ = apperrtest.RequireCode(t, err, public.CodeSignupTicketInvalid)

	// Concurrent ConsumeSignupTicket (GetDel) allows strictly 1 winner.
	concurrentDigest := crypto.SHA256Sum("signup-ticket-concurrent")
	if saveErr := cs.SaveSignupTicket(ctx, concurrentDigest[:], rec, 15*time.Minute); saveErr != nil {
		t.Fatalf("SaveSignupTicket concurrent: %v", saveErr)
	}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			got, cErr := cs.ConsumeSignupTicket(ctx, concurrentDigest[:])
			if cErr == nil && got.TicketID == rec.TicketID {
				winners.Add(1)
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("concurrent ConsumeSignupTicket winners = %d, want 1", winners.Load())
	}
}

func TestCeremonyStore_OneTapNonceTokenAndOTPContext(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	eph := kredis.NewEphemeralStore(nil, kredis.WithEphemeralClock(func() time.Time { return now }))
	cs := store.NewCeremonyStore(eph, func() time.Time { return now })
	ctx := t.Context()

	// 1. One Tap nonce: unknown fails check/consume, saved is reusable strictly within half-life (read-only, no extension)
	// and consumes strictly once under concurrency without resurrection.
	nonceDigest := crypto.SHA256Sum("onetap-secret-1")
	refreshed, err := cs.RefreshOneTapNonce(ctx, nonceDigest[:], 10*time.Minute)
	if err != nil || refreshed {
		t.Fatalf("RefreshOneTapNonce(missing) = (%v, %v), want (false, nil)", refreshed, err)
	}
	if saveErr := cs.SaveOneTapNonce(ctx, nonceDigest[:], 10*time.Minute); saveErr != nil {
		t.Fatalf("SaveOneTapNonce: %v", saveErr)
	}
	now = now.Add(2 * time.Minute)
	refreshed, err = cs.RefreshOneTapNonce(ctx, nonceDigest[:], 10*time.Minute)
	if err != nil || !refreshed {
		t.Fatalf("RefreshOneTapNonce(within half-life) = (%v, %v), want (true, nil)", refreshed, err)
	}
	// Advancing to t+5m (remaining == ttl/2) must return false, proving the earlier read did not extend expiry.
	now = now.Add(3 * time.Minute)
	refreshed, err = cs.RefreshOneTapNonce(ctx, nonceDigest[:], 10*time.Minute)
	if err != nil || refreshed {
		t.Fatalf("RefreshOneTapNonce(at half-life boundary) = (%v, %v), want (false, nil)", refreshed, err)
	}
	var nonceWinners atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			ok, cErr := cs.ConsumeOneTapNonce(ctx, nonceDigest[:])
			if cErr == nil && ok {
				nonceWinners.Add(1)
			}
		})
	}
	wg.Wait()
	if nonceWinners.Load() != 1 {
		t.Fatalf("concurrent ConsumeOneTapNonce winners = %d, want 1", nonceWinners.Load())
	}
	// Post-consumption read-only check must fail and never resurrect the consumed nonce.
	refreshed, err = cs.RefreshOneTapNonce(ctx, nonceDigest[:], 10*time.Minute)
	if err != nil || refreshed {
		t.Fatalf("RefreshOneTapNonce(after consume) = (%v, %v), want (false, nil)", refreshed, err)
	}
	consumedAgain, err := cs.ConsumeOneTapNonce(ctx, nonceDigest[:])
	if err != nil || consumedAgain {
		t.Fatalf("ConsumeOneTapNonce(after refresh) = (%v, %v), want (false, nil)", consumedAgain, err)
	}

	// 2. One Tap token replay guard claims strictly once until TTL expires.
	tokenDigest := crypto.SHA256Sum("onetap-id-token-jti-1")
	var tokenWinners atomic.Int32
	for range 16 {
		wg.Go(func() {
			ok, cErr := cs.ClaimOneTapToken(ctx, tokenDigest[:], time.Hour)
			if cErr == nil && ok {
				tokenWinners.Add(1)
			}
		})
	}
	wg.Wait()
	if tokenWinners.Load() != 1 {
		t.Fatalf("concurrent ClaimOneTapToken winners = %d, want 1", tokenWinners.Load())
	}

	// 3. OTP / MagicLink admission context resolves by both challengeID and magicTokenDigest and clears on delete.
	cid := uuid.NewV7()
	magicDigest := crypto.SHA256Sum("mc_mlk_ctx_test")
	meta := ports.OTPChallengeContext{
		TenantInvitationToken: "mc_tinv_secret",
		SignupInviteCode:      "mc_sinv_secret",
		ExpiresAt:             now.Add(10 * time.Minute),
	}
	if saveErr := cs.SaveOTPChallengeContext(ctx, cid, magicDigest[:], meta, 10*time.Minute); saveErr != nil {
		t.Fatalf("SaveOTPChallengeContext: %v", saveErr)
	}
	gotOTP, found, err := cs.GetOTPChallengeContext(ctx, cid)
	if err != nil || !found || gotOTP.TenantInvitationToken != "mc_tinv_secret" || gotOTP.SignupInviteCode != "mc_sinv_secret" {
		t.Fatalf("GetOTPChallengeContext = (%+v, %v, %v)", gotOTP, found, err)
	}
	gotMagic, found, err := cs.GetMagicLinkContext(ctx, magicDigest[:])
	if err != nil || !found || gotMagic.TenantInvitationToken != "mc_tinv_secret" || gotMagic.SignupInviteCode != "mc_sinv_secret" {
		t.Fatalf("GetMagicLinkContext = (%+v, %v, %v)", gotMagic, found, err)
	}
	if err := cs.DeleteOTPChallengeContext(ctx, cid, magicDigest[:]); err != nil {
		t.Fatalf("DeleteOTPChallengeContext: %v", err)
	}
	if _, found, err := cs.GetMagicLinkContext(ctx, magicDigest[:]); err != nil || found {
		t.Fatalf("GetMagicLinkContext after delete = (found=%v, err=%v), want false", found, err)
	}
}
