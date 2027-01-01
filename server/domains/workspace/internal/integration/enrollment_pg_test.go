package integration_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clientdist"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/pairing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type enrollmentSessions struct{ browser iampub.SessionID }

func enrollmentFixture(t *testing.T) (fixture, *pairing.Service) {
	t.Helper()
	return enrollmentFixtureWithMode(t, pairing.PreCutoverLegacy)
}

func enrollmentFixtureWithMode(t *testing.T, mode string) (fixture, *pairing.Service) {
	t.Helper()
	f := newFixture(t)
	if err := f.pools.App.RegisterExtraResetGUCs("app.workspace_enrollment_sha256"); err != nil {
		t.Fatal(err)
	}
	return f, pairing.New(pairing.Dependencies{
		PortalApprovalRolloutMode: mode,
		Base:                      shared.New(shared.Deps{Members: f.tenants, TenantTx: f.pools.App, Store: f.store}),
		Tenants:                   f.tenants, Environment: iampub.EnvTest, Limiter: redis.NewMemoryRateLimiter(),
		GlobalRead: f.pools.App, PublicBaseURL: "http://localhost:18080",
		ReleaseResolver: func(context.Context) (clientdist.InstallTarget, error) {
			return clientdist.InstallTarget{
				BaseURL:          "https://releases.example.test/cli",
				Version:          "2.3.4",
				POSIXScriptSHA:   strings.Repeat("a", 64),
				WindowsScriptSHA: strings.Repeat("b", 64),
			}, nil
		},
	})
}

func (s enrollmentSessions) IsEnrollmentBrowserSession(_ context.Context, _ db.GlobalReader, _ iampub.UserID, id iampub.SessionID) (bool, error) {
	return id == s.browser, nil
}

func (enrollmentSessions) IsEnrollmentReuseSession(context.Context, db.GlobalReader, iampub.UserID, iampub.TenantID, iampub.SessionID, int64) (bool, error) {
	return false, nil
}

func TestLegacyEnrollmentRolloutAndTenantFencePG(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{pairing.PortalEnabled, pairing.PortalPaused} {
		t.Run(mode, func(t *testing.T) {
			f, svc := enrollmentFixtureWithMode(t, mode)
			ctx := t.Context()
			tenant, user := uuid.NewV7(), uuid.NewV7()
			device := f.devices.approve(t, tenant, user)
			browser := iampub.NewSessionID()
			svc.SetEnrollmentSessionVerifier(enrollmentSessions{browser})
			ac := authctxtest.Customer(user, tenant, public.PermUse)
			ac.SessionID, ac.CredentialID = browser.String(), browser.String()
			_, err := svc.CreateConnectToken(authctx.WithContext(ctx, ac), tenant, "box", "", "", domain.OwnerScopeUser)
			_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeClientUpgradeRequired)
			issued, err := svc.CreateConnectToken(device.ctx, tenant, "box", "", "", domain.OwnerScopeUser)
			if err != nil {
				t.Fatal(err)
			}
			_, err = svc.RedeemWorkspaceEnrollmentForTenant(ctx, issued.Token, "", domain.OwnerScopeUser, uuid.NewV7(), uuid.NewV7())
			_ = apperrtest.RequireCode(t, err, authctx.CodeInvalidToken)
			receipt, err := svc.RedeemWorkspaceEnrollmentForTenant(ctx, issued.Token, "", domain.OwnerScopeUser, uuid.NewV7(), tenant)
			if err != nil || receipt.TenantID != tenant || receipt.WorkspaceID.IsZero() {
				t.Fatalf("tenant mismatch consumed the enrollment: %v", err)
			}
		})
	}
}

