package integration_test

import (
	"context"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination/paginationtest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

// The worker commits the opening input before Redis Ack. Hold the model
// response before the close seal so observers can still submit a follow-up.
type openingGate struct {
	db.TenantTransactor
	started                 atomic.Bool
	committed, ack, advance chan struct{}
	modelCalls              atomic.Int32
	lastRequest             atomic.Pointer[[]byte]
}

func openOperator(t *testing.T, ac authctx.AuthContext) (*agentsession.Module, *openingGate, func(), *op.InputCommand) {
	t.Helper()
	testDB, pools, _ := openTestEnv(t)
	cache := redistest.Connect(t).NewClient(t)
	cfg := agentsession.DefaultConfig()
	cfg.AllowInsecureCustomBaseURL = true
	wakeups := agentsession.DefaultWakeupConfig()
	wakeups.WakeupRiverSchema = "operator_jobs"
	ctx := t.Context()
	opts := wakeups.RiverMigrateOptions(app.IsolatedWorkerRiverMigrateOptions())
	if err := jobs.MigrateWithConfig(ctx, migrateConfigFor(testDB), opts); err != nil {
		t.Fatal(err)
	}
	gate := &openingGate{
		TenantTransactor: pools.Worker,
		committed:        make(chan struct{}),
		ack:              make(chan struct{}),
		advance:          make(chan struct{}),
	}
	upstream := newMockResponsesProbeServer(t, gate)
	module := func(pool *db.Pool, worker bool) *agentsession.Module {
		t.Helper()
		queue, err := jobs.NewEnqueuer(pool, jobs.WithSchema(wakeups.WakeupRiverSchema))
		if err != nil {
			t.Fatal(err)
		}
		deps := agentsession.Dependencies{
			Pool: pool, Redis: cache, Worker: worker, HTTPClient: upstream.Client(),
			WakeupConfig: wakeups, WakeupEnqueuer: queue,
			CursorSealer: paginationtest.NewSealer(),
		}
		if worker {
			deps.TenantTx = gate
		}
		return agentsession.New(cfg, deps)
	}
	api, worker := module(pools.App, false), module(pools.Worker, true)
	t.Cleanup(api.DrainObservers)
	river, err := jobs.NewWorkerClient(pools.Worker, worker.BuildWakeupRegistry(), worker.WakeupWorkerConfig(jobs.DefaultWorkerConfig()))
	if err != nil {
		t.Fatal(err)
	}
	// The lease owner gets no customer credentials from the API call.
	if err = worker.StartTurns(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worker.StopTurns(context.WithoutCancel(ctx)) })

	tenant := ac.TenantID
	member := authctx.WithContext(ctx, ac)
	input := llm.CreateProviderInput{
		TenantID: tenant, DisplayName: "Local gateway", AuthMode: llm.AuthModeNone,
		Config: llm.ResponsesConfig{BaseURL: upstream.URL + "/keyless", DefaultModel: "local"},
		Models: []llm.ModelSpec{{ID: "local", ContextWindow: new(int64(256000))}},
	}
	if _, err = api.Providers().CreateProvider(member, input); !hasErrCode(err, authctx.CodeForbidden) {
		t.Fatalf("member provider write: %v", err)
	}
	provider, err := api.Providers().CreateProvider(modelAdmin(ctx, tenant), input)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := api.Providers().ListModels(member, tenant, provider.ID)
	httpModels, ok := catalog.(llm.HTTPModelCatalog)
	if err != nil || !ok || len(httpModels.Models) != 1 || httpModels.Models[0].ID != "local" {
		t.Fatalf("member model catalog: %+v, %v", catalog, err)
	}
	start := func() {
		t.Helper()
		if err := river.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = river.Stop(context.WithoutCancel(ctx)) })
	}
	return api, gate, start, &op.InputCommand{ProviderID: provider.ID, Model: httpModels.Models[0].ID, Text: "ping"}
}

