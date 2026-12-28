package harness

import (
	"context"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	agent "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	model "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	session "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	cliFirstMessage = "hello from real e2e"
	cliPortalNote   = "progress from the portal"
	cliDefaultModel = "local"
	cliAltModel     = "local-v2"
)

// AgentCLISessions checks the customer RPCs independently of terminal delegation.
type AgentCLISessions struct {
	Operator          op.Service
	TenantID, ActorID uuid.UUID
	Owner             Browser
	Connector         *httptest.Server
}

type portalConversation struct {
	AgentCLISessions
	chat       agentsessionv1connect.AgentChatServiceClient
	tenant, id string
	stub       *AgentCLIStubLLM
}

func cliChat(b Browser) agentsessionv1connect.AgentChatServiceClient {
	return agentsessionv1connect.NewAgentChatServiceClient(rpckit.NewClient(b.Client, b.Origin.String()))
}

func cliInput(text string) *agent.SubmitControlRequest {
	return &agent.SubmitControlRequest{Action: &agent.SubmitControlRequest_Input{Input: &agent.ChatInput{Text: text}}}
}

func cliMachine(b Browser) *connect.Client {
	client := *b.Client
	client.Jar = nil
	return rpckit.NewClient(&client, b.Origin.String())
}

func issueAgentCLIPAT(t *testing.T, b Browser, name, tenantID string, scopes ...string) *iamv1.CreatePersonalAccessTokenResponse {
	t.Helper()
	resp, err := b.CreatePersonalAccessToken(BrowserContext(t.Context(), b), &iamv1.CreatePersonalAccessTokenRequest{
		Name: name, ScopedTenantId: tenantID, Scopes: scopes,
	})
	return Must(t, resp, err)
}

// CheckLifecycle uses an interactive login for conversation RPCs. A chat
// scope on a personal token does not grant access to the owner's sessions.
func (s AgentCLISessions) CheckLifecycle(t *testing.T, stub *AgentCLIStubLLM, member Browser, memberID, tenant, otherTenant, provider, failing string, drain func()) {
	t.Helper()
	p := portalConversation{AgentCLISessions: s, chat: cliChat(s.Owner), tenant: tenant, id: uuid.NewV7().String(), stub: stub}
	p.checkProviders(t, member, memberID, otherTenant, provider, failing)
	hits := stub.Hits()
	opening := &agent.SubmitControlRequest{
		ConversationId: p.id, MessageId: uuid.NewV7().String(),
		Action: &agent.SubmitControlRequest_Input{Input: &agent.ChatInput{Text: cliFirstMessage, ProviderId: provider, Model: cliDefaultModel}},
	}
	// An explicit repeat of the identical operation returns the original turn.
	for range 2 {
		p.submit(t, opening)
		p.requireTurn(t, opening.GetMessageId(), 1)
	}
	page := p.page(t, opening.GetMessageId())
	items := page.GetItems()
	if len(items) != 3 || items[0].GetUser().GetMessageId() != opening.GetMessageId() ||
		items[0].GetUser().GetText() != cliFirstMessage || items[1].GetFinalText() != stub.reply.ReplyText ||
		items[2].GetOutcome() != agent.ChatOutcome_CHAT_OUTCOME_SUCCESS || !slices.Equal(page.GetRecordedMessageIds(), []string{opening.GetMessageId()}) ||
		page.GetState().GetSettings().GetModel() != cliDefaultModel || stub.Hits() != hits+1 {
		t.Fatal("unexpected opening history, model or replay")
	}
	p.checkAccess(t, member, page, opening.GetMessageId(), provider)
	p.checkProgress(t, opening.GetMessageId(), page.GetState())
	p.checkControls(t)
	p.checkStop(t)
	p.checkDrain(t, provider, drain)
}

func (p portalConversation) ctx(t *testing.T) context.Context {
	t.Helper()
	return BrowserTenantContext(t.Context(), p.Owner, p.tenant)
}

func (p portalConversation) page(t *testing.T, ids ...string) *agent.GetConversationResponse {
	t.Helper()
	page, err := p.chat.GetConversation(p.ctx(t), &agent.GetConversationRequest{ConversationId: p.id, CheckMessageIds: ids})
	return Must(t, page, err)
}