func TestOneLineConnectTokenFullLifecyclePG(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tenantID := uuid.NewV7()
	memberID := uuid.NewV7()
	env, svc := enrollmentFixture(t)

	memberCtx := authctx.WithContext(ctx, authctxtest.Customer(memberID, tenantID, public.PermUse))
	issued, err := svc.CreateConnectToken(memberCtx, tenantID, "Mac Studio", "/work/app", "http://localhost:3029", "")
	if err != nil {
		t.Fatalf("CreateConnectToken: %v", err)
	}
	if issued.ID == uuid.Nil() || issued.ServerOrigin != "http://localhost:3029" || issued.Name != "Mac Studio" {
		t.Fatal("unexpected issued metadata")
	}
	if !strings.Contains(issued.Command, "https://releases.example.test/cli/install-2.3.4.sh") ||
		!strings.Contains(issued.Command, strings.Repeat("a", 64)) ||
		!strings.Contains(issued.Command, "--server 'http://localhost:3029'") ||
		!strings.Contains(issued.Command, "--workdir '/work/app'") ||
		strings.Contains(issued.Command, issued.Token) ||
		strings.Contains(issued.Command, "npm") ||
		strings.Contains(issued.Command, "@felinics/memoh") ||
		strings.Contains(issued.Command, "/connect.sh") ||
		strings.Contains(issued.Command, "/downloads/") ||
		strings.Contains(issued.Command, "--token") ||
		strings.Contains(issued.Command, "--name") ||
		!strings.Contains(issued.PowerShellCommand, "https://releases.example.test/cli/install-2.3.4.ps1") ||
		!strings.Contains(issued.PowerShellCommand, strings.Repeat("b", 64)) ||
		!strings.Contains(issued.PowerShellCommand, "-Server 'http://localhost:3029'") ||
		strings.Contains(issued.PowerShellCommand, issued.Token) ||
		strings.Contains(issued.PowerShellCommand, "npm") ||
		strings.Contains(issued.PowerShellCommand, "@felinics/memoh") ||
		strings.Contains(issued.PowerShellCommand, "/connect.ps1") ||
		strings.Contains(issued.PowerShellCommand, "/downloads/") {
		t.Fatalf("issued commands must be secret-free verified native installer commands: posix=%q ps=%q", issued.Command, issued.PowerShellCommand)
	}

	// Pending status before redemption.
	status, err := svc.GetConnectStatus(memberCtx, tenantID, issued.ID)
	if err != nil || status.Status != pairing.ConnectStatusPending || status.WorkspaceID != uuid.Nil() {
		t.Fatalf("pending status = (%+v, %v)", status, err)
	}

	// Identified caller cannot redeem on the public endpoint.
	if _, redeemErr := svc.RedeemWorkspaceEnrollment(memberCtx, issued.Token, "ignored", domain.OwnerScopeUser, uuid.NewV7()); redeemErr == nil {
		t.Fatal("identified caller must not redeem connect token")
	} else {
		_ = apperrtest.RequireError(t, redeemErr, apperr.KindPermissionDenied, authctx.CodeForbidden)
	}

	// Redemption persists only a registration; a separate device must bind.
	attempt := uuid.NewV7()
	redeemed, err := svc.RedeemWorkspaceEnrollment(ctx, issued.Token, "fallback-host", domain.OwnerScopeUser, attempt)
	if err != nil {
		t.Fatalf("RedeemWorkspaceEnrollment: %v", err)
	}
	if redeemed.TenantID != tenantID || redeemed.WorkspaceName != "Mac Studio" || redeemed.WorkspaceID.IsZero() {
		t.Fatal("unexpected redeemed workspace")
	}
	if receipt, e := svc.GetWorkspaceEnrollmentReceipt(memberCtx, tenantID, attempt); e != nil || receipt != redeemed || receipt.AttemptID != attempt {
		t.Fatalf("recover receipt: %+v %v", receipt, e)
	}

	// Single-use: second redemption must fail.
	if _, replayErr := svc.RedeemWorkspaceEnrollment(ctx, issued.Token, "replay", domain.OwnerScopeUser, uuid.NewV7()); replayErr == nil {
		t.Fatal("replaying redeemed connect token must fail")
	} else {
		_ = apperrtest.RequireError(t, replayErr, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	}

	// Status now reflects redeemed with workspace ID and name.
	status, err = svc.GetConnectStatus(memberCtx, tenantID, issued.ID)
	if err != nil || status.Status != pairing.ConnectStatusRedeemed || status.WorkspaceID != redeemed.WorkspaceID.UUID() || status.WorkspaceName != "Mac Studio" {
		t.Fatalf("redeemed status = (%+v, %v)", status, err)
	}

	device := env.devices.approve(t, tenantID, memberID)
	info, err := env.svc.GetNativeBinding(device.ctx, tenantID, redeemed.WorkspaceID)
	if err != nil || !info.CredentialID.IsZero() {
		t.Fatal("anonymous enrollment created a binding", err)
	}
	bound := env.devices.bind(t, env.svc.credentialService, device, redeemed.WorkspaceID)
	ac, err := env.devices.Authenticate(ctx, bound.token)
	if err != nil || ac.Plane != authctx.PlaneMachine || ac.TenantID != tenantID {
		t.Fatalf("authenticate LINK = (%+v, %v)", ac, err)
	}

	// Registered workspace is visible in the tenant registry.
	ws, err := env.svc.GetWorkspace(memberCtx, registry.GetWorkspaceInput{TenantID: tenantID, WorkspaceID: redeemed.WorkspaceID})
	if err != nil || ws.Name != "Mac Studio" {
		t.Fatalf("GetWorkspace = (%+v, %v)", ws, err)
	}

	// Agent connect guidance checks live membership and returns secret-free commands without creating an enrollment.
	var beforeCount, afterCount int
	if err = env.db.OpenSuperuser(t).QueryRow(ctx, `SELECT count(*) FROM public.ws_workspace_enrollments WHERE tenant_id = $1`, tenantID).Scan(&beforeCount); err != nil {
		t.Fatal(err)
	}
	guide, err := svc.BuildAgentConnectGuide(ctx, tenantID, memberID, "Laptop", "/work/repo")
	if err != nil {
		t.Fatalf("BuildAgentConnectGuide: %v", err)
	}
	if guide.ServerOrigin != "http://localhost:18080" || guide.Name != "Laptop" {
		t.Fatalf("unexpected agent guide: %+v", guide)
	}
	if !strings.Contains(guide.Command, "https://releases.example.test/cli/install-2.3.4.sh") ||
		!strings.Contains(guide.Command, "--workdir '/work/repo'") ||
		strings.Contains(guide.Command, "npm") ||
		strings.Contains(guide.Command, "@felinics/memoh") ||
		strings.Contains(guide.Command, "mc_enr_") ||
		strings.Contains(guide.PowerShellCommand, "mc_enr_") {
		t.Fatalf("agent guide commands must be secret-free: %+v", guide)
	}
	if err = env.db.OpenSuperuser(t).QueryRow(ctx, `SELECT count(*) FROM public.ws_workspace_enrollments WHERE tenant_id = $1`, tenantID).Scan(&afterCount); err != nil {
		t.Fatal(err)
	}
	if afterCount != beforeCount {
		t.Fatalf("BuildAgentConnectGuide created enrollment rows: before=%d after=%d", beforeCount, afterCount)
	}
}

func TestOneLineConnectTokenEdgeRPC(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tenantID := uuid.NewV7()
	memberID := uuid.NewV7()
	_, svc := enrollmentFixture(t)

	member := authctxtest.Customer(memberID, tenantID, public.PermUse)
	pat := authctxtest.Machine(memberID, tenantID, authctx.CredentialPAT, public.PermUse)
	pat.CredentialID = iampub.NewPersonalAccessTokenID().String()
	principals := map[string]authctx.AuthContext{
		"Bearer member": member,
		"Bearer pat":    pat,
	}
	strictAuth := httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
		if r == nil {
			return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
		}
		raw := r.Header.Get(httpkit.HeaderAuthorization)
		if raw == "" {
			return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
		}
		if ac, ok := principals[raw]; ok {
			return ac, nil
		}
		return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid token")
	})
	edge := rpckittest.NewEdgeServer(t, transport.NewPairingHandler(svc).RegisterBusiness, rpckittest.WithAuthenticator(strictAuth))

	memberClient := workspacev1connect.NewWorkspacePairingServiceClient(terminalTestClient(edge, "member"))
	patClient := workspacev1connect.NewWorkspacePairingServiceClient(terminalTestClient(edge, "pat"))
	anonClient := workspacev1connect.NewWorkspacePairingServiceClient(edge.ConnectClient())

	for _, tc := range []struct {
		name   string
		client workspacev1connect.WorkspacePairingServiceClient
	}{
		{"session", memberClient},
		{"pat", patClient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created, err := tc.client.CreateConnectToken(ctx, &workspacev1.CreateConnectTokenRequest{
				Name:         "Box-" + tc.name,
				ServerOrigin: "http://127.0.0.1:3029",
			})
			if err != nil {
				t.Fatalf("CreateConnectToken(%s): %v", tc.name, err)
			}
			if _, parseErr := domain.ParseEnrollmentID(created.GetEnrollmentId()); parseErr != nil {
				t.Fatalf("invalid enrollment ID %q: %v", created.GetEnrollmentId(), parseErr)
			}
			requireUpgrade(ctx, t, edge.URL(), created.GetToken())
			pending, e := tc.client.GetConnectStatus(ctx, &workspacev1.GetConnectStatusRequest{EnrollmentId: created.GetEnrollmentId()})
			if e != nil || pending.GetStatus() != workspacev1.ConnectTokenStatus_CONNECT_TOKEN_STATUS_PENDING {
				t.Fatal("retired method consumed code", e)
			}
			redeemed, err := anonClient.RedeemWorkspaceEnrollment(ctx, &workspacev1.RedeemWorkspaceEnrollmentRequest{
				Token: created.GetToken(), AttemptId: uuid.NewV7().String(), OwnerScope: created.GetOwnerScope(),
			})
			if err != nil {
				t.Fatalf("RedeemWorkspaceEnrollment(%s): %v", tc.name, err)
			}
			if redeemed.GetWorkspaceName() != "Box-"+tc.name {
				t.Fatalf("workspace_name = %q", redeemed.GetWorkspaceName())
			}
			statusResp, err := tc.client.GetConnectStatus(ctx, &workspacev1.GetConnectStatusRequest{
				EnrollmentId: created.GetEnrollmentId(),
			})
			if err != nil || statusResp.GetStatus() != workspacev1.ConnectTokenStatus_CONNECT_TOKEN_STATUS_REDEEMED || statusResp.GetWorkspaceId() != redeemed.GetWorkspaceId() {
				t.Fatalf("GetConnectStatus = (%+v, %v)", statusResp, err)
			}
		})
	}
}

