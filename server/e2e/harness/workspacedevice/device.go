// Package workspacedevice drives device approval and native binding on test listeners.
package workspacedevice

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

	iam "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	ws "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// Binding records the exact target for subsequent revocation or replacement.
type Binding struct {
	WorkspaceID  string
	CredentialID string
}

// Gateway routes owner RPCs to the API and leaves Link and tool calls on the connector.
func Gateway(api, connector http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/"+iamv1connect.NativeSessionServiceName+"/") ||
			strings.HasPrefix(r.URL.Path, "/"+workspacev1connect.WorkspaceNativeBindingServiceName+"/") {
			api.ServeHTTP(w, r)
			return
		}
		connector.ServeHTTP(w, r)
	})
}

func approve(t *testing.T, b harness.Browser, tenant, code string) {
	t.Helper()
	native := iamv1connect.NewNativeSessionServiceClient(rpckit.NewClient(b.Client, b.Origin.String()))
	resp, err := native.ApproveNativeLogin(harness.BrowserContext(t.Context(), b), &iam.ApproveNativeLoginRequest{UserCode: code, TenantId: tenant})
	harness.Must(t, resp, err)
}

func bindings(b harness.Browser) workspacev1connect.WorkspaceNativeBindingServiceClient {
	client := *b.Client
	client.Jar = nil
	return workspacev1connect.NewWorkspaceNativeBindingServiceClient(rpckit.NewClient(&client, b.Origin.String()))
}

func bind(ctx context.Context, b harness.Browser, id, session string, generation int64, previous Binding) (Binding, error) {
	client := bindings(b)
	current, err := client.GetWorkspaceNativeBinding(ctx, &ws.GetWorkspaceNativeBindingRequest{WorkspaceId: id})
	if err != nil {
		return Binding{}, err
	}
	if current.GetBoundToCallerSession() {
		return Binding{id, current.GetCredentialId()}, nil
	}
	req := &ws.BindWorkspaceNativeSessionRequest{
		WorkspaceId: id, NativeSessionId: session, ExpectedContextGeneration: generation,
		ExpectedOwnerScope: current.GetOwnerScope(), ExpectedAccessRevision: new(current.GetAccessRevision()),
	}
	if current.GetBound() && previous.WorkspaceID == id && previous.CredentialID == current.GetCredentialId() {
		req.ExpectedCredentialId = previous.CredentialID
	}
	resp, err := client.BindWorkspaceNativeSession(ctx, req)
	if err != nil {
		return Binding{}, err
	}
	return Binding{resp.GetWorkspaceId(), resp.GetCredentialId()}, nil
}

// LinkTicket exercises the public device flow for a raw Link test peer. The
// daemon path below never exports a LINK ticket through IPC.
func LinkTicket(t *testing.T, b harness.Browser, tenant, id string) (Binding, string) {
	t.Helper()
	client := *b.Client
	client.Jar = nil
	native := iamv1connect.NewNativeSessionServiceClient(rpckit.NewClient(&client, b.Origin.String()))
	verifier := rand.Text() + rand.Text()
	sum := sha256.Sum256([]byte(verifier))
	start, err := native.StartNativeLogin(t.Context(), &iam.StartNativeLoginRequest{ClientName: "Link peer", VerifierChallenge: base64.RawURLEncoding.EncodeToString(sum[:])})
	harness.Must(t, start, err)
	approve(t, b, tenant, start.GetUserCode())
	login, err := native.PollNativeLogin(t.Context(), &iam.PollNativeLoginRequest{DeviceCode: start.GetDeviceCode(), Verifier: verifier})
	if err != nil || login.GetStatus() != iam.NativeLoginPollStatus_NATIVE_LOGIN_POLL_STATUS_APPROVED || login.GetTenantId() != tenant {
		t.Fatalf("device approval: %v", err)
	}
	ticket := func(audience iam.NativeTicketAudience, credential string) string {
		t.Helper()
		resp, e := native.IssueNativeTicket(harness.MachineContext(t.Context(), login.GetGrantToken(), ""), &iam.IssueNativeTicketRequest{
			Audience: audience, ExpectedContextGeneration: login.GetContextGeneration(), TenantId: tenant, WorkspaceCredentialId: credential,
		})
		return harness.Must(t, resp, e).GetAccessToken()
	}
	api := ticket(iam.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_API, "")
	bound, err := bind(harness.MachineContext(t.Context(), api, tenant), b, id, login.GetSessionId(), login.GetContextGeneration(), Binding{})
	if err != nil || bound.WorkspaceID != id || bound.CredentialID == "" {
		t.Fatalf("bind Link peer: %v", err)
	}
	return bound, ticket(iam.NativeTicketAudience_NATIVE_TICKET_AUDIENCE_LINK, bound.CredentialID)
}

// Revoke targets only the observed binding, never a successor.
func (b Binding) Revoke(t *testing.T, owner harness.Browser, tenant string) {
	t.Helper()
	client := workspacev1connect.NewWorkspaceNativeBindingServiceClient(rpckit.NewClient(owner.Client, owner.Origin.String()))
	resp, err := client.RevokeWorkspaceNativeBinding(harness.BrowserTenantContext(t.Context(), owner, tenant), &ws.RevokeWorkspaceNativeBindingRequest{
		WorkspaceId: b.WorkspaceID, ExpectedCredentialId: b.CredentialID,
	})
	if err != nil || !resp.GetRevoked() {
		t.Fatalf("revoke native binding: %v", err)
	}
}