func (p portalConversation) submit(t *testing.T, req *agent.SubmitControlRequest) string {
	t.Helper()
	if req.GetMessageId() == "" {
		req.ConversationId, req.MessageId = p.id, uuid.NewV7().String()
		req.ExpectedTurnClock = p.page(t).GetState().GetTurnClock()
	}
	receipt, err := p.chat.SubmitControl(p.ctx(t), req)
	if Must(t, receipt, err).GetConversationId() != p.id || receipt.GetMessageId() != req.GetMessageId() {
		t.Fatal("admission changed the conversation or message ID")
	}
	return req.GetMessageId()
}

func (p portalConversation) settle(t *testing.T, msg string) (op.Settlement, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(authctxtest.WithCustomer(t.Context(), p.ActorID, p.TenantID, session.PermChatUse), 30*time.Second)
	defer cancel()
	return p.Operator.WatchTurn(ctx, p.TenantID, p.ActorID, p.id, msg, "", func(op.Event) error { return nil })
}

func (p portalConversation) requireTurn(t *testing.T, msg string, clock int64) {
	t.Helper()
	result, err := p.settle(t, msg)
	state := p.page(t).GetState()
	if err != nil || result.CompletedTurnClock == nil || *result.CompletedTurnClock != clock ||
		state.GetTurnOpen() || state.GetTurnClock() != clock || state.GetOutcome() != agent.ChatOutcome_CHAT_OUTCOME_SUCCESS {
		t.Fatalf("turn did not complete at clock %d: %v", clock, err)
	}
}

