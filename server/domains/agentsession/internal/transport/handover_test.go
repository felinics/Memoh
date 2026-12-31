package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type chatOperator struct {
	op.Service
	submitted   op.Submission
	admission   op.Admission
	submitErr   error
	events      []op.Event
	settlement  op.Settlement
	watchErr    error
	page        op.Conversation
	workPage    op.WorkPage
	directory   op.ConversationPage
	stoppedMsg  string
	stoppedTgt  *op.TurnTarget
	stoppedFail *string
	stopErr     error
}

type chatObserver struct {
	op.Observer
	view      op.Observation
	directory op.ConversationPage
}

func (s *chatOperator) SubmitControl(_ context.Context, req op.Submission) (op.Admission, error) {
	s.submitted = req
	return s.admission, s.submitErr
}

func (s *chatOperator) WatchTurn(ctx context.Context, tenant, actor uuid.UUID, conversation, message, after string, emit func(op.Event) error) (op.Settlement, error) {
	ac, _ := authctx.FromContext(ctx)
	if tenant != ac.TenantID || actor != ac.ActorID || conversation != s.admission.ConversationID || message != s.admission.MessageID || after != "10-2" {
		return op.Settlement{}, errors.New("incorrect watch scope or cursor")
	}
	for _, event := range s.events {
		if err := emit(event); err != nil {
			return op.Settlement{}, err
		}
	}
	return s.settlement, s.watchErr
}

func (s *chatOperator) StopTurn(ctx context.Context, tenant, actor uuid.UUID, conversation, message string, failure *string) error {
	ac, _ := authctx.FromContext(ctx)
	if tenant != ac.TenantID || actor != ac.ActorID || conversation != s.admission.ConversationID {
		return errors.New("incorrect stop scope or conversation")
	}
	s.stoppedMsg = message
	s.stoppedFail = failure
	return s.stopErr
}

func (s *chatOperator) StopTurnTarget(_ context.Context, _, _ uuid.UUID, _ string, target op.TurnTarget, failure *string) error {
	s.stoppedTgt = &target
	s.stoppedFail = failure
	return s.stopErr
}

func (s *chatOperator) GetConversation(context.Context, uuid.UUID, uuid.UUID, op.ConversationRequest) (op.Conversation, error) {
	return s.page, nil
}

func (s *chatOperator) GetChatWork(context.Context, uuid.UUID, uuid.UUID, op.WorkRequest) (op.WorkPage, error) {
	return s.workPage, nil
}

func (s *chatOperator) Observer(context.Context, uuid.UUID, uuid.UUID) (op.Observer, error) {
	return &chatObserver{view: s.page.State, directory: s.directory}, nil
}

func (s *chatOperator) SpawnSubagent(context.Context, uuid.UUID, uuid.UUID, op.SpawnSubagentRequest) (op.SpawnSubagentResponse, error) {
	return op.SpawnSubagentResponse{}, nil
}

func (o *chatObserver) ListConversations(context.Context, int32, string) (op.ConversationPage, error) {
	return o.directory, nil
}

func (o *chatObserver) ListConversationsFiltered(context.Context, int32, string, bool) (op.ConversationPage, error) {
	return o.directory, nil
}

func (o *chatObserver) ListConversationsByParent(context.Context, int32, string, bool, string) (op.ConversationPage, error) {
	return o.directory, nil
}

func (o *chatObserver) State(context.Context, string) (op.Observation, error) {
	return o.view, nil
}

func (o *chatObserver) Observe(_ context.Context, _ string, emit func(op.Observation) error) error {
	if err := emit(o.view); err != nil {
		return err
	}
	next := o.view
	next.CanAppend, next.Pending = false, nil
	return emit(next)
}

func TestSubmitControlAdmitsChatInput(t *testing.T) {
	t.Parallel()
	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermChatUse)
	svc := &chatOperator{admission: op.Admission{ConversationID: uuid.NewV7().String(), SessionID: public.NewSessionID().String(), MessageID: uuid.NewV7().String()}}
	id := llm.NewProviderID()
	workspaceID := workspace.NewWorkspaceID().String()
	input := &agentsessionv1.ChatInput{
		Text: "first", ProviderId: id.String(), RequireAcp: true, Model: "selected", ReasoningEffort: new("high"), ServiceTier: new("priority"),
		WorkspaceId: &workspaceID, WorkingDirectory: new("./project"),
	}
	req := &agentsessionv1.SubmitControlRequest{
		ConversationId: uuid.NewV7().String(), MessageId: uuid.NewV7().String(),
		Action: &agentsessionv1.SubmitControlRequest_Input{Input: input},
	}
	h := NewChatHandler(svc)
	ctx := authctx.WithContext(t.Context(), ac)
	resp, err := h.SubmitControl(ctx, req)
	if err != nil || resp.GetConversationId() != svc.admission.ConversationID || resp.GetMessageId() != svc.admission.MessageID ||
		resp.GetSessionId() != svc.admission.SessionID {
		t.Fatalf("admission: %v, %v", resp, err)
	}
	got := svc.submitted
	if got.TenantID != ac.TenantID || got.ActorID != ac.ActorID || got.ConversationID != req.GetConversationId() || got.MessageID != req.GetMessageId() || got.ExpectedTurnClock != 0 {
		t.Fatalf("submission: %+v", got)
	}
	cmd, ok := got.Action.(*op.InputCommand)
	if !ok || cmd.Text != "first" || cmd.ProviderID != id || !cmd.RequireACP || cmd.Model != "selected" ||
		cmd.ReasoningEffort == nil || *cmd.ReasoningEffort != llm.ReasoningEffortHigh ||
		cmd.ServiceTier == nil || *cmd.ServiceTier != llm.ServiceTierPriority {
		t.Fatalf("initial input: %+v", got.Action)
	}
	if cmd.WorkspaceID == nil || *cmd.WorkspaceID != workspaceID || cmd.WorkingDirectory == nil || *cmd.WorkingDirectory != "./project" {
		t.Fatalf("workspace selection lost: %+v", cmd)
	}
	req.ExpectedTurnClock = 4
	req.MessageId = uuid.NewV7().String()
	req.Action = &agentsessionv1.SubmitControlRequest_Input{Input: &agentsessionv1.ChatInput{Text: "follow-up"}}
	_, err = h.SubmitControl(ctx, req)
	cmd, ok = svc.submitted.Action.(*op.InputCommand)
	if err != nil || !ok || svc.submitted.ExpectedTurnClock != 4 || !reflect.DeepEqual(*cmd, op.InputCommand{Text: "follow-up"}) {
		t.Fatalf("follow-up: %+v, %v", svc.submitted, err)
	}
}

