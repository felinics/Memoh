package harness

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	llmrequestsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/db/agentevents"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	awaitModel   = "mock-model"
	awaitTool    = "await_event"
	awaitCallID  = "call_approval"
	awaitPayload = `{"approved":true,"reviewer":"alice"}`
	awaitTypeKey = "type"
)

// AwaitStack exercises the application's own worker assembly and signed-in browser.
type AwaitStack struct {
	t            *testing.T
	ctx          context.Context
	workerPool   *db.Pool
	eventsPool   *db.Pool
	publisher    eventbus.Publisher
	browser      Browser
	tenantID     uuid.UUID
	tenantHeader string
	actorID      uuid.UUID
	conversation uuid.UUID
	chat         agentsessionv1connect.AgentChatServiceClient
	observe      agentsessionv1connect.AgentObservationServiceClient
	streams      agentsessionv1connect.AgentStreamServiceClient
	release      chan struct{}
}

type awaitListener struct {
	Event    string
	Key      string
	Deadline time.Time
}

// AwaitEventsCluster opens the dedicated events template once per top-level test.
func AwaitEventsCluster(t *testing.T, namespace string) *dbtest.TemplateCluster {
	t.Helper()
	dbtest.RequireAgentEventsPostgres(t)
	roles := dbtest.AgentEventsRoleSpecs()
	return dbtest.OpenCluster(t, dbtest.ClusterSpec{
		DSNEnv:      dbtest.AgentEventsPostgresDSNEnv,
		RoleSpecs:   roles,
		TemplateKey: dbtest.MigrationFingerprintForRoles(namespace, "", roles, agentevents.FS),
		Migrate:     agentsession.RunAgentEventMigrations,
	})
}

// AwaitWorkerDeps verifies the runtime roles before assembly.
func AwaitWorkerDeps(t *testing.T, events *dbtest.TemplateCluster, main *dbtest.TestDatabase, cfg *bootstrap.AgentWorkerConfig) bootstrap.AgentWorkerDeps {
	t.Helper()
	eventsDB := events.NewDatabase(t)
	eventsPool := eventsDB.OpenRolePool(t, dbtest.RoleWorker, 0)
	workerPool := main.OpenRolePool(t, dbtest.RoleWorker, 8)
	if err := agentsession.NewAgentEventsMaintenance(workerPool, eventsPool).PreflightDB(t.Context()); err != nil {
		t.Fatalf("PreflightDB: %v", err)
	}
	cfg.AgentEvents.Enabled = true
	cfg.AgentEvents.DB = eventsDB.PoolConfig(dbtest.RoleWorker, 4)
	cfg.AgentWorker.FetchPollInterval = 50 * time.Millisecond
	cfg.AgentWorker.FetchCooldown = 25 * time.Millisecond
	cfg.AgentWorker.DrainTimeout = 5 * time.Second
	client := openOptionalTestRedis(t, cfg.Redis, true)
	if client == nil {
		t.Fatal("agent worker requires Redis")
	}
	return bootstrap.AgentWorkerDeps{Pool: workerPool, AgentEventsPool: eventsPool, Redis: client}
}

// StartAwaitWorker keeps the live publisher and drains the worker before closing its pools.
func StartAwaitWorker(t *testing.T, deps bootstrap.AgentWorkerDeps, worker *bootstrap.AgentWorkerAssembly) *AwaitStack {
	t.Helper()
	t.Cleanup(func() { _ = worker.Close() })
	publisher := worker.AgentSession.EventPublisher()
	if publisher == nil {
		t.Fatal("agent worker EventPublisher is unavailable")
	}
	drainer, err := worker.Start(t.Context())
	if err != nil {
		t.Fatalf("start agent worker: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		if err := drainer.Wait(ctx); err != nil {
			t.Errorf("drain agent worker: %v", err)
		}
	})
	return &AwaitStack{t: t, workerPool: deps.Pool, eventsPool: deps.AgentEventsPool, publisher: publisher}
}

