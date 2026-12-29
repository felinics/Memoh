package integration_test

import (
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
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
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func enrollmentFixture(t *testing.T) (fixture, *pairing.Service) {
	t.Helper()
	f := newFixture(t)
	if err := f.pools.App.RegisterExtraResetGUCs("app.workspace_enrollment_sha256"); err != nil {
		t.Fatal(err)
	}
	return f, pairing.New(pairing.Dependencies{
		Base:    shared.New(shared.Deps{Members: f.tenants, TenantTx: f.pools.App, Store: f.store}),
		Tenants: f.tenants, Environment: iampub.EnvTest, Limiter: redis.NewMemoryRateLimiter(),
		GlobalRead: f.pools.App, PublicBaseURL: "http://localhost:18080",
	})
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
	if !strings.HasPrefix(issued.Command, `printf '%s\n' '`+issued.Token+`' | `) || !strings.Contains(issued.Command, "'http://localhost:3029/connect.sh'") || strings.Contains(issued.Command, "--token") || !strings.HasPrefix(issued.PowerShellCommand, "'"+issued.Token+"' | ") ||
		!strings.Contains(issued.Command, "--name 'Mac Studio'") ||
		!strings.Contains(issued.Command, "--workdir '/work/app'") {
		t.Fatal("issued command does not match enrollment")
	}

	// Pending status before redemption.
	status, err := svc.GetConnectStatus(memberCtx, tenantID, issued.ID)
	if err != nil || status.Status != pairing.ConnectStatusPending || status.WorkspaceID != uuid.Nil() {
		t.Fatalf("pending status = (%+v, %v)", status, err)
	}

	// Identified caller cannot redeem on the public endpoint.
	if _, redeemErr := svc.RedeemConnectToken(memberCtx, issued.Token, "ignored"); redeemErr == nil {
		t.Fatal("identified caller must not redeem connect token")
	} else {
		_ = apperrtest.RequireError(t, redeemErr, apperr.KindPermissionDenied, authctx.CodeForbidden)
	}

	// Anonymous redemption creates the workspace and machine credential atomically.
	redeemed, err := svc.RedeemConnectToken(ctx, issued.Token, "fallback-host")
	if err != nil {
		t.Fatalf("RedeemConnectToken: %v", err)
	}
	if redeemed.TenantID != tenantID || redeemed.WorkspaceName != "Mac Studio" || redeemed.WorkspaceID.IsZero() {
		t.Fatal("unexpected redeemed workspace")
	}
	prefix, ok := crypto.VerifyStructuredTokenCRC32(redeemed.CredentialToken)
	if !ok || prefix != "mc_wk_"+iampub.EnvTest {
		t.Fatalf("invalid machine credential prefix=%q ok=%t", prefix, ok)
	}

	// Single-use: second redemption must fail.
	if _, replayErr := svc.RedeemConnectToken(ctx, issued.Token, "replay"); replayErr == nil {
		t.Fatal("replaying redeemed connect token must fail")
	} else {
		_ = apperrtest.RequireError(t, replayErr, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	}

	// Status now reflects redeemed with workspace ID and name.
	status, err = svc.GetConnectStatus(memberCtx, tenantID, issued.ID)
	if err != nil || status.Status != pairing.ConnectStatusRedeemed || status.WorkspaceID != redeemed.WorkspaceID.UUID() || status.WorkspaceName != "Mac Studio" {
		t.Fatalf("redeemed status = (%+v, %v)", status, err)
	}

	// Issued machine credential authenticates as PlaneMachine for Link v8.
	ac, err := env.svc.AuthenticateCredential(ctx, redeemed.CredentialToken)
	if err != nil || ac.Plane != authctx.PlaneMachine || ac.TenantID != tenantID {
		t.Fatalf("AuthenticateCredential = (%+v, %v)", ac, err)
	}

	// Registered workspace is visible in the tenant registry.
	ws, err := env.svc.GetWorkspace(memberCtx, registry.GetWorkspaceInput{TenantID: tenantID, WorkspaceID: redeemed.WorkspaceID})
	if err != nil || ws.Name != "Mac Studio" {
		t.Fatalf("GetWorkspace = (%+v, %v)", ws, err)
	}

	// Agent issuance works for verified tenant members and uses default public base URL.
	agentIssued, err := svc.IssueConnectTokenForAgent(ctx, tenantID, memberID, "", "")
	if err != nil {
		t.Fatalf("IssueConnectTokenForAgent: %v", err)
	}
	if agentIssued.ServerOrigin != "http://localhost:18080" {
		t.Fatalf("agent server origin = %q, want http://localhost:18080", agentIssued.ServerOrigin)
	}
	agentRedeemed, err := svc.RedeemConnectToken(ctx, agentIssued.Token, "agent-target-host")
	if err != nil || agentRedeemed.WorkspaceName != "agent-target-host" {
		t.Fatalf("agent workspace name = %q, error: %v", agentRedeemed.WorkspaceName, err)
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
			redeemed, err := anonClient.RedeemConnectToken(ctx, &workspacev1.RedeemConnectTokenRequest{
				Token: created.GetToken(),
			})
			if err != nil {
				t.Fatalf("RedeemConnectToken(%s): %v", tc.name, err)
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
	_, err = svc.RedeemConnectToken(ctx, "invalid", "")
	invalid := apperrtest.RequireCode(t, err, authctx.CodeInvalidToken)
	for _, record := range []iampub.Tenant{
		{Status: iampub.TenantPendingDeletion},
		{Status: iampub.TenantActive, SuspendedAt: &now},
		{Status: iampub.TenantActive, ID: iampub.TenantIDFromUUID(other)},
	} {
		f.tenants.tenant = record
		_, err = svc.RedeemConnectToken(ctx, issued.Token, "")
		denied := apperrtest.RequireCode(t, err, authctx.CodeInvalidToken)
		if denied.Message != invalid.Message {
			t.Fatal("redemption disclosed tenant state")
		}
	}
	f.tenants.tenant = iampub.Tenant{Status: iampub.TenantActive}
	redeemed, err := svc.RedeemConnectToken(ctx, issued.Token, "host")
	if err != nil {
		t.Fatal(err)
	}
	f.tenants.removeMember(tenant, member)
	_, err = svc.CreateConnectToken(owner, tenant, "", "", "", domain.OwnerScopeUser)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = svc.IssueConnectTokenForAgent(ctx, tenant, member, "", "")
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = svc.GetConnectStatus(owner, tenant, issued.ID)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	input := registry.GetWorkspaceInput{TenantID: tenant, WorkspaceID: redeemed.WorkspaceID}
	_, err = f.svc.GetWorkspace(owner, input)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	if _, err = f.svc.AuthenticateCredential(ctx, redeemed.CredentialToken); err != nil {
		t.Fatalf("issuer departure revoked the machine credential: %v", err)
	}
	peer := authctxtest.WithCustomer(ctx, uuid.NewV7(), tenant, public.PermUse)
	_, err = f.svc.GetWorkspace(peer, input)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
}

func TestConcurrentEnrollmentCreatesOneWorkspaceAndCredential(t *testing.T) {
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
			_, redeemErr := svc.RedeemConnectToken(ctx, issued.Token, "host")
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
	if err != nil || successes != 1 || workspaces != 1 || credentials != 1 {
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
	_, err = svc.RedeemConnectToken(ctx, issued.Token, "")
	_ = apperrtest.RequireCode(t, err, authctx.CodeInvalidToken)
	f.tenants.removeMember(tenant, issuer)
	_, err = svc.RedeemScoped(ctx, issued.Token, "", domain.OwnerScopeTenant)
	_ = apperrtest.RequireCode(t, err, authctx.CodeInvalidToken)
	f.tenants.restoreMember(tenant, issuer)
	redeemed, err := svc.RedeemScoped(ctx, issued.Token, "", domain.OwnerScopeTenant)
	if err != nil || redeemed.OwnerScope != domain.OwnerScopeTenant {
		t.Fatal("shared enrollment failed", err)
	}
	f.tenants.removeMember(tenant, issuer)
	ws, err := f.svc.GetWorkspace(member, registry.GetWorkspaceInput{TenantID: tenant, WorkspaceID: redeemed.WorkspaceID})
	if err != nil || ws.ID != redeemed.WorkspaceID {
		t.Fatal("remaining member lost access to shared registration", err)
	}
}
