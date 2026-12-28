package e2e_test

import (
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"

	agent "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	llm "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	ws "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestChatWorkspaceBindingChecksLifecycleOnlyOnAdmission(t *testing.T) {
	app := harness.StartOSSApp(t, harness.WithPlainHTTP(), harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
		cfg.IAM.LocalPassword.Enabled = true
	}))
	app.Flags.ReplaceSnapshot(nil, []flags.ReleaseRule{{
		Key: "workspace.enabled", Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints,
	}}, nil)
	owner := app.NewBrowser(t)
	tenant := registerPasswordUser(t, owner, "owner@example.com", selfHostInitialPassword, "Owner", "").GetActiveTenantId()
	asOwner := harness.BrowserTenantContext(t.Context(), owner, tenant)
	member, _ := inviteWorkspaceMember(t, app, owner, tenant, "member")
	asMember := harness.BrowserTenantContext(t.Context(), member, tenant)
	rpc := rpckit.NewClient(owner.Client, app.Public.URL)
	providers := llmrequestsv1connect.NewLlmProviderServiceClient(rpc)
	created, err := providers.CreateProvider(asOwner, &llm.CreateProviderRequest{
		DisplayName: "Chat", AuthMode: llm.AuthMode_AUTH_MODE_NONE, Models: []*llm.ModelSpec{{Id: "chat", ContextWindow: new(int64(256000))}},
		ProtocolConfig: &llm.CreateProviderRequest_ChatCompletions{ChatCompletions: &llm.ChatCompletionsProviderConfig{
			BaseUrl: "https://model.example.com/v1", DefaultModel: "chat",
		}},
	})
	provider := harness.Must(t, created, err).GetProvider().GetId()
	registry := workspacev1connect.NewWorkspaceServiceClient(rpc)
	registered, err := registry.RegisterMachine(asOwner, &ws.RegisterMachineRequest{Name: "offline"})
	id := harness.Must(t, registered, err).GetWorkspace().GetId()
	chat := agentsessionv1connect.NewAgentChatServiceClient(rpckit.NewClient(member.Client, app.Public.URL))
	first := func(selection *string) *agent.SubmitControlRequest {
		return &agent.SubmitControlRequest{
			ConversationId: uuid.NewV7().String(), MessageId: uuid.NewV7().String(),
			Action: &agent.SubmitControlRequest_Input{Input: &agent.ChatInput{ProviderId: provider, Model: "chat", Text: "Hello", WorkspaceId: selection}},
		}
	}
	accepted := func(req *agent.SubmitControlRequest) {
		t.Helper()
		resp, e := chat.SubmitControl(asMember, req)
		if harness.Must(t, resp, e).GetConversationId() != req.GetConversationId() || resp.GetMessageId() != req.GetMessageId() {
			t.Fatal("admission did not identify the original input")
		}
	}

	// The machine has never connected. No worker or model endpoint is running.
	original := first(&id)
	accepted(original)
	disabled, err := registry.DisableWorkspace(asOwner, &ws.DisableWorkspaceRequest{WorkspaceId: id})
	harness.Must(t, disabled, err)
	accepted(original)
	stale := first(&id)
	_, err = chat.SubmitControl(asMember, stale)
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, workspace.CodeWorkspaceDisabled)
	deleted, err := registry.DeleteWorkspace(asOwner, &ws.DeleteWorkspaceRequest{WorkspaceId: id})
	harness.Must(t, deleted, err)
	accepted(original)
	_, err = chat.SubmitControl(asMember, stale)
	harness.AssertCode(t, err, connect.CodeNotFound, workspace.CodeNotFound)

	app.Flags.ReplaceSnapshot(nil, nil, nil)
	_, err = chat.SubmitControl(asMember, stale)
	harness.AssertCode(t, err, connect.CodePermissionDenied, workspace.CodeFeatureBlocked)
	accepted(first(nil))
}
