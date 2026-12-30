package integration_test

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
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/client"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	operator "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/provider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	kernelredis "github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

var errEventsOffline = errors.New("events database offline")

type scriptedModelStep func(context.Context, llm.StreamRequest, func(llm.StreamEvent) error) (llm.StreamResult, error)

type scriptedModelResolver struct {
	mu     sync.Mutex
	steps  []scriptedModelStep
	onBind atomic.Pointer[func(context.Context) error]
}

type preTxHook struct {
	db.TenantTransactor
	beforeTx func()
}

type pauseAfterCommit struct {
	db.TenantTransactor
	gate atomic.Pointer[func()]
}

type switchableEventsTx struct {
	eventbus.EventsTransactor
	broken      atomic.Bool
	onRead      atomic.Pointer[func(context.Context)]
	onAfterRead atomic.Pointer[func()]
}

type recordingTimeoutScheduler struct {
	countingScheduler
	clock atomic.Pointer[time.Time]
	retry atomic.Pointer[scheduledTimeout]
}

type scheduledTimeout struct {
	req domain.AwaitTimeoutRequest
	at  time.Time
}

type testAwaitHarness struct {
	t                 *testing.T
	env               dualTestEnv
	redis             *kernelredis.Client
	turns             *store.TurnStore
	eventsTx          *switchableEventsTx
	bus               *eventbus.AgentEventBus
	timeouts          *recordingTimeoutScheduler
	runner            atomic.Pointer[runner.Runner]
	runnerTx          db.TenantTransactor
	dispatch          domain.WakeupHandler
	operator          *operator.Operator
	delivery          turncontrol.SystemDelivery
	tenantID, actorID uuid.UUID
	providerID        llm.ProviderID
	customerCtx       context.Context
}

type awaitOutput struct {
	Status     string         `json:"status"`
	Reason     string         `json:"reason"`
	Events     []string       `json:"events"`
	EventID    string         `json:"event_id"`
	Timestamp  time.Time      `json:"timestamp"`
	OccurredAt time.Time      `json:"occurred_at"`
	Payload    jsontext.Value `json:"payload"`
}

func newScriptedModelResolver(steps ...scriptedModelStep) *scriptedModelResolver {
	return &scriptedModelResolver{steps: steps}
}

