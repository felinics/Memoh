package nativesession_test

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/nativesession"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestNativeSessionServiceInputValidationAndIsolationInvariants(t *testing.T) {
	t.Parallel()

	svc := nativesession.New(nativesession.Deps{
		Policy: shared.NewPolicy(nil, public.EnvLive),
		Rates:  shared.NewRateGuard(redistest.NewFakeRateLimiter(true), nil, shared.RateLimitSettings{}),
	})
	ctx := t.Context()
	verifier := strings.Repeat("a", 43)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	// 1. StartNativeLogin validates PKCE challenge and client_name before touching persistence.
	_, err := svc.StartNativeLogin(ctx, public.StartNativeLoginInput{
		ClientName:        "Memoh CLI",
		VerifierChallenge: "bad-challenge",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	_, err = svc.StartNativeLogin(ctx, public.StartNativeLoginInput{
		ClientName:        "bad\x00name",
		VerifierChallenge: challenge,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// 2. PollNativeLogin rejects legacy PAT device codes (mc_dev_*) as EXPIRED without DB I/O.
	legacyDeviceCode, _, _, err := crypto.GenerateStructuredToken("mc_dev", 32)
	if err != nil {
		t.Fatal(err)
	}
	pollRes, err := svc.PollNativeLogin(ctx, legacyDeviceCode, verifier, "198.51.100.1")
	if err != nil || pollRes.Status != public.NativeLoginPollExpired || pollRes.GrantToken != "" {
		t.Fatalf("PollNativeLogin(legacy mc_dev) = (%+v, %v), want EXPIRED without grant", pollRes, err)
	}
	_, err = svc.PollNativeLogin(ctx, legacyDeviceCode, "short", "198.51.100.1")
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// 3. IssueNativeTicket validates audience, expected_context_generation, and workspace_credential_id exclusivity.
	userID := public.NewUserID()
	sessionID := public.NewSessionID()
	wsCredID := uuid.NewV7()

	_, err = svc.IssueNativeTicket(ctx, public.IssueNativeTicketInput{
		UserID: userID, SessionID: sessionID, Audience: public.NativeTicketAudienceLink, ExpectedContextGeneration: 1,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	apperrtest.RequireViolation(t, err, "workspace_credential_id", apperr.ViolationRequired)

	_, err = svc.IssueNativeTicket(ctx, public.IssueNativeTicketInput{
		UserID: userID, SessionID: sessionID, Audience: public.NativeTicketAudienceAPI, ExpectedContextGeneration: 1, WorkspaceCredentialID: &wsCredID,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	apperrtest.RequireViolation(t, err, "workspace_credential_id", apperr.ViolationNotAllowed)

	_, err = svc.IssueNativeTicket(ctx, public.IssueNativeTicketInput{
		UserID: userID, SessionID: sessionID, Audience: public.NativeTicketAudienceConnector, ExpectedContextGeneration: 0,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	apperrtest.RequireViolation(t, err, "expected_context_generation", apperr.ViolationMinValue)

	// 4. SwitchNativeTeam requires non-zero target_tenant_id and positive expected_context_generation.
	_, err = svc.SwitchNativeTeam(ctx, public.SwitchNativeTeamInput{
		UserID: userID, SessionID: sessionID, ExpectedContextGeneration: 0,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// 5. RevokeNativeSession forbids revoking another device's session ID.
	otherSessionID := public.NewSessionID()
	revoked, err := svc.RevokeNativeSession(ctx, userID, sessionID, otherSessionID)
	if revoked {
		t.Fatal("cross-device RevokeNativeSession must not report revoked=true")
	}
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTenantForbidden)

	// 6. NativeSessionLinkCoordinator validates required identifiers before touching tx.
	_, err = svc.GetNativeSessionTx(ctx, dbtest.FakeGlobalReader(), public.SessionID{})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = svc.LockAndSetNativeLinkTenantTx(ctx, dbtest.FakeGlobalTx(), public.SessionID{}, userID, public.NewTenantID(), time.Now().UTC())
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
}
