package transport_test

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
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
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

const testPairingTokenPrefix = "mc_wk_test_ABCDEF"

func newPairingEdgeClient(t *testing.T, auth httpkit.Authenticator) workspacev1connect.WorkspacePairingServiceClient {
	t.Helper()
	svc := pairing.New(
		shared.New(shared.Deps{Flags: flags.NewStore(nil, []flags.ReleaseRule{{
			Key: shared.FlagEnabled, Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints,
		}})}),
		nil,
		"test",
		redistest.NewFakeRateLimiter(true),
	)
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

func TestPairingIDFormatAndValidation(t *testing.T) {
	t.Parallel()
	id := domain.NewPairingID()
	if !strings.HasPrefix(id.String(), "wpr_") {
		t.Fatalf("pairing ID = %q, want wpr_ prefix", id.String())
	}
	parsed, err := domain.ParsePairingID(id.String())
	if err != nil || parsed != id || domain.PairingIDFromUUID(id.UUID()) != id {
		t.Fatalf("ParsePairingID roundtrip = (%v, %v), want %v", parsed, err, id)
	}
	for _, bad := range []string{
		"",
		domain.PairingID{}.String(),
		domain.NewCredentialID().String(),
		public.NewWorkspaceID().String(),
		iampub.NewTenantID().String(),
		id.UUID().String(),
	} {
		if _, err := domain.ParsePairingID(bad); err == nil {
			t.Errorf("ParsePairingID(%q) succeeded, want error", bad)
		}
	}
}

func TestPublicPairingEndpointsRejectIdentifiedAndInvalidBearerWithNoStore(t *testing.T) {
	t.Parallel()
	tenantID := iampub.NewTenantID()
	pairingID := domain.NewPairingID()
	proof := make([]byte, 32)
	digest := sha256.Sum256(proof)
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
			callCtx := func() (context.Context, *connect.CallInfo) {
				ctx, info := connect.NewClientContext(t.Context())
				info.RequestHeader().Set(httpkit.HeaderAuthorization, tc.auth)
				return ctx, info
			}

			ctx, info := callCtx()
			_, err := client.StartPairing(ctx, &workspacev1.StartPairingRequest{TenantId: tenantID.String(), ProofSha256: digest[:]})
			rpckittest.RequireCode(t, err, tc.wantCode, tc.wantErr)
			requireNoStore(t, info)

			ctx, info = callCtx()
			_, err = client.PollPairing(ctx, &workspacev1.PollPairingRequest{
				TenantId: tenantID.String(), PairingId: pairingID.String(),
				Proof: proof, TokenSha256: digest[:], TokenPrefix: testPairingTokenPrefix,
			})
			rpckittest.RequireCode(t, err, tc.wantCode, tc.wantErr)
			requireNoStore(t, info)

			ctx, info = callCtx()
			_, err = client.CancelPairing(ctx, &workspacev1.CancelPairingRequest{
				TenantId: tenantID.String(), PairingId: pairingID.String(), Proof: proof,
			})
			rpckittest.RequireCode(t, err, tc.wantCode, tc.wantErr)
			requireNoStore(t, info)
		})
	}
}

