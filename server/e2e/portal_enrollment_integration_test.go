package e2e_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	iam "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	ws "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clientdist"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	portalVersion   = "2.3.4"
	portalAPI       = iam.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_API
	portalConnector = iam.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_CONNECTOR
	portalLink      = iam.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_LINK
)

type portalFixture struct {
	app             *harness.OSSApp
	tenant          string
	owner           context.Context
	browser, device workspacev1connect.WorkspacePairingServiceClient
	workspaces      workspacev1connect.WorkspaceServiceClient
	native          iamv1connect.NativeSessionServiceClient
}

type portalAttempt struct {
	id, verifier, attempt, reserved string
}

func portalRelease(t *testing.T) string {
	t.Helper()
	channel, release, err := clientdist.ValidateVersion(portalVersion)
	if err != nil {
		t.Fatal(err)
	}
	artifact := func(name string) clientdist.Artifact {
		return clientdist.Artifact{File: name, Size: 100, SHA256: strings.Repeat("a", 64)}
	}
	m := clientdist.Manifest{
		Schema: clientdist.SchemaVersion, Product: clientdist.ProductName, Channel: channel, Version: portalVersion,
		ClientRelease: strconv.FormatUint(release, 10), Commit: strings.Repeat("b", 40), Artifacts: map[string]clientdist.Artifact{},
		Installers: clientdist.Installers{POSIX: artifact("install-" + portalVersion + ".sh"), PowerShell: artifact("install-" + portalVersion + ".ps1")},
	}
	for _, p := range []string{"darwin-amd64", "darwin-arm64", "linux-amd64", "linux-arm64", "windows-amd64", "windows-arm64"} {
		name, _ := clientdist.ExpectedBinaryName(p)
		m.Artifacts[p] = artifact(clientdist.ProductName + "-" + portalVersion + "-" + p + strings.TrimPrefix(name, clientdist.ProductName))
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) }))
	t.Cleanup(srv.Close)
	return srv.URL
}

func newPortalFixture(t *testing.T) portalFixture {
	t.Helper()
	url := portalRelease(t)
	app := harness.StartOSSApp(t, harness.WithNoviceOSSDefaults(), harness.WithRedis(), harness.WithPlainHTTP(), harness.WithWorkspaceConfig(workspace.Config{
		ClientDownloadBaseURL: url, PortalApprovalRolloutMode: "portal_enabled", PortalApprovalMinClientVersion: portalVersion,
	}))
	b := app.NewBrowser(t)
	reg := registerPasswordUser(t, b, "portal@example.com", selfHostInitialPassword, "Portal Owner", "")
	tenant := reg.GetActiveTenantId()
	client := *b.Client
	client.Jar = nil
	rpc := rpckit.NewClient(&client, app.Public.URL)
	return portalFixture{
		app: app, tenant: tenant, owner: harness.BrowserTenantContext(t.Context(), b, tenant),
		workspaces: workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(b.Client, app.Public.URL)),
		browser:    workspacev1connect.NewWorkspacePairingServiceClient(rpckit.NewClient(b.Client, app.Public.URL)),
		device:     workspacev1connect.NewWorkspacePairingServiceClient(rpc), native: iamv1connect.NewNativeSessionServiceClient(rpc),
	}
}

