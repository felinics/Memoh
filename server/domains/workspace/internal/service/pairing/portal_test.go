package pairing

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/portalenrollment"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type portalReader struct{}

type portalVerifier struct {
	actor   uuid.UUID
	browser iampub.SessionID
}

func (portalReader) WithinGlobalRead(ctx context.Context, _ *db.TxOptions, fn func(context.Context, db.GlobalReader) error) error {
	return fn(ctx, nil)
}

func (v portalVerifier) IsEnrollmentBrowserSession(_ context.Context, _ db.GlobalReader, user iampub.UserID, session iampub.SessionID) (bool, error) {
	return user.UUID() == v.actor && session == v.browser, nil
}

func (portalVerifier) IsEnrollmentReuseSession(context.Context, db.GlobalReader, iampub.UserID, iampub.TenantID, iampub.SessionID, int64) (bool, error) {
	panic("unexpected native session lookup")
}

func TestPortalBrowserAndLegacyCutover(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	browser, native := iampub.NewSessionID(), iampub.NewSessionID()
	ac := authctxtest.Customer(actor, tenant, public.PermUse)
	caller := domain.Caller{Session: true, MemberID: actor, SessionID: browser}
	s := New(Dependencies{GlobalRead: portalReader{}})
	if s.requireBrowser(t.Context(), nil, caller) == nil {
		t.Fatal("missing verifier accepted")
	}
	s.SetEnrollmentSessionVerifier(portalVerifier{actor: actor, browser: browser})
	if err := s.requireBrowser(t.Context(), nil, caller); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{PreCutoverLegacy, PortalEnabled, PortalPaused} {
		s.portalMode = mode
		ac.SessionID = browser.String()
		err := s.checkLegacyIssuer(authctx.WithContext(t.Context(), ac), tenant, caller)
		if mode == PreCutoverLegacy {
			if err != nil {
				t.Fatal(err)
			}
		} else {
			_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeClientUpgradeRequired)
		}
		ac.SessionID = native.String()
		if err := s.checkLegacyIssuer(authctx.WithContext(t.Context(), ac), tenant, caller); err != nil {
			t.Fatalf("native session blocked: %v", err)
		}
		if err := s.checkLegacyIssuer(t.Context(), tenant, domain.Caller{MemberID: actor}); err != nil {
			t.Fatalf("PAT blocked: %v", err)
		}
	}
	caller.SessionID = native
	if s.requireBrowser(t.Context(), nil, caller) == nil {
		t.Fatal("a native session was treated as a browser")
	}
}

func TestPortalIssuerAndDecisionFence(t *testing.T) {
	t.Parallel()
	session := uuid.NewV7()
	key := store.PortalBrowser{EnrollmentID: uuid.NewV7(), TenantID: uuid.NewV7(), CreatedByActorID: uuid.NewV7(), InitiatorBrowserSessionID: session}
	e := store.PortalEnrollment{ID: key.EnrollmentID, TenantID: key.TenantID, CreatedByActorID: key.CreatedByActorID, InitiatorBrowserSessionID: &session}
	if !matchesIssuer(e, key) {
		t.Fatal("original browser rejected")
	}
	for i := range 4 {
		other := key
		fields := []*uuid.UUID{&other.EnrollmentID, &other.TenantID, &other.CreatedByActorID, &other.InitiatorBrowserSessionID}
		*fields[i] = uuid.NewV7()
		if matchesIssuer(e, other) {
			t.Fatalf("issuer field %d not bound", i)
		}
	}
	a := store.PortalApproval{AttemptID: uuid.NewV4(), ReservedWorkspaceID: uuid.NewV7(), OwnerScope: "tenant", State: awaitingApproval, Revision: 1}
	d := PortalDecision{AttemptID: a.AttemptID, ReservedWorkspaceID: a.ReservedWorkspaceID, OwnerScope: domain.OwnerScopeTenant, Revision: 1}
	if !d.matches(a) {
		t.Fatal("original decision rejected")
	}
	for _, change := range []func(*PortalDecision){
		func(d *PortalDecision) { d.AttemptID = uuid.NewV4() },
		func(d *PortalDecision) { d.ReservedWorkspaceID = uuid.NewV7() },
		func(d *PortalDecision) { d.OwnerScope = domain.OwnerScopeUser },
		func(d *PortalDecision) { d.Revision++ },
	} {
		other := d
		change(&other)
		if other.matches(a) {
			t.Fatal("accepted decision for another snapshot")
		}
	}
	a.Revision++
	if d.matches(a) {
		t.Fatal("stale revision accepted while awaiting approval")
	}
	for _, state := range []string{"APPROVED", "DENIED", "CANCELED", "EXPIRED", "CLAIMED_BOUND", "COMPLETE", "CONFIRM_EXPIRED"} {
		a.State = state
		if !d.matches(a) {
			t.Fatalf("duplicate decision cannot recover %s", state)
		}
	}
}