func TestSubmitControlFailureKeepsOnlyConfirmedAdmission(t *testing.T) {
	t.Parallel()
	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermChatUse)
	req := &agentsessionv1.SubmitControlRequest{
		ConversationId: uuid.NewV7().String(), MessageId: uuid.NewV7().String(),
		Action: &agentsessionv1.SubmitControlRequest_Input{Input: &agentsessionv1.ChatInput{Text: "follow-up"}},
	}
	admitted := op.Admission{ConversationID: req.GetConversationId(), MessageID: req.GetMessageId()}
	timeout := apperr.Wrap(context.DeadlineExceeded, apperr.KindTimeout, public.CodeWakeupEnqueueFailed, "wakeup timeout")
	insert := apperr.Wrap(errors.New("insert failed"), apperr.KindInternal, public.CodeWakeupEnqueueFailed, "failed to enqueue session wakeup")
	for _, tc := range []struct {
		admission op.Admission
		failure   error
		code      connect.Code
		status    int32
	}{
		{op.Admission{}, timeout, connect.CodeDeadlineExceeded, http.StatusGatewayTimeout},
		{admitted, timeout, connect.CodeDeadlineExceeded, http.StatusGatewayTimeout},
		{admitted, insert, connect.CodeInternal, http.StatusInternalServerError},
	} {
		svc := &chatOperator{admission: tc.admission, submitErr: tc.failure}
		srv := rpckittest.NewEdgeServer(t, NewChatHandler(svc).RegisterBusiness, rpckittest.WithStaticAuth(ac))
		client := agentsessionv1connect.NewAgentChatServiceClient(srv.ConnectClient())
		_, err := client.SubmitControl(t.Context(), req)
		detail, ok := rpckit.ExtractErrorDetail(err)
		if !ok || detail.GetCode() != public.CodeWakeupEnqueueFailed || connect.CodeOf(err) != tc.code || detail.GetHttpStatus() != tc.status {
			t.Fatalf("dispatch error changed: %v, %v", err, detail)
		}
		meta := detail.GetMetadata()
		if meta["admitted_conversation_id"] != tc.admission.ConversationID || meta["admitted_message_id"] != tc.admission.MessageID || meta["settled_message_id"] != "" {
			t.Fatalf("wrong receipt for %+v: %v", tc.admission, meta)
		}
	}
}

func TestChatCommandRequiresActionAndValidProvider(t *testing.T) {
	t.Parallel()
	req := &agentsessionv1.SubmitControlRequest{}
	_, err := chatCommand(req)
	_ = apperrtest.RequireViolation(t, err, "action", apperr.ViolationRequired)
	req.Action = &agentsessionv1.SubmitControlRequest_Input{}
	_, err = chatCommand(req)
	_ = apperrtest.RequireViolation(t, err, "action", apperr.ViolationRequired)
	req.Action = &agentsessionv1.SubmitControlRequest_Input{Input: &agentsessionv1.ChatInput{ProviderId: "invalid"}}
	_, err = chatCommand(req)
	_ = apperrtest.RequireViolation(t, err, fieldProviderID, apperr.ViolationInvalidFormat)
}

