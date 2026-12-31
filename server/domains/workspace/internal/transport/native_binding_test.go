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

func (f *fakeNativeBindingRPCService) GetNativeBinding(_ context.Context, _ uuid.UUID, id public.WorkspaceID) (credential.NativeBindingInfo, error) {
	return credential.NativeBindingInfo{WorkspaceID: id, OwnerScope: domain.OwnerScopeUser, AccessRevision: 2}, f.err
}

func (f *fakeNativeBindingRPCService) RevokeNativeBinding(_ context.Context, tenant uuid.UUID, id public.WorkspaceID, expected domain.CredentialID) (bool, error) {
	return tenant == f.result.TenantID && id == f.result.WorkspaceID && expected == f.result.ID, f.err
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
	const scope = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
	_, err = client.BindWorkspaceNativeSession(t.Context(), &workspacev1.BindWorkspaceNativeSessionRequest{
		WorkspaceId: wsID.String(), NativeSessionId: sessionID.String(), ExpectedOwnerScope: scope, ExpectedContextGeneration: 1,
	})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	callCtx, callInfo := connect.NewClientContext(t.Context())
	resp, err := client.BindWorkspaceNativeSession(callCtx, &workspacev1.BindWorkspaceNativeSessionRequest{
		WorkspaceId:          wsID.String(),
		ExpectedCredentialId: expectedCredID.String(),
		NativeSessionId:      sessionID.String(),
		ExpectedOwnerScope:   scope, ExpectedContextGeneration: 1, ExpectedAccessRevision: new(int64),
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
	if fakeSvc.lastIn.ExpectedAccessRevision == nil || *fakeSvc.lastIn.ExpectedAccessRevision != 0 || fakeSvc.lastIn.ExpectedContextGeneration != 1 ||
		fakeSvc.lastIn.ExpectedOwnerScope != domain.OwnerScopeUser || fakeSvc.lastIn.TenantID != tenantID || fakeSvc.lastIn.WorkspaceID != wsID ||
		fakeSvc.lastIn.ExpectedCredentialID != expectedCredID || fakeSvc.lastIn.NativeSessionID != sessionID {
		t.Fatalf("unexpected service input: %+v", fakeSvc.lastIn)
	}
	info, err := client.GetWorkspaceNativeBinding(t.Context(), &workspacev1.GetWorkspaceNativeBindingRequest{WorkspaceId: wsID.String()})
	if err != nil || info.GetBound() || info.GetCreatedAt() != nil || info.GetCredentialId() != "" || info.GetWorkspaceId() != wsID.String() || info.GetAccessRevision() != 2 || info.GetOwnerScope() != scope {
		t.Fatalf("unbound metadata = %v, %v", info, err)
	}
	revoked, err := client.RevokeWorkspaceNativeBinding(t.Context(), &workspacev1.RevokeWorkspaceNativeBindingRequest{WorkspaceId: wsID.String(), ExpectedCredentialId: newCredID.String()})
	if err != nil || !revoked.GetRevoked() {
		t.Fatalf("revoke = %v, %v", revoked, err)
	}
}