// CheckPublisher checks that one persisted wait and one replayed fact yield one committed result.
func (s *AwaitStack) CheckPublisher(browser Browser, actor, tenant string) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), 30*time.Second)
	defer cancel()
	s.ctx = ctx
	provider := s.connect(browser, actor, tenant)
	clock := s.submit(provider)
	stream, err := s.streams.Observe(s.rpc(), &agentsessionv1.ObserveRequest{ConversationId: s.conversation.String()})
	if err != nil {
		s.t.Fatalf("Observe: %v", err)
	}
	defer func() { _ = stream.Close() }()

	parked := s.snapshot(stream, func(st *agentsessionv1.ConversationState) bool {
		return !st.GetTurnOpen() && st.GetStage() == "await_pending"
	})
	if clock <= 0 || parked.GetTurnClock() != clock || parked.GetOutcome() != agentsessionv1.ChatOutcome_CHAT_OUTCOME_UNSPECIFIED {
		s.t.Fatalf("parked state disagrees with receipt %d: %v", clock, parked)
	}
	instance, event := s.pending(parked)
	for i, payload := range []string{awaitPayload, `{"approved":false,"reviewer":"bob"}`} {
		receipt, publishErr := s.publisher.Occur(ctx, eventbus.OccurRequest{TenantID: s.tenantID, EventID: event, Payload: []byte(payload)})
		if publishErr != nil || receipt.AlreadyOccurred != (i > 0) {
			s.t.Fatalf("EventPublisher.Occur = (%+v, %v), want AlreadyOccurred=%t", receipt, publishErr, i > 0)
		}
	}

	active := s.snapshot(stream, func(st *agentsessionv1.ConversationState) bool {
		return st.GetTurnOpen() && st.GetTurnClock() > clock && st.GetCanAppend()
	})
	s.checkSystemTurn(active)
	close(s.release)
	final := s.snapshot(stream, func(st *agentsessionv1.ConversationState) bool {
		return !st.GetTurnOpen() && st.GetOutcome() == agentsessionv1.ChatOutcome_CHAT_OUTCOME_SUCCESS
	})
	s.settled(final, instance, event)
}

func (s *AwaitStack) connect(browser Browser, actor, tenant string) string {
	s.t.Helper()
	actorID, err := iampub.ParseUserID(actor)
	if err != nil {
		s.t.Fatalf("parse actor ID %q: %v", actor, err)
	}
	tenantID, err := iampub.ParseTenantID(tenant)
	if err != nil {
		s.t.Fatalf("parse tenant ID %q: %v", tenant, err)
	}
	s.browser, s.tenantHeader = browser, tenant
	s.actorID, s.tenantID = actorID.UUID(), tenantID.UUID()
	s.conversation, s.release = uuid.NewV7(), make(chan struct{})
	streamHTTP := *browser.Client
	streamHTTP.Timeout = 0
	client := rpckit.NewClient(&streamHTTP, browser.Origin.String())
	s.chat = agentsessionv1connect.NewAgentChatServiceClient(client)
	s.observe = agentsessionv1connect.NewAgentObservationServiceClient(client)
	s.streams = agentsessionv1connect.NewAgentStreamServiceClient(client)
	srv := httptest.NewServer(http.HandlerFunc(s.respond))
	s.t.Cleanup(srv.Close)
	providers := llmrequestsv1connect.NewLlmProviderServiceClient(client)
	resp, err := providers.CreateProvider(s.rpc(), &llmrequestsv1.CreateProviderRequest{
		DisplayName: "Await Mock Responses",
		AuthMode:    llmrequestsv1.AuthMode_AUTH_MODE_NONE,
		ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Responses{
			Responses: &llmrequestsv1.ResponsesProviderConfig{
				BaseUrl:      srv.URL + "/v1",
				DefaultModel: awaitModel,
			},
		},
		Models: []*llmrequestsv1.ModelSpec{
			{Id: awaitModel, DisplayName: "Mock Model", ContextWindow: new(int64(256000)), SupportsTools: new(true)},
		},
	})
	return Must(s.t, resp, err).GetProvider().GetId()
}