func TestChatCommandPreservesIntent(t *testing.T) {
	t.Parallel()
	id := llm.NewProviderID()
	cfg := &agentsessionv1.ChatConfig{
		ProviderId: id.String(), ServiceTier: new("default"), ReasoningEffort: new("high"),
	}
	req := &agentsessionv1.SubmitControlRequest{Action: &agentsessionv1.SubmitControlRequest_Config{Config: cfg}}
	for _, resume := range []*bool{nil, new(false), new(true)} {
		cfg.Resume = resume
		cmd, err := chatCommand(req)
		config, ok := cmd.(*op.ConfigCommand)
		if err != nil || !ok || !reflect.DeepEqual(config.Resume, resume) || config.ProviderID != id || config.ReasoningEffort != llm.ReasoningEffortHigh ||
			config.ServiceTier == nil || *config.ServiceTier != llm.ServiceTierDefault {
			t.Fatalf("config: %+v, %v", cmd, err)
		}
	}
	cfg.ProviderId = "invalid"
	_, err := chatCommand(req)
	_ = apperrtest.RequireViolation(t, err, fieldProviderID, apperr.ViolationInvalidFormat)
	req.Action = &agentsessionv1.SubmitControlRequest_Config{}
	_, err = chatCommand(req)
	_ = apperrtest.RequireViolation(t, err, "action", apperr.ViolationRequired)

	compact := &agentsessionv1.ChatCompact{}
	req.Action = &agentsessionv1.SubmitControlRequest_Compact{Compact: compact}
	for _, resume := range []*bool{nil, new(false), new(true)} {
		compact.Resume = resume
		cmd, compactErr := chatCommand(req)
		if c, ok := cmd.(*op.CompactCommand); compactErr != nil || !ok || !reflect.DeepEqual(c.Resume, resume) {
			t.Fatalf("compact: %+v, %v", cmd, compactErr)
		}
	}
	req.Action = &agentsessionv1.SubmitControlRequest_Compact{}
	_, err = chatCommand(req)
	_ = apperrtest.RequireViolation(t, err, "action", apperr.ViolationRequired)
}

func TestWatchTurnSettlement(t *testing.T) {
	t.Parallel()
	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermChatUse)
	for _, tc := range []struct {
		name   string
		clock  *int64
		events []op.Event
		want   []*agentsessionv1.WatchTurnResponse
		err    error
		code   connect.Code
	}{
		{
			name: "standalone control",
			want: []*agentsessionv1.WatchTurnResponse{
				{Event: &agentsessionv1.WatchTurnResponse_ControlApplied{ControlApplied: &agentsessionv1.ControlApplied{}}},
			},
		},
		{
			name: "closed turn", clock: new(int64(4)),
			events: []op.Event{
				{RequestIndex: 2, Offset: "10-2a", Content: op.ReasoningDelta{RequestBaseCommitIndex: 7, OutputIndex: 0, Text: "plan"}},
				{RequestIndex: 2, Offset: "10-3", Content: op.TextDelta{RequestBaseCommitIndex: 7, OutputIndex: 1, Text: "preview"}},
				{RequestIndex: 2, Offset: "10-4", CommitIndex: 8, Content: op.RequestCommitted{}},
				{RequestIndex: 2, Offset: "10-5", CommitIndex: 9, Content: op.Tool{InstanceID: "call", Name: "tool"}},
			},
			want: []*agentsessionv1.WatchTurnResponse{
				{RequestIndex: 2, Offset: "10-2a", RequestBaseCommitIndex: 7, OutputIndex: 0, Event: &agentsessionv1.WatchTurnResponse_ReasoningDelta{ReasoningDelta: "plan"}},
				{RequestIndex: 2, Offset: "10-3", RequestBaseCommitIndex: 7, OutputIndex: 1, Event: &agentsessionv1.WatchTurnResponse_TextDelta{TextDelta: "preview"}},
				{RequestIndex: 2, Offset: "10-4", Event: &agentsessionv1.WatchTurnResponse_RequestCommitIndex{RequestCommitIndex: 8}},
				{RequestIndex: 2, Offset: "10-5", ToolCommitIndex: 9, Event: &agentsessionv1.WatchTurnResponse_Tool{Tool: &agentsessionv1.ChatTool{InstanceId: "call", Name: "tool"}}},
				{Event: &agentsessionv1.WatchTurnResponse_CompletedTurnClock{CompletedTurnClock: 4}},
			},
		},
		{
			name:   "notice before failure",
			events: []op.Event{{Content: op.FailureNotice("failed")}},
			want:   []*agentsessionv1.WatchTurnResponse{{Event: &agentsessionv1.WatchTurnResponse_FailureNotice{FailureNotice: "failed"}}},
			err:    apperr.New(apperr.KindResourceExhausted, public.CodeRequestLimit, "request limit"), code: connect.CodeResourceExhausted,
		},
		{name: "unknown result", err: apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "expired"), code: connect.CodeNotFound},
		{name: "unknown event", events: []op.Event{{}}, code: connect.CodeInternal},
		{name: "zero clock", clock: new(int64), code: connect.CodeInternal},
		{name: "negative clock", clock: new(int64(-1)), code: connect.CodeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &chatOperator{
				admission: op.Admission{ConversationID: uuid.NewV7().String(), MessageID: uuid.NewV7().String()},
				events:    tc.events, settlement: op.Settlement{CompletedTurnClock: tc.clock}, watchErr: tc.err,
			}
			srv := rpckittest.NewEdgeServer(t, NewChatHandler(svc).RegisterStreams, rpckittest.WithStaticAuth(ac))
			client := agentsessionv1connect.NewAgentStreamServiceClient(srv.ConnectClient())
			ctx, info := connect.NewClientContext(t.Context())
			stream, err := client.WatchTurn(ctx, &agentsessionv1.WatchTurnRequest{
				ConversationId: svc.admission.ConversationID, MessageId: svc.admission.MessageID, AfterOffset: "10-2",
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stream.Close() }()
			for i, want := range tc.want {
				if got, recvErr := stream.Receive(); recvErr != nil || !proto.Equal(got, want) {
					t.Fatalf("event %d: got %v, %v; want %v", i, got, recvErr, want)
				}
			}
			extra, err := stream.Receive()
			if got := info.ResponseHeader().Get("Cache-Control"); got != "no-store" {
				t.Errorf("WatchTurn Cache-Control = %q, want no-store", got)
			}
			if tc.code != 0 {
				rpckittest.RequireCode(t, err, tc.code, "")
			} else if !errors.Is(err, io.EOF) {
				t.Fatalf("unexpected event after settlement: %v, %v", extra, err)
			}
		})
	}
}

