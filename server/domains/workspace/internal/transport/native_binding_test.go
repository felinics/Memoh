package transport_test

import (
	"context"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type fakeNativeBindingRPCService struct {
	lastIn credential.BindNativeSessionInput
	result domain.WorkspaceCredential
	err    error
}

func (f *fakeNativeBindingRPCService) BindNativeSession(_ context.Context, in credential.BindNativeSessionInput) (domain.WorkspaceCredential, error) {
	f.lastIn = in
	return f.result, f.err
}

func TestNativeBindingHandlerEdgeContract(t *testing.T) {
	t.Parallel()
	tenantID, userID := uuid.NewV7(), uuid.NewV7()
	wsID := public.NewWorkspaceID()
	expectedCredID := domain.NewCredentialID()
	newCredID := domain.NewCredentialID()
	sessionID := iampub.NewSessionID()
	sidUUID := sessionID.UUID()

	fakeSvc := &fakeNativeBindingRPCService{
		result: domain.WorkspaceCredential{
			ID: newCredID, TenantID: tenantID, WorkspaceID: wsID, NativeSessionID: &sidUUID,
		},
	}
	handler := transport.NewNativeBindingHandler(fakeSvc)
	srv := rpckittest.NewEdgeServer(
		t,
		handler.RegisterPublic,
		rpckittest.WithStaticAuth(authctxtest.Customer(userID, tenantID, public.PermUse)),
	)
	client := workspacev1connect.NewWorkspaceNativeBindingServiceClient(srv.ConnectClient())

	// Validation rejects malformed IDs before hitting service.
	_, err := client.BindWorkspaceNativeSession(t.Context(), &workspacev1.BindWorkspaceNativeSessionRequest{
		WorkspaceId: "bad", NativeSessionId: sessionID.String(),
	})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	_, err = client.BindWorkspaceNativeSession(t.Context(), &workspacev1.BindWorkspaceNativeSessionRequest{
		WorkspaceId: wsID.String(), ExpectedCredentialId: "bad", NativeSessionId: sessionID.String(),
	})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	_, err = client.BindWorkspaceNativeSession(t.Context(), &workspacev1.BindWorkspaceNativeSessionRequest{
		WorkspaceId: wsID.String(), NativeSessionId: "bad",
	})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)

	// Valid request passes typed IDs, returns bound=true, and sets Cache-Control: no-store.
	callCtx, callInfo := connect.NewClientContext(t.Context())
	resp, err := client.BindWorkspaceNativeSession(callCtx, &workspacev1.BindWorkspaceNativeSessionRequest{
		WorkspaceId:          wsID.String(),
		ExpectedCredentialId: expectedCredID.String(),
		NativeSessionId:      sessionID.String(),
	})
	if err != nil {
		t.Fatalf("BindWorkspaceNativeSession failed: %v", err)
	}
	if got := callInfo.ResponseHeader().Get(httpkit.HeaderCacheControl); got != httpkit.CacheControlNoStore {
		t.Fatalf("Cache-Control = %q, want %q", got, httpkit.CacheControlNoStore)
	}
	if !resp.GetBound() || resp.GetCredentialId() != newCredID.String() || resp.GetWorkspaceId() != wsID.String() {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if fakeSvc.lastIn.TenantID != tenantID || fakeSvc.lastIn.WorkspaceID != wsID ||
		fakeSvc.lastIn.ExpectedCredentialID != expectedCredID || fakeSvc.lastIn.NativeSessionID != sessionID {
		t.Fatalf("unexpected service input: %+v", fakeSvc.lastIn)
	}
}