func TestOperatorRunsTurnWithoutProviderWrite(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	ac := authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead)
	api, gate, start, prompt := openOperator(t, ac)
	chat := api.Operator()
	req := op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: uuid.NewV7().String(), MessageID: uuid.NewV7().String(),
		Action: prompt,
	}
	run, cancel := context.WithTimeout(authctx.WithContext(t.Context(), ac), 15*time.Second)
	defer cancel()
	// Admission does not need a subscriber or a running consumer.
	admitted, err := chat.SubmitControl(run, req)
	if err != nil || admitted.ConversationID != req.ConversationID || admitted.MessageID != req.MessageID {
		t.Fatalf("input admission: %+v, %v", admitted, err)
	}
	noteID := uuid.NewV7().String()
	query := op.ConversationRequest{ConversationID: admitted.ConversationID, CheckMessageIDs: []string{admitted.MessageID, noteID}}
	message := op.UserMessage{MessageID: admitted.MessageID, Text: prompt.Text}
	queued, err := chat.GetConversation(run, tenant, actor, query)
	if err != nil || queued.State.Initialized || !queued.State.TurnOpen || queued.State.CanAppend ||
		!reflect.DeepEqual(queued.State.Pending, []op.UserMessage{message}) || len(queued.RecordedMessageIDs) != 0 {
		t.Fatalf("queued input: %+v, %v", queued, err)
	}
	start()
	observer, err := chat.Observer(run, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}
	gate.checkAck(run, t, chat, observer, req, query)

	var preview, offset string
	turn, err := chat.WatchTurn(run, tenant, actor, admitted.ConversationID, admitted.MessageID, "", func(event op.Event) error {
		if event.Offset != "" {
			offset = event.Offset
		}
		if delta, ok := event.Content.(op.TextDelta); ok {
			preview += delta.Text
		}
		return nil
	})
	if err != nil || preview != "OK" || offset == "" || turn.CompletedTurnClock == nil || *turn.CompletedTurnClock <= 0 {
		t.Fatalf("watch input: preview=%q offset=%q settlement=%+v err=%v", preview, offset, turn, err)
	}
	// The gateway emits a preview but no final text item. Only the input and outcome are durable.
	page, err := chat.GetConversation(run, tenant, actor, query)
	if err != nil || page.State.TurnOpen || page.State.CanAppend || page.State.TurnClock != *turn.CompletedTurnClock ||
		page.State.Settings.ProviderID != prompt.ProviderID || page.State.Settings.Model != prompt.Model ||
		len(page.Items) != 2 || !reflect.DeepEqual(page.Items[0].Content, message) || page.Items[1].Content != op.OutcomeSuccess {
		t.Fatalf("closed conversation: %+v, %v", page, err)
	}

	// An identical note has its own settlement, not a user receipt or another model response.
	note := op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: admitted.ConversationID, MessageID: noteID,
		ExpectedTurnClock: page.State.TurnClock, Action: &op.ProgressCommand{Text: prompt.Text},
	}
	control, err := chat.SubmitControl(run, note)
	if err != nil || control.ConversationID != note.ConversationID || control.MessageID != noteID {
		t.Fatalf("progress admission: %+v, %v", control, err)
	}
	noOutput := func(event op.Event) error {
		t.Errorf("unexpected output: %+v", event)
		return nil
	}
	result, err := chat.WatchTurn(run, tenant, actor, control.ConversationID, control.MessageID, "", noOutput)
	if err != nil || result.CompletedTurnClock != nil {
		t.Fatalf("watch progress: %+v, %v", result, err)
	}
	// Reconnecting at the last offset still settles the original input, not the latest command.
	replay, err := chat.WatchTurn(run, tenant, actor, admitted.ConversationID, admitted.MessageID, offset, noOutput)
	if err != nil || replay.CompletedTurnClock == nil || *replay.CompletedTurnClock != *turn.CompletedTurnClock {
		t.Fatalf("rewatch input: %+v, %v", replay, err)
	}
	updated, err := chat.GetConversation(run, tenant, actor, query)
	if err != nil || updated.State.TurnOpen || !slices.Equal(updated.RecordedMessageIDs, []string{admitted.MessageID}) {
		t.Fatalf("user receipts after progress: %+v, %v", updated, err)
	}
	history, err := observer.History(run, op.HistoryRange{ConversationID: control.ConversationID, After: page.State.HeadCommitIndex}, false, 10)
	if err != nil || history.Next != nil || len(history.Items) != 1 || history.Items[0].Message == nil || history.Items[0].Message.Content != op.Progress(prompt.Text) {
		t.Fatalf("standalone progress: %+v, %v", history, err)
	}

	// A lost acknowledgement must not turn a repeat submission into another
	// checkpoint. A distinct command with no new work gets its own rejection.
	compact := op.Submission{TenantID: tenant, ActorID: actor, ConversationID: req.ConversationID, MessageID: uuid.NewV7().String(), ExpectedTurnClock: updated.State.TurnClock, Action: &op.CompactCommand{Resume: new(false)}}
	for range 2 {
		receipt, submitErr := chat.SubmitControl(run, compact)
		if submitErr != nil || receipt.MessageID != compact.MessageID {
			t.Fatalf("compact admission: %+v, %v", receipt, submitErr)
		}
		if _, watchErr := chat.WatchTurn(run, tenant, actor, req.ConversationID, compact.MessageID, "", noOutput); watchErr != nil {
			t.Fatalf("compact receipt: %v", watchErr)
		}
	}
	closed, err := chat.GetConversation(run, tenant, actor, query)
	if err != nil || closed.State.TurnOpen || closed.State.HeadCommitIndex != updated.State.HeadCommitIndex+1 || !slices.Equal(closed.RecordedMessageIDs, []string{admitted.MessageID}) {
		t.Fatalf("expected exactly one compact group: %+v, %v", closed.State, err)
	}
	compact.MessageID = uuid.NewV7().String()
	compact.ExpectedTurnClock = closed.State.TurnClock
	compact.Action = &op.CompactCommand{Resume: new(true)}
	if _, err = chat.SubmitControl(run, compact); err != nil {
		t.Fatal(err)
	}
	_, err = chat.WatchTurn(run, tenant, actor, req.ConversationID, compact.MessageID, "", noOutput)
	requirePrecondition(t, err, public.CodeInvalidInput)
	after, err := chat.GetConversation(run, tenant, actor, query)
	if err != nil {
		t.Fatal(err)
	}
	requireCompactRejection(run, t, gate.TenantTransactor, compact, closed, after)
}