func (p portalFixture) redeem(t *testing.T, old *iam.ClaimWorkspaceEnrollmentResponse) portalAttempt {
	t.Helper()
	const scope = ws.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
	issued, err := p.browser.CreatePortalEnrollment(p.owner, &ws.CreatePortalEnrollmentRequest{DisplayName: "Machine", OwnerScope: scope})
	harness.Must(t, issued, err)
	var raw [32]byte
	_, _ = rand.Read(raw[:])
	verifier := base64.RawURLEncoding.EncodeToString(raw[:])
	challenge := sha256.Sum256([]byte(verifier))
	poll := sha256.Sum256([]byte(rand.Text()))
	req := &ws.RedeemPortalEnrollmentRequest{
		Token: issued.GetToken(), AttemptId: uuid.NewV7().String(), OwnerScope: scope,
		CodeChallenge: base64.RawURLEncoding.EncodeToString(challenge[:]), PollProofSha256: poll[:], Hostname: "host", DeviceName: "device",
		Workdir: "/tmp/work", Platform: "linux", Arch: "arm64", ClientVersion: portalVersion, SessionMode: ws.PortalSessionMode_PORTAL_SESSION_MODE_NEW_SESSION,
	}
	if old != nil {
		req.SessionMode = ws.PortalSessionMode_PORTAL_SESSION_MODE_REUSE_SESSION
		req.ExpectedReuseSessionId = old.GetSessionId()
		req.ExpectedOldWorkspaceId = old.GetWorkspaceId()
		req.ExpectedOldCredentialId = old.GetCredentialId()
		req.ExpectedOldAccessRevision = new(old.GetAccessRevision())
		req.ExpectedContextGeneration = new(old.GetContextGeneration())
	}
	out, err := p.device.RedeemPortalEnrollment(t.Context(), req)
	harness.Must(t, out, err)
	if out.GetEnrollmentId() != issued.GetEnrollmentId() || out.GetTenantId() != p.tenant || out.GetReservedWorkspaceId() == "" {
		t.Fatal("reservation mismatch")
	}
	p.check(t, `SELECT NOT EXISTS(SELECT FROM ws_workspaces WHERE id=a.reserved_workspace_id)
		AND a.state='AWAITING_APPROVAL' AND a.hostname IS NOT NULL AND a.device_name IS NOT NULL AND a.workdir IS NOT NULL
		FROM ws_workspace_portal_approvals a WHERE attempt_id=$1`, req.GetAttemptId())
	return portalAttempt{issued.GetEnrollmentId(), verifier, req.GetAttemptId(), out.GetReservedWorkspaceId()}
}

func (p portalFixture) approve(t *testing.T, a portalAttempt) {
	t.Helper()
	view, err := p.browser.GetPortalEnrollment(p.owner, &ws.GetPortalEnrollmentRequest{EnrollmentId: a.id})
	projection := harness.Must(t, view, err).GetProjection()
	decision, err := p.browser.DecidePortalEnrollment(p.owner, &ws.DecidePortalEnrollmentRequest{
		EnrollmentId: a.id, AttemptId: a.attempt,
		ReservedWorkspaceId: a.reserved, Revision: projection.GetRevision(), OwnerScope: projection.GetOwnerScope(), Decision: ws.PortalEnrollmentDecision_PORTAL_ENROLLMENT_DECISION_APPROVE,
	})
	if harness.Must(t, decision, err).GetProjection().GetState() != ws.PortalEnrollmentState_PORTAL_ENROLLMENT_STATE_APPROVED {
		t.Fatal("approval missing")
	}
}

func (p portalFixture) check(t *testing.T, query string, args ...any) {
	t.Helper()
	var ok bool
	if err := p.app.Stack.DB.OpenSuperuser(t).QueryRow(t.Context(), query, args...).Scan(&ok); err != nil || !ok {
		t.Fatalf("portal invariant failed: %s: %v", query, err)
	}
}

func (p portalFixture) terminal(t *testing.T, a portalAttempt, state string) {
	t.Helper()
	p.check(t, `SELECT state=$2 AND hostname IS NULL AND device_name IS NULL AND workdir IS NULL
		AND NOT EXISTS(SELECT FROM iam_native_session_pending_confirmations)
		FROM ws_workspace_portal_approvals WHERE attempt_id=$1`, a.attempt, state)
}