func TestEnrollmentAttemptAndTransferFence(t *testing.T) {
	t.Parallel()
	f, svc := enrollmentFixture(t)
	tenant, attempt := uuid.NewV7(), uuid.NewV7()
	device := f.devices.approve(t, tenant, uuid.NewV7())
	issue := func() string {
		t.Helper()
		code, err := svc.CreateConnectToken(device.ctx, tenant, "box", "", "", domain.OwnerScopeUser)
		if err != nil {
			t.Fatal(err)
		}
		return code.Token
	}
	first, second := issue(), issue()
	receipt, err := svc.RedeemWorkspaceEnrollment(t.Context(), first, "", domain.OwnerScopeUser, attempt)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.RedeemWorkspaceEnrollment(t.Context(), second, "", domain.OwnerScopeUser, attempt)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	if _, err = svc.RedeemWorkspaceEnrollment(t.Context(), second, "", domain.OwnerScopeUser, uuid.NewV7()); err != nil {
		t.Fatal(err)
	}
	peer := tenantMember(t.Context(), tenant)
	_, err = svc.GetWorkspaceEnrollmentReceipt(peer, tenant, attempt)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	bound := f.devices.bind(t, f.svc.credentialService, device, receipt.WorkspaceID)
	change := registry.TransferWorkspaceScopeInput{WorkspaceID: receipt.WorkspaceID, TargetScope: domain.OwnerScopeTenant}
	f.events.Err = errors.New("outbox failed")
	_, err = f.svc.TransferWorkspaceScope(device.ctx, change)
	if !errors.Is(err, f.events.Err) || len(f.closed.ids) != 0 || f.bindingRow(t, tenant, bound.credentialID).RevokedAt != nil {
		t.Fatal("partial transfer", err)
	}
	f.events.Err = nil
	if got, e := svc.GetWorkspaceEnrollmentReceipt(device.ctx, tenant, attempt); e != nil || got != receipt {
		t.Fatal(got, e)
	}
	moved, err := f.svc.TransferWorkspaceScope(device.ctx, change)
	if err != nil || moved.AccessRevision <= 0 || len(f.closed.ids) != 1 || f.closed.ids[0] != bound.credentialID || f.bindingRow(t, tenant, bound.credentialID).RevokedAt == nil {
		t.Fatal("transfer did not revoke", err)
	}
	for _, caller := range []context.Context{device.ctx, peer} {
		_, err = svc.GetWorkspaceEnrollmentReceipt(caller, tenant, attempt)
		_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	}
	_, err = f.devices.Authenticate(t.Context(), bound.token)
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
}