// Standalone rejection closes with one durable diagnostic for lost-receipt
// recovery. It must not write another checkpoint, resume or model outcome.
func requireCompactRejection(ctx context.Context, t *testing.T, pool db.TenantTransactor, cmd op.Submission, before, after op.Conversation) {
	t.Helper()
	if after.State.TurnOpen || after.State.HeadCommitIndex != before.State.HeadCommitIndex+1 ||
		after.State.RevertClock != before.State.RevertClock || after.State.Stage != before.State.Stage ||
		after.State.Outcome != before.State.Outcome || !reflect.DeepEqual(after.State.LatestUsage, before.State.LatestUsage) ||
		!reflect.DeepEqual(after.Items, before.Items) || !slices.Equal(after.RecordedMessageIDs, before.RecordedMessageIDs) {
		t.Fatalf("rejected command changed business history: before=%+v after=%+v", before, after)
	}
	id, err := turncontrol.SessionID(cmd.TenantID, cmd.ActorID, cmd.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	var rows []domain.CommitRecord
	err = db.WithinTenantReadOpts(ctx, pool, cmd.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, reader db.Reader) error {
		var readErr error
		rows, readErr = store.New().GetCommitExact(ctx, reader, store.GetCommitExactParams{
			TenantID: cmd.TenantID, SessionID: id, CommitIndex: after.State.HeadCommitIndex, ExpectedRevertClock: &before.State.RevertClock,
		})
		return readErr
	})
	if err != nil || len(rows) != 1 || rows[0].PartIndex != 0 || rows[0].SourceEventID != "control:"+cmd.MessageID {
		t.Fatalf("expected exactly one rejection receipt for this command: %+v, %v", rows, err)
	}
	if log, ok := rows[0].Payload.(domain.DiagnosticLogPayload); !ok || log.Code != public.CodeInvalidInput || log.Message != "Chat control rejected" {
		t.Fatalf("unexpected rejection diagnostic: %+v", rows[0].Payload)
	}
}