func (s *AwaitStack) rpc() context.Context {
	return BrowserTenantContext(s.ctx, s.browser, s.tenantHeader)
}

func (s *AwaitStack) submit(provider string) int64 {
	s.t.Helper()
	message := uuid.NewV7().String()
	receipt, err := s.chat.SubmitControl(s.rpc(), &agentsessionv1.SubmitControlRequest{
		ConversationId: s.conversation.String(), MessageId: message,
		Action: &agentsessionv1.SubmitControlRequest_Input{Input: &agentsessionv1.ChatInput{
			Text: "Request approval", ProviderId: provider, Model: awaitModel,
		}},
	})
	assertAwaitRedacted(s.t, "SubmitControl", Must(s.t, receipt, err))
	stream, err := s.streams.WatchTurn(s.rpc(), &agentsessionv1.WatchTurnRequest{
		ConversationId: s.conversation.String(), MessageId: message,
	})
	if err != nil {
		s.t.Fatalf("WatchTurn: %v", err)
	}
	defer func() { _ = stream.Close() }()
	var clock int64
	for {
		frame, recvErr := stream.Receive()
		if errors.Is(recvErr, io.EOF) {
			return clock
		}
		if recvErr != nil {
			assertAwaitErrorRedacted(s.t, "WatchTurn", recvErr)
			s.t.Fatalf("WatchTurn: %v", recvErr)
		}
		assertAwaitRedacted(s.t, "WatchTurn", frame)
		if completed := frame.GetCompletedTurnClock(); completed > 0 {
			clock = completed
		}
	}
}

// Observation may coalesce updates. Check the directory against stable states only.
func (s *AwaitStack) snapshot(stream agentsessionv1connect.AgentStreamServiceObserveClientStream, ready func(*agentsessionv1.ConversationState) bool) *agentsessionv1.ConversationState {
	s.t.Helper()
	for {
		frame, err := stream.Receive()
		if err != nil {
			s.t.Fatalf("Observe: %v", err)
		}
		assertAwaitObservation(s.t, "Observe", frame)
		state := frame.GetState()
		if state.GetConversationId() != s.conversation.String() {
			s.t.Fatalf("unexpected observed conversation: %v", state)
		}
		if !ready(state) {
			continue
		}
		resp, listErr := s.observe.ListConversations(s.rpc(), &agentsessionv1.ListConversationsRequest{})
		page := Must(s.t, resp, listErr)
		assertAwaitObservation(s.t, "ListConversations", page)
		waiting := !state.GetTurnOpen() && len(state.GetPendingTools()) > 0
		if !slices.ContainsFunc(page.GetItems(), func(item *agentsessionv1.ConversationSummary) bool {
			return item.GetConversationId() == state.GetConversationId() &&
				item.GetTurnOpen() == state.GetTurnOpen() && item.GetWaiting() == waiting
		}) {
			s.t.Fatalf("directory %v disagrees with observation %v", page, state)
		}
		return state
	}
}

func (s *AwaitStack) conversationItems(state *agentsessionv1.ConversationState) []*agentsessionv1.ChatItem {
	s.t.Helper()
	resp, err := s.chat.GetConversation(s.rpc(), &agentsessionv1.GetConversationRequest{
		ConversationId: s.conversation.String(), ExpectedRevertClock: new(state.GetRevertClock()),
	})
	page := Must(s.t, resp, err)
	assertAwaitRedacted(s.t, "GetConversation", page)
	if !proto.Equal(page.GetState(), state) {
		s.t.Fatalf("GetConversation state %v disagrees with Observe %v", page.GetState(), state)
	}
	return page.GetItems()
}

