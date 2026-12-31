package domain_test

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestNativePKCEChallengeAndVerifierValidation(t *testing.T) {
	t.Parallel()

	verifier := strings.Repeat("a", 43)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	gotDigest, err := domain.ParsePKCEVerifierChallenge(challenge)
	if err != nil || len(gotDigest) != sha256.Size {
		t.Fatalf("ParsePKCEVerifierChallenge(valid) = (%d bytes, %v)", len(gotDigest), err)
	}
	if _, err := domain.ValidatePKCEVerifier(verifier); err != nil {
		t.Fatalf("ValidatePKCEVerifier(valid) = %v", err)
	}
	if err := domain.VerifyPKCEVerifier(verifier, gotDigest); err != nil {
		t.Fatalf("VerifyPKCEVerifier(matching) = %v", err)
	}

	wrongVerifier := strings.Repeat("b", 43)
	_ = apperrtest.RequireError(t, domain.VerifyPKCEVerifier(wrongVerifier, gotDigest), apperr.KindUnauthenticated, public.CodeNativeLoginInvalidVerifier)

	for _, badChallenge := range []string{
		"",
		"not-base64",
		base64.URLEncoding.EncodeToString(sum[:]), // padded base64url must be rejected
		base64.RawURLEncoding.EncodeToString(sum[:16]),
	} {
		if _, err := domain.ParsePKCEVerifierChallenge(badChallenge); err == nil {
			t.Fatalf("expected invalid PKCE challenge %q to be rejected", badChallenge)
		}
	}
	for _, badVerifier := range []string{
		"",
		strings.Repeat("a", 42),
		strings.Repeat("a", 129),
		strings.Repeat("a", 42) + "!",
	} {
		if _, err := domain.ValidatePKCEVerifier(badVerifier); err == nil {
			t.Fatalf("expected invalid PKCE verifier %q to be rejected", badVerifier)
		}
	}
}

func TestNativeAuthorizationStateMachineAndSingleUse(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	codeHash := sha256.Sum256([]byte("device-code"))
	challengeHash := sha256.Sum256([]byte(strings.Repeat("v", 43)))

	agg, err := domain.NewNativeAuthorization(
		uuid.NewV7(), codeHash[:], "BCDFGHJK", "Memoh CLI", challengeHash[:], 5, 10*time.Minute, "198.51.100.0/24", "memoh/1.0", now,
	)
	if err != nil {
		t.Fatalf("NewNativeAuthorization: %v", err)
	}

	// 1. First poll returns PENDING and updates LastPolledAt.
	out := agg.Poll(now.Add(time.Second))
	if out.Status != public.NativeLoginPollPending || !out.RecordPoll || out.IntervalDelta != 0 {
		t.Fatalf("first poll = %+v, want PENDING", out)
	}

	// 2. Too-fast second poll triggers SLOW_DOWN (+5s penalty).
	out = agg.Poll(now.Add(2 * time.Second))
	if out.Status != public.NativeLoginPollSlowDown || !out.RecordPoll || out.IntervalDelta != domain.DeviceSlowDownDeltaSeconds {
		t.Fatalf("fast poll = %+v, want SLOW_DOWN +5s", out)
	}

	// 3. Approve transitions PENDING -> APPROVED; polling after interval yields APPROVED.
	userID := public.NewUserID()
	tenantID := public.NewTenantID()
	if err := agg.Approve(userID, &tenantID, now.Add(3*time.Second)); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	out = agg.Poll(now.Add(15 * time.Second))
	if out.Status != public.NativeLoginPollApproved || out.RecordPoll || out.AlreadyUsed {
		t.Fatalf("approved poll = %+v, want APPROVED", out)
	}

	// 4. Once CONSUMED, subsequent poll reports AlreadyUsed (single-use enforcement).
	consumedAt := now.Add(16 * time.Second)
	agg.Record.Status = domain.DeviceStatusConsumed
	agg.Record.ConsumedAt = &consumedAt
	out = agg.Poll(now.Add(25 * time.Second))
	if !out.AlreadyUsed {
		t.Fatalf("post-consume poll = %+v, want AlreadyUsed=true", out)
	}
}

func TestComputeNativeTicketExpiryAndWorkspaceCredentialTypeID(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	longIdle := now.Add(24 * time.Hour)
	longAbs := now.Add(72 * time.Hour)

	apiExp, ok := domain.ComputeNativeTicketExpiry(public.NativeTicketAudienceAPI, now, longIdle, longAbs)
	if !ok || !apiExp.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("API ticket expiry = (%s, %v), want +5m", apiExp, ok)
	}
	connExp, ok := domain.ComputeNativeTicketExpiry(public.NativeTicketAudienceConnector, now, longIdle, longAbs)
	if !ok || !connExp.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("CONNECTOR ticket expiry = (%s, %v), want +5m", connExp, ok)
	}
	linkExp, ok := domain.ComputeNativeTicketExpiry(public.NativeTicketAudienceLink, now, longIdle, longAbs)
	if !ok || !linkExp.Equal(now.Add(60*time.Second)) {
		t.Fatalf("LINK ticket expiry = (%s, %v), want +60s", linkExp, ok)
	}

	// Clamping to parent session expiration ceiling.
	shortIdle := now.Add(30 * time.Second)
	clamped, ok := domain.ComputeNativeTicketExpiry(public.NativeTicketAudienceAPI, now, shortIdle, longAbs)
	if !ok || !clamped.Equal(shortIdle) {
		t.Fatalf("clamped API expiry = (%s, %v), want %s", clamped, ok, shortIdle)
	}
	if _, ok := domain.ComputeNativeTicketExpiry(public.NativeTicketAudienceAPI, now, now, longAbs); ok {
		t.Fatal("expected expired parent session to return ok=false")
	}

	// Workspace credential TypeID strict validation.
	rawUUID := uuid.NewV7()
	formatted := domain.FormatWorkspaceCredentialID(rawUUID)
	if !strings.HasPrefix(formatted, "wcr_") {
		t.Fatalf("FormatWorkspaceCredentialID = %q, want wcr_ prefix", formatted)
	}
	parsed, err := domain.ParseWorkspaceCredentialUUID(formatted)
	if err != nil || parsed != rawUUID {
		t.Fatalf("ParseWorkspaceCredentialUUID = (%s, %v), want %s", parsed, err, rawUUID)
	}
	for _, bad := range []string{"", rawUUID.String(), public.NewSessionID().String(), "wcr_00000000000000000000000000"} {
		if _, err := domain.ParseWorkspaceCredentialUUID(bad); err == nil {
			t.Fatalf("expected ParseWorkspaceCredentialUUID(%q) to fail", bad)
		}
	}
}
