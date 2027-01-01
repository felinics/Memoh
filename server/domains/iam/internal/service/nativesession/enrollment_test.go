package nativesession

import (
	"crypto/sha256"
	"encoding/base64"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
)

func approvalFixture() iamspi.PortalApproval {
	now := time.Unix(1700000000, 0).UTC()
	return iamspi.PortalApproval{
		TenantID: public.NewTenantID(), UserID: public.NewUserID(), BrowserSessionID: public.NewSessionID(),
		EnrollmentID: uuid.NewV7(), AttemptID: uuid.NewV4(), WorkspaceID: uuid.NewV7(), CredentialID: uuid.NewV7(),
		DecidedAt: now, ClaimedAt: now.Add(time.Minute), SessionMode: modeNew, OwnerScope: scopeUser, Revision: 3,
	}
}

func TestPendingAuthorizesOnlyExactLiveLink(t *testing.T) {
	t.Parallel()
	a := approvalFixture()
	id := public.NewSessionID()
	p := &store.PendingConfirmation{PortalCompletion: completionFor(a, id), Live: true}
	sess := domain.NativeSessionRecord{LinkTenantID: &a.TenantID}
	in := public.IssueNativeTicketInput{UserID: a.UserID, SessionID: id, Audience: public.NativeTicketAudienceLink, WorkspaceCredentialID: &a.CredentialID}
	if err := authorizePendingTicket(p, sess, in); err != nil {
		t.Fatal(err)
	}
	for _, aud := range []public.NativeTicketAudience{public.NativeTicketAudienceAPI, public.NativeTicketAudienceConnector} {
		other := in
		other.Audience, other.WorkspaceCredentialID = aud, nil
		if authorizePendingTicket(p, sess, other) == nil || authorizePendingTicket(nil, sess, other) != nil {
			t.Fatalf("wrong pending gate for %s", aud)
		}
	}
	other := in
	other.WorkspaceCredentialID = new(uuid.NewV7())
	if authorizePendingTicket(p, sess, other) == nil {
		t.Fatal("accepted a different credential")
	}
	other = in
	other.TenantID = new(public.NewTenantID())
	if authorizePendingTicket(p, sess, other) == nil {
		t.Fatal("accepted a different tenant")
	}
	p.Live = false
	if authorizePendingTicket(p, sess, in) == nil {
		t.Fatal("accepted expired pending link")
	}
}

func TestClaimVerifierCanonicalAndBound(t *testing.T) {
	t.Parallel()
	proof := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	sum := sha256.Sum256([]byte(proof))
	if !validClaimProof(proof, sum[:]) || validClaimProof(proof, sum[:31]) {
		t.Fatal("challenge length mismatch")
	}
	wrong := "B" + proof[1:]
	if validClaimProof(wrong, sum[:]) {
		t.Fatal("accepted wrong verifier")
	}
	for _, invalid := range []string{proof + "=", proof[:42] + "B", proof[:42], " " + proof} {
		digest := sha256.Sum256([]byte(invalid))
		if validClaimProof(invalid, digest[:]) {
			t.Fatal("accepted noncanonical verifier")
		}
	}
}

func TestClaimModeAndRevocationFence(t *testing.T) {
	t.Parallel()
	a := approvalFixture()
	in := public.EnrollmentClaim{TenantID: a.TenantID, EnrollmentID: a.EnrollmentID, AttemptID: a.AttemptID}
	id := public.NewSessionID()
	if !matchesClaim(a, in, public.UserID{}, public.SessionID{}) || matchesClaim(a, in, a.UserID, id) {
		t.Fatal("new claim crossed modes")
	}
	a.SessionMode, a.ExpectedReuseSessionID, a.ExpectedContextGeneration = modeReuse, id, 3
	if !matchesClaim(a, in, a.UserID, id) || matchesClaim(a, in, public.UserID{}, public.SessionID{}) ||
		matchesClaim(a, in, public.NewUserID(), id) || matchesClaim(a, in, a.UserID, public.NewSessionID()) {
		t.Fatal("reuse must pin the original user and root")
	}
	in.AttemptID = uuid.NewV4()
	if matchesClaim(a, in, a.UserID, id) {
		t.Fatal("accepted another attempt")
	}
	user := public.User{ID: a.UserID, Status: public.UserActive}
	for _, d := range []time.Duration{-time.Microsecond, 0, time.Microsecond} {
		user.CredentialsRevokedAt = new(a.DecidedAt.Add(d))
		if canClaim(user, a) != (d < 0) {
			t.Fatalf("incorrect revocation fence at %s", d)
		}
	}
}