func (s *AwaitStack) pending(state *agentsessionv1.ConversationState) (string, eventbus.DynamicEventID) {
	s.t.Helper()
	if len(state.GetPendingTools()) != 1 || state.GetPendingTools()[0].GetName() != awaitTool {
		s.t.Fatalf("expected one pending wait: %v", state)
	}
	instance := state.GetPendingTools()[0].GetInstanceId()
	var pending []*agentsessionv1.ChatTool
	for _, item := range s.conversationItems(state) {
		if item.GetPos() == nil && item.GetTool() != nil {
			pending = append(pending, item.GetTool())
		}
	}
	if instance == "" || len(pending) != 1 || pending[0].GetInstanceId() != instance || pending[0].GetName() != awaitTool ||
		pending[0].GetResultJson() != "" || !pending[0].GetTimeoutAt().IsValid() {
		s.t.Fatalf("pending tools %v disagree with observed wait %q", pending, instance)
	}
	return instance, s.registeredEvent(instance, pending[0].GetTimeoutAt().AsTime())
}

func (s *AwaitStack) registeredEvent(instance string, timeout time.Time) eventbus.DynamicEventID {
	s.t.Helper()
	event, deadline, err := s.event(s.ctx)
	if err != nil || deadline == nil || deadline.IsZero() || !deadline.Equal(timeout) {
		s.t.Fatalf("primary deadline %v, want %v for wait %q: %v", deadline, timeout, instance, err)
	}
	session, _ := event.SessionID()
	listeners := s.listeners(session.UUID())
	if len(listeners) != 1 || listeners[0].Event != event.String() || listeners[0].Key != session.UUID().String()+":"+instance ||
		!listeners[0].Deadline.Equal(timeout) {
		s.t.Fatalf("listeners %+v disagree with pending wait %q on %s", listeners, instance, event)
	}
	return event
}

func (s *AwaitStack) checkSystemTurn(active *agentsessionv1.ConversationState) {
	s.t.Helper()
	resp, err := s.observe.GetConversationState(s.rpc(), &agentsessionv1.GetConversationStateRequest{ConversationId: s.conversation.String()})
	assertAwaitObservation(s.t, "GetConversationState", Must(s.t, resp, err))
	for _, state := range []*agentsessionv1.ConversationState{active, resp.GetState()} {
		if !state.GetTurnOpen() || state.GetActiveMessageId() != "" || !state.GetCanAppend() {
			s.t.Fatalf("expected an appendable system turn without a message stream: %v", state)
		}
	}
	_, err = s.chat.StopTurn(s.rpc(), &agentsessionv1.StopTurnRequest{
		ConversationId: s.conversation.String(),
		TargetTurn:     &agentsessionv1.SessionTurnTarget{RevertClock: active.GetRevertClock(), TurnClock: active.GetTurnClock() + 1},
	})
	assertAwaitErrorRedacted(s.t, "StopTurn", err)
	AssertCode(s.t, err, connect.CodeAlreadyExists, public.CodeClockConflict)
}

func (s *AwaitStack) settled(state *agentsessionv1.ConversationState, instance string, event eventbus.DynamicEventID) {
	s.t.Helper()
	if len(state.GetPendingTools()) != 0 {
		s.t.Fatalf("settled conversation still has pending tools: %v", state)
	}
	var tools []*agentsessionv1.ChatItem
	var finalText bool
	for _, item := range s.conversationItems(state) {
		if item.GetTool() != nil && item.GetPos() == nil {
			s.t.Fatalf("stale pending tool: %v", item)
		}
		finalText = finalText || item.GetFinalText() != ""
		if work := item.GetWork(); work.GetToolCount() > 0 {
			tools = append(tools, s.workTools(state.GetRevertClock(), work)...)
		}
	}
	if !finalText || len(tools) != 1 || tools[0].GetPos().GetCommitIndex() <= 0 {
		s.t.Fatalf("expected a final answer and one committed tool, got final=%t tools=%v", finalText, tools)
	}
	tool := tools[0].GetTool()
	if tool.GetInstanceId() != instance || tool.GetName() != awaitTool || tool.GetTimeoutAt() != nil || tool.GetIsError() {
		s.t.Fatalf("invalid settlement for %q: %v", instance, tool)
	}
	s.checkFact(event, tool.GetResultJson())
	s.checkHistory(state, instance, tools[0].GetPos())
	session, _ := event.SessionID()
	Eventually(s.t, "event listener cleanup", func() bool { return len(s.listeners(session.UUID())) == 0 })
}