func TestOperatorMemberRPC(t *testing.T) {
	t.Parallel()
	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermChatUse, public.PermProvidersRead)
	api, gate, start, prompt := openOperator(t, ac)
	srv := rpckittest.NewEdgeServer(t, api.RegisterBusiness, rpckittest.WithStaticAuth(ac))
	connector := rpckittest.NewEdgeServer(t, api.RegisterStreams, rpckittest.WithStaticAuth(ac))
	client := srv.ConnectClient()
	chat := agentsessionv1connect.NewAgentChatServiceClient(client)
	observer := agentsessionv1connect.NewAgentObservationServiceClient(client)
	patNoChat := authctxtest.Machine(ac.ActorID, ac.TenantID, authctx.CredentialPAT, public.PermProvidersRead)
	tokenServer := rpckittest.NewEdgeServer(t, api.RegisterBusiness, rpckittest.WithStaticAuth(patNoChat))
	patChat := agentsessionv1connect.NewAgentChatServiceClient(tokenServer.ConnectClient())
	patObserver := agentsessionv1connect.NewAgentObservationServiceClient(tokenServer.ConnectClient())
	streams := agentsessionv1connect.NewAgentStreamServiceClient(connector.ConnectClient())
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	conversation := uuid.NewV7().String()
	submit := func(req *pb.SubmitControlRequest) string {
		t.Helper()
		req.ConversationId, req.MessageId = conversation, uuid.NewV7().String()
		_, denied := patChat.SubmitControl(ctx, req)
		rpckittest.RequireCode(t, denied, connect.CodePermissionDenied, authctx.CodeForbidden)
		got, err := chat.SubmitControl(ctx, req)
		if err != nil || got.GetConversationId() != conversation || got.GetMessageId() != req.GetMessageId() {
			t.Fatalf("admit %T: %v, %v", req.GetAction(), got, err)
		}
		return got.GetMessageId()
	}
	first := submit(&pb.SubmitControlRequest{Action: &pb.SubmitControlRequest_Input{Input: &pb.ChatInput{
		ProviderId: prompt.ProviderID.String(), Model: prompt.Model, Text: prompt.Text,
	}}})
	start()
	close(gate.ack)
	states, err := streams.Observe(ctx, &pb.ObserveRequest{ConversationId: conversation})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = states.Close() }()
	var state *pb.ConversationState
	for !state.GetCanAppend() {
		frame, receiveErr := states.Receive()
		if receiveErr != nil {
			t.Fatal(receiveErr)
		}
		state = frame.GetState()
	}
	clock := state.GetTurnClock()
	if state.GetActiveMessageId() != first || clock <= 0 {
		t.Fatalf("unexpected opening: %v", state)
	}
	_, err = patChat.StopTurn(ctx, &pb.StopTurnRequest{ConversationId: conversation, MessageId: first})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	follow := submit(&pb.SubmitControlRequest{
		ExpectedTurnClock: clock,
		Action:            &pb.SubmitControlRequest_Input{Input: &pb.ChatInput{Text: "second"}},
	})
	close(gate.advance)

	// The joined input and its owner settle on the same turn, even when
	// reading through different command IDs and resuming at the final offset.
	watch := func(id, after string) (*pb.WatchTurnResponse, string) {
		t.Helper()
		stream, openErr := streams.WatchTurn(ctx, &pb.WatchTurnRequest{ConversationId: conversation, MessageId: id, AfterOffset: after})
		if openErr != nil {
			t.Fatal(openErr)
		}
		defer func() { _ = stream.Close() }()
		var last *pb.WatchTurnResponse
		var offset string
		for {
			frame, receiveErr := stream.Receive()
			if errors.Is(receiveErr, io.EOF) {
				return last, offset
			}
			if receiveErr != nil || last.GetCompletedTurnClock() != 0 || last.GetControlApplied() != nil {
				t.Fatalf("unexpected stream result after %v: %v, %v", last, frame, receiveErr)
			}
			last = frame
			if frame.GetOffset() != "" {
				offset = frame.GetOffset()
			}
		}
	}
	joined, offset := watch(follow, "")
	if joined.GetCompletedTurnClock() != clock || offset == "" {
		t.Fatalf("joined input: %v, offset %q", joined, offset)
	}
	if owner, extra := watch(first, offset); owner.GetCompletedTurnClock() != clock || extra != "" {
		t.Fatalf("resume owner: %v, offset %q", owner, extra)
	}
	query := &pb.GetConversationRequest{ConversationId: conversation, CheckMessageIds: []string{first, follow}}
	before, err := chat.GetConversation(ctx, query)
	recorded := before.GetRecordedMessageIds()
	if err != nil || before.GetState().GetTurnClock() != clock || before.GetState().GetTurnOpen() ||
		len(recorded) != 2 || !slices.Contains(recorded, first) || !slices.Contains(recorded, follow) {
		t.Fatalf("committed inputs: %v, %v", before, err)
	}
	checkConversationReads(ctx, t, api, ac, query, before)
	checkPATConversationDenied(ctx, t, patChat, patObserver, query, before.GetState())
	config := submit(&pb.SubmitControlRequest{
		ExpectedTurnClock: clock,
		Action:            &pb.SubmitControlRequest_Config{Config: &pb.ChatConfig{ServiceTier: new("default"), Resume: new(false)}},
	})
	if result, extra := watch(config, ""); result.GetControlApplied() == nil || extra != "" {
		t.Fatalf("standalone configuration: %v, offset %q", result, extra)
	}
	after, err := observer.GetConversationState(ctx, &pb.GetConversationStateRequest{ConversationId: conversation})
	if err != nil || after.GetState().GetTurnOpen() || after.GetState().GetSettings().GetServiceTier() != "default" {
		t.Fatalf("configured state: %v, %v", after, err)
	}
	usage, err := observer.GetConversationUsage(ctx, &pb.GetConversationUsageRequest{
		ConversationId: conversation, AfterCommitIndex: before.GetState().GetHeadCommitIndex(),
	})
	if err != nil || usage == nil || usage.GetRequestCount() != 0 {
		t.Fatalf("configuration ran inference: %v, %v", usage, err)
	}
}

func checkPATConversationDenied(
	ctx context.Context, t *testing.T, chat agentsessionv1connect.AgentChatServiceClient, observer agentsessionv1connect.AgentObservationServiceClient,
	query *pb.GetConversationRequest, state *pb.ConversationState,
) {
	t.Helper()
	id := query.GetConversationId()
	span := &pb.ConversationRange{ConversationId: id, ExpectedRevertClock: new(state.GetRevertClock()), UpToCommitIndex: new(state.GetHeadCommitIndex())}
	_, err := chat.GetConversation(ctx, query)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = observer.ListConversations(ctx, &pb.ListConversationsRequest{})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = observer.GetConversationState(ctx, &pb.GetConversationStateRequest{ConversationId: id})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = observer.GetConversationIndex(ctx, &pb.GetConversationIndexRequest{ConversationId: id})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = observer.GetConversationHistory(ctx, &pb.GetConversationHistoryRequest{Range: span})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = observer.CountConversationHistory(ctx, &pb.CountConversationHistoryRequest{Range: span})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = observer.GetConversationUsage(ctx, &pb.GetConversationUsageRequest{ConversationId: id})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
}