func TestPortalTargetAndLegacyTenantAssertion(t *testing.T) {
	t.Parallel()
	target := testInstallTarget()
	target.Version = "1.2.3"
	s := New(Dependencies{PublicBaseURL: "https://example.org", ReleaseResolver: func(context.Context) (clientdist.InstallTarget, error) {
		return target, nil
	}})
	for _, minimum := range []string{"", "1.2.4", "invalid"} {
		s.portalMinVersion = minimum
		_, _, err := s.portalCommands(t.Context(), "", "", domain.OwnerScopeUser)
		_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeClientUpgradeRequired)
	}
	s.portalMinVersion = target.Version
	cmd, _, err := s.portalCommands(t.Context(), "", "", domain.OwnerScopeUser)
	if err != nil || cmd.name != "Workspace" || strings.Contains(cmd.command+cmd.windows, portalenrollment.TokenPrefix) {
		t.Fatalf("invalid installer or default name: %v", err)
	}
	e := store.Enrollment{TenantID: uuid.NewV7(), OwnerScope: domain.OwnerScopeTenant}
	if !matchesEnrollmentTarget(e, e.OwnerScope, uuid.Nil()) || !matchesEnrollmentTarget(e, e.OwnerScope, e.TenantID) ||
		matchesEnrollmentTarget(e, e.OwnerScope, uuid.NewV7()) || matchesEnrollmentTarget(e, domain.OwnerScopeUser, e.TenantID) {
		t.Fatal("legacy scope or expected tenant check failed")
	}
}

func TestPortalDigestAndFingerprint(t *testing.T) {
	t.Parallel()
	token, _, legacy, err := crypto.GenerateStructuredToken(portalenrollment.TokenPrefix+"test", 0)
	if err != nil {
		t.Fatal(err)
	}
	prefix, ok := crypto.VerifyStructuredTokenCRC32(token)
	if !ok || prefix != "mc_penr_test" || portalenrollment.TokenDigest(token) == legacy ||
		portalenrollment.TokenDigest(token) != sha256.Sum256([]byte("memoh-portal-enrollment-v1:"+token)) {
		t.Fatal("portal token domain separation failed")
	}
	var tenant, enrollment, attempt, reserved uuid.UUID
	tenant[15], enrollment[15], attempt[15], reserved[15] = 1, 2, 10, 3
	challenge := make([]byte, sha256.Size)
	for i := range challenge {
		challenge[i] = byte(i)
	}
	snapshot := store.PortalSnapshot{
		TenantID: tenant, EnrollmentID: enrollment, AttemptID: attempt,
		ReservedWorkspaceID: reserved, SessionMode: PortalNewSession, CodeChallengeSha256: challenge,
	}
	if got := portalFingerprint("test", "user", snapshot); got != "C8NA-MW1T" {
		t.Fatalf("fingerprint = %s", got)
	}
}

func TestPortalDeviceAndProofIsolation(t *testing.T) {
	t.Parallel()
	challenge, proof := sha256.Sum256([]byte("challenge")), sha256.Sum256([]byte("proof"))
	in := PortalExchange{
		AttemptID: uuid.NewV4(), OwnerScope: domain.OwnerScopeUser, SessionMode: PortalNewSession,
		CodeChallenge: base64.RawURLEncoding.EncodeToString(challenge[:]), PollProofSHA256: proof[:],
		Hostname: "host", DeviceName: "device", Platform: "linux", Arch: "amd64", Workdir: "/project", ClientVersion: "1.2.3",
	}
	if _, err := in.snapshot(); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"", "\xff", "a\nb", "a\u202eb", "a\u2066b", "mc_penr_test_secret", "mc_enr_live_secret", "mc_wk_test_secret"} {
		for i := range 6 {
			bad := in
			fields := []*string{&bad.Hostname, &bad.DeviceName, &bad.Platform, &bad.Arch, &bad.Workdir, &bad.ClientVersion}
			*fields[i] = invalid
			if _, err := bad.snapshot(); err == nil || (invalid != "" && strings.Contains(err.Error(), invalid)) {
				t.Fatalf("invalid device field %d accepted or echoed", i)
			}
		}
	}
	for _, change := range []func(*PortalExchange){
		func(e *PortalExchange) { e.Workdir = strings.Repeat("x", 4097) },
		func(e *PortalExchange) { e.PollProofSHA256 = challenge[:] },
		func(e *PortalExchange) { e.PollProofSHA256 = proof[:31] },
		func(e *PortalExchange) { e.CodeChallenge += "=" },
		func(e *PortalExchange) { e.SessionMode = PortalReuseSession },
		func(e *PortalExchange) { e.ReuseSessionID = iampub.NewSessionID().String() },
	} {
		bad := in
		change(&bad)
		if _, err := bad.snapshot(); err == nil {
			t.Fatal("invalid snapshot accepted")
		}
	}
	generation, revision := int64(1), int64(0)
	in.SessionMode, in.ReuseSessionID, in.ContextGeneration = PortalReuseSession, iampub.NewSessionID().String(), &generation
	in.OldWorkspaceID, in.OldCredentialID = public.NewWorkspaceID().String(), domain.NewCredentialID().String()
	if _, err := in.snapshot(); err == nil {
		t.Fatal("missing access revision accepted")
	}
	in.OldAccessRevision = &revision
	snapshot, err := in.snapshot()
	if err != nil || snapshot.ExpectedOldAccessRevision == nil || *snapshot.ExpectedOldAccessRevision != 0 {
		t.Fatalf("explicit zero revision lost: %v", err)
	}
}