func (p portalConversation) checkProviders(t *testing.T, member Browser, memberID, otherTenant, provider, failing string) {
	t.Helper()
	providers := llmrequestsv1connect.NewLlmProviderServiceClient(cliMachine(p.Owner))
	p.checkReadOnly(t, providers, otherTenant, provider)
	pat := issueAgentCLIPAT(t, member, "member-admin", p.tenant, string(session.PermProvidersRead), string(session.PermProvidersWrite), string(session.PermChatUse))
	memberCtx := func() context.Context { return MachineContext(t.Context(), pat.GetRawToken(), p.tenant) }
	for _, id := range []string{provider, failing} {
		res, probeErr := providers.ProbeProvider(memberCtx(), &model.ProbeProviderRequest{ProviderId: id})
		if Must(t, res, probeErr).GetOk() != (id == provider) {
			t.Fatal("probe did not distinguish the healthy and failed endpoints")
		}
	}
	_, err := p.Owner.UpdateTenantMemberRole(p.ctx(t), &iamv1.UpdateTenantMemberRoleRequest{UserId: memberID, Role: string(iampub.RoleMember)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = providers.ProbeProvider(memberCtx(), &model.ProbeProviderRequest{ProviderId: provider})
	AssertCode(t, err, connect.CodePermissionDenied, "")
	get := &model.GetProviderRequest{ProviderId: provider}
	item, err := providers.GetProvider(memberCtx(), get)
	if Must(t, item, err).GetProvider().GetId() != provider {
		t.Fatal("role change removed member read access")
	}
	_, err = member.RevokePersonalAccessToken(BrowserContext(t.Context(), member), &iamv1.RevokePersonalAccessTokenRequest{TokenId: pat.GetToken().GetId()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = providers.GetProvider(memberCtx(), get)
	AssertCode(t, err, connect.CodeUnauthenticated, "auth.invalid_token")
}

func (p portalConversation) checkReadOnly(t *testing.T, providers llmrequestsv1connect.LlmProviderServiceClient, otherTenant, provider string) {
	t.Helper()
	read := issueAgentCLIPAT(t, p.Owner, "read-models", p.tenant, string(session.PermProvidersRead)).GetRawToken()
	readCtx := func() context.Context { return MachineContext(t.Context(), read, p.tenant) }
	get := &model.GetProviderRequest{ProviderId: provider}
	item, err := providers.GetProvider(readCtx(), get)
	if got := Must(t, item, err).GetProvider(); got.GetId() != provider || got.GetResponses().GetDefaultModel() != cliDefaultModel ||
		len(got.GetModels()) != 2 || got.GetModels()[1].GetId() != cliAltModel {
		t.Fatal("provider read lost the stored model catalog")
	}
	_, err = providers.GetProvider(readCtx(), &model.GetProviderRequest{ProviderId: llm.NewProviderID().String()})
	AssertCode(t, err, connect.CodeNotFound, llm.CodeProviderNotFound)
	_, err = providers.GetProvider(MachineContext(t.Context(), read, otherTenant), get)
	AssertCode(t, err, connect.CodePermissionDenied, "")
	probe := &model.ProbeProviderRequest{ProviderId: provider}
	_, err = providers.ProbeProvider(readCtx(), probe)
	AssertCode(t, err, connect.CodePermissionDenied, "")
	_, err = agentsessionv1connect.NewAgentObservationServiceClient(cliMachine(p.Owner)).ListConversations(readCtx(), &agent.ListConversationsRequest{})
	AssertCode(t, err, connect.CodePermissionDenied, "")

	global := issueAgentCLIPAT(t, p.Owner, "global-chat", "", string(session.PermChatUse))
	_, err = agentsessionv1connect.NewAgentObservationServiceClient(cliMachine(p.Owner)).ListConversations(
		MachineContext(t.Context(), global.GetRawToken(), otherTenant), &agent.ListConversationsRequest{})
	AssertCode(t, err, connect.CodePermissionDenied, "")
}

func (p portalConversation) checkAccess(t *testing.T, member Browser, page *agent.GetConversationResponse, msg, provider string) {
	t.Helper()
	query := &agent.GetConversationRequest{ConversationId: p.id, CheckMessageIds: []string{msg}}
	other := cliChat(member)
	_, err := other.GetConversation(BrowserTenantContext(t.Context(), member, p.tenant), query)
	AssertCode(t, err, connect.CodeNotFound, session.CodeSessionNotFound)
	_, err = other.SubmitControl(BrowserTenantContext(t.Context(), member, p.tenant), &agent.SubmitControlRequest{
		ConversationId: p.id, MessageId: uuid.NewV7().String(), ExpectedTurnClock: 1,
		Action: &agent.SubmitControlRequest_Progress{Progress: &agent.ChatProgress{Text: "hijack"}},
	})
	AssertCode(t, err, connect.CodeNotFound, session.CodeSessionNotFound)

	p.checkPortalObservation(t, page)
	rpc := cliMachine(p.Owner)
	p.checkChatPATDenied(t, rpc, query, msg)
	p.checkTenantKey(t, rpc, query, provider)
}

func (p portalConversation) checkPortalObservation(t *testing.T, page *agent.GetConversationResponse) {
	t.Helper()
	obs := agentsessionv1connect.NewAgentObservationServiceClient(rpckit.NewClient(p.Owner.Client, p.Owner.Origin.String()))
	state, err := obs.GetConversationState(p.ctx(t), &agent.GetConversationStateRequest{ConversationId: p.id})
	if !proto.Equal(Must(t, state, err).GetState(), page.GetState()) {
		t.Fatal("interactive observation and chat states differ")
	}
	usage, err := obs.GetConversationUsage(p.ctx(t), &agent.GetConversationUsageRequest{ConversationId: p.id})
	if Must(t, usage, err).GetTotalTokens() != p.stub.reply.InputTokens+p.stub.reply.OutputTokens || usage.GetRequestCount() != 1 {
		t.Fatal("unexpected opening usage")
	}
	history, err := obs.GetConversationHistory(p.ctx(t), &agent.GetConversationHistoryRequest{Range: &agent.ConversationRange{ConversationId: p.id}})
	var messages []*agent.ChatItem
	for _, item := range Must(t, history, err).GetItems() {
		if message := item.GetMessage(); message != nil {
			messages = append(messages, message)
		}
	}
	if !slices.EqualFunc(messages, page.GetItems(), func(a, b *agent.ChatItem) bool { return proto.Equal(a, b) }) {
		t.Fatal("interactive observation and chat histories differ")
	}
}

func (p portalConversation) checkChatPATDenied(t *testing.T, rpc *connect.Client, query *agent.GetConversationRequest, msg string) {
	t.Helper()
	chat := agentsessionv1connect.NewAgentChatServiceClient(rpc)
	token := issueAgentCLIPAT(t, p.Owner, "chat-only", p.tenant, string(session.PermChatUse)).GetRawToken()
	ctx := func() context.Context { return MachineContext(t.Context(), token, p.tenant) }
	_, err := chat.GetConversation(ctx(), query)
	AssertCode(t, err, connect.CodePermissionDenied, "")
	_, err = chat.SubmitControl(ctx(), &agent.SubmitControlRequest{
		ConversationId: p.id, MessageId: uuid.NewV7().String(), ExpectedTurnClock: 1,
		Action: &agent.SubmitControlRequest_Progress{Progress: &agent.ChatProgress{Text: "unauthorized note"}},
	})
	AssertCode(t, err, connect.CodePermissionDenied, "")
	_, err = chat.StopTurn(ctx(), &agent.StopTurnRequest{ConversationId: p.id, MessageId: msg})
	AssertCode(t, err, connect.CodePermissionDenied, "")
	providers := llmrequestsv1connect.NewLlmProviderServiceClient(rpc)
	_, err = providers.ListProviders(ctx(), &model.ListProvidersRequest{})
	AssertCode(t, err, connect.CodePermissionDenied, "")
	p.checkPATObservationDenied(t, rpc, token)
	p.checkPATStreamsDenied(t, token, msg)
}

func (p portalConversation) checkPATObservationDenied(t *testing.T, rpc *connect.Client, token string) {
	t.Helper()
	obs := agentsessionv1connect.NewAgentObservationServiceClient(rpc)
	ctx := func() context.Context { return MachineContext(t.Context(), token, p.tenant) }
	_, err := obs.ListConversations(ctx(), &agent.ListConversationsRequest{})
	AssertCode(t, err, connect.CodePermissionDenied, "")
	_, err = obs.GetConversationState(ctx(), &agent.GetConversationStateRequest{ConversationId: p.id})
	AssertCode(t, err, connect.CodePermissionDenied, "")
	_, err = obs.GetConversationUsage(ctx(), &agent.GetConversationUsageRequest{ConversationId: p.id})
	AssertCode(t, err, connect.CodePermissionDenied, "")
	_, err = obs.GetConversationIndex(ctx(), &agent.GetConversationIndexRequest{ConversationId: p.id})
	AssertCode(t, err, connect.CodePermissionDenied, "")
	span := &agent.ConversationRange{ConversationId: p.id}
	_, err = obs.GetConversationHistory(ctx(), &agent.GetConversationHistoryRequest{Range: span})
	AssertCode(t, err, connect.CodePermissionDenied, "")
	_, err = obs.CountConversationHistory(ctx(), &agent.CountConversationHistoryRequest{Range: span})
	AssertCode(t, err, connect.CodePermissionDenied, "")
}

func (p portalConversation) checkTenantKey(t *testing.T, rpc *connect.Client, query *agent.GetConversationRequest, provider string) {
	t.Helper()
	key, err := p.Owner.CreateTenantAPIKey(p.ctx(t), &iamv1.CreateTenantAPIKeyRequest{
		Name: "cli-tenant-key", Scopes: []string{string(session.PermChatUse), string(session.PermProvidersRead)},
	})
	token := Must(t, key, err).GetRawKey()
	ctx := func() context.Context { return MachineContext(t.Context(), token, p.tenant) }
	// A tenant key with a chat scope has no user history.
	_, err = agentsessionv1connect.NewAgentChatServiceClient(rpc).GetConversation(ctx(), query)
	AssertCode(t, err, connect.CodePermissionDenied, "")
	_, err = agentsessionv1connect.NewAgentObservationServiceClient(rpc).ListConversations(ctx(), &agent.ListConversationsRequest{})
	AssertCode(t, err, connect.CodePermissionDenied, "")
	providers := llmrequestsv1connect.NewLlmProviderServiceClient(rpc)
	got, err := providers.GetProvider(ctx(), &model.GetProviderRequest{ProviderId: provider})
	if Must(t, got, err).GetProvider().GetId() != provider {
		t.Fatal("tenant key could not read the provider")
	}
	_, err = providers.ProbeProvider(ctx(), &model.ProbeProviderRequest{ProviderId: provider})
	AssertCode(t, err, connect.CodePermissionDenied, "")
}

func (p portalConversation) checkPATStreamsDenied(t *testing.T, token, msgID string) {
	t.Helper()
	connector, tenantID, convID := p.Connector, p.tenant, p.id
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	streams := agentsessionv1connect.NewAgentStreamServiceClient(rpckit.NewClient(connector.Client(), connector.URL))
	turn, err := streams.WatchTurn(MachineContext(ctx, token, tenantID), &agent.WatchTurnRequest{ConversationId: convID, MessageId: msgID})
	if err == nil {
		defer func() { _ = turn.Close() }()
		_, err = turn.Receive()
	}
	AssertCode(t, err, connect.CodePermissionDenied, "")
	stream, err := streams.Observe(MachineContext(ctx, token, tenantID), &agent.ObserveRequest{ConversationId: convID})
	if err == nil {
		defer func() { _ = stream.Close() }()
		_, err = stream.Receive()
	}
	AssertCode(t, err, connect.CodePermissionDenied, "")
}

func (p portalConversation) checkProgress(t *testing.T, opening string, before *agent.ConversationState) {
	t.Helper()
	hits := p.stub.Hits()
	note := p.submit(t, &agent.SubmitControlRequest{Action: &agent.SubmitControlRequest_Progress{Progress: &agent.ChatProgress{Text: cliPortalNote}}})
	browser := NewBrowser(t, p.Connector)
	browser.Client.Jar = p.Owner.Cookies
	streams := agentsessionv1connect.NewAgentStreamServiceClient(rpckit.NewClient(browser.Client, p.Connector.URL))
	turn, err := streams.WatchTurn(BrowserTenantContext(t.Context(), browser, p.tenant), &agent.WatchTurnRequest{ConversationId: p.id, MessageId: note})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = turn.Close() }()
	result, err := turn.Receive()
	if err != nil || result.GetControlApplied() == nil {
		t.Fatalf("portal progress did not settle independently: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := streams.Observe(BrowserTenantContext(ctx, browser, p.tenant), &agent.ObserveRequest{ConversationId: p.id})
	if err != nil {
		t.Fatal(err)
	}
	frame, err := stream.Receive()
	cancel()
	_ = stream.Close()
	state := frame.GetState()
	if err != nil || state.GetTurnOpen() || state.GetTurnClock() != before.GetTurnClock() ||
		state.GetHeadCommitIndex() <= before.GetHeadCommitIndex() || state.GetOutcome() != agent.ChatOutcome_CHAT_OUTCOME_SUCCESS || hits != p.stub.Hits() {
		t.Fatal("idle progress must advance only the history, not the turn or inference")
	}
	p.checkNote(t, opening, note, state.GetRevertClock())
}

func (p portalConversation) checkNote(t *testing.T, opening, note string, revision int64) {
	t.Helper()
	page := p.page(t, opening, note)
	items := page.GetItems()
	if !slices.Equal(page.GetRecordedMessageIds(), []string{opening}) || len(items) == 0 || items[len(items)-1].GetWork().GetProgressCount() != 1 {
		t.Fatal("progress was lost or recorded as user input")
	}
	group := items[len(items)-1].GetWork()
	req := &agent.GetChatWorkRequest{ConversationId: p.id, ExpectedRevertClock: revision, First: group.GetFirst(), Last: group.GetLast()}
	work, err := p.chat.GetChatWork(p.ctx(t), req)
	if len(Must(t, work, err).GetItems()) != 1 || work.GetItems()[0].GetProgress() != cliPortalNote {
		t.Fatal("portal could not expand its progress note")
	}
	token := issueAgentCLIPAT(t, p.Owner, "read-work", p.tenant, string(session.PermChatUse)).GetRawToken()
	_, err = agentsessionv1connect.NewAgentChatServiceClient(cliMachine(p.Owner)).GetChatWork(MachineContext(t.Context(), token, p.tenant), req)
	AssertCode(t, err, connect.CodePermissionDenied, "")
}

func (p portalConversation) checkControls(t *testing.T) {
	t.Helper()
	control := func(req *agent.SubmitControlRequest) {
		t.Helper()
		result, err := p.settle(t, p.submit(t, req))
		if err != nil || result.CompletedTurnClock != nil || p.page(t).GetState().GetTurnOpen() {
			t.Fatalf("control did not settle independently: %v", err)
		}
	}
	run := func(req *agent.SubmitControlRequest) {
		t.Helper()
		hits := p.stub.Hits()
		id := p.submit(t, req)
		p.requireTurn(t, id, req.GetExpectedTurnClock()+1)
		if hits >= p.stub.Hits() {
			t.Fatal("resumed turn did not reach the model")
		}
	}
	hits := p.stub.Hits()
	control(&agent.SubmitControlRequest{Action: &agent.SubmitControlRequest_Config{Config: &agent.ChatConfig{Resume: new(false), Model: cliAltModel}}})
	if p.page(t).GetState().GetSettings().GetModel() != cliAltModel || hits != p.stub.Hits() {
		t.Fatal("configuration change was lost or triggered inference")
	}
	run(&agent.SubmitControlRequest{Action: &agent.SubmitControlRequest_Config{Config: &agent.ChatConfig{Resume: new(true), Model: cliDefaultModel}}})
	control(&agent.SubmitControlRequest{Action: &agent.SubmitControlRequest_Compact{Compact: &agent.ChatCompact{Resume: new(false)}}})
	run(cliInput("turn before compact resume"))
	run(&agent.SubmitControlRequest{Action: &agent.SubmitControlRequest_Compact{Compact: &agent.ChatCompact{Resume: new(true)}}})
	run(&agent.SubmitControlRequest{Action: &agent.SubmitControlRequest_Resume{Resume: &agent.ChatResume{}}})
}

func (p portalConversation) checkStop(t *testing.T) {
	t.Helper()
	gate := p.stub.ArmHold()
	defer gate.Unlock()
	req := cliInput("cancel me")
	msg := p.submit(t, req)
	gate.WaitStarted(t)
	_, err := p.chat.StopTurn(p.ctx(t), &agent.StopTurnRequest{ConversationId: p.id, MessageId: msg})
	if err != nil {
		t.Fatal(err)
	}
	result, err := p.settle(t, msg)
	failure := apperrtest.RequireCode(t, err, apperr.CodeRPCCanceled)
	if result.CompletedTurnClock != nil || failure.Fields["settled_message_id"] != msg {
		t.Fatal("cancellation settled the wrong turn")
	}
	gate.waitCanceled(t)
	state := p.page(t).GetState()
	if state.GetTurnOpen() || state.GetTurnClock() != req.GetExpectedTurnClock()+1 || state.GetOutcome() != agent.ChatOutcome_CHAT_OUTCOME_CANCELLED {
		t.Fatal("session did not record cancellation")
	}
}

func (p portalConversation) interruptProbe(t *testing.T, provider string) {
	t.Helper()
	gate := p.stub.ArmHold()
	defer gate.Unlock()
	client := llmrequestsv1connect.NewLlmProviderServiceClient(rpckit.NewClient(p.Owner.Client, p.Owner.Origin.String()))
	ctx, cancel := context.WithTimeout(p.ctx(t), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := client.ProbeProvider(ctx, &model.ProbeProviderRequest{ProviderId: provider})
		done <- err
	}()
	gate.WaitStarted(t)
	cancel()
	AssertCode(t, <-done, connect.CodeCanceled, "")
	gate.waitCanceled(t)
}

func (p portalConversation) checkDrain(t *testing.T, provider string, drain func()) {
	t.Helper()
	for _, text := range []string{"survive probe cancellation", "survive drain"} {
		turn := p.stub.ArmHold()
		defer turn.Unlock()
		hits := p.stub.Hits()
		req := cliInput(text)
		msg := p.submit(t, req)
		turn.WaitStarted(t)
		state := p.page(t).GetState()
		if !state.GetTurnOpen() || state.GetActiveMessageId() != msg || state.GetOutcome() != 0 {
			t.Fatal("expected an active admitted turn")
		}
		clock := req.GetExpectedTurnClock() + 1
		calls := int64(1)
		if text == "survive drain" {
			drain()
			turn.Unlock()
		} else {
			calls++
			p.interruptProbe(t, provider)
			turn.Unlock()
			p.requireTurn(t, msg, clock)
		}
		p.requireTurnHistory(t, msg, text, clock)
		if p.stub.Hits()-hits != calls {
			t.Fatal("unexpected replay after disruption")
		}
	}
}

// Drain closes subscriptions but leaves the durable snapshot readable.
func (p portalConversation) requireTurnHistory(t *testing.T, msg, message string, clock int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(authctxtest.WithCustomer(t.Context(), p.ActorID, p.TenantID, session.PermChatUse), 30*time.Second)
	defer cancel()
	obs, err := p.Operator.Observer(ctx, p.TenantID, p.ActorID)
	if err != nil {
		t.Fatal(err)
	}
	Eventually(t, "admitted turn completes after disruption", func() bool {
		state, stateErr := obs.State(ctx, p.id)
		return stateErr == nil && !state.TurnOpen && state.TurnClock == clock && state.Outcome == op.OutcomeSuccess
	})
	page, err := p.Operator.GetConversation(ctx, p.TenantID, p.ActorID, op.ConversationRequest{ConversationID: p.id})
	if err != nil || page.State.TurnOpen || page.State.TurnClock != clock || page.State.Outcome != op.OutcomeSuccess {
		t.Fatalf("expected durable successful turn %d: %v", clock, err)
	}
	n := len(page.Items)
	if n < 3 || page.Items[n-3].Content != (op.UserMessage{MessageID: msg, Text: message}) ||
		page.Items[n-2].Content != op.FinalText("PART1 PART2") || page.Items[n-1].Content != op.OutcomeSuccess {
		t.Fatal("unexpected durable turn history")
	}
}