func (p portalFixture) claim(t *testing.T, a portalAttempt) *iam.ClaimWorkspaceEnrollmentResponse {
	t.Helper()
	p.approve(t, a)
	out, err := p.native.ClaimWorkspaceEnrollment(t.Context(), &iam.ClaimWorkspaceEnrollmentRequest{TenantId: p.tenant, EnrollmentId: a.id, AttemptId: a.attempt, CodeVerifier: a.verifier})
	harness.Must(t, out, err)
	if out.GetWorkspaceId() != a.reserved || out.GetRootGrant() == "" {
		t.Fatal("claim did not bind the reserved workspace")
	}
	p.check(t, `SELECT a.state='CLAIMED_BOUND' AND w.access_revision=0 AND c.revoked_at IS NULL
		AND d.confirm_expires_at BETWEEN now()+interval '4 minutes' AND now()+interval '5 minutes'
		FROM ws_workspace_portal_approvals a JOIN ws_workspaces w ON w.id=a.reserved_workspace_id
		JOIN ws_workspace_credentials c ON c.workspace_id=w.id AND c.id=a.workspace_credential_id
		JOIN iam_native_session_pending_confirmations d ON d.session_id=c.native_session_id AND d.enrollment_id=a.enrollment_id
		AND d.workspace_id=w.id AND d.workspace_credential_id=c.id WHERE a.attempt_id=$1`, a.attempt)
	return out
}

func (p portalFixture) ticket(t *testing.T, root *iam.ClaimWorkspaceEnrollmentResponse, audience iam.NativeTicketAudience, credential string) error {
	t.Helper()
	out, err := p.native.IssueNativeTicket(harness.MachineContext(t.Context(), root.GetRootGrant(), ""), &iam.IssueNativeTicketRequest{
		TenantId: p.tenant, ExpectedContextGeneration: root.GetContextGeneration(), Audience: audience, WorkspaceCredentialId: credential,
	})
	if err == nil && out.GetAccessToken() == "" {
		t.Fatal("empty access token")
	}
	if err == nil && audience == portalLink && credential == root.GetCredentialId() {
		stream, welcome, linkErr := openWorkspaceLink(t, p.app, out.GetAccessToken(), root.GetWorkspaceId())
		if linkErr != nil || welcome.GetWelcome().GetStartSequence() == 0 {
			t.Fatalf("link handshake failed: %v", linkErr)
		}
		hello := &linkv1.Hello{StartSequence: welcome.GetWelcome().GetStartSequence()}
		if sendErr := stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: hello}}); sendErr != nil {
			t.Fatal(sendErr)
		}
		for deadline := time.Now().Add(5 * time.Second); ; {
			got, getErr := p.workspaces.GetWorkspace(p.owner, &ws.GetWorkspaceRequest{WorkspaceId: root.GetWorkspaceId()})
			if harness.Must(t, got, getErr).GetWorkspace().GetEnvironment().GetAvailability() == ws.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("link did not become active")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	return err
}

func TestPortalConfirmAndReplace(t *testing.T) {
	p := newPortalFixture(t)
	a := p.redeem(t, nil)
	root := p.claim(t, a)
	ctx := harness.MachineContext(t.Context(), root.GetRootGrant(), "")
	for _, aud := range []iam.NativeTicketAudience{portalAPI, portalConnector} {
		harness.AssertCode(t, p.ticket(t, root, aud, ""), connect.CodePermissionDenied, iampub.CodeTenantForbidden)
	}
	_, err := p.native.SwitchNativeTeam(ctx, &iam.SwitchNativeTeamRequest{TargetTenantId: p.tenant, ExpectedContextGeneration: root.GetContextGeneration()})
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeTenantForbidden)
	wrongCredential := "wcr_01h00000000000000000000000"
	harness.AssertCode(t, p.ticket(t, root, portalLink, wrongCredential), connect.CodePermissionDenied, iampub.CodeTenantForbidden)
	if err = p.ticket(t, root, portalLink, root.GetCredentialId()); err != nil {
		t.Fatal(err)
	}
	done, err := p.native.CompleteWorkspaceEnrollment(ctx, &iam.CompleteWorkspaceEnrollmentRequest{EnrollmentId: a.id, WorkspaceId: a.reserved, CredentialId: root.GetCredentialId()})
	if !harness.Must(t, done, err).GetCompleted() {
		t.Fatal("confirmation missing")
	}
	p.terminal(t, a, "COMPLETE")
	for _, aud := range []iam.NativeTicketAudience{portalAPI, portalConnector} {
		if err = p.ticket(t, root, aud, ""); err != nil {
			t.Fatal(err)
		}
	}
	p.replace(t, root)
}