func TestConversationStateAcrossReads(t *testing.T) {
	t.Parallel()
	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermChatUse)
	conversation, active, pending := uuid.NewV7().String(), uuid.NewV7().String(), uuid.NewV7().String()
	id := llm.NewProviderID()
	view := op.Observation{
		ConversationID: conversation, Initialized: true, RevertClock: 2, HeadCommitIndex: 8,
		TurnClock: 3, TurnOpen: true, CanAppend: true, Phase: "streaming", ActiveMessageID: active,
		Pending: []op.UserMessage{{MessageID: pending, Text: "next"}},
		Tools:   []op.ObservedTool{{InstanceID: "call", Name: "tool"}},
		Settings: op.ObservedSettings{
			ProviderID: id, Model: "selected", Protocol: llm.ProtocolResponses,
			ReasoningEffort: llm.ReasoningEffortHigh, ThinkingBudgetTokens: 256, ServiceTier: llm.ServiceTierPriority,
		},
		LatestUsage: &op.ObservedUsage{InputTokens: new(int64)},
	}
	svc := &chatOperator{page: op.Conversation{State: view, Unchanged: true, RecordedMessageIDs: []string{active}}}
	h := NewChatHandler(svc)
	srv := rpckittest.NewEdgeServer(t, h.RegisterBusiness, rpckittest.WithStaticAuth(ac))
	connector := rpckittest.NewEdgeServer(t, h.RegisterStreams, rpckittest.WithStaticAuth(ac))
	client := srv.ConnectClient()
	chat := agentsessionv1connect.NewAgentChatServiceClient(client)
	observer := agentsessionv1connect.NewAgentObservationServiceClient(client)
	streams := agentsessionv1connect.NewAgentStreamServiceClient(connector.ConnectClient())
	page, err := chat.GetConversation(t.Context(), &agentsessionv1.GetConversationRequest{
		ConversationId: conversation, KnownHeadCommitIndex: new(int64(8)), ExpectedRevertClock: new(int64(2)), CheckMessageIds: []string{active, pending},
	})
	if err != nil || !page.GetUnchanged() || len(page.GetRecordedMessageIds()) != 1 || page.GetRecordedMessageIds()[0] != active {
		t.Fatalf("conditional read: %v, %v", page, err)
	}
	want := &agentsessionv1.ConversationState{
		ConversationId: conversation, Initialized: true, RevertClock: 2, HeadCommitIndex: 8, TurnClock: 3,
		TurnOpen: true, CanAppend: true, Phase: "streaming", ActiveMessageId: active,
		Pending:      []*agentsessionv1.ChatUserMessage{{MessageId: pending, Text: "next"}},
		PendingTools: []*agentsessionv1.ObservedTool{{InstanceId: "call", Name: "tool"}},
		Settings: &agentsessionv1.ObservedSettings{
			ProviderId: id.String(), Model: "selected", Protocol: string(llm.ProtocolResponses),
			ReasoningEffort: "high", ThinkingBudgetTokens: 256, ServiceTier: "priority",
		},
		LatestUsage: &agentsessionv1.ObservedUsage{InputTokens: new(int64)},
	}
	if !proto.Equal(page.GetState(), want) {
		t.Fatalf("history state: got %v, want %v", page.GetState(), want)
	}
	state, err := observer.GetConversationState(t.Context(), &agentsessionv1.GetConversationStateRequest{ConversationId: conversation})
	if err != nil || !proto.Equal(state.GetState(), want) {
		t.Fatalf("state: %v, %v", state, err)
	}
	ctx, info := connect.NewClientContext(t.Context())
	stream, err := streams.Observe(ctx, &agentsessionv1.ObserveRequest{ConversationId: conversation})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	frame, err := stream.Receive()
	if err != nil || !proto.Equal(frame.GetState(), want) {
		t.Fatalf("observation: %v, %v", frame, err)
	}
	if got := info.ResponseHeader().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Observe Cache-Control = %q, want no-store", got)
	}
	want.CanAppend, want.Pending = false, nil
	frame, err = stream.Receive()
	if err != nil || !proto.Equal(frame.GetState(), want) {
		t.Fatalf("replacement at the same head: %v, %v", frame, err)
	}
	if empty := toConversationState(op.Observation{}); empty.GetSettings() != nil || empty.GetLatestUsage() != nil {
		t.Fatalf("missing state fabricated settings or usage: %v", empty)
	}
}

