package factor_test

import (
	"encoding/base64"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestListPasskeysMetadataAndFinishPasskeyLoginSignalErrors(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	activeUser := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "signal-active@example.com", "signal-active@example.com"
	})
	suspendedUser := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "signal-suspended@example.com", "signal-suspended@example.com"
		u.Status = public.UserSuspended
	})
	sess := iamtest.NewTestSession(activeUser.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(time.Hour)
		s.AAL = shared.AAL2
		s.StepUpVerifiedAt = &now
	})

	aaguid := uuid.MustParse("08987058-cadc-4b81-b6e1-30de50dcbe96")
	zeroAAGUID := make([]byte, 16)
	credActive := []byte("active-cred-id-bytes")
	credZero := []byte("zero-aaguid-cred-id")
	credSuspended := []byte("suspended-cred-id-bytes")
	credUnknown := []byte("deleted-cred-id-bytes")

	st := iamtest.NewMemStore()
	st.Users.Seed(activeUser, suspendedUser)
	st.Sessions.Seed(sess)
	st.Passkeys.Seed(
		ports.Passkey{
			ID:           uuid.NewV7(),
			Nickname:     "MacBook",
			CreatedAt:    now,
			UserID:       activeUser.ID,
			CredentialID: credActive,
			AAGUID:       aaguid[:],
		},
		ports.Passkey{
			ID:           uuid.NewV7(),
			Nickname:     "Legacy",
			CreatedAt:    now,
			UserID:       activeUser.ID,
			CredentialID: credZero,
			AAGUID:       zeroAAGUID,
		},
		ports.Passkey{
			ID:           uuid.NewV7(),
			Nickname:     "SuspendedKey",
			CreatedAt:    now,
			UserID:       suspendedUser.ID,
			CredentialID: credSuspended,
		},
	)

	wa := &iamtest.FakeWebAuthnProvider{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	limiter := redistest.NewFakeRateLimiter(true)
	clock := shared.NewClock(func() time.Time { return now })
	settings := shared.CustomerSettings{
		WebAuthnEnabled:    true,
		FactorChallengeTTL: 5 * time.Minute,
		SessionTTL:         time.Hour,
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 20})
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)
	svc := factor.New(factor.Deps{
		Passkeys:    st.Passkeys,
		MFA:         st.MFA,
		SessionRepo: st.Sessions,
		Ceremonies:  st.Ceremonies,
		WebAuthn:    wa,
		Sessions:    sessions,
		Security:    security,
		Rates:       rates,
		Clock:       clock,
		Settings:    settings,
	})

	// 1. ListPasskeys populates base64url WebAuthnUserID, CredentialID, and canonical AAGUID (empty for all-zero).
	list, err := svc.ListPasskeys(t.Context(), public.SessionActor{UserID: activeUser.ID, SessionID: sess.ID})
	if err != nil {
		t.Fatalf("ListPasskeys failed: %v", err)
	}
	uidBytes := activeUser.ID.UUID()
	wantUserID := base64.RawURLEncoding.EncodeToString(uidBytes[:])
	if list.WebAuthnUserID != wantUserID {
		t.Fatalf("WebAuthnUserID = %q, want %q", list.WebAuthnUserID, wantUserID)
	}
	if len(list.Items) != 2 {
		t.Fatalf("len(Items) = %d, want 2", len(list.Items))
	}
	if list.Items[0].CredentialID != base64.RawURLEncoding.EncodeToString(credActive) || list.Items[0].AAGUID != aaguid.String() {
		t.Fatalf("Items[0] = (cred=%q, aaguid=%q), want (%q, %q)", list.Items[0].CredentialID, list.Items[0].AAGUID, base64.RawURLEncoding.EncodeToString(credActive), aaguid.String())
	}
	if list.Items[1].CredentialID != base64.RawURLEncoding.EncodeToString(credZero) || list.Items[1].AAGUID != "" {
		t.Fatalf("Items[1] = (cred=%q, aaguid=%q), want empty AAGUID for zero bytes", list.Items[1].CredentialID, list.Items[1].AAGUID)
	}

	// 2. FinishPasskeyLogin with unknown/deleted credential ID after valid challenge returns CodePasskeyNotFound (Unauthenticated).
	opts1, err := svc.BeginPasskeyLogin(t.Context(), "198.51.100.1")
	if err != nil {
		t.Fatal(err)
	}
	wa.RawCredentialID = credUnknown
	_, err = svc.FinishPasskeyLogin(t.Context(), opts1.ChallengeID, "{}", public.LoginClient{ClientIP: "198.51.100.1"})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodePasskeyNotFound)

	// 3. FinishPasskeyLogin for a suspended user's credential stays masked as CodePasskeyInvalid (never CodePasskeyNotFound).
	opts2, err := svc.BeginPasskeyLogin(t.Context(), "198.51.100.2")
	if err != nil {
		t.Fatal(err)
	}
	wa.RawCredentialID = credSuspended
	_, err = svc.FinishPasskeyLogin(t.Context(), opts2.ChallengeID, "{}", public.LoginClient{ClientIP: "198.51.100.2"})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodePasskeyInvalid)
}