func TestPublicPairingValidatesTypedIDsWithoutEchoingInputAndSetsNoStore(t *testing.T) {
	t.Parallel()
	tenantID := iampub.NewTenantID()
	pairingID := domain.NewPairingID()
	proof := make([]byte, 32)
	digest := sha256.Sum256(proof)
	client := newPairingEdgeClient(t, pairingEdgeAuth(nil))
	badSentinel := "secret-bad-id-value"

	ctx, info := connect.NewClientContext(t.Context())
	_, err := client.StartPairing(ctx, &workspacev1.StartPairingRequest{TenantId: badSentinel, ProofSha256: digest[:]})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	if strings.Contains(err.Error(), badSentinel) {
		t.Fatalf("error echoed raw tenant_id: %v", err)
	}
	requireNoStore(t, info)

	ctx, info = connect.NewClientContext(t.Context())
	_, err = client.PollPairing(ctx, &workspacev1.PollPairingRequest{
		TenantId: tenantID.String(), PairingId: badSentinel,
		Proof: proof, TokenSha256: digest[:], TokenPrefix: testPairingTokenPrefix,
	})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	if strings.Contains(err.Error(), badSentinel) {
		t.Fatalf("error echoed raw pairing_id: %v", err)
	}
	requireNoStore(t, info)

	ctx, info = connect.NewClientContext(t.Context())
	_, err = client.CancelPairing(ctx, &workspacev1.CancelPairingRequest{
		TenantId: tenantID.String(), PairingId: domain.NewCredentialID().String(), Proof: proof,
	})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	requireNoStore(t, info)

	// Valid anonymous requests pass transport checks and reach pairing.Service.
	ctx, info = connect.NewClientContext(t.Context())
	_, err = client.StartPairing(ctx, &workspacev1.StartPairingRequest{TenantId: tenantID.String(), ProofSha256: digest[:]})
	rpckittest.RequireCode(t, err, connect.CodeInternal, public.CodeStoreFailed)
	requireNoStore(t, info)

	ctx, info = connect.NewClientContext(t.Context())
	_, err = client.PollPairing(ctx, &workspacev1.PollPairingRequest{
		TenantId: tenantID.String(), PairingId: pairingID.String(),
		Proof: proof, TokenSha256: digest[:], TokenPrefix: testPairingTokenPrefix,
	})
	rpckittest.RequireCode(t, err, connect.CodeInternal, public.CodeStoreFailed)
	requireNoStore(t, info)

	ctx, info = connect.NewClientContext(t.Context())
	_, err = client.CancelPairing(ctx, &workspacev1.CancelPairingRequest{
		TenantId: tenantID.String(), PairingId: pairingID.String(), Proof: proof,
	})
	rpckittest.RequireCode(t, err, connect.CodeInternal, public.CodeStoreFailed)
	requireNoStore(t, info)
}

func TestOwnerPairingEndpointsRequireTenantLoginSessionWithWorkspaceUse(t *testing.T) {
	t.Parallel()
	tenantID := iampub.NewTenantID()
	pairingID := domain.NewPairingID()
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
		{"personal token", "Bearer pat", connect.CodePermissionDenied, authctx.CodeCustomerOnly},
		{"tenant key", "Bearer tenant-key", connect.CodePermissionDenied, authctx.CodeCustomerOnly},
		{"daemon", "Bearer daemon", connect.CodePermissionDenied, authctx.CodeCustomerOnly},
		{"tool", "Bearer tool", connect.CodePermissionDenied, authctx.CodeCustomerOnly},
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

			_, err := client.InspectPairing(callCtx(), &workspacev1.InspectPairingRequest{UserCode: "ABCD2345EFGH"})
			rpckittest.RequireCode(t, err, tc.wantCode, tc.wantErr)

			_, err = client.ApprovePairing(callCtx(), &workspacev1.ApprovePairingRequest{
				UserCode: "ABCD2345EFGH", PairingId: pairingID.String(), Name: "devbox",
			})
			rpckittest.RequireCode(t, err, tc.wantCode, tc.wantErr)

			_, err = client.DenyPairing(callCtx(), &workspacev1.DenyPairingRequest{
				UserCode: "ABCD2345EFGH", PairingId: pairingID.String(),
			})
			rpckittest.RequireCode(t, err, tc.wantCode, tc.wantErr)
		})
	}

	sessionCtx := func() (context.Context, *connect.CallInfo) {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer session")
		return ctx, info
	}

	badSentinel := "secret-bad-pairing-id"
	ctx, info := sessionCtx()
	_, err := client.ApprovePairing(ctx, &workspacev1.ApprovePairingRequest{
		UserCode: "ABCD2345EFGH", PairingId: badSentinel, Name: "devbox",
	})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	if strings.Contains(err.Error(), badSentinel) {
		t.Fatalf("error echoed raw pairing_id: %v", err)
	}
	requireNoStore(t, info)

	ctx, info = sessionCtx()
	_, err = client.DenyPairing(ctx, &workspacev1.DenyPairingRequest{
		UserCode: "ABCD2345EFGH", PairingId: public.NewWorkspaceID().String(),
	})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	requireNoStore(t, info)

	ctx, info = sessionCtx()
	_, err = client.InspectPairing(ctx, &workspacev1.InspectPairingRequest{UserCode: "ABCD2345EFGH"})
	rpckittest.RequireCode(t, err, connect.CodeInternal, public.CodeStoreFailed)
	requireNoStore(t, info)

	ctx, info = sessionCtx()
	_, err = client.ApprovePairing(ctx, &workspacev1.ApprovePairingRequest{
		UserCode: "ABCD2345EFGH", PairingId: pairingID.String(), Name: "devbox",
	})
	rpckittest.RequireCode(t, err, connect.CodeInternal, public.CodeStoreFailed)
	requireNoStore(t, info)

	ctx, info = sessionCtx()
	_, err = client.DenyPairing(ctx, &workspacev1.DenyPairingRequest{
		UserCode: "ABCD2345EFGH", PairingId: pairingID.String(),
	})
	rpckittest.RequireCode(t, err, connect.CodeInternal, public.CodeStoreFailed)
	requireNoStore(t, info)
}