func checkConversationReads(ctx context.Context, t *testing.T, api *agentsession.Module, owner authctx.AuthContext, query *pb.GetConversationRequest, want *pb.GetConversationResponse) {
	t.Helper()
	srv := rpckittest.NewEdgeServer(t, api.RegisterBusiness, rpckittest.WithStaticAuth(owner))
	chat := agentsessionv1connect.NewAgentChatServiceClient(srv.ConnectClient())
	observer := agentsessionv1connect.NewAgentObservationServiceClient(srv.ConnectClient())
	id := query.GetConversationId()
	page, err := chat.GetConversation(ctx, query)
	// Receipts are a set; history items retain their committed order.
	slices.Sort(page.GetRecordedMessageIds())
	slices.Sort(want.GetRecordedMessageIds())
	if err != nil || !proto.Equal(page, want) {
		t.Fatalf("conversation changed across interactive reads: %v, %v", page, err)
	}
	list, err := observer.ListConversations(ctx, &pb.ListConversationsRequest{})
	if err != nil || len(list.GetItems()) != 1 || list.GetItems()[0].GetConversationId() != id {
		t.Fatalf("conversation directory: %v, %v", list, err)
	}
	state, err := observer.GetConversationState(ctx, &pb.GetConversationStateRequest{ConversationId: id})
	if err != nil || !proto.Equal(state.GetState(), want.GetState()) {
		t.Fatalf("conversation state: %v, %v", state, err)
	}
	head := want.GetState().GetHeadCommitIndex()
	index, err := observer.GetConversationIndex(ctx, &pb.GetConversationIndexRequest{ConversationId: id})
	if err != nil || index.GetHeadCommitIndex() != head || len(index.GetItems()) == 0 {
		t.Fatalf("conversation index: %v, %v", index, err)
	}
	span := &pb.ConversationRange{ConversationId: id, ExpectedRevertClock: new(index.GetRevertClock()), UpToCommitIndex: &head}
	history, err := observer.GetConversationHistory(ctx, &pb.GetConversationHistoryRequest{Range: span})
	if err != nil || history.GetHeadCommitIndex() != head || len(history.GetItems()) == 0 {
		t.Fatalf("conversation history: %v, %v", history, err)
	}
	count, err := observer.CountConversationHistory(ctx, &pb.CountConversationHistoryRequest{Range: span})
	if err != nil || count.GetHeadCommitIndex() != head || count.GetCount() < int64(len(history.GetItems())) {
		t.Fatalf("conversation count: %v, %v", count, err)
	}
	usage, err := observer.GetConversationUsage(ctx, &pb.GetConversationUsageRequest{ConversationId: id})
	if err != nil || usage.GetHeadCommitIndex() != head || usage.GetRequestCount() == 0 {
		t.Fatalf("conversation usage: %v, %v", usage, err)
	}
	for _, other := range []authctx.AuthContext{
		authctxtest.Customer(uuid.NewV7(), owner.TenantID, public.PermChatUse),
		authctxtest.Customer(owner.ActorID, uuid.NewV7(), public.PermChatUse),
	} {
		otherSrv := rpckittest.NewEdgeServer(t, api.RegisterBusiness, rpckittest.WithStaticAuth(other))
		otherClient := agentsessionv1connect.NewAgentObservationServiceClient(otherSrv.ConnectClient())
		directory, err := otherClient.ListConversations(ctx, &pb.ListConversationsRequest{})
		if err != nil || len(directory.GetItems()) != 0 {
			t.Fatalf("unrelated customer directory: %v, %v", directory, err)
		}
		_, err = otherClient.GetConversationHistory(ctx, &pb.GetConversationHistoryRequest{Range: span})
		rpckittest.RequireCode(t, err, connect.CodeNotFound, public.CodeSessionNotFound)
	}
}