func TestSubmitControlPreservesUserActions(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	user := authctxtest.WithCustomer(t.Context(), actor, tenant, public.PermChatUse)
	pat := authctxtest.WithMachine(t.Context(), actor, tenant, authctx.CredentialPAT, public.PermChatUse)
	provider := llm.NewProviderID()
	input := &agentsessionv1.ChatInput{
		Text: "  hello\n", ProviderId: provider.String(), Model: "initial", ReasoningEffort: new("high"), ServiceTier: new("priority"),
	}
	cfg := &agentsessionv1.ChatConfig{
		Model: "next", ThinkingBudgetTokens: new(int32(1024)), Resume: new(false), ServiceTier: new("default"),
	}
	for _, tc := range []struct {
		req  *agentsessionv1.SubmitControlRequest
		want op.Command
	}{
		{
			req: &agentsessionv1.SubmitControlRequest{Action: &agentsessionv1.SubmitControlRequest_Input{Input: input}},
			want: &op.InputCommand{
				Text: "  hello\n", ProviderID: provider, Model: "initial",
				ReasoningEffort: new(llm.ReasoningEffortHigh), ServiceTier: new(llm.ServiceTierPriority),
			},
		},
		{
			req:  &agentsessionv1.SubmitControlRequest{Action: &agentsessionv1.SubmitControlRequest_Progress{Progress: &agentsessionv1.ChatProgress{Text: "  note\n"}}},
			want: &op.ProgressCommand{Text: "  note\n"},
		},
		{
			req:  &agentsessionv1.SubmitControlRequest{Action: &agentsessionv1.SubmitControlRequest_Resume{Resume: &agentsessionv1.ChatResume{}}},
			want: &op.ResumeCommand{},
		},
		{
			req:  &agentsessionv1.SubmitControlRequest{Action: &agentsessionv1.SubmitControlRequest_Compact{Compact: &agentsessionv1.ChatCompact{Resume: new(true)}}},
			want: &op.CompactCommand{Resume: new(true)},
		},
		{
			req:  &agentsessionv1.SubmitControlRequest{Action: &agentsessionv1.SubmitControlRequest_Config{Config: cfg}},
			want: &op.ConfigCommand{Model: "next", ThinkingBudgetTokens: new(1024), ServiceTier: new(llm.ServiceTierDefault), Resume: new(false)},
		},
	} {
		req := tc.req
		req.ConversationId, req.MessageId = uuid.NewV7().String(), uuid.NewV7().String()
		if req.GetInput() == nil {
			req.ExpectedTurnClock = 7
		}
		want := op.Submission{
			TenantID: tenant, ActorID: actor, ConversationID: req.GetConversationId(), MessageID: req.GetMessageId(),
			ExpectedTurnClock: req.GetExpectedTurnClock(), Action: tc.want,
		}
		svc := &chatOperator{admission: op.Admission{ConversationID: want.ConversationID, MessageID: want.MessageID}}
		h := NewChatHandler(svc)
		unscopedPAT := authctxtest.WithMachine(t.Context(), actor, tenant, authctx.CredentialPAT, public.PermProvidersRead)
		_, err := h.SubmitControl(unscopedPAT, req)
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
		if svc.submitted.Action != nil {
			t.Fatalf("unscoped PAT %T reached the operator", tc.want)
		}
		for _, caller := range []context.Context{user, pat} {
			svc.submitted = op.Submission{}
			got, err := h.SubmitControl(caller, req)
			if err != nil || got.GetConversationId() != want.ConversationID || got.GetMessageId() != want.MessageID || !reflect.DeepEqual(svc.submitted, want) {
				t.Fatalf("%T: got %+v (%+v), receipt %v, error %v", tc.want, svc.submitted, svc.submitted.Action, got, err)
			}
		}
	}
}

func TestStopTurnEnforcesChatPermissionAcrossSessionAndPAT(t *testing.T) {
	t.Parallel()
	actor, tenant := uuid.NewV7(), uuid.NewV7()
	admission := op.Admission{ConversationID: uuid.NewV7().String(), MessageID: uuid.NewV7().String()}
	pat := authctxtest.Machine(actor, tenant, authctx.CredentialPAT, public.PermChatUse)
	patNoScope := authctxtest.Machine(actor, tenant, authctx.CredentialPAT, public.PermProvidersRead)
	machineTool := authctxtest.Machine(actor, tenant, authctx.CredentialMachine, public.PermChatUse)
	user := authctxtest.Customer(actor, tenant, public.PermChatUse)
	for _, tc := range []struct {
		ac       authctx.AuthContext
		failure  *string
		wantCode string
	}{
		{pat, nil, ""},
		{pat, new(""), ""},
		{pat, new("failed"), ""},
		{patNoScope, nil, authctx.CodeForbidden},
		{machineTool, nil, authctx.CodeCustomerOnly},
		{user, nil, ""},
		{user, new("failed"), ""},
	} {
		svc := &chatOperator{admission: admission}
		srv := rpckittest.NewEdgeServer(t, NewChatHandler(svc).RegisterBusiness, rpckittest.WithStaticAuth(tc.ac))
		client := agentsessionv1connect.NewAgentChatServiceClient(srv.ConnectClient())
		_, err := client.StopTurn(t.Context(), &agentsessionv1.StopTurnRequest{
			ConversationId: admission.ConversationID, MessageId: admission.MessageID, FailureMessage: tc.failure,
		})
		if tc.wantCode != "" {
			rpckittest.RequireCode(t, err, connect.CodePermissionDenied, tc.wantCode)
			if svc.stoppedMsg != "" {
				t.Fatal("unauthorized stop reached the operator")
			}
		} else if err != nil || svc.stoppedMsg != admission.MessageID || !reflect.DeepEqual(svc.stoppedFail, tc.failure) {
			t.Fatalf("%s stop: incorrect target or reason, error %v", tc.ac.CredentialKind, err)
		}
	}
}