func requireUpgrade(ctx context.Context, t *testing.T, origin, token string) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/memoh.workspace.v1.WorkspacePairingService/RedeemConnectToken", strings.NewReader(`{"token":"`+token+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var envelope struct {
		Code string `json:"code"`
	}
	if err = json.UnmarshalRead(resp.Body, &envelope); err != nil || resp.StatusCode != http.StatusBadRequest || envelope.Code != "failed_precondition" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("legacy endpoint: HTTP %d code=%s err=%v", resp.StatusCode, envelope.Code, err)
	}
}

func TestEnrollmentIsTenantScopedAndRequiresCurrentMembership(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, svc := enrollmentFixture(t)
	tenant, member, other := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	owner := authctxtest.WithCustomer(ctx, member, tenant, public.PermUse)
	issued, err := svc.CreateConnectToken(owner, tenant, "", "", "", domain.OwnerScopeUser)
	if err != nil {
		t.Fatal(err)
	}
	foreign := authctxtest.WithCustomer(ctx, member, other, public.PermUse)
	_, err = svc.GetConnectStatus(foreign, other, issued.ID)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)

	// Anonymous redemption must not distinguish an unavailable tenant from a bad token.
	now := time.Now()
	_, err = svc.RedeemWorkspaceEnrollment(ctx, "invalid", "", domain.OwnerScopeUser, uuid.NewV7())
	invalid := apperrtest.RequireCode(t, err, authctx.CodeInvalidToken)
	for _, record := range []iampub.Tenant{
		{Status: iampub.TenantPendingDeletion},
		{Status: iampub.TenantActive, SuspendedAt: &now},
		{Status: iampub.TenantActive, ID: iampub.TenantIDFromUUID(other)},
	} {
		f.tenants.tenant = record
		_, err = svc.RedeemWorkspaceEnrollment(ctx, issued.Token, "", domain.OwnerScopeUser, uuid.NewV7())
		denied := apperrtest.RequireCode(t, err, authctx.CodeInvalidToken)
		if denied.Message != invalid.Message {
			t.Fatal("redemption disclosed tenant state")
		}
	}
	f.tenants.tenant = iampub.Tenant{Status: iampub.TenantActive}
	redeemed, err := svc.RedeemWorkspaceEnrollment(ctx, issued.Token, "host", domain.OwnerScopeUser, uuid.NewV7())
	if err != nil {
		t.Fatal(err)
	}
	f.tenants.removeMember(tenant, member)
	_, err = svc.CreateConnectToken(owner, tenant, "", "", "", domain.OwnerScopeUser)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = svc.BuildAgentConnectGuide(ctx, tenant, member, "", "")
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = svc.GetConnectStatus(owner, tenant, issued.ID)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	input := registry.GetWorkspaceInput{TenantID: tenant, WorkspaceID: redeemed.WorkspaceID}
	_, err = f.svc.GetWorkspace(owner, input)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = svc.GetWorkspaceEnrollmentReceipt(owner, tenant, redeemed.AttemptID)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	peer := authctxtest.WithCustomer(ctx, uuid.NewV7(), tenant, public.PermUse)
	_, err = f.svc.GetWorkspace(peer, input)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
}

func TestConcurrentEnrollmentCreatesOneUnboundWorkspace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, svc := enrollmentFixture(t)
	tenant := uuid.NewV7()
	member := authctxtest.WithCustomer(ctx, f.memberID, tenant, public.PermUse)
	issued, err := svc.CreateConnectToken(member, tenant, "", "", "", domain.OwnerScopeUser)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	const attempts = 6
	results := make(chan error, attempts)
	for range attempts {
		go func() {
			<-start
			_, redeemErr := svc.RedeemWorkspaceEnrollment(ctx, issued.Token, "host", domain.OwnerScopeUser, uuid.NewV7())
			results <- redeemErr
		}()
	}
	close(start)
	var successes int
	for range attempts {
		if redeemErr := <-results; redeemErr != nil {
			_ = apperrtest.RequireCode(t, redeemErr, authctx.CodeInvalidToken)
		} else {
			successes++
		}
	}
	var workspaces, credentials int
	err = f.db.OpenSuperuser(t).QueryRow(ctx, `SELECT
		(SELECT count(*) FROM public.ws_workspaces WHERE tenant_id = $1),
		(SELECT count(*) FROM public.ws_workspace_credentials WHERE tenant_id = $1)`, tenant).Scan(&workspaces, &credentials)
	if err != nil || successes != 1 || workspaces != 1 || credentials != 0 {
		t.Fatalf("successes=%d workspaces=%d credentials=%d err=%v", successes, workspaces, credentials, err)
	}
}

func TestSharedEnrollmentRequiresMatchingScopeAndCurrentIssuer(t *testing.T) {
	t.Parallel()
	f, svc := enrollmentFixture(t)
	ctx := t.Context()
	tenant, issuer := uuid.NewV7(), uuid.NewV7()
	member := authctxtest.WithCustomer(ctx, uuid.NewV7(), tenant, public.PermUse)
	admin := authctxtest.WithCustomer(ctx, issuer, tenant, public.PermUse, public.PermManage)
	_, err := svc.CreateConnectToken(member, tenant, "box", "", "", domain.OwnerScopeTenant)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	issued, err := svc.CreateConnectToken(admin, tenant, "box", "", "", domain.OwnerScopeTenant)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.RedeemWorkspaceEnrollment(ctx, issued.Token, "", domain.OwnerScopeUser, uuid.NewV7())
	_ = apperrtest.RequireCode(t, err, authctx.CodeInvalidToken)
	f.tenants.removeMember(tenant, issuer)
	_, err = svc.RedeemWorkspaceEnrollment(ctx, issued.Token, "", domain.OwnerScopeTenant, uuid.NewV7())
	_ = apperrtest.RequireCode(t, err, authctx.CodeInvalidToken)
	f.tenants.restoreMember(tenant, issuer)
	redeemed, err := svc.RedeemWorkspaceEnrollment(ctx, issued.Token, "", domain.OwnerScopeTenant, uuid.NewV7())
	if err != nil || redeemed.OwnerScope != domain.OwnerScopeTenant {
		t.Fatal("shared enrollment failed", err)
	}
	if receipt, e := svc.GetWorkspaceEnrollmentReceipt(admin, tenant, redeemed.AttemptID); e != nil || receipt != redeemed {
		t.Fatal(receipt, e)
	}
	_, err = svc.GetWorkspaceEnrollmentReceipt(member, tenant, redeemed.AttemptID)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	f.tenants.removeMember(tenant, issuer)
	ws, err := f.svc.GetWorkspace(member, registry.GetWorkspaceInput{TenantID: tenant, WorkspaceID: redeemed.WorkspaceID})
	if err != nil || ws.ID != redeemed.WorkspaceID {
		t.Fatal("remaining member lost access to shared registration", err)
	}
}
