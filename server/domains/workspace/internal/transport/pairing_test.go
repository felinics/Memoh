package transport_test

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clientdist"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/pairing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func newPairingEdgeClient(t *testing.T, auth httpkit.Authenticator) workspacev1connect.WorkspacePairingServiceClient {
	t.Helper()
	svc := pairing.New(pairing.Dependencies{
		Base: shared.New(shared.Deps{}), Environment: "test", Limiter: redistest.NewFakeRateLimiter(true),
		ReleaseResolver: func(context.Context) (clientdist.InstallTarget, error) {
			return clientdist.InstallTarget{
				BaseURL:          "https://releases.example.test/cli",
				Version:          "2.3.4",
				POSIXScriptSHA:   strings.Repeat("a", 64),
				WindowsScriptSHA: strings.Repeat("b", 64),
			}, nil
		},
	})
	handler := transport.NewPairingHandler(svc)
	srv := rpckittest.NewEdgeServer(t, handler.RegisterBusiness, rpckittest.WithAuthenticator(auth))
	return workspacev1connect.NewWorkspacePairingServiceClient(srv.ConnectClient())
}

func pairingTestPrincipals(tenantID, actorID uuid.UUID) map[string]authctx.AuthContext {
	unscoped := authctxtest.Customer(actorID, tenantID)
	pat := authctxtest.Machine(actorID, tenantID, authctx.CredentialPAT, public.PermUse)
	pat.CredentialID = iampub.NewPersonalAccessTokenID().String()
	keyID := iampub.NewTenantAPIKeyID()
	tenantKey := authctxtest.Machine(keyID.UUID(), tenantID, authctx.CredentialTenantAPIKey, public.PermUse)
	tenantKey.CredentialID, tenantKey.CredentialIssuerID = keyID.String(), actorID
	staff := authctxtest.Staff(uuid.NewV7(), "SUPPORT", authctx.StaffReadOnly)
	return map[string]authctx.AuthContext{
		"Bearer session":    authctxtest.Customer(actorID, tenantID, public.PermUse),
		"Bearer unscoped":   unscoped,
		"Bearer pat":        pat,
		"Bearer tenant-key": tenantKey,
		"Bearer daemon":     authctxtest.Machine(uuid.NewV7(), tenantID, authctx.CredentialMachine, public.PermConnect),
		"Bearer tool":       authctxtest.Machine(uuid.NewV7(), tenantID, authctx.CredentialMachine, public.PermTool),
		"Bearer staff":      staff,
	}
}

func pairingEdgeAuth(principals map[string]authctx.AuthContext) httpkit.Authenticator {
	return httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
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
}

func requireNoStore(t *testing.T, info *connect.CallInfo) {
	t.Helper()
	if got := info.ResponseHeader().Get(httpkit.HeaderCacheControl); got != httpkit.CacheControlNoStore {
		t.Fatalf("Cache-Control = %q, want %q", got, httpkit.CacheControlNoStore)
	}
}

func TestEnrollmentIDFormatAndValidation(t *testing.T) {
	t.Parallel()
	id := domain.NewEnrollmentID()
	if !strings.HasPrefix(id.String(), "wen_") {
		t.Fatalf("enrollment ID = %q, want wen_ prefix", id.String())
	}
	parsed, err := domain.ParseEnrollmentID(id.String())
	if err != nil || parsed != id || domain.EnrollmentIDFromUUID(id.UUID()) != id {
		t.Fatalf("ParseEnrollmentID roundtrip = (%v, %v), want %v", parsed, err, id)
	}
	for _, bad := range []string{
		"",
		domain.EnrollmentID{}.String(),
		domain.NewCredentialID().String(),
		public.NewWorkspaceID().String(),
		iampub.NewTenantID().String(),
		id.UUID().String(),
	} {
		if _, err := domain.ParseEnrollmentID(bad); err == nil {
			t.Errorf("ParseEnrollmentID(%q) succeeded, want error", bad)
		}
	}
}