func TestWorkspaceConversationReaderScope(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	browser := authctxtest.WithCustomer(t.Context(), actor, tenant, public.PermChatUse, workspace.PermUse)
	unscopedPAT := authctxtest.WithMachine(t.Context(), actor, tenant, authctx.CredentialPAT, workspace.PermUse)
	scopedPAT := authctxtest.WithMachine(t.Context(), actor, tenant, authctx.CredentialPAT, public.PermChatUse, workspace.PermUse)
	lease, opening := openWorkspaceSession(browser, t, pools.Worker, turns, tenant, actor, "start", false)
	ackOpeningControl(browser, t, turns, lease, opening)
	call := originRead(waitExecution)
	previousHead := appendOriginCall(browser, t, pools.Worker, lease, call)
	svc := sessionoperator.New(pools.App, st, turns, nil, nil).WithCursorSealer(paginationtest.NewSealer())
	requireDenied := func(err error) {
		t.Helper()
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
	}
	_, err := svc.Observer(unscopedPAT, tenant, actor)
	requireDenied(err)
	// Reuse the same observer to verify that each read uses its caller's credentials.
	observer, err := svc.Observer(browser, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}
	_, err = observer.ListConversations(unscopedPAT, 1, "")
	requireDenied(err)
	patList, err := observer.ListConversations(scopedPAT, 1, "")
	if err != nil || len(patList.Items) != 1 {
		t.Fatalf("scoped PAT ListConversations: %+v, %v", patList, err)
	}
	list, err := observer.ListConversations(browser, 1, "")
	if err != nil || len(list.Items) != 1 {
		t.Fatalf("workspace conversation directory: %+v, %v", list, err)
	}
	id := list.Items[0].ConversationID
	query := op.ConversationRequest{ConversationID: id, CheckMessageIDs: []string{opening}}
	wantTools := []op.ObservedTool{{InstanceID: call.InstanceID, Name: call.Name, Title: domain.ToolTitleFromArguments(call.Name, call.Arguments)}}
	_, err = svc.GetConversation(unscopedPAT, tenant, actor, query)
	requireDenied(err)
	page, err := svc.GetConversation(browser, tenant, actor, query)
	if err != nil || !slices.Equal(page.RecordedMessageIDs, query.CheckMessageIDs) || len(page.Items) == 0 ||
		!reflect.DeepEqual(page.Items[0].Content, op.UserMessage{MessageID: opening, Text: "start"}) {
		t.Fatalf("visible input and receipt: %+v, %v", page, err)
	}
	_, err = observer.State(unscopedPAT, id)
	requireDenied(err)
	state, err := observer.State(browser, id)
	if err != nil || state.HistoryHead != page.State.HistoryHead {
		t.Fatalf("state and history differ: %+v, %+v, %v", state, page.State, err)
	}
	for _, view := range []op.Observation{state, page.State} {
		if !view.TurnOpen || view.ActiveMessageID != opening || !view.CanAppend || !slices.Equal(view.Tools, wantTools) {
			t.Fatalf("interactive observation: %+v", view)
		}
	}
	tool, ok := page.Items[len(page.Items)-1].Content.(op.Tool)
	if !ok || tool.InstanceID != call.InstanceID || !strings.Contains(tool.ArgumentsJSON, waitExecution) {
		t.Fatalf("interactive pending tool: %+v", page.Items)
	}
	span := op.HistoryRange{ConversationID: id, After: previousHead}
	_, err = observer.History(unscopedPAT, span, false, 1)
	requireDenied(err)
	history, err := observer.History(browser, span, false, 1)
	if err != nil || len(history.Items) != 1 || history.Items[0].Message != nil || !slices.Equal(history.Items[0].Tools, wantTools) {
		t.Fatalf("interactive pending record: %+v, %v", history, err)
	}
	_, err = observer.Index(unscopedPAT, id, nil, nil, 10)
	requireDenied(err)
	index, err := observer.Index(browser, id, nil, nil, 10)
	if err != nil || index.OpenPendingCount != 1 || index.HistoryHead != history.HistoryHead {
		t.Fatalf("interactive index: %+v, %v", index, err)
	}
}

func TestPATCannotControlWorkspaceBoundConversation(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	tenant, actor, conversation := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	session, err := turncontrol.SessionID(tenant, actor, conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	ctx := authctxtest.WithCustomer(t.Context(), actor, tenant, public.PermChatUse, workspace.PermUse)
	pat := authctxtest.WithMachine(t.Context(), actor, tenant, authctx.CredentialPAT, workspace.PermUse)
	if err = pools.App.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		commits := statemachine.InputCommits(uuid.NewV7().String(), "start", "", nil, &domain.LlmSettingsSnapshotPayload{
			ProviderID: llm.NewProviderID(), Model: "local", Protocol: llm.ProtocolResponses,
			Cwd: &domain.WorkspaceCwd{EnvironmentID: workspace.NewWorkspaceID().String(), Path: "."},
		})
		current, _, createErr := st.CreateSessionAndOpenTurn(ctx, tx, store.CreateSessionParams{
			ID: session, TenantID: tenant, ActorID: &actor, ConversationID: &conversation,
		}, commits)
		if createErr != nil {
			return createErr
		}
		_, stopErr := st.StopTurn(ctx, tx, store.StopTurnParams{TenantID: tenant, SessionID: session, Fence: current.Fence()})
		return stopErr
	}); err != nil {
		t.Fatal(err)
	}
	wakes := 0
	svc := sessionoperator.New(pools.App, st, turns, func(context.Context, domain.WakeupRequest) error {
		wakes++
		return nil
	}, nil)
	req := op.Submission{TenantID: tenant, ActorID: actor, ConversationID: conversation.String(), ExpectedTurnClock: 1}
	for _, action := range []op.Command{
		&op.InputCommand{Text: "next"}, &op.ResumeCommand{}, &op.CompactCommand{Resume: new(true)},
		&op.ConfigCommand{Model: "next", Resume: new(false)}, &op.ProgressCommand{Text: "note"},
	} {
		req.Action, req.MessageID = action, uuid.NewV7().String()
		if got, submitErr := svc.SubmitControl(pat, req); !hasErrCode(submitErr, authctx.CodeForbidden) || got != (op.Admission{}) {
			t.Fatalf("bound PAT %T: %+v, %v", action, got, submitErr)
		}
	}
	// The owner can queue a note. Its receipt cannot authorize a PAT wakeup or cancellation.
	if _, err = svc.SubmitControl(ctx, req); err != nil {
		t.Fatal(err)
	}
	if got, retryErr := svc.SubmitControl(pat, req); !hasErrCode(retryErr, authctx.CodeForbidden) || got != (op.Admission{}) {
		t.Fatalf("bound PAT retry: %+v, %v", got, retryErr)
	}
	if err = svc.StopTurn(pat, tenant, actor, req.ConversationID, req.MessageID, nil); !hasErrCode(err, authctx.CodeForbidden) {
		t.Fatalf("bound PAT cancellation: %v", err)
	}
	if wakes != 1 {
		t.Fatalf("expected only the interactive admission to wake the worker, got %d wakeups", wakes)
	}
}