func (s *AwaitStack) workTools(revert int64, work *agentsessionv1.ChatWorkGroup) []*agentsessionv1.ChatItem {
	s.t.Helper()
	var tools []*agentsessionv1.ChatItem
	for first := work.GetFirst(); first != nil; {
		resp, err := s.chat.GetChatWork(s.rpc(), &agentsessionv1.GetChatWorkRequest{
			ConversationId: s.conversation.String(), ExpectedRevertClock: revert, First: first, Last: work.GetLast(),
		})
		page := Must(s.t, resp, err)
		assertAwaitRedacted(s.t, "GetChatWork", page)
		for _, row := range page.GetItems() {
			if row.GetTool() != nil {
				tools = append(tools, row)
			}
		}
		first = page.GetNextFirst()
	}
	return tools
}

func (s *AwaitStack) checkHistory(state *agentsessionv1.ConversationState, instance string, pos *agentsessionv1.ChatPosition) {
	s.t.Helper()
	span := &agentsessionv1.ConversationRange{
		ConversationId: s.conversation.String(), ExpectedRevertClock: new(state.GetRevertClock()), UpToCommitIndex: new(state.GetHeadCommitIndex()),
	}
	var pending bool
	var settled int
	for span != nil {
		resp, err := s.observe.GetConversationHistory(s.rpc(), &agentsessionv1.GetConversationHistoryRequest{Range: span})
		page := Must(s.t, resp, err)
		assertAwaitObservation(s.t, "GetConversationHistory", page)
		for _, record := range page.GetItems() {
			tools := record.GetTools()
			if len(tools) == 0 {
				continue
			}
			if len(tools) != 1 || tools[0].GetInstanceId() != instance || tools[0].GetName() != awaitTool {
				s.t.Fatalf("unexpected tools in history: %v", tools)
			}
			switch record.GetCommitType() {
			case "Snapshot.PendingTools":
				pending = true
			case "Work.CompletedTool":
				settled++
				if !proto.Equal(record.GetPos(), pos) {
					s.t.Fatalf("history position %v differs from GetChatWork %v", record.GetPos(), pos)
				}
			}
		}
		span = page.GetNext()
	}
	if !pending || settled != 1 {
		s.t.Fatalf("history for %q: pending snapshot=%t, settlements=%d", instance, pending, settled)
	}
}

func (s *AwaitStack) tenantRead(ctx context.Context, pool *db.Pool, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, pool.RawPool(), pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, s.tenantID.String()); err != nil {
			return fmt.Errorf("set tenant_id: %w", err)
		}
		return fn(tx)
	})
}