func TestRedemptionRejectsIdentifiedAndInvalidBearerWithNoStore(t *testing.T) {
	t.Parallel()
	tenantID := iampub.NewTenantID()
	principals := pairingTestPrincipals(tenantID.UUID(), uuid.NewV7())
	client := newPairingEdgeClient(t, pairingEdgeAuth(principals))

	for _, tc := range []struct {
		name     string
		auth     string
		wantCode connect.Code
		wantErr  string
	}{
		{"session", "Bearer session", connect.CodePermissionDenied, authctx.CodeForbidden},
		{"unscoped session", "Bearer unscoped", connect.CodePermissionDenied, authctx.CodeForbidden},
		{"personal token", "Bearer pat", connect.CodePermissionDenied, authctx.CodeForbidden},
		{"tenant key", "Bearer tenant-key", connect.CodePermissionDenied, authctx.CodeForbidden},
		{"daemon", "Bearer daemon", connect.CodePermissionDenied, authctx.CodeForbidden},
		{"tool", "Bearer tool", connect.CodePermissionDenied, authctx.CodeForbidden},
		{"staff", "Bearer staff", connect.CodePermissionDenied, authctx.CodeForbidden},
		{"invalid bearer", "Bearer not-a-valid-token", connect.CodeUnauthenticated, authctx.CodeInvalidToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, info := connect.NewClientContext(t.Context())
			info.RequestHeader().Set(httpkit.HeaderAuthorization, tc.auth)
			_, err := client.RedeemWorkspaceEnrollment(ctx, &workspacev1.RedeemWorkspaceEnrollmentRequest{Token: "invalid"})
			rpckittest.RequireCode(t, err, tc.wantCode, tc.wantErr)
			requireNoStore(t, info)
		})
	}
}

func TestEnrollmentIssuanceStatusAndRecoveryRequireWorkspaceUse(t *testing.T) {
	t.Parallel()
	tenantID := iampub.NewTenantID()
	principals := pairingTestPrincipals(tenantID.UUID(), uuid.NewV7())
	client := newPairingEdgeClient(t, pairingEdgeAuth(principals))

	for _, tc := range []struct {
		name     string
		auth     string
		wantCode connect.Code
		wantErr  string
	}{
		{"anonymous", "", connect.CodeUnauthenticated, authctx.CodeUnauthenticated},
		{"unscoped session", "Bearer unscoped", connect.CodePermissionDenied, authctx.CodeForbidden},
		{"daemon", "Bearer daemon", connect.CodePermissionDenied, authctx.CodeForbidden},
		{"tool", "Bearer tool", connect.CodePermissionDenied, authctx.CodeForbidden},
		{"staff", "Bearer staff", connect.CodePermissionDenied, authctx.CodeWrongPlane},
	} {
		t.Run(tc.name, func(t *testing.T) {
			callCtx := func() context.Context {
				ctx, info := connect.NewClientContext(t.Context())
				if tc.auth != "" {
					info.RequestHeader().Set(httpkit.HeaderAuthorization, tc.auth)
				}
				return ctx
			}

			_, err := client.CreateConnectToken(callCtx(), &workspacev1.CreateConnectTokenRequest{})
			rpckittest.RequireCode(t, err, tc.wantCode, tc.wantErr)
			_, err = client.GetConnectStatus(callCtx(), &workspacev1.GetConnectStatusRequest{})
			rpckittest.RequireCode(t, err, tc.wantCode, tc.wantErr)
			wantReceiptErr := tc.wantErr
			if principals[tc.auth].Plane == authctx.PlaneMachine {
				wantReceiptErr = authctx.CodeCustomerOnly
			}
			_, err = client.GetWorkspaceEnrollmentReceipt(callCtx(), &workspacev1.GetWorkspaceEnrollmentReceiptRequest{})
			rpckittest.RequireCode(t, err, tc.wantCode, wantReceiptErr)
		})
	}
	for _, auth := range []string{"Bearer pat", "Bearer tenant-key"} {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set(httpkit.HeaderAuthorization, auth)
		_, err := client.GetWorkspaceEnrollmentReceipt(ctx, &workspacev1.GetWorkspaceEnrollmentReceiptRequest{AttemptId: uuid.NewV7().String()})
		rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeCustomerOnly)
	}
}

func TestEnrollmentRejectsInvalidInputsWithoutCachingOrEchoingThem(t *testing.T) {
	t.Parallel()
	client := newPairingEdgeClient(t, pairingEdgeAuth(pairingTestPrincipals(uuid.NewV7(), uuid.NewV7())))
	const sentinel = "private-input"
	ctx, info := connect.NewClientContext(t.Context())
	_, err := client.RedeemWorkspaceEnrollment(ctx, &workspacev1.RedeemWorkspaceEnrollmentRequest{
		Token: sentinel, AttemptId: uuid.NewV7().String(), OwnerScope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
	})
	rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, authctx.CodeInvalidToken)
	requireNoStore(t, info)
	if strings.Contains(err.Error(), sentinel) {
		t.Fatal("redeem error exposed token")
	}
	for _, auth := range []string{"Bearer session", "Bearer pat", "Bearer tenant-key"} {
		statusCtx, statusInfo := connect.NewClientContext(t.Context())
		statusInfo.RequestHeader().Set(httpkit.HeaderAuthorization, auth)
		_, err = client.GetConnectStatus(statusCtx, &workspacev1.GetConnectStatusRequest{EnrollmentId: sentinel})
		rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
		requireNoStore(t, statusInfo)
		if strings.Contains(err.Error(), sentinel) {
			t.Fatal("status error exposed ID")
		}
		issueCtx, issueInfo := connect.NewClientContext(t.Context())
		issueInfo.RequestHeader().Set(httpkit.HeaderAuthorization, auth)
		_, err = client.CreateConnectToken(issueCtx, &workspacev1.CreateConnectTokenRequest{ServerOrigin: sentinel})
		if auth == "Bearer tenant-key" {
			rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
		} else {
			rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
		}
		requireNoStore(t, issueInfo)
		if strings.Contains(err.Error(), sentinel) {
			t.Fatal("issue error exposed origin")
		}
	}
	for _, secret := range []string{"mc_enr_live_secret", "mc_wk_live_secret"} {
		for _, req := range []*workspacev1.CreateConnectTokenRequest{
			{Name: secret, ServerOrigin: "https://example.com"},
			{Workdir: "/work/" + secret, ServerOrigin: "https://example.com"},
		} {
			issueCtx, issueInfo := connect.NewClientContext(t.Context())
			issueInfo.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer session")
			_, err = client.CreateConnectToken(issueCtx, req)
			rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
			requireNoStore(t, issueInfo)
			if strings.Contains(err.Error(), secret) {
				t.Fatal("issue error echoed secret marker")
			}
		}
	}
}