func TestChatRPCRejectsUnscopedPATAndAllowsScopedPAT(t *testing.T) {
	t.Parallel()
	unscopedPAT := authctxtest.Machine(uuid.NewV7(), uuid.NewV7(), authctx.CredentialPAT, workspace.PermUse)
	svc := &chatOperator{}
	srv := rpckittest.NewEdgeServer(t, NewChatHandler(svc).RegisterBusiness, rpckittest.WithStaticAuth(unscopedPAT))
	client := agentsessionv1connect.NewAgentChatServiceClient(srv.ConnectClient())
	for _, input := range []*agentsessionv1.ChatInput{
		{},
		{WorkspaceId: new(workspace.NewWorkspaceID().String())},
		{WorkingDirectory: new(".")},
		{WorkspaceId: new(""), WorkingDirectory: new("")},
	} {
		input.Text, input.ProviderId = "start", llm.NewProviderID().String()
		_, err := client.SubmitControl(t.Context(), &agentsessionv1.SubmitControlRequest{
			ConversationId: uuid.NewV7().String(), MessageId: uuid.NewV7().String(),
			Action: &agentsessionv1.SubmitControlRequest_Input{Input: input},
		})
		rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	}
	if svc.submitted.Action != nil {
		t.Fatal("unscoped PAT input reached the operator")
	}

	scopedPAT := authctxtest.Machine(uuid.NewV7(), uuid.NewV7(), authctx.CredentialPAT, public.PermChatUse, workspace.PermUse)
	allowedSvc := &chatOperator{admission: op.Admission{ConversationID: uuid.NewV7().String(), MessageID: uuid.NewV7().String()}}
	allowedSrv := rpckittest.NewEdgeServer(t, NewChatHandler(allowedSvc).RegisterBusiness, rpckittest.WithStaticAuth(scopedPAT))
	allowedClient := agentsessionv1connect.NewAgentChatServiceClient(allowedSrv.ConnectClient())
	_, err := allowedClient.SubmitControl(t.Context(), &agentsessionv1.SubmitControlRequest{
		ConversationId: allowedSvc.admission.ConversationID, MessageId: allowedSvc.admission.MessageID,
		Action: &agentsessionv1.SubmitControlRequest_Input{Input: &agentsessionv1.ChatInput{Text: "start", ProviderId: llm.NewProviderID().String()}},
	})
	if err != nil {
		t.Fatalf("scoped PAT SubmitControl failed: %v", err)
	}
}

func TestConversationAndScheduleHandlersRejectUnscopedPAT(t *testing.T) {
	t.Parallel()
	ctx := authctxtest.WithMachine(t.Context(), uuid.NewV7(), uuid.NewV7(), authctx.CredentialPAT, public.PermProvidersRead)
	id := uuid.NewV7().String()
	svc := &chatOperator{admission: op.Admission{ConversationID: id}}
	h := NewChatHandler(svc)
	requireDenied := func(err error) {
		t.Helper()
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
	}
	_, err := h.GetConversation(ctx, &agentsessionv1.GetConversationRequest{ConversationId: id})
	requireDenied(err)
	_, err = h.GetChatWork(ctx, &agentsessionv1.GetChatWorkRequest{ConversationId: id})
	requireDenied(err)
	_, err = h.ListConversations(ctx, &agentsessionv1.ListConversationsRequest{})
	requireDenied(err)
	_, err = h.GetConversationState(ctx, &agentsessionv1.GetConversationStateRequest{ConversationId: id})
	requireDenied(err)
	_, err = h.GetConversationIndex(ctx, &agentsessionv1.GetConversationIndexRequest{ConversationId: id})
	requireDenied(err)
	span := &agentsessionv1.ConversationRange{ConversationId: id}
	_, err = h.GetConversationHistory(ctx, &agentsessionv1.GetConversationHistoryRequest{Range: span})
	requireDenied(err)
	_, err = h.CountConversationHistory(ctx, &agentsessionv1.CountConversationHistoryRequest{Range: span})
	requireDenied(err)
	_, err = h.GetConversationUsage(ctx, &agentsessionv1.GetConversationUsageRequest{ConversationId: id})
	requireDenied(err)
	requireDenied(h.WatchTurn(ctx, &agentsessionv1.WatchTurnRequest{ConversationId: id}, agentsessionv1connect.AgentStreamServiceWatchTurnServerStream{}))
	requireDenied(h.Observe(ctx, &agentsessionv1.ObserveRequest{ConversationId: id}, agentsessionv1connect.AgentStreamServiceObserveServerStream{}))

	schedules := NewScheduleHandler(nil)
	_, err = schedules.ListSchedules(ctx, &agentsessionv1.ListSchedulesRequest{})
	requireDenied(err)
	_, err = schedules.ChangeSchedule(ctx, &agentsessionv1.ChangeScheduleRequest{ConversationId: id})
	requireDenied(err)

	for _, failure := range []*string{nil, new("failed")} {
		_, err = h.StopTurn(ctx, &agentsessionv1.StopTurnRequest{
			ConversationId: id, MessageId: uuid.NewV7().String(), FailureMessage: failure,
		})
		requireDenied(err)
		_, err = h.StopTurn(ctx, &agentsessionv1.StopTurnRequest{
			ConversationId: id, TargetTurn: &agentsessionv1.SessionTurnTarget{TurnClock: 1}, FailureMessage: failure,
		})
		requireDenied(err)
	}
	if svc.stoppedMsg != "" || svc.stoppedTgt != nil {
		t.Fatal("PAT stop reached the operator")
	}
}