func (s *AwaitStack) event(ctx context.Context) (eventbus.DynamicEventID, *time.Time, error) {
	var session uuid.UUID
	var deadline *time.Time
	err := s.tenantRead(ctx, s.workerPool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT id, next_await_timeout_at FROM public.agent_sessions
			WHERE tenant_id = $1 AND actor_id = $2 AND conversation_id = $3`,
			s.tenantID, s.actorID, s.conversation).Scan(&session, &deadline)
	})
	if err != nil {
		return eventbus.DynamicEventID{}, nil, err
	}
	event, err := eventbus.AskAnswered(public.SessionIDFromUUID(session), 1)
	return event, deadline, err
}

func (s *AwaitStack) listeners(session uuid.UUID) []awaitListener {
	s.t.Helper()
	var listeners []awaitListener
	err := s.tenantRead(s.ctx, s.eventsPool, func(tx pgx.Tx) error {
		rows, err := tx.Query(s.ctx, `SELECT event_id, k, (v->>'timeout_at')::timestamptz
			FROM public.pending_events CROSS JOIN LATERAL jsonb_each(listeners) AS l(k, v)
			WHERE tenant_id = $1 AND starts_with(k, $2)`, s.tenantID, session.String()+":")
		if err != nil {
			return err
		}
		listeners, err = pgx.CollectRows(rows, pgx.RowToStructByPos[awaitListener])
		return err
	})
	if err != nil {
		s.t.Fatalf("read event listeners: %v", err)
	}
	return listeners
}

func (s *AwaitStack) checkFact(event eventbus.DynamicEventID, result string) {
	s.t.Helper()
	var got struct {
		Status     string         `json:"status"`
		EventID    string         `json:"event_id"`
		Payload    jsontext.Value `json:"payload"`
		OccurredAt time.Time      `json:"occurred_at"`
	}
	if err := json.Unmarshal([]byte(result), &got); err != nil || got.Status != "event_occurred" || got.EventID != event.String() {
		s.t.Fatalf("invalid tool result for %s: %s (%v)", event, result, err)
	}
	var matches bool
	err := s.tenantRead(s.ctx, s.eventsPool, func(tx pgx.Tx) error {
		return tx.QueryRow(s.ctx, `SELECT payload = $3::jsonb AND payload = $4::jsonb AND occurred_at = $5
			FROM public.pending_events WHERE tenant_id = $1 AND event_id = $2`,
			s.tenantID, event.String(), awaitPayload, string(got.Payload), got.OccurredAt).Scan(&matches)
	})
	if err != nil || !matches {
		s.t.Fatalf("published fact and settlement disagree: %s (%v)", result, err)
	}
}

// The provider answers from replayed history, not a request counter. Hold the
// final answer so a system turn is observable regardless of notification timing.
func (s *AwaitStack) respond(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Input []struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		} `json:"input"`
	}
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, item := range req.Input {
		if item.Type == "function_call_output" && item.CallID == awaitCallID {
			select {
			case <-s.release:
				writeAwaitResponse(w, "resp_final", map[string]any{
					awaitTypeKey: "message", "id": "msg_final", "role": "assistant", "phase": "final_answer",
					"content": []map[string]string{{awaitTypeKey: "output_text", "text": "Done"}},
				})
			case <-r.Context().Done():
			case <-s.ctx.Done():
			}
			return
		}
	}
	event, _, err := s.event(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeAwaitResponse(w, "resp_await", map[string]any{
		awaitTypeKey: "function_call", "id": "fc_approval", "call_id": awaitCallID, "name": awaitTool,
		"arguments": fmt.Sprintf(`{"events":[%q],"message":"Approval","timeout":60}`, event.String()),
	})
}

func writeAwaitResponse(w http.ResponseWriter, id string, item map[string]any) {
	data, err := json.Marshal(map[string]any{
		awaitTypeKey: "response.completed",
		"response": map[string]any{
			"id": id, "status": "completed", "output": []any{item},
			"usage": map[string]int{"input_tokens": 8, "output_tokens": 4, "total_tokens": 12},
		},
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", data)
}

func assertAwaitRedacted(t *testing.T, label string, msg proto.Message) {
	t.Helper()
	assertNoInternalLeakage(t, label, prototext.Format(msg))
}

// Observation exposes tool identities, not the event address or its payload.
func assertAwaitObservation(t *testing.T, label string, msg proto.Message) {
	t.Helper()
	assertNoInternalLeakage(t, label, prototext.Format(msg), "ask:", "reviewer")
}

func assertAwaitErrorRedacted(t *testing.T, label string, err error) {
	t.Helper()
	if err == nil {
		return
	}
	assertNoInternalLeakage(t, label+".error", err.Error())
	if detail, ok := rpckit.ExtractErrorDetail(err); ok {
		assertAwaitRedacted(t, label+".detail", detail)
		for k, v := range detail.GetMetadata() {
			assertNoInternalLeakage(t, label+".metadata."+k, v)
		}
	}
}

func assertNoInternalLeakage(t *testing.T, label, text string, extra ...string) {
	t.Helper()
	for _, needle := range append([]string{"sys:", "postgres://", "postgresql://", "memoh_test_pg", "role_worker", "role_system_ro"}, extra...) {
		if strings.Contains(text, needle) {
			t.Fatalf("%s leaked forbidden internal marker %q", label, needle)
		}
	}
}