func (p portalFixture) replace(t *testing.T, root *iam.ClaimWorkspaceEnrollmentResponse) {
	t.Helper()
	a := p.redeem(t, root)
	p.approve(t, a)
	out, err := p.native.ClaimWorkspaceEnrollmentReuse(harness.MachineContext(t.Context(), root.GetRootGrant(), ""), &iam.ClaimWorkspaceEnrollmentReuseRequest{
		TenantId: p.tenant, EnrollmentId: a.id, AttemptId: a.attempt, CodeVerifier: a.verifier,
	})
	harness.Must(t, out, err)
	if out.GetSessionId() != root.GetSessionId() || out.GetWorkspaceId() != a.reserved || out.GetCredentialId() == root.GetCredentialId() {
		t.Fatal("replacement did not migrate the binding")
	}
	p.check(t, `SELECT NOT EXISTS(SELECT FROM iam_native_session_pending_confirmations)
		AND old.revoked_at IS NOT NULL AND fresh.revoked_at IS NULL AND fresh.native_session_id=old.native_session_id
		FROM ws_workspace_portal_approvals a JOIN ws_workspace_credentials old ON old.id=a.expected_old_credential_id
		JOIN ws_workspace_credentials fresh ON fresh.id=a.workspace_credential_id WHERE a.attempt_id=$1`, a.attempt)
	p.check(t, `UPDATE ws_workspace_portal_approvals SET confirm_expires_at=now()-interval '1 second' WHERE attempt_id=$1 RETURNING state='CLAIMED_BOUND'`, a.attempt)
	if err = p.app.Assembly.Workspace.ReapExpiredPortalApprovals(t.Context(), 50); err != nil {
		t.Fatal(err)
	}
	p.terminal(t, a, "CONFIRM_EXPIRED")
	if err = p.ticket(t, root, portalAPI, ""); err != nil {
		t.Fatal(err)
	}
	if err = p.ticket(t, root, portalLink, out.GetCredentialId()); err != nil {
		t.Fatal(err)
	}
}

func TestPortalUnattendedExpiry(t *testing.T) {
	p := newPortalFixture(t)
	a := p.redeem(t, nil)
	p.check(t, `UPDATE ws_workspace_portal_approvals SET approval_expires_at=now()-interval '1 second' WHERE attempt_id=$1 RETURNING state='AWAITING_APPROVAL'`, a.attempt)
	if err := p.app.Assembly.Workspace.ReapExpiredPortalApprovals(t.Context(), 50); err != nil {
		t.Fatal(err)
	}
	p.terminal(t, a, "EXPIRED")
	p.expireClaim(t, false)
}

func TestPortalLazyExpiry(t *testing.T) {
	newPortalFixture(t).expireClaim(t, true)
}

func (p portalFixture) expireClaim(t *testing.T, lazy bool) {
	t.Helper()
	a := p.redeem(t, nil)
	root := p.claim(t, a)
	p.check(t, `WITH due AS (UPDATE ws_workspace_portal_approvals SET confirm_expires_at=now()-interval '1 second'
		WHERE attempt_id=$1 RETURNING enrollment_id,confirm_expires_at)
		UPDATE iam_native_session_pending_confirmations d SET confirm_expires_at=due.confirm_expires_at
		FROM due WHERE due.enrollment_id=d.enrollment_id RETURNING true`, a.attempt)
	if lazy {
		if err := p.ticket(t, root, portalLink, root.GetCredentialId()); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("expired session: %v", err)
		}
	} else if err := p.app.Assembly.IAM.ReapExpiredPendingConfirmations(t.Context(), 50); err != nil {
		t.Fatal(err)
	}
	p.terminal(t, a, "CONFIRM_EXPIRED")
	p.check(t, `SELECT s.revoked_at IS NOT NULL AND c.revoked_at IS NOT NULL AND w.lifecycle='deleted'
		FROM ws_workspace_portal_approvals a JOIN iam_sessions s ON s.id=a.native_session_id
		JOIN ws_workspace_credentials c ON c.id=a.workspace_credential_id
		JOIN ws_workspaces w ON w.id=a.reserved_workspace_id WHERE a.attempt_id=$1`, a.attempt)
}