func TestSubmitAskResponseRequiresAuthorizedPrincipalAndRevision(t *testing.T) {
	t.Parallel()
	actor, tenant := uuid.NewV7(), uuid.NewV7()
	svc := &chatOperator{}
	h := NewChatHandler(svc)
	response := &agentsessionv1.SubmitAskResponse{AskId: 3, Answers: map[string]*agentsessionv1.QuestionAnswer{
		"choice": {Answers: []string{"A", "B"}, UserNote: new(" note ")},
		"other":  {Skipped: true},
	}}
	req := &agentsessionv1.SubmitControlRequest{
		ConversationId: uuid.NewV7().String(), MessageId: uuid.NewV7().String(), ExpectedTurnClock: 2,
		Action: &agentsessionv1.SubmitControlRequest_SubmitAskResponse{SubmitAskResponse: response},
	}
	for _, kind := range []authctx.CredentialKind{authctx.CredentialPAT, authctx.CredentialTenantAPIKey} {
		_, err := h.SubmitControl(authctxtest.WithMachine(t.Context(), actor, tenant, kind, public.PermProvidersRead), req)
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
	}
	_, err := h.SubmitControl(authctxtest.WithMachine(t.Context(), actor, tenant, authctx.CredentialMachine, public.PermChatUse), req)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeCustomerOnly)
	ctx := authctxtest.WithCustomer(t.Context(), actor, tenant, public.PermChatUse)
	_, err = h.SubmitControl(ctx, req)
	_ = apperrtest.RequireViolation(t, err, "expected_revert_clock", apperr.ViolationRequired)
	if svc.submitted.Action != nil {
		t.Fatal("unauthorized or unversioned response reached the operator")
	}
	response.ExpectedRevertClock = new(int64)
	want := op.Submission{
		ActorID: actor, TenantID: tenant, ConversationID: req.GetConversationId(), MessageID: req.GetMessageId(), ExpectedTurnClock: 2,
		Action: &op.AnswerCommand{AskID: 3, Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{
			"choice": {Answers: []string{"A", "B"}, UserNote: new(" note ")},
			"other":  {Skipped: true},
		}}},
	}
	if _, err = h.SubmitControl(ctx, req); err != nil || !reflect.DeepEqual(svc.submitted, want) {
		t.Fatalf("answer or caller identity changed: %v", err)
	}
}

func TestChatRequiresTenantUserAndEffectivePermission(t *testing.T) {
	t.Parallel()
	actor, tenant := uuid.NewV7(), uuid.NewV7()
	pat := authctxtest.Machine(actor, tenant, authctx.CredentialPAT, public.PermChatUse)
	noActor := authctxtest.Customer(actor, tenant, public.PermChatUse)
	noActorPAT := pat
	noActor.ActorID, noActorPAT.ActorID = uuid.Nil(), uuid.Nil()
	bare, suspendedPAT := pat, pat
	bare.CredentialKind = ""
	suspendedPAT.TenantSuspended, suspendedPAT.Permissions = true, nil
	suspended := authctxtest.Customer(actor, tenant)
	suspended.TenantSuspended = true
	for _, tc := range []struct {
		name string
		ac   authctx.AuthContext
		code string
	}{
		{"no actor", noActor, authctx.CodeCustomerOnly},
		{"no tenant", authctxtest.Customer(actor, uuid.Nil(), public.PermChatUse), authctx.CodeTenantRequired},
		{"no permission", authctxtest.Customer(actor, tenant, public.PermProvidersRead), authctx.CodeForbidden},
		{"suspended", suspended, authctx.CodeTenantSuspended},
		{"PAT no actor", noActorPAT, authctx.CodeCustomerOnly},
		{"PAT no tenant", authctxtest.Machine(actor, uuid.Nil(), authctx.CredentialPAT, public.PermChatUse), authctx.CodeTenantRequired},
		{"PAT no permission", authctxtest.Machine(actor, tenant, authctx.CredentialPAT, public.PermProvidersRead), authctx.CodeForbidden},
		{"PAT suspended", suspendedPAT, authctx.CodeTenantSuspended},
		{"unknown machine", bare, authctx.CodeCustomerOnly},
		{"machine", authctxtest.Machine(actor, tenant, authctx.CredentialMachine, public.PermChatUse), authctx.CodeCustomerOnly},
		{"tenant key no permission", authctxtest.Machine(actor, tenant, authctx.CredentialTenantAPIKey, public.PermProvidersRead), authctx.CodeForbidden},
		{"staff", authctxtest.Staff(actor, "", public.PermChatUse), authctx.CodeWrongPlane},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := authctx.WithContext(t.Context(), tc.ac)
			h := NewChatHandler(&chatOperator{})
			_, err := h.SubmitControl(ctx, &agentsessionv1.SubmitControlRequest{})
			_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, tc.code)
			_, err = h.GetConversationState(ctx, &agentsessionv1.GetConversationStateRequest{})
			_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, tc.code)
		})
	}
}