func (m *scriptedModelResolver) BindModel(ctx context.Context, _ uuid.UUID, _ llm.ProviderID, _ string) (llm.BoundModel, error) {
	if hook := m.onBind.Swap(nil); hook != nil {
		if err := (*hook)(ctx); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (*scriptedModelResolver) Profile() llm.ModelProfile {
	return llm.ModelProfile{
		Protocol: llm.ProtocolResponses, EndpointDigest: strings.Repeat("a", 64),
		Model:        llm.ModelSpec{ID: "mock-model", ContextWindow: new(int64(256000)), MaxOutputTokens: new(int64(4096)), SupportsTools: new(true)},
		Capabilities: llm.CapabilitiesFor(llm.ResponsesConfig{}),
		Compaction:   llm.CompactionStrategy{Mode: llm.CompactionStrategyAuto},
	}
}

func (m *scriptedModelResolver) Stream(ctx context.Context, req llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
	m.mu.Lock()
	if len(m.steps) == 0 {
		m.mu.Unlock()
		return llm.StreamResult{}, errors.New("no model output left")
	}
	step := m.steps[0]
	m.steps = m.steps[1:]
	m.mu.Unlock()
	return step(ctx, req, emit)
}

func stepOutput(reason llm.FinishReason, events ...llm.StreamEvent) scriptedModelStep {
	return func(_ context.Context, _ llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
		for _, event := range events {
			if err := emit(event); err != nil {
				return llm.StreamResult{}, err
			}
		}
		return llm.StreamResult{
			Model: "mock-model", FinishReason: reason,
			Usage: llm.Usage{InputTokens: new(int64(10)), OutputTokens: new(int64(5)), TotalTokens: new(int64(15))},
		}, nil
	}
}

func toolCallEvent(id, name, args string) llm.OutputItemEvent {
	return llm.OutputItemEvent{Item: llm.ToolCallItem{ID: "fc_" + id, CallID: id, Name: name, Arguments: jsontext.Value(args)}}
}

func stepAwaitCall(callID, argsJSON string, siblings ...string) scriptedModelStep {
	events := make([]llm.StreamEvent, 1+len(siblings))
	events[0] = toolCallEvent(callID, domain.AwaitEventToolName, argsJSON)
	for i, args := range siblings {
		id := fmt.Sprintf("%s_%d", callID, i+1)
		events[i+1] = toolCallEvent(id, domain.AwaitEventToolName, args)
	}
	return stepOutput(llm.FinishReasonToolCalls, events...)
}

func stepToolCall(callID, argsJSON string) scriptedModelStep {
	const name = "spawn_terminal"
	text := "calling " + name
	return stepOutput(llm.FinishReasonToolCalls, llm.TextDeltaEvent{Text: text},
		llm.OutputItemEvent{Item: llm.MessageItem{ID: "msg_" + callID, Role: llm.RoleAssistant, Phase: llm.MessagePhaseCommentary, Text: text}},
		toolCallEvent(callID, name, argsJSON))
}

func stepFinalText(text string) scriptedModelStep {
	return stepOutput(llm.FinishReasonStop, llm.TextDeltaEvent{Text: text},
		llm.OutputItemEvent{Item: llm.MessageItem{ID: "msg_" + uuid.NewV7().String(), Role: llm.RoleAssistant, Phase: llm.MessagePhaseFinal, Text: text}})
}

func mustAskEventID(t *testing.T, sessionID public.SessionID, askID int64) eventbuspub.DynamicEventID {
	t.Helper()
	id, err := eventbuspub.AskAnswered(sessionID, askID)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func mustTerminalEventID(t *testing.T, terminalID string) eventbuspub.DynamicEventID {
	t.Helper()
	id, err := eventbuspub.TerminalExited(terminalID)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func mustCompletionEventID(t *testing.T, sessionID public.SessionID) eventbuspub.DynamicEventID {
	t.Helper()
	id, err := eventbuspub.SessionCompleted(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (h *testAwaitHarness) askArgs(conv string, askID int64, message string, timeout int) string {
	h.t.Helper()
	id := mustAskEventID(h.t, h.sessionID(conv), askID)
	return fmt.Sprintf(`{"events":[%q],"message":%q,"timeout":%d}`, id.String(), message, timeout)
}

func (h *preTxHook) WithinTenantTx(ctx context.Context, tenantID uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	if h.beforeTx != nil {
		h.beforeTx()
	}
	return h.TenantTransactor.WithinTenantTx(ctx, tenantID, opts, fn)
}

func (s *switchableEventsTx) WithinTenantTx(ctx context.Context, tenant uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	return s.read(ctx, func() error { return s.EventsTransactor.WithinTenantTx(ctx, tenant, opts, fn) })
}

func (s *switchableEventsTx) WithinTenantRead(ctx context.Context, tenant uuid.UUID, fn func(context.Context, db.Reader) error) error {
	return s.read(ctx, func() error { return s.EventsTransactor.WithinTenantRead(ctx, tenant, fn) })
}

func (s *switchableEventsTx) WithinSystemRead(ctx context.Context, fn func(context.Context, db.GlobalReader) error) error {
	if s.broken.Load() {
		return errEventsOffline
	}
	return s.EventsTransactor.WithinSystemRead(ctx, fn)
}

func (s *switchableEventsTx) read(ctx context.Context, read func() error) error {
	if before := s.onRead.Load(); before != nil {
		(*before)(ctx)
	}
	if s.broken.Load() {
		return errEventsOffline
	}
	if err := read(); err != nil {
		return err
	}
	if after := s.onAfterRead.Swap(nil); after != nil {
		(*after)()
	}
	return nil
}

func (s *recordingTimeoutScheduler) EnqueueScheduledAt(_ context.Context, req domain.AwaitTimeoutRequest, at time.Time) (kerneljobs.InsertResult, error) {
	s.retry.Store(&scheduledTimeout{req, at})
	return kerneljobs.InsertResult{}, nil
}

func (s *recordingTimeoutScheduler) now() time.Time {
	if now := s.clock.Load(); now != nil {
		return *now
	}
	// Match the precision of the primary's commit timestamp.
	return time.Now().UTC().Truncate(time.Microsecond)
}

func newTestAwaitHarness(t *testing.T, models llm.ModelResolver, acceptNew *bool, opts ...runner.Option) *testAwaitHarness {
	t.Helper()
	return newAwaitHarness(t, models, acceptNew, nil, opts...)
}

func newAwaitHarness(t *testing.T, models llm.ModelResolver, acceptNew *bool, upstream *httptest.Server, opts ...runner.Option) *testAwaitHarness {
	t.Helper()
	ctx := t.Context()
	env := openDualTestEnv(t)
	rc := redistest.Connect(t).NewClient(t)
	h := &testAwaitHarness{
		t: t, env: env, runnerTx: env.PrimaryPools.Worker, tenantID: uuid.NewV7(), actorID: uuid.NewV7(),
		redis: rc, turns: store.NewTurnStore(rc), timeouts: &recordingTimeoutScheduler{},
		eventsTx: &switchableEventsTx{EventsTransactor: env.EventPool},
	}
	kr, err := crypto.NewKeyring("k1", make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	base := "http://127.0.0.1:1/v1"
	if upstream != nil {
		base = upstream.URL + "/v1"
		models = client.WorkerModels(client.New(client.Dependencies{
			TenantTx: env.PrimaryPools.Worker, Store: env.Store, Keyring: kr, AllowInsecureCustomBaseURL: true,
			Wire: wire.NewExecutor(wire.Options{AllowInsecureCustomBaseURL: true, HTTPClient: upstream.Client()}),
		}))
	}
	providers := provider.New(provider.Options{DefaultPageSize: 20, MaxPageSize: 100, AllowInsecureCustomBaseURL: true},
		provider.Dependencies{TenantTx: env.PrimaryPools.App, Store: env.Store, Keyring: kr})
	prov, err := providers.CreateProvider(modelAdmin(ctx, h.tenantID), llm.CreateProviderInput{
		TenantID: h.tenantID, DisplayName: "Mock Responses", AuthMode: llm.AuthModeNone,
		Config: llm.ResponsesConfig{BaseURL: base, DefaultModel: "mock-model"},
		Models: []llm.ModelSpec{{ID: "mock-model", ContextWindow: new(int64(256000)), SupportsTools: new(true)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.providerID = prov.ID
	h.customerCtx = authctx.WithContext(ctx, authctxtest.Customer(h.actorID, h.tenantID, public.PermChatUse, public.PermProvidersRead))
	wake := make(chan domain.WakeupRequest, 64)
	h.dispatch = func(c context.Context, req domain.WakeupRequest) error {
		select {
		case wake <- req:
			return nil
		case <-c.Done():
			return c.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	h.delivery = turncontrol.NewSystemDeliverer(h.turns, h.dispatch)
	h.bus = eventbus.New(h.eventsTx, nil, h.delivery, eventbus.Config{AcceptNewDynamicWaits: acceptNew})
	h.operator = operator.New(env.PrimaryPools.App, env.Store, h.turns, h.dispatch, nil)
	h.startRunnerWithTestClock(ctx, models, opts...)
	var pump sync.WaitGroup
	pump.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case req := <-wake:
				for ctx.Err() == nil {
					current := h.runner.Load()
					err := current.Wake(ctx, req)
					if err == nil || (!kerneljobs.IsSnooze(err) && current == h.runner.Load()) {
						break
					}
					select {
					case <-ctx.Done():
						return
					case <-time.After(15 * time.Millisecond):
					}
				}
			}
		}
	})
	t.Cleanup(func() {
		pump.Wait()
		_ = h.runner.Load().Stop(context.WithoutCancel(ctx))
	})
	return h
}

func (h *testAwaitHarness) startRunnerWithTestClock(ctx context.Context, models llm.ModelResolver, opts ...runner.Option) {
	h.t.Helper()
	h.startRunner(ctx, models, append([]runner.Option{runner.WithAwaitSupport(h.bus, h.timeouts, h.timeouts.now)}, opts...)...)
}

func (h *testAwaitHarness) startRunner(ctx context.Context, models llm.ModelResolver, opts ...runner.Option) {
	h.t.Helper()
	next := runner.New(h.runnerTx, h.env.Store, models, h.turns, h.dispatch, nil, 4, opts...)
	if err := next.Start(ctx); err != nil {
		h.t.Fatal(err)
	}
	if old := h.runner.Swap(next); old != nil {
		if err := old.Stop(context.WithoutCancel(ctx)); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *testAwaitHarness) sessionID(conv string) public.SessionID {
	h.t.Helper()
	id, err := turncontrol.SessionID(h.tenantID, h.actorID, conv)
	if err != nil {
		h.t.Fatal(err)
	}
	return id
}

func (h *testAwaitHarness) submitUser(conv string, clock int64, text string) string {
	h.t.Helper()
	msg := uuid.NewV7().String()
	input := &op.InputCommand{Text: text}
	if clock == 0 {
		input.ProviderID, input.Model = h.providerID, "mock-model"
	}
	if _, err := h.operator.SubmitControl(h.customerCtx, op.Submission{
		TenantID: h.tenantID, ActorID: h.actorID, ConversationID: conv,
		MessageID: msg, ExpectedTurnClock: clock, Action: input,
	}); err != nil {
		h.t.Fatalf("submit %q: %v", text, err)
	}
	return msg
}

func (h *testAwaitHarness) stopParked(conv string, parked domain.Session) {
	h.t.Helper()
	target := op.TurnTarget{TurnClock: parked.TurnClock, RevertClock: parked.RevertClock}
	if err := h.operator.StopTurnTarget(h.customerCtx, h.tenantID, h.actorID, conv, target, nil); err != nil {
		h.t.Errorf("stop parked turn: %v", err)
	}
}

func pollUntil(timeout, interval time.Duration, ready func() bool) bool {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for !ready() {
		select {
		case <-deadline.C:
			return false
		case <-tick.C:
		}
	}
	return true
}

func (h *testAwaitHarness) waitState(conv, desc string, pred func(domain.Session, domain.AgentState) bool) (domain.Session, domain.AgentState) {
	h.t.Helper()
	sid := h.sessionID(conv)
	var sess domain.Session
	var state domain.AgentState
	if !pollUntil(10*time.Second, 20*time.Millisecond, func() bool {
		err := h.env.PrimaryPools.Worker.WithinTenantRead(h.t.Context(), h.tenantID, func(c context.Context, r db.Reader) error {
			var err error
			sess, err = h.env.Store.GetSession(c, r, h.tenantID, sid)
			if err == nil {
				state, err = turncontrol.StateAtHead(c, h.env.Store, r, sess)
			}
			return err
		})
		if turncontrol.MissingSession(err) {
			return false
		}
		if err != nil {
			h.t.Fatalf("%s: %v", desc, err)
		}
		return pred(sess, state.AtSafePoint())
	}) {
		h.t.Fatalf("waiting for %s: %+v, stage=%s, pending=%d", desc, sess, state.Stage, len(state.PendingCalls))
	}
	return sess, state.AtSafePoint()
}

func (h *testAwaitHarness) waitRedisIdle(conv, desc string) {
	h.t.Helper()
	key := store.TurnKey{TenantID: h.tenantID, SessionID: h.sessionID(conv)}
	var snap store.TurnSnapshot
	if !pollUntil(10*time.Second, 20*time.Millisecond, func() bool {
		var err error
		snap, err = h.turns.Inspect(h.t.Context(), key)
		if err != nil {
			h.t.Fatalf("%s: %v", desc, err)
		}
		return !snap.Active() && !snap.Running
	}) {
		h.t.Fatalf("waiting for Redis idle (%s): %+v", desc, snap)
	}
}

func (h *testAwaitHarness) waitClosed(conv, desc string, stage domain.StateStage) (domain.Session, domain.AgentState) {
	h.t.Helper()
	return h.waitState(conv, desc, func(s domain.Session, st domain.AgentState) bool {
		return !s.TurnOpen && st.Stage == stage
	})
}

func (h *testAwaitHarness) park(conv, input, desc string) (domain.Session, domain.AgentState) {
	h.t.Helper()
	h.submitUser(conv, 0, input)
	session, state := h.waitClosed(conv, "parked "+desc, domain.StateStageAwaitPending)
	h.waitRedisIdle(conv, desc)
	return session, state
}

func (h *testAwaitHarness) recordsOfType(conv string, kind domain.CommitType) []domain.CommitRecord {
	h.t.Helper()
	id := h.sessionID(conv)
	var out []domain.CommitRecord
	err := h.env.PrimaryPools.Worker.WithinTenantRead(h.t.Context(), h.tenantID, func(c context.Context, r db.Reader) error {
		sess, err := h.env.Store.GetSession(c, r, h.tenantID, id)
		if err != nil {
			return err
		}
		var next *store.CommitRange
		out, next, err = h.env.Store.ListCommitPage(c, r, store.ListCommitsRangeParams{
			TenantID: h.tenantID, SessionID: id, GroupLimit: 100,
			Range: store.CommitRange{UpToCommitIndex: &sess.HeadCommitIndex, CommitTypes: []domain.CommitType{kind}},
		})
		if next != nil {
			return errors.New("incomplete test history")
		}
		return err
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return out
}

func (h *testAwaitHarness) listCompletedTools(conv string) []domain.CompletedToolPayload {
	h.t.Helper()
	rows := h.recordsOfType(conv, domain.CommitTypeWorkCompletedTool)
	tools := make([]domain.CompletedToolPayload, len(rows))
	for i, row := range rows {
		tools[i] = awaitCommitPayload[domain.CompletedToolPayload](h.t, row)
	}
	return tools
}

func awaitCommitPayload[P domain.CommitPayload](t *testing.T, row domain.CommitRecord) P {
	t.Helper()
	payload, ok := row.Payload.(P)
	if !ok {
		t.Fatalf("commit %d (%s): got %T, want %T", row.CommitIndex, row.CommitType, row.Payload, payload)
	}
	return payload
}

func decodeAwaitResult(t *testing.T, tool domain.CompletedToolPayload) awaitOutput {
	t.Helper()
	var out awaitOutput
	if err := json.Unmarshal(tool.Result.Output, &out); err != nil || tool.Result.IsError || out.Timestamp.IsZero() || out.Events == nil {
		t.Fatalf("invalid wait output %s: %v", tool.Result.Output, err)
	}
	return out
}

// Match the result group to the durable input, not to the delivery that woke it.
func (h *testAwaitHarness) settlement(conv string, want ...string) []awaitOutput {
	h.t.Helper()
	if len(want) == 0 {
		h.t.Fatal("settlement requires at least one expected result")
	}
	cancelled := want[0] == "cancelled"
	stage := domain.StateStageCompletedSuccess
	if cancelled {
		stage = domain.StateStageCompletedFailure
	}
	session, state := h.waitClosed(conv, "settled batch", stage)
	h.waitRedisIdle(conv, "settled batch")
	if session.NextAwaitTimeoutAt != nil || len(state.PendingCalls) != 0 || state.FailureCancelled != cancelled {
		h.t.Fatalf("nonterminal batch: %+v, %+v", session, state)
	}
	rows := h.recordsOfType(conv, domain.CommitTypeWorkCompletedTool)
	snapshots := h.recordsOfType(conv, domain.CommitTypeSnapshotPendingTools)
	if len(rows) != len(want) || len(snapshots) < 2 {
		h.t.Fatalf("results=%d, snapshots=%d, want %v", len(rows), len(snapshots), want)
	}
	first, last := snapshots[0], snapshots[len(snapshots)-1]
	calls := awaitCommitPayload[domain.PendingToolsSnapshotPayload](h.t, first).Calls
	remaining := awaitCommitPayload[domain.PendingToolsSnapshotPayload](h.t, last).Calls
	if len(calls) != len(rows) || last.CommitIndex != rows[0].CommitIndex || len(remaining) != 0 {
		h.t.Fatalf("settled batch did not close its snapshot: %+v", snapshots)
	}
	out := make([]awaitOutput, len(want))
	for i, status := range want {
		row := rows[i]
		tool := awaitCommitPayload[domain.CompletedToolPayload](h.t, row)
		if row.CommitIndex != last.CommitIndex || !row.CreatedAt.Equal(last.CreatedAt) || tool.Call.InstanceID != calls[i].InstanceID || tool.Result.IsError != cancelled {
			h.t.Fatalf("split, reordered or duplicate settlement at %d: %+v", i, row)
		}
		if !cancelled {
			out[i] = decodeAwaitResult(h.t, tool)
			if out[i].Status != status || !out[i].Timestamp.Equal(row.CreatedAt) {
				h.t.Fatalf("result %d: %+v, want %s at %v", i, out[i], status, row.CreatedAt)
			}
		}
	}
	return out
}

func (h *testAwaitHarness) deliverTimeout(ctx context.Context, session public.SessionID, instance string, dynamic bool) {
	h.t.Helper()
	key := store.TurnKey{TenantID: h.tenantID, SessionID: session}
	if err := h.delivery.DeliverAwaitTimeout(ctx, key, turncontrol.AwaitTimeoutControl{InstanceID: instance, Dynamic: dynamic}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *testAwaitHarness) occurWithoutDelivery(ctx context.Context, id, payload string) error {
	return h.env.EventPool.WithinTenantTx(ctx, h.tenantID, nil, func(c context.Context, tx db.Tx) error {
		_, err := store.NewEventStore().Occur(c, tx, store.OccurEventParams{
			TenantID: h.tenantID, EventID: id, Payload: []byte(payload), Retention: time.Hour,
		})
		return err
	})
}

func (h *testAwaitHarness) primaryClock() time.Time {
	h.t.Helper()
	var now time.Time
	if err := db.SingleTenantRead(h.t.Context(), h.env.PrimaryPools.Worker, h.tenantID, func(c context.Context, r db.Reader) error {
		var err error
		now, err = h.env.Store.AwaitClock(c, r)
		return err
	}); err != nil {
		h.t.Fatal(err)
	}
	return now
}

func TestAwaitRunnerSharedEventSettlesOneGroup(t *testing.T) {
	for _, via := range []string{"registration", "delivery", "timeout", "stop", "user"} {
		t.Run(via, func(t *testing.T) {
			ctx, conv := t.Context(), uuid.NewV7().String()
			models := newScriptedModelResolver()
			h := newTestAwaitHarness(t, models, nil)
			key := store.TurnKey{TenantID: h.tenantID, SessionID: h.sessionID(conv)}
			a := mustAskEventID(t, key.SessionID, 1).String()
			b := mustAskEventID(t, key.SessionID, 2).String()
			c := mustAskEventID(t, key.SessionID, 3).String()
			models.steps = []scriptedModelStep{stepAwaitCall("shared",
				fmt.Sprintf(`{"events":[%q,%q,%q],"message":"ordered","timeout":30}`, b, a, b),
				h.askArgs(conv, 2, "shared", 3600), h.askArgs(conv, 3, "other", 3600),
				`{"message":"timer","timeout":30}`), stepFinalText("done")}
			var parked domain.Session
			var pending domain.AgentState
			if via != "registration" {
				parked, pending = h.park(conv, "wait", via)
				if len(pending.PendingCalls) != 4 {
					t.Fatalf("incomplete batch: %+v", pending)
				}
			}
			// The timer crosses its deadline between inspection and settlement.
			// The later clock stamps the group but cannot change the decision.
			before := h.primaryClock()
			inspected, settled := before.Add(-time.Minute), before.Add(time.Minute)
			h.timeouts.clock.Store(&inspected)
			if via == "user" {
				h.submitUser(conv, parked.TurnClock, "interrupt")
				out := h.settlement(conv, "interrupted", "interrupted", "interrupted", "interrupted")
				after := h.primaryClock()
				for _, result := range out {
					if result.Reason != "user_input" || result.Timestamp.Before(before) || result.Timestamp.After(after) {
						t.Fatalf("user settlement outside primary clock bounds: %+v", result)
					}
				}
				return
			}
			if err := h.occurWithoutDelivery(ctx, a, `{"priority":2}`); err != nil {
				t.Fatal(err)
			}
			const payload = `{"priority":1}`
			if via == "delivery" {
				if err := h.occurWithoutDelivery(ctx, b, payload); err != nil {
					t.Fatal(err)
				}
				ready := turncontrol.EventReadyControl{InstanceID: pending.PendingCalls[0].InstanceID, EventID: a, CompletionSourceID: "stale"}
				if err := h.delivery.DeliverEventReady(ctx, key, ready); err != nil {
					t.Fatal(err)
				}
				h.waitRedisIdle(conv, "stale source")
				if len(h.listCompletedTools(conv)) != 0 {
					t.Fatal("mismatched source settled the batch")
				}
				h.timeouts.clock.Store(new(h.primaryClock()))
				ready.CompletionSourceID = ""
				if err := h.delivery.DeliverEventReady(ctx, key, ready); err != nil {
					t.Fatal(err)
				}
			} else {
				h.eventsTx.onRead.Store(new(func(c context.Context) {
					h.eventsTx.onRead.Store(nil)
					if err := h.occurWithoutDelivery(c, b, payload); err != nil {
						t.Errorf("publish before inspection: %v", err)
					}
				}))
				h.eventsTx.onAfterRead.Store(new(func() {
					h.timeouts.clock.Store(&settled)
					if via == "stop" {
						h.stopParked(conv, parked)
					}
				}))
				if via == "registration" {
					h.submitUser(conv, 0, "wait")
				} else {
					h.deliverTimeout(ctx, parked.ID, pending.PendingCalls[0].InstanceID, true)
				}
			}
			if via == "stop" {
				h.settlement(conv, "cancelled", "cancelled", "cancelled", "cancelled")
				return
			}
			out := h.settlement(conv, "event_occurred", "event_occurred", "interrupted", "interrupted")
			fact := requireEvent(t, h.bus, h.tenantID, b, true)
			for i, targets := range [][]string{{b, a}, {b}, {c}, {}} {
				result := out[i]
				if !slices.Equal(result.Events, targets) || (via != "delivery" && !result.Timestamp.Equal(settled)) {
					t.Fatalf("wrong targets or group time: %+v", result)
				}
				if i < 2 {
					if result.EventID != b || !result.OccurredAt.Equal(*fact.OccurredAt) || !result.OccurredAt.After(inspected) ||
						result.OccurredAt.After(settled) || !domain.JSONValuesEqualLossless(result.Payload, []byte(payload)) {
						t.Fatalf("wrong shared occurrence: %+v", result)
					}
				} else if result.Reason != "sibling_event_triggered" {
					t.Fatalf("retroactive timeout: %+v", result)
				}
			}
		})
	}
}

func TestAwaitRunnerTimeoutKeepsSiblingDeadline(t *testing.T) {
	conv := uuid.NewV7().String()
	models := newScriptedModelResolver(stepAwaitCall("short", `{"message":"short","timeout":30}`, `{"message":"long","timeout":3600}`), stepFinalText("done"))
	h := newTestAwaitHarness(t, models, nil)
	h.timeouts.clock.Store(new(time.Now().Add(-time.Hour)))
	parked, state := h.park(conv, "wait", "timers")
	short, long := state.PendingCalls[0], state.PendingCalls[1]
	snap := h.recordsOfType(conv, domain.CommitTypeSnapshotPendingTools)
	if len(snap) != 1 || short.TimeoutAt == nil || long.TimeoutAt == nil || parked.NextAwaitTimeoutAt == nil ||
		!short.TimeoutAt.Equal(snap[0].CreatedAt.Add(30*time.Second)) || !long.TimeoutAt.Equal(snap[0].CreatedAt.Add(time.Hour)) ||
		!parked.NextAwaitTimeoutAt.Equal(*short.TimeoutAt) {
		t.Fatalf("deadlines not anchored to snapshot: %+v, %+v", parked, state)
	}
	h.deliverTimeout(t.Context(), parked.ID, short.InstanceID, false)
	h.waitRedisIdle(conv, "early timer")
	retry := h.timeouts.retry.Load()
	if len(h.listCompletedTools(conv)) != 0 || retry == nil || retry.req.InstanceID != short.InstanceID || !retry.at.Equal(*short.TimeoutAt) {
		t.Fatalf("early timer lost its deadline: %+v", retry)
	}
	for i, due := range []domain.PendingToolCall{short, long} {
		h.timeouts.clock.Store(due.TimeoutAt)
		h.deliverTimeout(t.Context(), parked.ID, due.InstanceID, false)
		h.waitRedisIdle(conv, "due timer")
		tools := h.listCompletedTools(conv)
		if len(tools) != i+1 || tools[i].Call.InstanceID != due.InstanceID || decodeAwaitResult(t, tools[i]).Status != "timed_out" {
			t.Fatalf("wrong timer settled: %+v", tools)
		}
		if i == 0 {
			next, rest := h.waitClosed(conv, "remaining timer", domain.StateStageAwaitPending)
			if len(rest.PendingCalls) != 1 || !long.Equal(rest.PendingCalls[0]) || next.NextAwaitTimeoutAt == nil || !next.NextAwaitTimeoutAt.Equal(*long.TimeoutAt) {
				t.Fatalf("sibling changed: %+v, %+v", next, rest)
			}
		}
	}
	final, _ := h.waitClosed(conv, "timers complete", domain.StateStageCompletedSuccess)
	if final.NextAwaitTimeoutAt != nil {
		t.Fatalf("residual deadline: %v", final.NextAwaitTimeoutAt)
	}
}

func (h *testAwaitHarness) riverTimeout(s domain.Session, call domain.PendingToolCall, delivery turncontrol.SystemDelivery) error {
	handler := runner.NewAwaitTimeoutHandler(h.env.PrimaryPools.Worker, h.env.Store, h.bus, delivery, h.dispatch, h.timeouts.now)
	return handler(h.t.Context(), domain.AwaitTimeoutRequest{
		TenantID: h.tenantID, SessionID: s.ID, InstanceID: call.InstanceID, TimeoutAt: *call.TimeoutAt,
	})
}

func (h *testAwaitHarness) commitUser(s domain.Session) error {
	st := h.env.Store
	return h.env.PrimaryPools.Worker.WithinTenantTx(h.t.Context(), h.tenantID, nil, func(ctx context.Context, tx db.Tx) error {
		open, err := st.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: h.tenantID, SessionID: s.ID, ExpectedTurnClock: &s.TurnClock})
		if err != nil {
			return err
		}
		if _, _, err = statemachine.AppendUserTx(ctx, tx, st, open, uuid.NewV7().String(), "interrupt", nil); err != nil {
			return err
		}
		_, err = st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: h.tenantID, SessionID: s.ID, Fence: open.Fence(), CloseTurn: true,
			Commits: []store.CommitInput{
				{Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "done"}}}},
				{Payload: domain.CompletedSuccessPayload{}},
			},
		})
		return err
	})
}

func TestAwaitRunnerArbitration(t *testing.T) {
	// River can propose a timeout. Only the final event read chooses an
	// occurrence, and a later primary write must still own the pending set.
	for _, tc := range []struct {
		order string
		want  []string
	}{
		{"event_before_timeout", []string{"event_occurred"}},
		{"river_then_event", []string{"event_occurred"}},
		{"inspection_then_event", []string{"timed_out"}},
		{"inspection_then_user", []string{"interrupted", "interrupted"}},
	} {
		t.Run(tc.order, func(t *testing.T) {
			ctx, conv := t.Context(), uuid.NewV7().String()
			models := newScriptedModelResolver()
			h := newTestAwaitHarness(t, models, nil)
			var siblings []string
			if tc.order == "inspection_then_user" {
				siblings = []string{`{"message":"long timer","timeout":3600}`}
			}
			models.steps = []scriptedModelStep{stepAwaitCall("wait", h.askArgs(conv, 1, "wait", 120), siblings...), stepFinalText("done")}
			s, st := h.park(conv, "wait", tc.order)
			call := st.PendingCalls[0]
			h.timeouts.clock.Store(call.TimeoutAt)
			id := mustAskEventID(t, s.ID, 1)
			const payload = `{"ready":true}`
			switch tc.order {
			case "river_then_event", "event_before_timeout":
				if tc.order == "river_then_event" {
					if err := h.riverTimeout(s, call, turncontrol.NewSystemDeliverer(h.turns, ignoreWakeup)); err != nil {
						t.Fatal(err)
					}
				}
				if err := h.occurWithoutDelivery(ctx, id.String(), payload); err != nil {
					t.Fatal(err)
				}
			case "inspection_then_event":
				h.eventsTx.onAfterRead.Store(new(func() {
					_, err := h.bus.Publisher().Occur(ctx, eventbuspub.OccurRequest{TenantID: h.tenantID, EventID: id, Payload: []byte(payload)})
					if err != nil {
						t.Errorf("late occurrence: %v", err)
					}
				}))
			case "inspection_then_user":
				h.eventsTx.onAfterRead.Store(new(func() {
					if err := h.commitUser(s); err != nil {
						t.Errorf("competing user commit: %v", err)
					}
				}))
			}
			if tc.order == "river_then_event" {
				if err := h.dispatch(ctx, domain.WakeupRequest{TenantID: h.tenantID, SessionID: s.ID, Reason: domain.WakeupReasonAwaitTimeout}); err != nil {
					t.Fatal(err)
				}
			} else {
				h.deliverTimeout(ctx, s.ID, call.InstanceID, true)
			}
			first, _ := h.waitClosed(conv, "first arbitration", domain.StateStageCompletedSuccess)
			h.waitRedisIdle(conv, "first arbitration")
			h.deliverTimeout(ctx, s.ID, call.InstanceID, true)
			out := h.settlement(conv, tc.want...)
			replayed, _ := h.waitClosed(conv, "redelivered timeout", domain.StateStageCompletedSuccess)
			if replayed.HeadCommitIndex != first.HeadCommitIndex || replayed.TurnClock != first.TurnClock {
				t.Fatalf("redelivery changed the terminal head: %+v -> %+v", first, replayed)
			}
			if tc.order == "inspection_then_user" {
				for _, result := range out {
					if result.Reason != "user_input" {
						t.Fatalf("stale timeout overwrote user settlement: %+v", result)
					}
				}
				return
			}
			fact := requireEvent(t, h.bus, h.tenantID, id.String(), true)
			if !fact.Occurred() || !domain.JSONValuesEqualLossless(fact.Payload, []byte(payload)) {
				t.Fatalf("missing occurrence: %+v", fact)
			}
			if out[0].Status == "event_occurred" && (out[0].EventID != id.String() || !domain.JSONValuesEqualLossless(out[0].Payload, fact.Payload)) {
				t.Fatalf("wrong event: %+v", out[0])
			}
		})
	}
}

func (h *testAwaitHarness) unchanged(conv string, s domain.Session, st domain.AgentState) {
	h.t.Helper()
	h.waitRedisIdle(conv, "deferred system control")
	got, state := h.waitState(conv, "durable pending set", func(domain.Session, domain.AgentState) bool { return true })
	if got.TurnOpen != s.TurnOpen || got.TurnClock != s.TurnClock || got.SystemOriginTurnClock != nil || got.HeadCommitIndex != s.HeadCommitIndex ||
		(got.NextAwaitTimeoutAt == nil) != (s.NextAwaitTimeoutAt == nil) || (got.NextAwaitTimeoutAt != nil && !got.NextAwaitTimeoutAt.Equal(*s.NextAwaitTimeoutAt)) ||
		state.Stage != st.Stage || !slices.EqualFunc(state.PendingCalls, st.PendingCalls, domain.PendingToolCall.Equal) ||
		len(h.listCompletedTools(conv)) != 0 {
		h.t.Fatalf("deferred control changed the pending set: %+v, %+v", got, state)
	}
}

func TestAwaitRunnerDeferSystemControl(t *testing.T) {
	for _, tc := range []struct {
		fault, control, recovery string
	}{
		{"offline", "event", "user"},
		{"offline", "event", "stop"},
		{"offline", "event", "event"},
		{"offline", "timeout", "timeout"},
		{"blocked", "event", "user"},
		{"blocked", "timeout", "user"},
		{"missing_owner", "event", "event"},
		{"missing_owner", "timer", "timeout"},
	} {
		t.Run(tc.fault+"/"+tc.control+"/"+tc.recovery, func(t *testing.T) {
			ctx, conv := t.Context(), uuid.NewV7().String()
			models := newScriptedModelResolver()
			h := newTestAwaitHarness(t, models, nil)
			args := h.askArgs(conv, 1, "wait", 120)
			const timer = `{"message":"timer","timeout":120}`
			if tc.control == "timer" {
				args = timer
			}
			var siblings []string
			switch tc.recovery {
			case "user":
				siblings = []string{args}
			case "stop":
				siblings = []string{timer}
			}
			models.steps = []scriptedModelStep{stepAwaitCall("wait", args, siblings...), stepFinalText("done")}
			parked, state := h.park(conv, "wait", tc.fault)
			call := state.PendingCalls[0]
			id := mustAskEventID(t, parked.ID, 1)
			key := store.TurnKey{TenantID: h.tenantID, SessionID: parked.ID}
			h.timeouts.clock.Store(call.TimeoutAt)
			deliver := func() {
				t.Helper()
				if tc.control == "event" {
					if err := h.delivery.DeliverEventReady(ctx, key, turncontrol.EventReadyControl{InstanceID: call.InstanceID, EventID: id.String()}); err != nil {
						t.Fatal(err)
					}
				} else {
					h.deliverTimeout(ctx, parked.ID, call.InstanceID, tc.control == "timeout")
				}
			}
			var deadline atomic.Bool
			const payload = `{"recovered":true}`
			switch tc.fault {
			case "offline":
				h.eventsTx.broken.Store(true)
				if tc.control == "timeout" {
					if err := h.riverTimeout(parked, call, h.delivery); !errors.Is(err, errEventsOffline) {
						t.Fatalf("unconfirmed timeout: %v", err)
					}
				}
			case "blocked":
				h.startRunnerWithTestClock(ctx, models, runner.WithEventsOpTimeout(150*time.Millisecond))
				h.eventsTx.onRead.Store(new(func(c context.Context) {
					<-c.Done()
					deadline.Store(errors.Is(c.Err(), context.DeadlineExceeded))
				}))
			case "missing_owner":
				if tc.control == "event" {
					if err := h.occurWithoutDelivery(ctx, id.String(), payload); err != nil {
						t.Fatal(err)
					}
				}
				// Only the primary retains an open customer turn.
				if err := h.env.PrimaryPools.Worker.WithinTenantTx(ctx, h.tenantID, nil, func(c context.Context, tx db.Tx) error {
					var err error
					parked, err = h.env.Store.BeginTurn(c, tx, store.BeginTurnParams{TenantID: h.tenantID, SessionID: key.SessionID})
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.recovery == "stop" {
				h.eventsTx.onRead.Store(new(func(context.Context) {
					h.eventsTx.onRead.Store(nil)
					h.stopParked(conv, parked)
				}))
				deliver()
				h.settlement(conv, "cancelled", "cancelled")
				return
			}
			deliver()
			h.unchanged(conv, parked, state)
			if tc.fault == "blocked" && !deadline.Load() {
				t.Fatal("blocked event read escaped its budget")
			}
			if tc.control == "timeout" {
				retry := h.timeouts.retry.Load()
				if retry == nil || retry.req.InstanceID != call.InstanceID || !retry.req.TimeoutAt.Equal(*call.TimeoutAt) || !retry.at.Equal(call.TimeoutAt.Add(5*time.Second)) {
					t.Fatalf("lost deferred timeout: %+v", retry)
				}
			}
			if tc.recovery == "user" {
				h.submitUser(conv, parked.TurnClock, "interrupt")
				for _, out := range h.settlement(conv, "interrupted", "interrupted") {
					if out.Reason != "user_input" || !slices.Equal(out.Events, []string{id.String()}) {
						t.Fatalf("wrong interruption: %+v", out)
					}
				}
				return
			}
			h.eventsTx.broken.Store(false)
			if tc.fault == "missing_owner" {
				if err := h.env.PrimaryPools.Worker.WithinTenantTx(ctx, h.tenantID, nil, func(c context.Context, tx db.Tx) error {
					_, err := h.env.Store.StopTurn(c, tx, store.StopTurnParams{TenantID: h.tenantID, SessionID: parked.ID, Fence: parked.Fence()})
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.recovery == "event" && tc.fault == "offline" {
				if _, err := h.bus.Publisher().Occur(ctx, eventbuspub.OccurRequest{TenantID: h.tenantID, EventID: id, Payload: []byte(payload)}); err != nil {
					t.Fatal(err)
				}
			} else {
				deliver()
			}
			if tc.recovery == "timeout" {
				h.settlement(conv, "timed_out")
			} else if out := h.settlement(conv, "event_occurred")[0]; out.EventID != id.String() || !domain.JSONValuesEqualLossless(out.Payload, []byte(payload)) {
				t.Fatalf("recovered event: %+v", out)
			}
		})
	}
}

func awaitBarrier(t *testing.T, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not reach the transaction boundary")
	}
}

func (h *testAwaitHarness) dropRedis(key store.TurnKey, suffix string) {
	h.t.Helper()
	ctx := h.t.Context()
	state, err := h.turns.StateKey(key)
	if err != nil {
		h.t.Fatal(err)
	}
	raw, err := h.redis.Raw(ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	if n, err := raw.Do(ctx, raw.B().Del().Key(state+suffix).Build()).AsInt64(); err != nil || n != 1 {
		h.t.Fatalf("expire turn state %q: %d, %v", suffix, n, err)
	}
}

func TestAwaitRunnerOrphanProgressPreservesRegistration(t *testing.T) {
	t.Parallel()
	t.Run("independent", func(t *testing.T) { checkProgressRecovery(t, false, false) })
	t.Run("late cancel", func(t *testing.T) { checkProgressRecovery(t, true, false) })
	t.Run("late cancel and lost finish", func(t *testing.T) { checkProgressRecovery(t, true, true) })
	t.Run("cancel before decision", checkUncommittedProgressStop)
}

func orphanProgressFixture(t *testing.T) (*testAwaitHarness, *scriptedModelResolver, runner.Option, string, domain.PendingToolCall, store.TurnControl) {
	t.Helper()
	ctx, conv := t.Context(), uuid.NewV7().String()
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil)
	models.steps = []scriptedModelStep{stepAwaitCall("wait", h.askArgs(conv, 1, "wait", 3600)), stepFinalText("done")}
	key := store.TurnKey{TenantID: h.tenantID, SessionID: h.sessionID(conv)}
	opts := runner.WithAwaitSupport(h.bus, newAwaitRiverEnqueuer(t, h.env), nil)
	h.dispatch = ignoreWakeup
	h.eventsTx.broken.Store(true)
	h.startRunner(ctx, models, opts)
	call, note := leaveOrphanProgress(t, h, conv, key)
	h.eventsTx.broken.Store(false)
	return h, models, opts, conv, call, note
}

func checkProgressRecovery(t *testing.T, lateStop, loseFinish bool) {
	t.Helper()
	ctx := t.Context()
	h, models, opts, conv, call, note := orphanProgressFixture(t)
	key := store.TurnKey{TenantID: h.tenantID, SessionID: h.sessionID(conv)}
	wait := domain.EventWaitKey{TenantID: key.TenantID, SessionID: key.SessionID, InstanceID: call.InstanceID}
	pool := h.env.PrimaryPools.Worker
	var wakes []domain.WakeupRequest
	for pass := range 2 {
		requireRecoveryWake(t, pool, h.redis, h.turns, key)
		if pass == 0 && lateStop {
			stopAfterProgress(t, h, models, opts, conv, note, loseFinish)
			if loseFinish {
				requireRecoveryWake(t, pool, h.redis, h.turns, key)
				runSingleTurnSync(ctx, t, pool, h.env.Store, models, h.turns, key, &wakes, opts)
			}
		} else {
			runSingleTurnSync(ctx, t, pool, h.env.Store, models, h.turns, key, &wakes, opts)
		}
		if len(wakes) != 0 {
			t.Fatalf("pass %d issued extra wakeups: %+v", pass, wakes)
		}
		checkOrphanProgress(t, h, conv, key, note, wait, pass)
	}
	checkRegisteredAfterProgress(t, h, conv, key, call)
}

func stopAfterProgress(t *testing.T, h *testAwaitHarness, models llm.ModelResolver, opts runner.Option, conv string, note store.TurnControl, loseFinish bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	key := store.TurnKey{TenantID: h.tenantID, SessionID: h.sessionID(conv)}
	pool := &pauseAfterCommit{TenantTransactor: h.env.PrimaryPools.Worker}
	r := runner.New(pool, h.env.Store, models, h.turns, func(context.Context, domain.WakeupRequest) error {
		t.Error("unexpected wakeup after independent progress")
		return nil
	}, nil, 1, opts)
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Stop(context.WithoutCancel(ctx)) }()
	// Pause after the opening transaction, then after the progress write.
	opened, resumeOpen := pauseRunnerCommit(pool)
	defer resumeOpen()
	if err := r.Wake(ctx, domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonRecovery}); err != nil {
		t.Fatal(err)
	}
	awaitBarrier(t, opened)
	written, resumeWrite := pauseRunnerCommit(pool)
	defer resumeWrite()
	resumeOpen()
	awaitBarrier(t, written)
	stopID := cancelRecordedProgress(t, h, conv, key, note)
	resumeStoppedProgress(t, h, pool, key, resumeWrite, loseFinish)
	if err := r.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	checkProgressRelease(ctx, t, h, key, note, stopID, loseFinish)
}

func resumeStoppedProgress(t *testing.T, h *testAwaitHarness, pool *pauseAfterCommit, key store.TurnKey, resumeWrite func(), loseFinish bool) {
	t.Helper()
	if !loseFinish {
		resumeWrite()
		return
	}
	// Lose the lease after PG reconciliation but before the Redis receipt.
	reconciled, resumeFinish := pauseRunnerCommit(pool)
	defer resumeFinish()
	resumeWrite()
	awaitBarrier(t, reconciled)
	h.dropRedis(key, ":lease")
}

func pauseRunnerCommit(pool *pauseAfterCommit) (<-chan struct{}, func()) {
	entered, release := make(chan struct{}), make(chan struct{})
	pool.gate.Store(new(func() { close(entered); <-release }))
	return entered, sync.OnceFunc(func() { close(release) })
}

func cancelRecordedProgress(t *testing.T, h *testAwaitHarness, conv string, key store.TurnKey, note store.TurnControl) string {
	t.Helper()
	notes := h.recordsOfType(conv, domain.CommitTypeIndexEventNoSteer)
	if len(notes) != 1 || notes[0].SourceEventID != domain.ProgressSourceID(note.MessageID) {
		t.Fatalf("stop did not follow the progress commit: %+v", notes)
	}
	svc := operator.New(h.env.PrimaryPools.App, h.env.Store, h.turns, ignoreWakeup, nil)
	var stopID string
	for range 2 {
		if err := svc.StopTurn(h.customerCtx, h.tenantID, h.actorID, conv, note.MessageID, nil); err != nil {
			t.Fatal(err)
		}
		view, err := h.turns.Inspect(t.Context(), key)
		if err != nil || !turncontrol.CancelTargetsQueuedHead(view.Cancel, view.Pending) || view.Cancel.StopID == "" ||
			stopID != "" && view.Cancel.StopID != stopID {
			t.Fatalf("late stop lost its target or identity: %+v err=%v", view, err)
		}
		stopID = view.Cancel.StopID
	}
	return stopID
}

func checkProgressRelease(ctx context.Context, t *testing.T, h *testAwaitHarness, key store.TurnKey, note store.TurnControl, stopID string, lost bool) {
	t.Helper()
	view, err := h.turns.Inspect(ctx, key)
	if err != nil || view.Running || view.MessageID != "" || !isInRecoveryIndex(ctx, t, h.redis, h.turns, key) {
		t.Fatalf("lost recovery after progress: %+v err=%v", view, err)
	}
	if lost {
		if len(view.Pending) != 1 || view.Pending[0].MessageID != note.MessageID || view.Cancel == nil || view.Cancel.StopID != stopID {
			t.Fatalf("failed finish separated the stop from its delivery: %+v", view)
		}
	} else if view.Active() {
		t.Fatalf("settled progress left work behind: %+v", view)
	}
}

func checkUncommittedProgressStop(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	h, models, opts, conv, _, note := orphanProgressFixture(t)
	key := store.TurnKey{TenantID: h.tenantID, SessionID: h.sessionID(conv)}
	if err := h.turns.Cancel(ctx, key, note.MessageID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	before, err := h.turns.Inspect(ctx, key)
	if err != nil || !turncontrol.CancelTargetsQueuedHead(before.Cancel, before.Pending) {
		t.Fatalf("missing early stop: %+v err=%v", before, err)
	}
	var wakes []domain.WakeupRequest
	runSingleTurnSync(ctx, t, h.env.PrimaryPools.Worker, h.env.Store, models, h.turns, key, &wakes, opts)
	h.settlement(conv, "cancelled")
	rows := h.recordsOfType(conv, domain.CommitTypeCompletedFailure)
	if len(wakes) != 0 || len(rows) != 1 || awaitCommitPayload[domain.CompletedFailurePayload](t, rows[0]).CancelID != before.Cancel.StopID ||
		len(h.recordsOfType(conv, domain.CommitTypeIndexEventNoSteer)) != 0 || isInRecoveryIndex(ctx, t, h.redis, h.turns, key) {
		t.Fatalf("early stop was lost or replayed: failures=%+v wakes=%+v", rows, wakes)
	}
}

func leaveOrphanProgress(t *testing.T, h *testAwaitHarness, conv string, key store.TurnKey) (domain.PendingToolCall, store.TurnControl) {
	t.Helper()
	ctx := t.Context()
	msg := h.submitUser(conv, 0, "wait")
	open, state := h.waitState(conv, "unregistered wait", func(s domain.Session, st domain.AgentState) bool {
		return s.TurnOpen && st.Stage == domain.StateStageAwaitPending && len(st.PendingCalls) == 1
	})
	call := state.PendingCalls[0]
	wait := domain.EventWaitKey{TenantID: key.TenantID, SessionID: key.SessionID, InstanceID: call.InstanceID}
	if !pollUntil(10*time.Second, 20*time.Millisecond, func() bool {
		view, err := h.turns.Inspect(ctx, key)
		return err == nil && !view.Running && view.MessageID == msg
	}) || !call.IsDynamicAwait() || countWaitListeners(ctx, t, h.env.EventPool, wait) != 0 {
		t.Fatal("expected a committed wait without a listener")
	}
	note := store.TurnControl{
		Scope: store.ScopeClient, MessageID: uuid.NewV7().String(), ExpectedTurnClock: open.TurnClock,
		Payload: `{"command":{"kind":"progress","text":"still waiting"}}`,
	}
	if _, err := h.turns.AdmitControl(ctx, key, msg, note); err != nil {
		t.Fatal(err)
	}
	h.dropRedis(key, "")
	view, err := h.turns.Inspect(ctx, key)
	if err != nil || view.MessageID != "" || len(view.Pending) != 1 || view.Pending[0].MessageID != note.MessageID {
		t.Fatalf("expected only the queued progress delivery: %+v err=%v", view, err)
	}
	return call, note
}

func checkOrphanProgress(t *testing.T, h *testAwaitHarness, conv string, key store.TurnKey, note store.TurnControl, wait domain.EventWaitKey, pass int) {
	t.Helper()
	ctx := t.Context()
	events, receipt := readAllStreamEvents(t, h.turns, key, note.MessageID)
	if len(events) != 0 || receipt == nil || receipt.Clock != 0 || receipt.Code != "" {
		t.Fatalf("progress inherited the interrupted stream: %+v %+v", events, receipt)
	}
	notes := h.recordsOfType(conv, domain.CommitTypeIndexEventNoSteer)
	if len(notes) != 1 || notes[0].SourceEventID != domain.ProgressSourceID(note.MessageID) {
		t.Fatalf("expected one progress decision: %+v", notes)
	}
	if isInRecoveryIndex(ctx, t, h.redis, h.turns, key) != (pass == 0) ||
		countWaitListeners(ctx, t, h.env.EventPool, wait) != int64(pass) || len(h.listCompletedTools(conv)) != 0 {
		t.Fatalf("wrong recovery entry, registration or settlement on pass %d", pass)
	}
	if pass == 0 {
		h.waitState(conv, "open after progress", func(s domain.Session, state domain.AgentState) bool {
			return s.TurnOpen && s.TurnClock == note.ExpectedTurnClock && state.Stage == domain.StateStageAwaitPending && len(state.PendingCalls) == 1 &&
				state.PendingCalls[0].InstanceID == wait.InstanceID
		})
	}
}

func checkRegisteredAfterProgress(t *testing.T, h *testAwaitHarness, conv string, key store.TurnKey, call domain.PendingToolCall) {
	t.Helper()
	ctx := t.Context()
	parked, state := h.waitClosed(conv, "registered after progress", domain.StateStageAwaitPending)
	if len(state.PendingCalls) != 1 || !state.PendingCalls[0].Equal(call) || parked.NextAwaitTimeoutAt == nil ||
		!parked.NextAwaitTimeoutAt.Equal(*call.TimeoutAt) {
		t.Fatalf("recovery changed the original wait: %+v %+v", parked, state)
	}
	requireParkedTimeout(t, h.env.PrimaryDB, key, call.InstanceID, *call.TimeoutAt)
	now := time.Now()
	makeRecoveryEntryDueNow(ctx, t, h.redis, h.turns, key, now)
	pool := h.env.PrimaryPools.Worker
	wd := watchdog.New(h.turns, watchdog.NewSessionInspector(pool, h.turns), ignoreWakeup, watchdog.Config{Now: func() time.Time { return now }})
	if report, err := wd.Sweep(ctx); err != nil || report != (watchdog.SweepReport{Scanned: 1, Removed: 1}) {
		t.Fatalf("parked wait was not retired: %+v err=%v", report, err)
	}
	checkRecoveryHead(t, pool, h.env.Store, key, parked.TurnClock, parked.HeadCommitIndex, false)
	id := mustAskEventID(t, key.SessionID, 1).String()
	if result, err := h.bus.Occur(ctx, eventbus.OccurRequest{TenantID: h.tenantID, EventID: id}); err != nil || result.NotifiedListeners != 1 {
		t.Fatalf("notify registered wait: %+v err=%v", result, err)
	}
	if out := h.settlement(conv, "event_occurred")[0]; out.EventID != id {
		t.Fatalf("wrong event: %+v", out)
	}
}

func TestAwaitRunnerStopStandaloneHeadPreservesParkedWait(t *testing.T) {
	for _, kind := range []string{"event", "timer"} {
		t.Run(kind, func(t *testing.T) {
			ctx, conv := t.Context(), uuid.NewV7().String()
			models := newScriptedModelResolver()
			h := newTestAwaitHarness(t, models, nil)
			args := `{"message":"timer","timeout":3600}`
			if kind == "event" {
				args = h.askArgs(conv, 1, "wait", 3600)
			}
			models.steps = []scriptedModelStep{stepAwaitCall("wait", args)}
			parked, state := h.park(conv, "wait", kind)
			key := store.TurnKey{TenantID: h.tenantID, SessionID: parked.ID}
			if len(state.PendingCalls) != 1 || state.PendingCalls[0].TimeoutAt == nil || parked.NextAwaitTimeoutAt == nil ||
				!parked.NextAwaitTimeoutAt.Equal(*state.PendingCalls[0].TimeoutAt) || state.PendingCalls[0].IsDynamicAwait() != (kind == "event") {
				t.Fatalf("expected one parked %s wait with a deadline: %+v", kind, state.PendingCalls)
			}
			wait := domain.EventWaitKey{TenantID: h.tenantID, SessionID: parked.ID, InstanceID: state.PendingCalls[0].InstanceID}
			var eventID, version string
			if kind == "event" {
				eventID = mustAskEventID(t, parked.ID, 1).String()
				version, _ = fetchListenerMeta(ctx, t, h.env.EventPool, wait, eventID)
			}

			// Hold only the submission wakeup. StopTurn wakes the real runner
			// with the unconsumed standalone message still at the queue head.
			queued := operator.New(h.env.PrimaryPools.App, h.env.Store, h.turns, ignoreWakeup, nil)
			for _, action := range []op.Command{
				&op.ProgressCommand{Text: "still waiting"},
				&op.CreateAskCommand{ExpectedRevertClock: parked.RevertClock, Form: op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: "Continue?"}}}},
			} {
				id := uuid.NewV7().String()
				admitted, err := queued.SubmitControl(h.customerCtx, op.Submission{
					TenantID: h.tenantID, ActorID: h.actorID, ConversationID: conv, MessageID: id,
					ExpectedTurnClock: parked.TurnClock, Action: action,
				})
				if err != nil || admitted.MessageID != id || admitted.ConversationID != conv {
					t.Fatalf("admit %T: %+v, %v", action, admitted, err)
				}
				view, err := h.turns.Inspect(ctx, key)
				if err != nil || view.Running || view.MessageID != "" || len(view.Pending) != 1 || view.Pending[0].MessageID != id {
					t.Fatalf("expected %T alone at the queue head: %+v, %v", action, view, err)
				}
				input, system, err := turncontrol.DecodeTurnControl(view.Pending[0])
				if err != nil || system || input.Predecessor != "" {
					t.Fatalf("expected standalone %T without a predecessor: %+v, %v", action, input, err)
				}
				if err = h.operator.StopTurn(h.customerCtx, h.tenantID, h.actorID, conv, id, nil); err != nil {
					t.Fatalf("stop %T: %v", action, err)
				}
				h.unchanged(conv, parked, state)
				page, err := h.turns.Read(ctx, key, id, "")
				if err != nil || page.StreamID != id || len(page.Frames) != 0 || page.Result == nil ||
					page.Result.Code != apperr.CodeRPCCanceled || page.Result.Clock != 0 {
					t.Fatalf("%T did not receive its own cancellation: %+v, %v", action, page, err)
				}
				if kind == "event" {
					if got, occurred := fetchListenerMeta(ctx, t, h.env.EventPool, wait, eventID); got != version || occurred != nil {
						t.Fatalf("stopping %T changed the parked listener", action)
					}
				}
			}
			h.stopParked(conv, parked)
			h.settlement(conv, "cancelled")
			if countWaitListeners(ctx, t, h.env.EventPool, wait) != 0 {
				t.Fatal("turn-targeted stop left a listener behind")
			}
		})
	}
}

func TestAwaitRunnerAcceptedCustomerStopSurvivesLeaseLoss(t *testing.T) {
	t.Run("owner only", func(t *testing.T) { checkCustomerStopTakeover(t, false) })
	t.Run("queued progress", func(t *testing.T) { checkCustomerStopTakeover(t, true) })
}

func checkCustomerStopTakeover(t *testing.T, queueProgress bool) {
	t.Helper()
	ctx, conv := t.Context(), uuid.NewV7().String()
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	models := newScriptedModelResolver(stepFinalText("next message"))
	models.onBind.Store(new(func(c context.Context) error {
		close(entered)
		<-release
		return c.Err()
	}))
	h := newTestAwaitHarness(t, models, nil)
	msg := h.submitUser(conv, 0, "stop before takeover")
	awaitBarrier(t, entered)
	key := store.TurnKey{TenantID: h.tenantID, SessionID: h.sessionID(conv)}
	var progressID string
	if queueProgress {
		progressID = uuid.NewV7().String()
		if _, err := h.operator.SubmitControl(h.customerCtx, op.Submission{
			TenantID: h.tenantID, ActorID: h.actorID, ConversationID: conv, MessageID: progressID,
			ExpectedTurnClock: 1, Action: &op.ProgressCommand{Text: "queued before stop"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.operator.StopTurnTarget(h.customerCtx, h.tenantID, h.actorID, conv, op.TurnTarget{TurnClock: 1}, nil); err != nil {
		t.Fatal(err)
	}
	view, err := h.turns.Inspect(ctx, key)
	if err != nil || view.MessageID != msg || view.Cancel == nil || view.Cancel.MessageID != msg {
		t.Fatalf("stop not bound to the acknowledged message: %+v, %v", view, err)
	}
	h.dropRedis(key, ":lease")
	if err = h.dispatch(ctx, domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
		t.Fatal(err)
	}
	h.waitRedisIdle(conv, "accepted stop")
	clock := checkCustomerStopReceipts(t, h, key, msg, progressID, view)
	checkAfterCustomerStop(t, h, conv, progressID, clock)
}

func checkAfterCustomerStop(t *testing.T, h *testAwaitHarness, conv, progressID string, clock int64) {
	t.Helper()
	closed, state := h.waitClosed(conv, "accepted stop", domain.StateStageCompletedFailure)
	rows := h.recordsOfType(conv, domain.CommitTypeCompletedFailure)
	if closed.TurnClock != clock || closed.SystemOriginTurnClock != nil || !state.FailureCancelled ||
		len(rows) != 1 || awaitCommitPayload[domain.CompletedFailurePayload](t, rows[0]).StopCommandID != "target:0:1" ||
		len(h.recordsOfType(conv, domain.CommitTypeLogProviderRequest)) != 0 {
		t.Fatalf("wrong cancellation after takeover: %+v, %+v", closed, rows)
	}
	if progressID != "" {
		notes := h.recordsOfType(conv, domain.CommitTypeIndexEventNoSteer)
		if len(notes) != 1 || notes[0].SourceEventID != domain.ProgressSourceID(progressID) || notes[0].CommitIndex <= rows[0].CommitIndex {
			t.Fatalf("queued progress was not committed once after the stop: %+v", notes)
		}
	}
	h.submitUser(conv, closed.TurnClock, "continue")
	if next, _ := h.waitClosed(conv, "new user turn", domain.StateStageCompletedSuccess); next.TurnClock != clock+1 {
		t.Fatalf("stale stop affected next turn: %+v", next)
	}
}

func checkCustomerStopReceipts(t *testing.T, h *testAwaitHarness, key store.TurnKey, msg, progressID string, view store.TurnSnapshot) int64 {
	t.Helper()
	page, err := h.turns.Read(t.Context(), key, msg, "")
	if err != nil || page.Result == nil || page.Result.Clock != 1 || page.Result.Code != apperr.CodeRPCCanceled {
		t.Fatalf("stop advanced the original clock: %+v err=%v", page.Result, err)
	}
	clock := int64(1)
	if progressID != "" {
		if len(view.Pending) != 1 || view.Pending[0].MessageID != progressID || view.Pending[0].ExpectedTurnClock != 1 {
			t.Fatalf("missing queued command before takeover: %+v", view.Pending)
		}
		input, system, decodeErr := turncontrol.DecodeTurnControl(view.Pending[0])
		if decodeErr != nil || system || input.Predecessor != msg {
			t.Fatalf("queued progress lost its active predecessor: %+v, %v", input, decodeErr)
		}
		page, err = h.turns.Read(t.Context(), key, progressID, "")
		if err != nil || page.Result == nil || page.Result.Code != "" {
			t.Fatalf("queued progress rejected: %+v err=%v", page.Result, err)
		}
		clock++
	}
	return clock
}

func (p *pauseAfterCommit) WithinTenantTx(ctx context.Context, tenant uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	if err := p.TenantTransactor.WithinTenantTx(ctx, tenant, opts, fn); err != nil {
		return err
	}
	if gate := p.gate.Swap(nil); gate != nil {
		(*gate)()
	}
	return nil
}

func pausedOutput(t *testing.T, next scriptedModelStep) (scriptedModelStep, <-chan struct{}, func()) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	t.Cleanup(resume)
	return func(c context.Context, req llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
		close(entered)
		select {
		case <-c.Done():
			return llm.StreamResult{}, c.Err()
		case <-release:
			return next(c, req, emit)
		}
	}, entered, resume
}

func TestAwaitRunnerStopFenceAfterRedisExpiry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		offset   int64
		takeover bool
	}{
		{"origin", 0, false},
		{"current", 1, false},
		{"origin_after_takeover", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, conv := t.Context(), uuid.NewV7().String()
			models := newScriptedModelResolver()
			h := newTestAwaitHarness(t, models, nil)
			pool := &pauseAfterCommit{TenantTransactor: h.runnerTx}
			h.runnerTx = pool
			h.startRunnerWithTestClock(ctx, models)
			system, active, resume := pausedOutput(t, stepFinalText("system"))
			user, joined, finish := pausedOutput(t, stepFinalText("user"))
			models.steps = []scriptedModelStep{stepFinalText("first"), stepAwaitCall("wait", h.askArgs(conv, 1, "wait", 120)), system, user}
			h.submitUser(conv, 0, "first")
			prior, _ := h.waitClosed(conv, "prior turn", domain.StateStageCompletedSuccess)
			h.waitRedisIdle(conv, "prior turn")
			h.submitUser(conv, prior.TurnClock, "park")
			parked, _ := h.waitClosed(conv, "park", domain.StateStageAwaitPending)
			h.waitRedisIdle(conv, "park")
			key := store.TurnKey{TenantID: h.tenantID, SessionID: parked.ID}
			origin := parked.TurnClock
			h.dropRedis(key, "")
			committed, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			if !tc.takeover {
				// The primary already owns the new clock; Redis has not acknowledged it.
				pool.gate.Store(new(func() { close(committed); <-release }))
			}
			if _, err := h.bus.Publisher().Occur(ctx, eventbuspub.OccurRequest{
				TenantID: h.tenantID, EventID: mustAskEventID(t, parked.ID, 1), Payload: []byte(`{}`),
			}); err != nil {
				t.Fatal(err)
			}
			if tc.takeover {
				awaitBarrier(t, active)
			} else {
				awaitBarrier(t, committed)
			}
			checkOrigin := func(s domain.Session, clock int64) {
				t.Helper()
				if !s.TurnOpen || s.TurnClock != clock || s.SystemOriginTurnClock == nil || *s.SystemOriginTurnClock != origin {
					t.Fatalf("wrong system interval [%d,%d]: %+v", origin, clock, s)
				}
			}
			open, _ := h.waitState(conv, "system turn", func(s domain.Session, _ domain.AgentState) bool { return s.TurnOpen })
			checkOrigin(open, origin+1)
			if tc.takeover {
				if err := h.env.PrimaryPools.Worker.WithinTenantTx(ctx, h.tenantID, nil, func(c context.Context, tx db.Tx) error {
					var err error
					open, err = h.env.Store.BeginTurn(c, tx, store.BeginTurnParams{
						TenantID: h.tenantID, SessionID: parked.ID, TurnOpenMode: store.TurnOpenModeSystemTakeover,
					})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				checkOrigin(open, origin+2)
			}
			stop := func(clock int64) error {
				return h.operator.StopTurnTarget(h.customerCtx, h.tenantID, h.actorID, conv, op.TurnTarget{TurnClock: clock}, nil)
			}
			reject := func(clock int64) {
				t.Helper()
				err := stop(clock)
				if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != public.CodeClockConflict {
					t.Fatalf("out-of-range stop(%d): %v", clock, err)
				}
			}
			reject(origin - 1)
			reject(open.TurnClock + 1)
			if err := stop(origin + tc.offset); err != nil {
				t.Fatal(err)
			}
			unblock()
			resume()
			closed, state := h.waitClosed(conv, "cancelled", domain.StateStageCompletedFailure)
			h.waitRedisIdle(conv, "cancelled")
			if closed.SystemOriginTurnClock != nil || !state.FailureCancelled || closed.TurnClock < open.TurnClock || (!tc.takeover && closed.TurnClock != open.TurnClock) {
				t.Fatalf("wrong cancellation boundary: %+v, %+v", closed, state)
			}
			if tc.takeover {
				h.submitUser(conv, closed.TurnClock, "next user turn")
				awaitBarrier(t, joined)
				for clock := origin; clock <= closed.TurnClock; clock++ {
					reject(clock)
				}
				finish()
				if next, _ := h.waitClosed(conv, "next user turn", domain.StateStageCompletedSuccess); next.TurnClock != closed.TurnClock+1 {
					t.Fatalf("next user turn: %+v", next)
				}
			}
		})
	}
}

func TestAwaitRunnerJoinedStream(t *testing.T) {
	for _, takeover := range []bool{false, true} {
		t.Run(fmt.Sprintf("takeover=%t", takeover), func(t *testing.T) {
			ctx, conv := t.Context(), uuid.NewV7().String()
			first, started, resume := pausedOutput(t, stepToolCall("one", `{"cmd":"echo one"}`))
			paused := make(chan struct{})
			models := newScriptedModelResolver()
			second := func(c context.Context, req llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
				// Stop before the next request can become in-flight to verify stream
				// request index monotonicity across takeover.
				if takeover {
					models.onBind.Store(new(func(bind context.Context) error {
						close(paused)
						<-bind.Done()
						return bind.Err()
					}))
				}
				return stepToolCall("two", `{"cmd":"echo two"}`)(c, req, emit)
			}
			models.steps = []scriptedModelStep{first, second, stepFinalText("done")}
			h := newTestAwaitHarness(t, models, nil)
			msg := h.submitUser(conv, 0, "first")
			awaitBarrier(t, started)
			defer resume()
			h.submitUser(conv, 1, "reset the input budget")
			resume()
			if takeover {
				awaitBarrier(t, paused)
				h.startRunnerWithTestClock(ctx, newScriptedModelResolver(stepToolCall("three", `{"cmd":"echo three"}`), stepFinalText("done after takeover")))
			}
			var indices []int32
			pending, completed := map[string]int32{}, map[string]int32{}
			watch, cancel := context.WithTimeout(h.customerCtx, 10*time.Second)
			defer cancel()
			result, err := h.operator.WatchTurn(watch, h.tenantID, h.actorID, conv, msg, "", func(ev op.Event) error {
				if ev.RequestIndex <= 0 {
					t.Errorf("unbound stream event: %+v", ev)
				}
				switch tool := ev.Content.(type) {
				case op.RequestCommitted:
					indices = append(indices, ev.RequestIndex)
				case op.Tool:
					id := tool.InstanceID
					if id == "" || completed[id] != 0 {
						t.Errorf("missing or duplicate tool: %+v", ev)
					}
					if tool.ResultJSON == "" {
						if pending[id] != 0 {
							t.Errorf("duplicate invocation: %s", id)
						}
						pending[id] = ev.RequestIndex
					} else {
						if pending[id] != ev.RequestIndex || tool.TimeoutAt != nil {
							t.Errorf("wrong result origin or deadline: %+v", ev)
						}
						completed[id] = ev.RequestIndex
					}
				}
				return nil
			})
			wantTools := 2
			wantIndices := []int32{1, 2, 3}
			if takeover {
				wantTools = 3
				wantIndices = []int32{1, 2, 3, 4}
				if err != nil || result.CompletedTurnClock == nil || *result.CompletedTurnClock != 2 {
					t.Fatalf("takeover stream: %+v, %v", result, err)
				}
				if s, _ := h.waitClosed(conv, "takeover complete", domain.StateStageCompletedSuccess); s.TurnClock != 2 {
					t.Fatalf("takeover clock: %d", s.TurnClock)
				}
			} else if err != nil || result.CompletedTurnClock == nil || *result.CompletedTurnClock != 1 {
				t.Fatalf("joined budget: %+v, %v", result, err)
			}
			tools := h.listCompletedTools(conv)
			if !slices.Equal(indices, wantIndices) || len(tools) != wantTools || len(pending) != wantTools || len(completed) != wantTools {
				t.Fatalf("requests=%v, pending=%v, completed=%v, tools=%+v", indices, pending, completed, tools)
			}
			for i, tool := range tools {
				if completed[tool.Call.InstanceID] != indices[i] {
					t.Fatalf("wrong request for %s: %v", tool.Call.InstanceID, completed)
				}
			}
		})
	}
}

func TestAwaitRunnerDrainPreservesAdmission(t *testing.T) {
	for _, action := range []string{"event", "timeout", "user", "unregistered"} {
		t.Run(action, func(t *testing.T) {
			ctx, conv := t.Context(), uuid.NewV7().String()
			models := newScriptedModelResolver()
			h := newTestAwaitHarness(t, models, nil)
			models.steps = []scriptedModelStep{stepAwaitCall("watch", h.askArgs(conv, 1, "watch", 120)), stepFinalText("done")}
			var parked domain.Session
			var state domain.AgentState
			if action == "unregistered" {
				// Cut the first owner off after the primary snapshot and before registration.
				blocked := make(chan struct{})
				h.eventsTx.onRead.Store(new(func(c context.Context) {
					h.eventsTx.onRead.Store(nil)
					close(blocked)
					<-c.Done()
				}))
				h.submitUser(conv, 0, "watch")
				awaitBarrier(t, blocked)
				parked, state = h.waitState(conv, "admitted wait", func(s domain.Session, st domain.AgentState) bool {
					return s.TurnOpen && st.Stage == domain.StateStageAwaitPending
				})
			} else {
				parked, state = h.park(conv, "watch", action)
			}
			h.bus = eventbus.New(h.eventsTx, nil, h.delivery, eventbus.Config{AcceptNewDynamicWaits: new(false)})
			h.startRunnerWithTestClock(ctx, models)
			if action == "unregistered" {
				var resumed domain.AgentState
				parked, resumed = h.waitClosed(conv, "registered during drain", domain.StateStageAwaitPending)
				h.waitRedisIdle(conv, "registered during drain")
				if !slices.EqualFunc(state.PendingCalls, resumed.PendingCalls, domain.PendingToolCall.Equal) {
					t.Fatalf("takeover changed the original wait: %+v -> %+v", state, resumed)
				}
			}
			call := state.PendingCalls[0]
			id := mustAskEventID(t, parked.ID, 1)
			switch action {
			case "timeout":
				h.timeouts.clock.Store(call.TimeoutAt)
				h.deliverTimeout(ctx, parked.ID, call.InstanceID, true)
				h.settlement(conv, "timed_out")
			case "user":
				h.submitUser(conv, parked.TurnClock, "interrupt")
				if got := h.settlement(conv, "interrupted")[0]; got.Reason != "user_input" {
					t.Fatalf("wrong interruption: %+v", got)
				}
			default:
				if _, err := h.bus.Publisher().Occur(ctx, eventbuspub.OccurRequest{TenantID: h.tenantID, EventID: id, Payload: []byte(`{}`)}); err != nil {
					t.Fatal(err)
				}
				if got := h.settlement(conv, "event_occurred")[0]; got.EventID != id.String() {
					t.Fatalf("wrong occurrence: %+v", got)
				}
			}
		})
	}
}

func requireAwaitError(t *testing.T, tool domain.CompletedToolPayload, code, field string) {
	t.Helper()
	var out map[string]string
	if err := json.Unmarshal(tool.Result.Output, &out); err != nil || !tool.Result.IsError ||
		out["status"] != "error" || out["code"] != code || out["field"] != field || out["error"] == "" {
		t.Fatalf("tool %s: %s, %v, want %s(%s)", tool.Call.CallID, tool.Result.Output, err, code, field)
	}
}

func TestAwaitRunnerTakeoverDeniedCleansRegisteredListener(t *testing.T) {
	t.Parallel()
	ctx, conv := t.Context(), uuid.NewV7().String()
	id := mustTerminalEventID(t, "job").String()
	models := newScriptedModelResolver(stepAwaitCall("watch",
		fmt.Sprintf(`{"events":[%q],"message":"watch","timeout":120}`, id)), stepFinalText("done"))
	registered := make(chan struct{})
	var h *testAwaitHarness
	allow := func(work context.Context, _ uuid.UUID, _ public.SessionID, _ []eventbuspub.DynamicEventID) error {
		h.eventsTx.onAfterRead.Store(new(func() { close(registered); <-work.Done() }))
		return nil
	}
	h = newTestAwaitHarness(t, models, nil, runner.WithAwaitAuthorizer(allow))
	h.submitUser(conv, 0, "watch terminal")
	awaitBarrier(t, registered)
	current, state := h.waitState(conv, "open wait", func(s domain.Session, st domain.AgentState) bool {
		return s.TurnOpen && st.Stage == domain.StateStageAwaitPending && len(st.PendingCalls) == 1
	})
	call := state.PendingCalls[0]
	wait := domain.EventWaitKey{TenantID: h.tenantID, SessionID: current.ID, InstanceID: call.InstanceID}
	pool := h.env.EventPool
	rows, _ := scanListenerPage(t, pool, store.ScanListenersParams{Now: *call.TimeoutAt})
	if len(rows) != 1 || rows[0].WaitKey() != wait || rows[0].EventID != id {
		t.Fatalf("registered listeners: %+v", rows)
	}
	other := wait
	other.InstanceID = "other"
	registerPendingWait(ctx, t, h.bus, other, *call.TimeoutAt, id)

	// A successor without permission must commit the rejection before
	// releasing the original listener, without touching another instance.
	cleaning, proceed := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	defer release()
	h.eventsTx.onRead.Store(new(func(context.Context) {
		h.eventsTx.onRead.Store(nil)
		close(cleaning)
		<-proceed
	}))
	h.startRunnerWithTestClock(ctx, models)
	awaitBarrier(t, cleaning)
	tools := h.listCompletedTools(conv)
	if countWaitListeners(ctx, t, pool, wait) != 1 || len(tools) != 1 || tools[0].Call.InstanceID != wait.InstanceID {
		t.Fatalf("missing durable rejection before cleanup: %+v", tools)
	}
	requireAwaitError(t, tools[0], "event_not_authorized", "events[0]")
	release()
	final, _ := h.waitClosed(conv, "denied wait", domain.StateStageCompletedSuccess)
	if final.TurnClock != current.TurnClock+1 || final.NextAwaitTimeoutAt != nil ||
		countWaitListeners(ctx, t, pool, wait) != 0 || countWaitListeners(ctx, t, pool, other) != 1 {
		t.Fatalf("incorrect listener ownership after takeover: %+v", final)
	}
}

func TestAwaitRunnerSystemFollowUp(t *testing.T) {
	for _, tc := range []struct {
		name              string
		event, stop, file bool
	}{
		{name: "timeout"},
		{name: "event", event: true},
		{name: "file without text", file: true},
		{name: "stop after admission", stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, conv := t.Context(), uuid.NewV7().String()
			models := newScriptedModelResolver()
			h := newTestAwaitHarness(t, models, nil)
			args := `{"message":"wait","timeout":30}`
			if tc.event {
				args = h.askArgs(conv, 1, "wait", 120)
			} else {
				h.timeouts.clock.Store(new(time.Now().Add(-time.Hour)))
			}
			const text = "also check the logs"
			var seen atomic.Bool
			blocked, entered, release := pausedOutput(t, stepFinalText("system reply"))
			checkInput := func(ctx context.Context, req llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
				seen.Store(slices.ContainsFunc(req.Input, func(item llm.InputItem) bool {
					msg, ok := item.(llm.MessageItem)
					if !ok || msg.Role != llm.RoleUser {
						return false
					}
					if tc.file {
						return slices.ContainsFunc(msg.Parts, func(part llm.ContentPart) bool {
							return part.Type == llm.ContentPartTypeFile && part.Filename == "logs.txt" && part.Data == "bG9ncw=="
						})
					}
					return msg.Text == text
				}))
				return stepFinalText("checked")(ctx, req, emit)
			}
			models.steps = []scriptedModelStep{stepAwaitCall("wait", args), blocked, checkInput}
			parked, state := h.park(conv, "start", tc.name)
			if tc.event {
				if result, err := h.bus.Occur(ctx, eventbus.OccurRequest{
					TenantID: h.tenantID, EventID: mustAskEventID(t, parked.ID, 1).String(), Payload: []byte(`{}`),
				}); err != nil || result.NotifiedListeners != 1 {
					t.Fatalf("wake by event: %+v, %v", result, err)
				}
			} else {
				call := state.PendingCalls[0]
				h.timeouts.clock.Store(call.TimeoutAt)
				h.deliverTimeout(ctx, parked.ID, call.InstanceID, false)
			}
			awaitBarrier(t, entered)
			page, err := h.operator.GetConversation(h.customerCtx, h.tenantID, h.actorID, op.ConversationRequest{ConversationID: conv})
			open := page.State
			if err != nil || !open.TurnOpen || !open.CanAppend || open.ActiveMessageID != "" || open.TurnClock <= parked.TurnClock {
				t.Fatalf("active system turn = %+v, %v", open, err)
			}
			if _, err = h.operator.SubmitControl(h.customerCtx, op.Submission{
				TenantID: h.tenantID, ActorID: h.actorID, ConversationID: conv, MessageID: uuid.NewV7().String(),
				ExpectedTurnClock: parked.TurnClock, Action: &op.InputCommand{Text: "stale"},
			}); !hasErrCode(err, public.CodeClockConflict) {
				t.Fatalf("follow-up with the parked clock: %v", err)
			}

			id := uuid.NewV7().String()
			input := &op.InputCommand{Text: text}
			if tc.file {
				input = &op.InputCommand{Attachments: []op.Attachment{{
					Kind: "file", Name: "logs.txt", MIMEType: "text/plain", URL: "data:text/plain;base64,bG9ncw==",
				}}}
			}
			if _, err = h.operator.SubmitControl(h.customerCtx, op.Submission{
				TenantID: h.tenantID, ActorID: h.actorID, ConversationID: conv, MessageID: id,
				ExpectedTurnClock: open.TurnClock, Action: input,
			}); err != nil {
				t.Fatal(err)
			}
			wantClock := open.TurnClock
			if tc.stop {
				target := op.TurnTarget{RevertClock: open.RevertClock, TurnClock: open.TurnClock}
				if err = h.operator.StopTurnTarget(h.customerCtx, h.tenantID, h.actorID, conv, target, nil); err != nil {
					t.Fatal(err)
				}
				wantClock++
			}
			release()
			closed, _ := h.waitClosed(conv, "follow-up answered", domain.StateStageCompletedSuccess)
			h.waitRedisIdle(conv, "follow-up settled")
			if !seen.Load() {
				t.Fatal("missing follow-up in the next model request")
			}
			if closed.TurnClock != wantClock {
				t.Fatalf("final turn clock = %d, want %d", closed.TurnClock, wantClock)
			}
			if tc.stop {
				if failures := h.recordsOfType(conv, domain.CommitTypeCompletedFailure); len(failures) != 1 {
					t.Fatalf("stopped system turn failures = %d, want 1", len(failures))
				}
				return
			}
			key := store.TurnKey{TenantID: h.tenantID, SessionID: parked.ID}
			receipt, err := h.turns.Read(ctx, key, id, "")
			if err != nil || receipt.StreamID != id || len(receipt.Frames) != 0 || receipt.Result == nil || receipt.Result.Clock != 0 || receipt.Result.Code != "" {
				t.Fatalf("expected an applied receipt without a stream: %+v, %v", receipt, err)
			}
		})
	}
}

func TestAwaitRunnerStructuredErrors(t *testing.T) {
	conv := uuid.NewV7().String()
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil)
	own := mustAskEventID(t, h.sessionID(conv), 1).String()
	foreign := mustAskEventID(t, public.NewSessionID(), 1).String()
	cases := []struct{ raw, code, field string }{
		{`[]`, "invalid_arguments", ""},
		{`{"event_ids":[],"message":"wait","timeout":1}`, "unknown_field", "event_ids"},
		{`{"events":null,"message":"wait","timeout":1}`, "invalid_events", "events"},
		{`{"events":[` + strings.Repeat(`"terminal:t:exited",`, 64) + `"terminal:t:exited"],"message":"wait","timeout":1}`, "too_many_events", "events"},
		{fmt.Sprintf(`{"events":[%q,"bad"],"message":"wait","timeout":1}`, own), "invalid_event_id", "events[1]"},
		{`{"message":"  ","timeout":1}`, "invalid_message", "message"},
		{`{"message":"wait","timeout":0}`, "invalid_timeout", "timeout"},
		{fmt.Sprintf(`{"events":[%q],"message":"wait","timeout":1}`, foreign), "event_not_authorized", "events[0]"},
		{fmt.Sprintf(`{"events":[%q,%q,%q],"message":"wait","timeout":1}`, own, own, foreign), "event_not_authorized", "events[2]"},
		{`{"events":["terminal:t:exited"],"message":"wait","timeout":1}`, "event_not_authorized", "events[0]"},
	}
	for i, tc := range cases {
		models.steps = append(models.steps, stepAwaitCall(fmt.Sprintf("invalid_%d", i), tc.raw))
	}
	models.steps = append(models.steps, stepFinalText("done"))
	h.submitUser(conv, 0, "validate")
	h.waitClosed(conv, "structured errors", domain.StateStageCompletedSuccess)
	tools := h.listCompletedTools(conv)
	if len(tools) != len(cases) {
		t.Fatalf("got %d errors, want %d", len(tools), len(cases))
	}
	for i, tc := range cases {
		requireAwaitError(t, tools[i], tc.code, tc.field)
	}

	drain := newScriptedModelResolver()
	d := newTestAwaitHarness(t, drain, new(false))
	drain.steps = []scriptedModelStep{stepAwaitCall("dynamic", d.askArgs(conv, 1, "watch", 60)), stepAwaitCall("timer", `{"message":"wait","timeout":120}`)}
	_, st := d.park(conv, "watch", "draining")
	rejected := d.listCompletedTools(conv)
	if len(rejected) != 1 || len(st.PendingCalls) != 1 || st.PendingCalls[0].CallID != "timer" {
		t.Fatalf("wrong admission partition: %+v, %+v", rejected, st)
	}
	requireAwaitError(t, rejected[0], "dynamic_events_disabled", "events")
}

func TestAwaitUpstreamSchema(t *testing.T) {
	var captured atomic.Pointer[[]byte]
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		captured.Store(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, `event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"message","id":"m1","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"ok"}]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"r1","status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}

`)
	}))
	t.Cleanup(upstream.Close)
	h := newAwaitHarness(t, nil, nil, upstream)
	conv := uuid.NewV7().String()
	h.submitUser(conv, 0, "schema")
	h.waitClosed(conv, "HTTP response", domain.StateStageCompletedSuccess)
	var req struct {
		Tools []struct {
			Name       string `json:"name"`
			Parameters struct {
				Properties map[string]struct {
					MaxItems int `json:"maxItems"`
				} `json:"properties"`
				Additional *bool `json:"additionalProperties"`
			} `json:"parameters"`
		} `json:"tools"`
	}
	body := captured.Load()
	if body == nil {
		t.Fatal("missing upstream request")
	}
	if err := json.Unmarshal(*body, &req); err != nil {
		t.Fatal(err)
	}
	for _, tool := range req.Tools {
		if tool.Name == "await_event" {
			p := tool.Parameters
			if _, old := p.Properties["event_ids"]; old || p.Properties["events"].MaxItems != 64 || p.Additional == nil || *p.Additional {
				t.Fatalf("wrong upstream schema: %+v", p)
			}
			return
		}
	}
	t.Fatal("missing upstream await_event schema")
}

func TestCompletionWatermarkToggleDisableReenablePostgres18(t *testing.T) {
	// All paths start with a visible completion A at sequence 1. Reopening
	// invalidates A even if the events database is disabled until cycle B ends.
	for _, tc := range []struct {
		path string
		seq  int64
		hit  bool
	}{
		{"watcher", 3, true},
		{"online_watcher", 3, true},
		{"direct_completion", 3, true},
		{"offline_completion", 3, true},
		{"revert", 2, false},
	} {
		path := tc.path
		t.Run(path, func(t *testing.T) {
			ctx, conv := t.Context(), uuid.NewV7().String()
			producer := public.NewSessionID()
			id := mustCompletionEventID(t, producer).String()
			models := newScriptedModelResolver(stepAwaitCall("watch", fmt.Sprintf(`{"events":[%q],"message":"watch","timeout":120}`, id)), stepFinalText("done"))
			h := newTestAwaitHarness(t, models, nil, runner.WithAwaitAuthorizer(func(_ context.Context, _ uuid.UUID, _ public.SessionID, ids []eventbuspub.DynamicEventID) error {
				if len(ids) != 1 || ids[0].String() != id {
					return domain.ErrUnauthorizedAwaitEvent
				}
				return nil
			}))
			pool, tenant, st := h.env.PrimaryPools.Worker, h.tenantID, h.env.Store
			disabled := st.WithCompletionIntentsEnabled(false)
			relay := eventbus.NewCompletionRelay(pool, st, h.bus, eventbus.RelayConfig{})
			tx := func(fn func(context.Context, db.Tx) error) {
				t.Helper()
				if err := pool.WithinTenantTx(ctx, tenant, nil, fn); err != nil {
					t.Fatal(err)
				}
			}
			check := func(seq int64, resetPending bool, earliest int64) bool {
				t.Helper()
				var matches bool
				err := pool.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
					s, err := st.GetSessionBaseline(c, r, tenant, producer)
					if err != nil {
						return err
					}
					intent, found, err := st.GetEarliestCompletionIntent(c, r, tenant, producer)
					matches = s.CompletionSeq == seq && s.CompletionResetPending == resetPending &&
						found == (earliest != 0) && intent.Seq == earliest && (earliest != 2 || intent.Operation == domain.CompletionOpReset)
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
				return matches
			}
			apply := func(count int, seq int64, occurred bool) {
				t.Helper()
				rep, err := relay.RelaySession(ctx, tenant, producer)
				if err != nil || rep.Applied != count || rep.Acked != count || !check(seq, false, 0) {
					t.Fatalf("relay to %d: %+v, %v", seq, rep, err)
				}
				requireRelayedCompletion(ctx, t, h.env, tenant, producer, seq, occurred)
			}
			seedCompleteTurn(ctx, t, pool, st, tenant, producer, time.Now().UTC(), "mock-model")
			apply(1, 1, true)
			var open domain.Session
			tx(func(c context.Context, tx db.Tx) error {
				var err error
				open, err = st.BeginTurn(c, tx, store.BeginTurnParams{TenantID: tenant, SessionID: producer})
				return err
			})
			appendGroup := func(writer *store.Store, payload domain.CommitPayload, closeTurn bool) store.AppendCommitGroupResult {
				t.Helper()
				var result store.AppendCommitGroupResult
				tx(func(c context.Context, tx db.Tx) error {
					var err error
					result, err = writer.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
						TenantID: tenant, SessionID: producer, Fence: open.Fence(), CloseTurn: closeTurn,
						Commits: []store.CommitInput{{SourceEventID: uuid.NewV7().String(), Payload: payload}},
					})
					return err
				})
				return result
			}
			var b int64
			if path == "revert" {
				tx(func(c context.Context, tx db.Tx) error {
					s, err := disabled.RevertTo(c, tx, store.RevertToParams{
						TenantID: tenant, SessionID: producer, Fence: open.Fence(), TargetCommitIndex: 1,
					})
					if err == nil && (s.CompletionSeq != 1 || !s.CompletionResetPending) {
						t.Fatalf("lost pending reset on revert: %+v", s)
					}
					return err
				})
			} else {
				writer := disabled
				if path == "online_watcher" {
					writer = st
				}
				appendGroup(writer, domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "B"}}}, false)
				if path == "offline_completion" {
					b = appendGroup(disabled, domain.CompletedSuccessPayload{}, false).CommitIndex
				}
			}
			if path != "online_watcher" && !check(1, true, 0) {
				t.Fatal("disabled writes must retain the watermark and owe a reset without publishing")
			}

			switch path {
			case "watcher", "online_watcher":
				h.submitUser(conv, 0, "watch B")
				h.waitState(conv, "unprojected reset", func(s domain.Session, state domain.AgentState) bool {
					return s.TurnOpen && state.Stage == domain.StateStageAwaitPending && len(state.PendingCalls) == 1
				})
				if !pollUntil(5*time.Second, 20*time.Millisecond, func() bool { return check(2, false, 2) }) || len(h.listCompletedTools(conv)) != 0 {
					t.Fatal("watcher consumed A or failed to materialize the reset")
				}
				apply(1, 2, false)
				if err := h.dispatch(ctx, domain.WakeupRequest{TenantID: tenant, SessionID: h.sessionID(conv), Reason: domain.WakeupReasonHandoff}); err != nil {
					t.Fatal(err)
				}
				parked, state := h.waitClosed(conv, "fresh listener", domain.StateStageAwaitPending)
				h.waitRedisIdle(conv, "fresh listener")
				result := appendGroup(st, domain.CompletedSuccessPayload{}, true)
				if intents := result.CompletionIntents; len(intents) != 1 || intents[0].Seq != 3 || intents[0].Operation != domain.CompletionOpComplete {
					t.Fatalf("expected Complete(3): %+v", intents)
				}
				// A due timeout cannot substitute for the still-unrelayed B.
				call := state.PendingCalls[0]
				h.timeouts.clock.Store(call.TimeoutAt)
				h.deliverTimeout(ctx, parked.ID, call.InstanceID, true)
				h.unchanged(conv, parked, state)
				apply(1, tc.seq, tc.hit)
				got := h.settlement(conv, "event_occurred")[0]
				if got.EventID != id {
					t.Fatalf("wrong completion: %+v", got)
				}
				requireCompletionResult(t, got.Payload, result.CommitIndex)
				return
			case "direct_completion":
				result := appendGroup(st, domain.CompletedSuccessPayload{}, true)
				b = result.CommitIndex
				if intents := result.CompletionIntents; len(intents) != 2 || intents[0].Seq != 2 || intents[0].Operation != domain.CompletionOpReset ||
					intents[1].Seq != 3 || intents[1].Operation != domain.CompletionOpComplete {
					t.Fatalf("expected Reset(2), Complete(3): %+v", intents)
				}
			case "offline_completion", "revert":
				if path == "offline_completion" {
					// The open turn still owns B. A reader must wait for its close,
					// even one that cannot publish.
					err := pool.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
						_, _, err := st.ReconcilePendingCompletionReset(c, tx, tenant, producer, time.Now().UTC())
						return err
					})
					if !errors.Is(err, store.ErrProjectionBehind) || !check(1, true, 0) {
						t.Fatalf("reconcile an open terminal turn: %v", err)
					}
					tx(func(c context.Context, tx db.Tx) error {
						_, err := disabled.StopTurn(c, tx, store.StopTurnParams{TenantID: tenant, SessionID: producer, Fence: open.Fence()})
						return err
					})
				}
				for _, changed := range []bool{true, false} {
					tx(func(c context.Context, tx db.Tx) error {
						seq, reconciled, err := st.ReconcilePendingCompletionReset(c, tx, tenant, producer, time.Now().UTC())
						if err == nil && (seq != tc.seq || reconciled != changed) {
							t.Fatalf("reset reconciliation: seq=%d reconciled=%t", seq, reconciled)
						}
						return err
					})
				}
			}
			reg := eventbus.RegisterAndReadRequest{
				Wait:     domain.EventWaitKey{TenantID: tenant, SessionID: public.NewSessionID(), InstanceID: "watch"},
				EventIDs: []string{id}, CompletionMinSeq: map[string]int64{id: tc.seq}, TimeoutAt: time.Now().Add(time.Hour),
			}
			if _, err := h.bus.RegisterAndRead(ctx, reg); !errors.Is(err, store.ErrProjectionBehind) || !check(tc.seq, false, 2) {
				t.Fatalf("stale A visible before relay: %v", err)
			}
			apply(int(tc.seq-1), tc.seq, tc.hit)
			got, err := h.bus.RegisterAndRead(ctx, reg)
			if err != nil || got.Occurred != tc.hit || (got.Event != nil) != tc.hit {
				t.Fatalf("registration at sequence %d: %+v, %v", tc.seq, got, err)
			}
			if tc.hit {
				requireCompletionResult(t, got.Event.Payload, b)
			}
		})
	}
}

func requireCompletionResult(t *testing.T, payload jsontext.Value, commit int64) {
	t.Helper()
	var result domain.CompletionImmutableResult
	if err := json.Unmarshal(payload, &result); err != nil || result.CommitIndex != commit || result.Outcome != domain.CompletionOutcomeSuccess {
		t.Fatalf("completion %s, %v, want commit %d", payload, err, commit)
	}
}