func TestPortalAuthorizationAndProofFences(t *testing.T) {
	p := newPortalFixture(t)
	a := p.redeem(t, nil)

	// A second browser session of the same user in the same tenant cannot read or approve.
	otherBrowser := p.app.NewBrowser(t)
	signIn, err := otherBrowser.LoginWithPassword(harness.BrowserContext(t.Context(), otherBrowser), &iam.LoginWithPasswordRequest{
		Email:    "portal@example.com",
		Password: selfHostInitialPassword,
	})
	if harness.Must(t, signIn, err).GetOutcome() != iam.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED {
		t.Fatalf("second browser sign-in failed: %+v", signIn)
	}
	otherCtx := harness.BrowserTenantContext(t.Context(), otherBrowser, p.tenant)
	otherClient := workspacev1connect.NewWorkspacePairingServiceClient(rpckit.NewClient(otherBrowser.Client, p.app.Public.URL))
	if got, getErr := otherClient.GetPortalEnrollment(otherCtx, &ws.GetPortalEnrollmentRequest{EnrollmentId: a.id}); getErr == nil || got != nil {
		t.Fatalf("second browser session read portal enrollment: resp=%+v err=%v", got, getErr)
	}
	if got, decErr := otherClient.DecidePortalEnrollment(otherCtx, &ws.DecidePortalEnrollmentRequest{
		EnrollmentId:        a.id,
		AttemptId:           a.attempt,
		ReservedWorkspaceId: a.reserved,
		Revision:            1,
		OwnerScope:          ws.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
		Decision:            ws.PortalEnrollmentDecision_PORTAL_ENROLLMENT_DECISION_APPROVE,
	}); decErr == nil || got != nil {
		t.Fatalf("second browser session decided portal enrollment: resp=%+v err=%v", got, decErr)
	}
	p.check(t, `SELECT state='AWAITING_APPROVAL' FROM ws_workspace_portal_approvals WHERE attempt_id=$1`, a.attempt)

	// Original browser approves; wrong PKCE verifier is rejected without consuming the valid claim right.
	p.approve(t, a)
	wrong := "A" + a.verifier[1:]
	if wrong == a.verifier {
		wrong = "B" + a.verifier[1:]
	}
	if got, wrongErr := p.native.ClaimWorkspaceEnrollment(t.Context(), &iam.ClaimWorkspaceEnrollmentRequest{
		TenantId: p.tenant, EnrollmentId: a.id, AttemptId: a.attempt, CodeVerifier: wrong,
	}); wrongErr == nil || got != nil {
		t.Fatalf("wrong PKCE verifier succeeded: resp=%+v err=%v", got, wrongErr)
	}
	p.check(t, `SELECT state='APPROVED' FROM ws_workspace_portal_approvals WHERE attempt_id=$1`, a.attempt)

	// Valid verifier succeeds once; replaying the exact same valid verifier is rejected without minting a second session.
	first, err := p.native.ClaimWorkspaceEnrollment(t.Context(), &iam.ClaimWorkspaceEnrollmentRequest{
		TenantId: p.tenant, EnrollmentId: a.id, AttemptId: a.attempt, CodeVerifier: a.verifier,
	})
	if harness.Must(t, first, err).GetRootGrant() == "" {
		t.Fatal("valid claim did not return root grant")
	}
	if second, replayErr := p.native.ClaimWorkspaceEnrollment(t.Context(), &iam.ClaimWorkspaceEnrollmentRequest{
		TenantId: p.tenant, EnrollmentId: a.id, AttemptId: a.attempt, CodeVerifier: a.verifier,
	}); replayErr == nil || second != nil {
		t.Fatalf("replayed claim succeeded: resp=%+v err=%v", second, replayErr)
	}
	p.check(t, `SELECT COUNT(*) = 1 FROM iam_sessions WHERE session_source = 'native'`)
}