func TestOperatorStopBeforeAck(t *testing.T) {
	t.Parallel()
	actor, tenant := uuid.NewV7(), uuid.NewV7()
	ac := authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead)
	api, gate, start, prompt := openOperator(t, ac)
	chat := api.Operator()
	ctx, cancel := context.WithTimeout(authctx.WithContext(t.Context(), ac), 15*time.Second)
	defer cancel()
	conversation, id := uuid.NewV7().String(), uuid.NewV7().String()
	if _, err := chat.SubmitControl(ctx, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: conversation, MessageID: id, Action: prompt,
	}); err != nil {
		t.Fatal(err)
	}
	start()
	gate.waitForCommit(ctx, t)
	if err := chat.StopTurn(ctx, tenant, actor, conversation, uuid.NewV7().String(), nil); !hasErrCode(err, public.CodeClockConflict) {
		t.Fatalf("unrelated stop target: %v", err)
	}
	srv := rpckittest.NewEdgeServer(t, api.RegisterPublic, rpckittest.WithStaticAuth(ac))
	client := agentsessionv1connect.NewAgentChatServiceClient(srv.ConnectClient())
	if _, err := client.StopTurn(ctx, &pb.StopTurnRequest{ConversationId: conversation, MessageId: id}); err != nil {
		t.Fatal(err)
	}
	query := op.ConversationRequest{ConversationID: conversation, CheckMessageIDs: []string{id}}
	pending, err := chat.GetConversation(ctx, tenant, actor, query)
	if err != nil || !pending.State.TurnOpen || pending.State.ActiveMessageID != id ||
		pending.State.CanAppend || pending.State.Phase != "cancelling" {
		t.Fatalf("pending stop: %+v, %v", pending.State, err)
	}
	close(gate.ack)
	close(gate.advance)
	result, err := chat.WatchTurn(ctx, tenant, actor, conversation, id, "", func(event op.Event) error {
		t.Errorf("unexpected output after stop: %+v", event)
		return nil
	})
	if !hasErrCode(err, apperr.CodeRPCCanceled) || result.CompletedTurnClock != nil {
		t.Fatalf("stop settlement: %+v, %v", result, err)
	}
	streams := agentsessionv1connect.NewAgentStreamServiceClient(srv.ConnectClient())
	stream, err := streams.WatchTurn(ctx, &pb.WatchTurnRequest{ConversationId: conversation, MessageId: id})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	_, err = stream.Receive()
	if detail, ok := rpckit.ExtractErrorDetail(err); !ok || detail.GetCode() != apperr.CodeRPCCanceled || detail.GetMetadata()["settled_message_id"] != id {
		t.Fatalf("missing cancellation receipt for %s: %v, %v", id, detail, err)
	}
	page, err := chat.GetConversation(ctx, tenant, actor, query)
	if err != nil || page.State.TurnOpen || page.State.Outcome != op.OutcomeCancelled || page.State.LatestUsage != nil ||
		!slices.Equal(page.RecordedMessageIDs, []string{id}) || len(page.Items) != 2 || page.Items[1].Content != op.OutcomeCancelled {
		t.Fatalf("cancelled history: %+v, %v", page, err)
	}
}