func TestStopTurnMutualExclusionAndTargetDispatch(t *testing.T) {
	t.Parallel()
	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermChatUse)
	ctx := authctx.WithContext(t.Context(), ac)
	convID := uuid.NewV7().String()

	svc := &chatOperator{}
	h := NewChatHandler(svc)

	_, err := h.StopTurn(ctx, &agentsessionv1.StopTurnRequest{ConversationId: convID})
	_ = apperrtest.RequireViolation(t, err, "message_id", apperr.ViolationRequired)

	_, err = h.StopTurn(ctx, &agentsessionv1.StopTurnRequest{
		ConversationId: convID,
		MessageId:      uuid.NewV7().String(),
		TargetTurn:     &agentsessionv1.SessionTurnTarget{RevertClock: 1, TurnClock: 2},
	})
	_ = apperrtest.RequireViolation(t, err, "target_turn", apperr.ViolationConflict)

	failMsg := "stop now"
	_, err = h.StopTurn(ctx, &agentsessionv1.StopTurnRequest{
		ConversationId: convID,
		TargetTurn:     &agentsessionv1.SessionTurnTarget{RevertClock: 3, TurnClock: 7},
		FailureMessage: &failMsg,
	})
	if err != nil {
		t.Fatalf("StopTurn(target_turn): %v", err)
	}
	if svc.stoppedTgt == nil || svc.stoppedTgt.RevertClock != 3 || svc.stoppedTgt.TurnClock != 7 || svc.stoppedFail == nil || *svc.stoppedFail != failMsg {
		t.Fatalf("StopTurnTarget received target=%+v failure=%v", svc.stoppedTgt, svc.stoppedFail)
	}
}

func TestTransportProjectsToolTimeoutAtAndDirectoryWaiting(t *testing.T) {
	t.Parallel()
	deadline := time.Date(2026, 12, 26, 4, 30, 0, 250000000, time.UTC)
	withDeadline := toChatTool(op.Tool{
		InstanceID:    "wait-1",
		Name:          "await_event",
		ArgumentsJSON: `{"message":"wait","timeout":60}`,
		TimeoutAt:     &deadline,
	})
	if !proto.Equal(withDeadline.GetTimeoutAt(), timestamppb.New(deadline)) {
		t.Fatalf("toChatTool TimeoutAt = %v, want %v", withDeadline.GetTimeoutAt(), timestamppb.New(deadline))
	}
	withoutDeadline := toChatTool(op.Tool{InstanceID: "tool-1", Name: "spawn_terminal"})
	if withoutDeadline.GetTimeoutAt() != nil {
		t.Fatalf("ordinary tool TimeoutAt = %v, want nil", withoutDeadline.GetTimeoutAt())
	}

	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermChatUse)
	now := time.Date(2026, 12, 26, 4, 0, 0, 0, time.UTC)
	svc := &chatOperator{
		directory: op.ConversationPage{
			Items: []op.ConversationSummary{
				{ConversationID: uuid.NewV7().String(), Preview: "waiting", CreatedAt: now, UpdatedAt: now, TurnClock: 2, TurnOpen: false, Waiting: true},
				{ConversationID: uuid.NewV7().String(), Preview: "running", CreatedAt: now, UpdatedAt: now, TurnClock: 3, TurnOpen: true, Waiting: false},
			},
		},
	}
	h := NewChatHandler(svc)
	resp, err := h.ListConversations(authctx.WithContext(t.Context(), ac), &agentsessionv1.ListConversationsRequest{PageSize: 10})
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}
	if len(resp.GetItems()) != 2 || !resp.GetItems()[0].GetWaiting() || resp.GetItems()[0].GetTurnOpen() ||
		resp.GetItems()[1].GetWaiting() || !resp.GetItems()[1].GetTurnOpen() {
		t.Fatalf("ListConversations waiting projection mismatch: %+v", resp.GetItems())
	}
}

func TestChatWorkAndReasoningMapping(t *testing.T) {
	t.Parallel()
	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermChatUse)
	first := &public.CommitPos{CommitIndex: 2, PartIndex: 0}
	last := &public.CommitPos{CommitIndex: 4, PartIndex: 1}
	svc := &chatOperator{
		page: op.Conversation{
			Items: []op.Item{{
				Pos: first,
				Content: op.WorkGroup{
					First: first, Last: last, ToolCount: 1, ProgressCount: 2, ReasoningCount: 3,
				},
			}},
		},
		workPage: op.WorkPage{
			Items: []op.Item{{
				Pos:     first,
				Content: op.ReasoningText("visible reasoning"),
			}},
		},
	}
	srv := rpckittest.NewEdgeServer(t, NewChatHandler(svc).RegisterBusiness, rpckittest.WithStaticAuth(ac))
	client := agentsessionv1connect.NewAgentChatServiceClient(srv.ConnectClient())

	conv, err := client.GetConversation(t.Context(), &agentsessionv1.GetConversationRequest{ConversationId: uuid.NewV7().String()})
	if err != nil || len(conv.GetItems()) != 1 {
		t.Fatalf("GetConversation: %v, %v", conv, err)
	}
	wantWork := &agentsessionv1.ChatWorkGroup{
		First: toChatPosition(first), Last: toChatPosition(last),
		ToolCount: 1, ProgressCount: 2, ReasoningCount: 3,
	}
	if !proto.Equal(conv.GetItems()[0].GetWork(), wantWork) {
		t.Fatalf("work group = %v, want %v", conv.GetItems()[0].GetWork(), wantWork)
	}

	work, err := client.GetChatWork(t.Context(), &agentsessionv1.GetChatWorkRequest{
		ConversationId: uuid.NewV7().String(), First: toChatPosition(first), Last: toChatPosition(last),
	})
	if err != nil || len(work.GetItems()) != 1 || work.GetItems()[0].GetReasoningText() != "visible reasoning" {
		t.Fatalf("GetChatWork: %v, %v", work, err)
	}
}