func TestClaimLockedSessionFences(t *testing.T) {
	t.Parallel()
	a := approvalFixture()
	a.SessionMode, a.ExpectedReuseSessionID, a.ExpectedContextGeneration = modeReuse, public.NewSessionID(), 2
	expiry := a.ClaimedAt.Add(time.Minute)
	browser := store.EnrollmentSession{Source: domain.SessionSourceBrowser, UserID: a.UserID, ExpiresAt: expiry, AbsoluteExpiresAt: expiry}
	native := store.EnrollmentSession{Source: domain.SessionSourceNative, UserID: a.UserID, ExpiresAt: expiry, AbsoluteExpiresAt: expiry, ActiveTenantID: &a.TenantID, ContextGeneration: 2}
	check := func(b, n store.EnrollmentSession) bool {
		return validClaimSessions(a, map[public.SessionID]store.EnrollmentSession{a.BrowserSessionID: b, a.ExpectedReuseSessionID: n})
	}
	if !check(browser, native) {
		t.Fatal("active unbound reuse rejected")
	}
	native.LinkTenantID = &a.TenantID
	if !check(browser, native) {
		t.Fatal("same tenant binding rejected")
	}
	other := native
	other.LinkTenantID = new(public.NewTenantID())
	if check(browser, other) {
		t.Fatal("cross-tenant link accepted")
	}
	other = native
	other.ContextGeneration++
	if check(browser, other) {
		t.Fatal("stale generation accepted")
	}
	other = browser
	other.ActiveTenantID = &a.TenantID
	if check(other, native) || check(native, native) {
		t.Fatal("non-browser approver accepted")
	}
	browser.ExpiresAt = a.ClaimedAt
	if check(browser, native) {
		t.Fatal("browser expiry is exclusive")
	}
}

func TestCompletionAndReaperAreMutuallyExclusive(t *testing.T) {
	t.Parallel()
	c := completionFor(approvalFixture(), public.NewSessionID())
	p := &store.PendingConfirmation{PortalCompletion: c, Live: true}
	if checkCompletion(p, c) != nil || canReap(p, c.UserID, c.SessionID) {
		t.Fatal("live pending must only allow completion")
	}
	for _, change := range []func(*iamspi.PortalCompletion){
		func(x *iamspi.PortalCompletion) { x.CredentialID = uuid.NewV7() },
		func(x *iamspi.PortalCompletion) { x.WorkspaceID = uuid.NewV7() },
		func(x *iamspi.PortalCompletion) { x.EnrollmentID = uuid.NewV7() },
		func(x *iamspi.PortalCompletion) { x.TenantID = public.NewTenantID() },
		func(x *iamspi.PortalCompletion) { x.SessionID = public.NewSessionID() },
		func(x *iamspi.PortalCompletion) { x.UserID = public.NewUserID() },
	} {
		other := c
		change(&other)
		if checkCompletion(p, other) == nil {
			t.Fatal("accepted mismatched completion")
		}
	}
	p.Live = false
	if checkCompletion(p, c) == nil || !canReap(p, c.UserID, c.SessionID) {
		t.Fatal("expired pending must only allow cleanup")
	}
	if canReap(nil, c.UserID, c.SessionID) || canReap(p, c.UserID, public.NewSessionID()) || canReap(p, public.NewUserID(), c.SessionID) {
		t.Fatal("stale candidate must not revoke another or already confirmed session")
	}
}