func TestEnrollmentRequiresExplicitScopeAndNonzeroAttempt(t *testing.T) {
	t.Parallel()
	client := newPairingEdgeClient(t, pairingEdgeAuth(pairingTestPrincipals(uuid.NewV7(), uuid.NewV7())))
	ctx, info := connect.NewClientContext(t.Context())
	_, err := client.RedeemWorkspaceEnrollment(ctx, &workspacev1.RedeemWorkspaceEnrollmentRequest{
		Token: "invalid", AttemptId: uuid.NewV7().String(),
	})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	requireNoStore(t, info)
	for _, id := range []string{"", uuid.Nil().String(), "not-a-uuid", domain.NewEnrollmentID().String()} {
		redeemCtx, redeemInfo := connect.NewClientContext(t.Context())
		_, err = client.RedeemWorkspaceEnrollment(redeemCtx, &workspacev1.RedeemWorkspaceEnrollmentRequest{
			Token: "invalid", AttemptId: id, OwnerScope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT,
		})
		rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
		requireNoStore(t, redeemInfo)
		receiptCtx, receiptInfo := connect.NewClientContext(t.Context())
		receiptInfo.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer session")
		_, err = client.GetWorkspaceEnrollmentReceipt(receiptCtx, &workspacev1.GetWorkspaceEnrollmentReceiptRequest{AttemptId: id})
		rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
		requireNoStore(t, receiptInfo)
	}
}

func TestRedemptionRejectsCredentialsWithoutMiddleware(t *testing.T) {
	t.Parallel()
	h := transport.NewPairingHandler(nil)
	for _, principal := range pairingTestPrincipals(uuid.NewV7(), uuid.NewV7()) {
		_, err := h.RedeemWorkspaceEnrollment(authctx.WithContext(t.Context(), principal), &workspacev1.RedeemWorkspaceEnrollmentRequest{})
		_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	}

	// Even without EdgeMiddleware header scrubbing, a raw Authorization header on a public RPC fails closed with no-store.
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	router := httpkit.NewRouter()
	h.RegisterBusiness(reg, router)
	rawSrv := httptest.NewTestServer(t, router)
	rawSrv.Start()
	rawClient := workspacev1connect.NewWorkspacePairingServiceClient(rpckit.NewClient(rawSrv.Client(), rawSrv.URL))
	ctx, info := connect.NewClientContext(t.Context())
	info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer unstripped")
	_, err := rawClient.RedeemWorkspaceEnrollment(ctx, &workspacev1.RedeemWorkspaceEnrollmentRequest{})
	rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, authctx.CodeInvalidToken)
	requireNoStore(t, info)
}

func TestRetiredRedemptionRejectsBeforeReadingBody(t *testing.T) {
	t.Parallel()
	router := httpkit.NewRouter()
	transport.NewPairingHandler(nil).RegisterBusiness(rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER), router)
	const path = "/memoh.workspace.v1.WorkspacePairingService/RedeemConnectToken"
	body := strings.NewReader(`{"token":"private-input"}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, body)
	req.Header.Set(httpkit.HeaderContentType, httpkit.MediaTypeJSON)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if int64(body.Len()) != req.ContentLength || rec.Header().Get(httpkit.HeaderCacheControl) != httpkit.CacheControlNoStore {
		t.Fatal("legacy rejection must not read the body or allow caching")
	}
	var envelope struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest || envelope.Code != connect.CodeFailedPrecondition.String() ||
		!strings.Contains(envelope.Message, "upgrade") || strings.Contains(rec.Body.String(), "private-input") {
		t.Fatalf("unexpected legacy rejection: %d %+v", rec.Code, envelope)
	}
}