func (g *openingGate) WithinTenantTx(ctx context.Context, tenant uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	if g.started.Swap(true) {
		return g.TenantTransactor.WithinTenantTx(ctx, tenant, opts, fn)
	}
	if err := g.TenantTransactor.WithinTenantTx(ctx, tenant, opts, fn); err != nil {
		return err
	}
	close(g.committed)
	select {
	case <-g.ack:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *openingGate) waitForCommit(ctx context.Context, t *testing.T) {
	t.Helper()
	select {
	case <-g.committed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func (g *openingGate) checkAck(ctx context.Context, t *testing.T, chat op.Service, observer op.Observer, req op.Submission, query op.ConversationRequest) {
	t.Helper()
	g.waitForCommit(ctx, t)
	before, err := chat.GetConversation(ctx, req.TenantID, req.ActorID, query)
	state := before.State
	if err != nil || !state.Initialized || !state.TurnOpen || state.CanAppend || state.TurnClock <= 0 ||
		state.ActiveMessageID != req.MessageID || !slices.Equal(before.RecordedMessageIDs, []string{req.MessageID}) {
		t.Fatalf("committed before Ack: %+v, %v", before, err)
	}
	followUp := op.Submission{
		TenantID: req.TenantID, ActorID: req.ActorID, ConversationID: req.ConversationID, MessageID: uuid.NewV7().String(),
		ExpectedTurnClock: state.TurnClock, Action: &op.InputCommand{Text: "follow-up"},
	}
	if _, err = chat.SubmitControl(ctx, followUp); !hasErrCode(err, public.CodeClockConflict) {
		t.Fatalf("append before Ack: %v", err)
	}
	acknowledged := errors.New("append enabled")
	released := false
	err = observer.Observe(ctx, req.ConversationID, func(view op.Observation) error {
		if view.HistoryHead != state.HistoryHead || view.TurnClock != state.TurnClock || view.ActiveMessageID != req.MessageID || !view.TurnOpen {
			t.Fatalf("opening changed across Ack: %+v -> %+v", state, view)
		}
		if !released {
			if view.CanAppend {
				t.Fatal("observer allowed append before Ack")
			}
			close(g.ack)
			released = true
		} else if view.CanAppend {
			return acknowledged
		}
		return nil
	})
	if !errors.Is(err, acknowledged) {
		t.Fatalf("observe Ack: %v", err)
	}
	query.ExpectedRevertClock, query.KnownHeadCommitIndex = &state.RevertClock, &state.HeadCommitIndex
	after, err := chat.GetConversation(ctx, req.TenantID, req.ActorID, query)
	if err != nil || !after.Unchanged || len(after.Items) != 0 || !after.State.CanAppend ||
		after.State.HistoryHead != state.HistoryHead || !slices.Equal(after.RecordedMessageIDs, []string{req.MessageID}) {
		t.Fatalf("conditional refresh after Ack: %+v, %v", after, err)
	}
	close(g.advance)
}

func TestOperatorGetChatWorkPaginationPG(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	conversation := uuid.NewV7().String()
	sessionID, err := turncontrol.SessionID(tenant, actor, conversation)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err = pools.App.WithinTenantTx(t.Context(), tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, createErr := st.CreateSession(txCtx, tx, store.CreateSessionParams{ID: sessionID, TenantID: tenant, Now: now}); createErr != nil {
			return createErr
		}
		turn, turnErr := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenant, SessionID: sessionID, Now: now})
		if turnErr != nil {
			return turnErr
		}
		var inputs []store.CommitInput
		for i := range 33 {
			inputs = append(inputs, store.CommitInput{Payload: domain.ReasoningPayload{
				Protocol: llm.ProtocolResponses, EncryptedContent: "enc",
			}})
			inputs = append(inputs, store.CommitInput{Payload: domain.ReasoningPayload{
				Protocol: llm.ProtocolResponses, VisibleText: "vis-" + string(rune('a'+(i%26))),
			}})
		}
		_, appendErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: sessionID, Fence: turn.Fence(), Commits: inputs, Now: now,
		})
		return appendErr
	}); err != nil {
		t.Fatalf("seed chat work session: %v", err)
	}

	ac := authctxtest.Customer(actor, tenant, public.PermChatUse)
	ctx := authctx.WithContext(t.Context(), ac)
	svc := sessionoperator.New(pools.App, st, nil, nil, nil)
	first := &public.CommitPos{CommitIndex: 1, PartIndex: 0}
	last := &public.CommitPos{CommitIndex: 1, PartIndex: 200}

	page1, err := svc.GetChatWork(ctx, tenant, actor, op.WorkRequest{
		ConversationID: conversation, ExpectedRevertClock: 0, First: first, Last: last,
	})
	if err != nil || len(page1.Items) != 32 || page1.NextFirst == nil || *page1.NextFirst != (public.CommitPos{CommitIndex: 1, PartIndex: 65}) {
		t.Fatalf("page1 = (len=%d, next=%v, err=%v), want 32 items and next=(1,65)", len(page1.Items), page1.NextFirst, err)
	}
	if got, ok := page1.Items[0].Content.(op.ReasoningText); !ok || got != "vis-a" {
		t.Fatalf("page1[0] = %#v, want ReasoningText(vis-a)", page1.Items[0].Content)
	}

	page2, err := svc.GetChatWork(ctx, tenant, actor, op.WorkRequest{
		ConversationID: conversation, ExpectedRevertClock: 0, First: page1.NextFirst, Last: last,
	})
	if err != nil || len(page2.Items) != 1 || page2.NextFirst != nil {
		t.Fatalf("page2 = (len=%d, next=%v, err=%v), want 1 item and nil next", len(page2.Items), page2.NextFirst, err)
	}
	if got, ok := page2.Items[0].Content.(op.ReasoningText); !ok || got != "vis-g" {
		t.Fatalf("page2[0] = %#v, want ReasoningText(vis-g)", page2.Items[0].Content)
	}
}