func TestPairingHandlerDirectDefenseInDepth(t *testing.T) {
	t.Parallel()
	tenantID := iampub.NewTenantID()
	pairingID := domain.NewPairingID()
	svc := pairing.New(shared.New(shared.Deps{}), nil, "test", redistest.NewFakeRateLimiter(true))
	h := transport.NewPairingHandler(svc)

	machineCtx := authctxtest.WithMachine(t.Context(), uuid.NewV7(), tenantID.UUID(), authctx.CredentialPAT, public.PermUse)
	_, err := h.InspectPairing(machineCtx, &workspacev1.InspectPairingRequest{UserCode: "ABCD2345EFGH"})
	_ = apperrtest.RequireCode(t, err, authctx.CodeCustomerOnly)
	_, err = h.ApprovePairing(machineCtx, &workspacev1.ApprovePairingRequest{UserCode: "ABCD2345EFGH", PairingId: pairingID.String(), Name: "devbox"})
	_ = apperrtest.RequireCode(t, err, authctx.CodeCustomerOnly)
	_, err = h.DenyPairing(machineCtx, &workspacev1.DenyPairingRequest{UserCode: "ABCD2345EFGH", PairingId: pairingID.String()})
	_ = apperrtest.RequireCode(t, err, authctx.CodeCustomerOnly)

	sessionCtx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenantID.UUID(), public.PermUse)
	_, err = h.StartPairing(sessionCtx, &workspacev1.StartPairingRequest{TenantId: tenantID.String()})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = h.PollPairing(sessionCtx, &workspacev1.PollPairingRequest{TenantId: tenantID.String(), PairingId: pairingID.String()})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = h.CancelPairing(sessionCtx, &workspacev1.CancelPairingRequest{TenantId: tenantID.String(), PairingId: pairingID.String()})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)

	staffCtx := authctxtest.WithStaff(t.Context(), uuid.NewV7(), "SUPPORT", authctx.StaffReadOnly)
	_, err = h.StartPairing(staffCtx, &workspacev1.StartPairingRequest{TenantId: tenantID.String()})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)

	// Even without EdgeMiddleware header scrubbing, a raw Authorization header on a public RPC fails closed with no-store.
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	router := httpkit.NewRouter()
	h.RegisterBusiness(reg, router)
	rawSrv := httptest.NewTestServer(t, router)
	rawSrv.Start()
	rawClient := workspacev1connect.NewWorkspacePairingServiceClient(rpckit.NewClient(rawSrv.Client(), rawSrv.URL))
	ctx, info := connect.NewClientContext(t.Context())
	info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer unstripped")
	_, err = rawClient.StartPairing(ctx, &workspacev1.StartPairingRequest{TenantId: tenantID.String()})
	rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, authctx.CodeInvalidToken)
	requireNoStore(t, info)
}
