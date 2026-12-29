package integration_test

import (
	"net/http"
	"strings"
	"testing"
	"uuid"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/pairing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestOneLineConnectTokenFullLifecyclePG(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tenantID := uuid.NewV7()
	memberID := uuid.NewV7()
	env := newPairingEnv(t, tenantID)
	if err := env.pools.App.RegisterExtraResetGUCs("app.workspace_enrollment_sha256"); err != nil {
		t.Fatalf("RegisterExtraResetGUCs: %v", err)
	}
	env.pairings.SetConnectOptions(env.pools.App, "http://localhost:18080")

	memberCtx := authctx.WithContext(ctx, authctxtest.Customer(memberID, tenantID, public.PermUse))
	issued, err := env.pairings.CreateConnectToken(memberCtx, tenantID, "Mac Studio", "/work/app", "http://localhost:3029", "")
	if err != nil {
		t.Fatalf("CreateConnectToken: %v", err)
	}
	if issued.ID == uuid.Nil() || issued.ServerOrigin != "http://localhost:3029" || issued.Name != "Mac Studio" {
		t.Fatalf("unexpected issued metadata: %+v", issued)
	}
	if !strings.HasPrefix(issued.Command, "curl -fsSL 'http://localhost:3029/connect.sh' | sh -s -- --server 'http://localhost:3029' --token "+issued.Token) ||
		!strings.Contains(issued.Command, "--name 'Mac Studio'") ||
		!strings.Contains(issued.Command, "--workdir '/work/app'") {
		t.Fatalf("unexpected command: %q", issued.Command)
	}

	// Pending status before redemption.
	status, err := env.pairings.GetConnectStatus(memberCtx, tenantID, issued.ID)
	if err != nil || status.Status != pairing.ConnectStatusPending || status.WorkspaceID != uuid.Nil() {
		t.Fatalf("pending status = (%+v, %v)", status, err)
	}

	// Identified caller cannot redeem on the public endpoint.
	if _, redeemErr := env.pairings.RedeemConnectToken(memberCtx, issued.Token, "ignored"); redeemErr == nil {
		t.Fatal("identified caller must not redeem connect token")
	} else {
		_ = apperrtest.RequireError(t, redeemErr, apperr.KindPermissionDenied, authctx.CodeForbidden)
	}

	// Anonymous redemption creates the workspace and machine credential atomically.
	redeemed, err := env.pairings.RedeemConnectToken(ctx, issued.Token, "fallback-host")
	if err != nil {
		t.Fatalf("RedeemConnectToken: %v", err)
	}
	if redeemed.TenantID != tenantID || redeemed.WorkspaceName != "Mac Studio" || redeemed.WorkspaceID.IsZero() {
		t.Fatalf("unexpected redeemed result: %+v", redeemed)
	}
	prefix, ok := crypto.VerifyStructuredTokenCRC32(redeemed.CredentialToken)
	if !ok || prefix != "mc_wk_"+iampub.EnvTest {
		t.Fatalf("invalid machine credential prefix=%q ok=%t", prefix, ok)
	}

	// Single-use: second redemption must fail.
	if _, replayErr := env.pairings.RedeemConnectToken(ctx, issued.Token, "replay"); replayErr == nil {
		t.Fatal("replaying redeemed connect token must fail")
	} else {
		_ = apperrtest.RequireError(t, replayErr, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	}

	// Status now reflects redeemed with workspace ID and name.
	status, err = env.pairings.GetConnectStatus(memberCtx, tenantID, issued.ID)
	if err != nil || status.Status != pairing.ConnectStatusRedeemed || status.WorkspaceID != redeemed.WorkspaceID.UUID() || status.WorkspaceName != "Mac Studio" {
		t.Fatalf("redeemed status = (%+v, %v)", status, err)
	}

	// Issued machine credential authenticates as PlaneMachine for Link v8.
	ac, err := env.creds.AuthenticateCredential(ctx, redeemed.CredentialToken)
	if err != nil || ac.Plane != authctx.PlaneMachine || ac.TenantID != tenantID {
		t.Fatalf("AuthenticateCredential = (%+v, %v)", ac, err)
	}

	// Registered workspace is visible in the tenant registry.
	ws, err := env.registry.GetWorkspace(memberCtx, registry.GetWorkspaceInput{TenantID: tenantID, WorkspaceID: redeemed.WorkspaceID})
	if err != nil || ws.Name != "Mac Studio" {
		t.Fatalf("GetWorkspace = (%+v, %v)", ws, err)
	}

	// Agent issuance works for verified tenant members and uses default public base URL.
	agentIssued, err := env.pairings.IssueConnectTokenForAgent(ctx, tenantID, memberID, "", "")
	if err != nil {
		t.Fatalf("IssueConnectTokenForAgent: %v", err)
	}
	if agentIssued.ServerOrigin != "http://localhost:18080" {
		t.Fatalf("agent server origin = %q, want http://localhost:18080", agentIssued.ServerOrigin)
	}
	agentRedeemed, err := env.pairings.RedeemConnectToken(ctx, agentIssued.Token, "agent-target-host")
	if err != nil || agentRedeemed.WorkspaceName != "agent-target-host" {
		t.Fatalf("agent redeem = (%+v, %v)", agentRedeemed, err)
	}
}

func TestOneLineConnectTokenEdgeRPC(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tenantID := uuid.NewV7()
	memberID := uuid.NewV7()
	env := newPairingEnv(t, tenantID)
	if err := env.pools.App.RegisterExtraResetGUCs("app.workspace_enrollment_sha256"); err != nil {
		t.Fatalf("RegisterExtraResetGUCs: %v", err)
	}
	env.pairings.SetConnectOptions(env.pools.App, "http://localhost:18080")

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
	edge := rpckittest.NewEdgeServer(t, transport.NewPairingHandler(env.pairings).RegisterBusiness, rpckittest.WithAuthenticator(strictAuth))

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
