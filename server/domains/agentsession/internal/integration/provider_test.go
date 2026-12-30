package integration_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	turnprefix "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/prefix"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type providerPGSession struct {
	t          *testing.T
	pool       db.TenantTransactor
	store      *store.Store
	tenantID   uuid.UUID
	sessionID  public.SessionID
	settings   domain.LlmSettingsSnapshotPayload
	caps       llm.ProviderCapabilities
	fence      domain.SessionFence
	lastIdx    int64
	cache      bool
	restore429 bool
}

type providerStubTurn struct {
	res    llm.StreamResult
	events []llm.StreamEvent
	err    error
}

type providerModelStub struct {
	t           *testing.T
	tenantID    uuid.UUID
	providerID  llm.ProviderID
	profile     llm.ModelProfile
	turns       []providerStubTurn
	streamReqs  []llm.StreamRequest
	boundModels []string
	onBind      func(int) error
	stream      func(context.Context, llm.StreamRequest, func(llm.StreamEvent) error) (llm.StreamResult, error)
}

type providerBoundModel struct {
	stub    *providerModelStub
	profile llm.ModelProfile
	used    bool
}

type providerTxProbe struct {
	db.TenantTransactor
	writes  int
	readErr error
}

func (c *providerTxProbe) WithinTenantTx(ctx context.Context, tenant uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	c.writes++
	return c.TenantTransactor.WithinTenantTx(ctx, tenant, opts, fn)
}

func (c *providerTxProbe) WithinTenantRead(ctx context.Context, tenant uuid.UUID, fn func(context.Context, db.Reader) error) error {
	if c.readErr != nil {
		return c.readErr
	}
	return c.TenantTransactor.WithinTenantRead(ctx, tenant, fn)
}

func seedProviderPGSession(t *testing.T, cfg llm.ProtocolConfig, model, prompt string) *providerPGSession {
	t.Helper()
	return seedProviderHistory(t, cfg, model, userInput(prompt))
}

func seedProviderHistory(t *testing.T, cfg llm.ProtocolConfig, model string, opening domain.CommitPayload) *providerPGSession {
	t.Helper()

	_, pools, st := openTestEnv(t)
	sess := &providerPGSession{
		t:         t,
		pool:      pools.App,
		store:     st,
		tenantID:  uuid.NewV7(),
		sessionID: public.NewSessionID(),
		caps:      llm.CapabilitiesFor(cfg),
		settings: domain.LlmSettingsSnapshotPayload{
			ProviderID: llm.NewProviderID(),
			Protocol:   cfg.Protocol(),
			Model:      model,
			Cwd:        &domain.WorkspaceCwd{EnvironmentID: waitWorkspace, Path: "/workspace"},
		},
		lastIdx: 1,
	}

	sess.seed(opening)
	return sess
}

func (s *providerPGSession) seed(opening ...domain.CommitPayload) {
	s.t.Helper()
	commits := make([]store.CommitInput, 0, 1+len(opening))
	commits = append(commits, store.CommitInput{Payload: s.settings})
	for _, p := range opening {
		commits = append(commits, store.CommitInput{Payload: p})
	}
	if txErr := s.pool.WithinTenantTx(s.t.Context(), s.tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, cErr := s.store.CreateSession(txCtx, tx, store.CreateSessionParams{ID: s.sessionID, TenantID: s.tenantID}); cErr != nil {
			return cErr
		}
		turn, bErr := s.store.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: s.tenantID, SessionID: s.sessionID})
		if bErr != nil {
			return bErr
		}
		s.fence = turn.Fence()
		_, aErr := s.store.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{TenantID: s.tenantID, SessionID: s.sessionID, Fence: s.fence, Commits: commits})
		return aErr
	}); txErr != nil {
		s.t.Fatalf("seed session: %v", txErr)
	}
}

func (s *providerPGSession) newModelStub(contextWindow int64, turns ...providerStubTurn) *providerModelStub {
	return &providerModelStub{
		t:          s.t,
		tenantID:   s.tenantID,
		providerID: s.settings.ProviderID,
		profile: llm.ModelProfile{
			Protocol:       s.settings.Protocol,
			Stateful:       s.caps.SupportsContinuation,
			EndpointDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Model:          llm.ModelSpec{ID: s.settings.Model, ContextWindow: new(contextWindow)},
			Capabilities:   s.caps,
			Compaction:     llm.CompactionStrategy{Mode: llm.CompactionStrategyAuto},
		},
		turns: turns,
	}
}

func (s *providerPGSession) openProvider(
	models llm.ModelResolver,
	configure func(*domain.ProviderTurn),
) domain.AgentStateMachine {
	s.t.Helper()

	spec := domain.ProviderTurn{
		TenantID:        s.tenantID,
		SessionID:       s.sessionID,
		Fence:           s.fence,
		Tools:           []llm.ToolDefinition{{Name: "lookup", Parameters: jsontext.Value(`{"type":"object"}`)}},
		EnableTurnCache: s.cache,
		Restore429:      s.restore429,
	}
	if configure != nil {
		configure(&spec)
	}
	prov, err := statemachine.New(spec, s.pool, s.store, models, nil)
	if err != nil {
		s.t.Fatalf("bind test turn: %v", err)
	}
	return prov
}

func (s *providerPGSession) readGroup(idx int64, stepErr error) (domain.AgentState, map[domain.CommitType]domain.CommitPayload) {
	s.t.Helper()

	if stepErr != nil || idx <= s.lastIdx {
		s.t.Fatalf("provider step returned (%d, %v), want commit index > %d", idx, stepErr, s.lastIdx)
	}
	s.lastIdx = idx

	var state domain.AgentState
	byType := make(map[domain.CommitType]domain.CommitPayload)
	if readErr := s.pool.WithinTenantRead(s.t.Context(), s.tenantID, func(rCtx context.Context, r db.Reader) error {
		recs, recErr := s.store.GetCommitExact(rCtx, r, store.GetCommitExactParams{
			TenantID:    s.tenantID,
			SessionID:   s.sessionID,
			CommitIndex: idx,
		})
		if recErr != nil {
			return recErr
		}
		for _, rec := range recs {
			byType[rec.CommitType] = rec.Payload
		}
		var stateErr error
		state, stateErr = s.store.GetStateAt(rCtx, r, store.GetStateAtParams{
			TenantID:  s.tenantID,
			SessionID: s.sessionID,
		})
		return stateErr
	}); readErr != nil {
		s.t.Fatalf("readGroup(%d): %v", idx, readErr)
	}
	return state, byType
}

func (s *providerPGSession) readHead() (int64, domain.AgentState) {
	s.t.Helper()

	var (
		head  int64
		state domain.AgentState
	)
	if readErr := s.pool.WithinTenantRead(s.t.Context(), s.tenantID, func(rCtx context.Context, r db.Reader) error {
		session, sessErr := s.store.GetSession(rCtx, r, s.tenantID, s.sessionID)
		if sessErr != nil {
			return sessErr
		}
		head = session.HeadCommitIndex
		var stateErr error
		state, stateErr = s.store.GetStateAt(rCtx, r, store.GetStateAtParams{
			TenantID:  s.tenantID,
			SessionID: s.sessionID,
		})
		return stateErr
	}); readErr != nil {
		s.t.Fatalf("readHead: %v", readErr)
	}
	return head, state
}

func (m *providerModelStub) BindModel(
	_ context.Context,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	model string,
) (llm.BoundModel, error) {
	if tenantID != m.tenantID || providerID != m.providerID || model != m.profile.Model.ID {
		m.t.Fatalf("BindModel(%s, %s, %q) mismatch", tenantID, providerID, model)
	}
	m.boundModels = append(m.boundModels, model)
	if m.onBind != nil {
		if err := m.onBind(len(m.boundModels)); err != nil {
			return nil, err
		}
	}
	return &providerBoundModel{stub: m, profile: m.profile}, nil
}

func (b *providerBoundModel) Profile() llm.ModelProfile {
	return b.profile
}

func (b *providerBoundModel) Stream(
	ctx context.Context,
	req llm.StreamRequest,
	onEvent func(llm.StreamEvent) error,
) (llm.StreamResult, error) {
	b.consume(req.TenantID, req.ProviderID, req.Model)
	b.stub.streamReqs = append(b.stub.streamReqs, req)
	if b.stub.stream != nil {
		return b.stub.stream(ctx, req, onEvent)
	}
	if len(b.stub.streamReqs) > len(b.stub.turns) {
		b.stub.t.Fatalf("unexpected dispatch %d", len(b.stub.streamReqs))
	}
	turn := b.stub.turns[len(b.stub.streamReqs)-1]
	for _, ev := range turn.events {
		if err := onEvent(ev); err != nil {
			return llm.StreamResult{}, err
		}
	}
	res := turn.res
	if turn.err == nil {
		if res.Model == "" {
			res.Model = b.profile.Model.ID
		}
		if res.FinishReason == "" {
			res.FinishReason = llm.FinishReasonStop
		}
	}
	return res, turn.err
}

func (b *providerBoundModel) consume(tenantID uuid.UUID, providerID llm.ProviderID, model string) {
	if b.used {
		b.stub.t.Fatalf("BoundModel reused after single operation")
	}
	if (tenantID != uuid.Nil() && tenantID != b.stub.tenantID) ||
		(!providerID.IsZero() && providerID != b.stub.providerID) ||
		(model != "" && model != b.profile.Model.ID) {
		b.stub.t.Fatalf("BoundModel request identity mismatch: tenant=%s provider=%s model=%q", tenantID, providerID, model)
	}
	b.used = true
}

func assistantStopTurn(id string, phase llm.MessagePhase, text string, usage llm.Usage) providerStubTurn {
	return providerStubTurn{
		res: llm.StreamResult{Usage: usage},
		events: []llm.StreamEvent{
			llm.OutputItemEvent{Item: llm.MessageItem{
				ID:    id,
				Role:  llm.RoleAssistant,
				Phase: phase,
				Text:  text,
			}},
		},
	}
}

func (s *providerPGSession) cachedTurn(models llm.ModelResolver) (domain.AgentStateMachine, *providerTxProbe) {
	s.t.Helper()
	tx := &providerTxProbe{TenantTransactor: s.pool}
	turn, err := statemachine.New(domain.ProviderTurn{
		TenantID: s.tenantID, SessionID: s.sessionID, Fence: s.fence, EnableTurnCache: true,
	}, tx, s.store, models, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return turn, tx
}

// A normal stop is terminal. Settle a tool to reach the next inference with
// both the snapshot and history still cached from the previous dispatch.
func (s *providerPGSession) cachedAfterTool() (domain.AgentStateMachine, *providerModelStub, *providerTxProbe) {
	s.t.Helper()
	ctx := s.t.Context()
	models := s.newModelStub(256000,
		providerStubTurn{
			res: llm.StreamResult{FinishReason: llm.FinishReasonToolCalls},
			events: []llm.StreamEvent{llm.OutputItemEvent{Item: llm.ToolCallItem{
				ID: "fc_1", CallID: "call_1", Name: "lookup", Arguments: jsontext.Value(`{}`),
			}}},
		},
		assistantStopTurn("second", llm.MessagePhaseFinal, "done", llm.Usage{}),
	)
	turn, tx := s.cachedTurn(models)
	state, _ := s.readGroup(turn.RequestLLM(ctx, nil))
	if state.Stage != domain.StateStageToolPending || len(state.PendingCalls) != 1 {
		s.t.Fatalf("expected one pending tool, got %+v", state)
	}
	state, _ = s.readGroup(turn.CompleteToolCall(ctx, state.PendingCalls[0], domain.ToolResult{Output: jsontext.Value(`"ok"`)}))
	if state.Stage != domain.StateStageToolCompleted || tx.writes != 2 {
		s.t.Fatalf("after tool: state=%s writes=%d", state.Stage, tx.writes)
	}
	return turn, models, tx
}

func TestProviderCachedReadFailureDefersDispatch(t *testing.T) {
	ctx := t.Context()
	sess := seedProviderPGSession(t, llm.ResponsesConfig{}, "main", "initial")
	turn, models, tx := sess.cachedAfterTool()
	// Fail before the read callback, after the cached step has bound its model.
	tx.readErr = errors.New("tenant read unavailable")
	idx, err := turn.RequestLLM(ctx, nil)
	if idx != 0 || !errors.Is(err, domain.ErrDispatchCheckFailed) || !errors.Is(err, tx.readErr) {
		t.Fatalf("dispatch = (%d, %v), want a retryable coordination failure", idx, err)
	}
	if head, _ := sess.readHead(); head != sess.lastIdx || tx.writes != 2 || len(models.boundModels) != 2 || len(models.streamReqs) != 1 {
		t.Fatalf("head=%d writes=%d bindings=%d streams=%d, want unchanged history and no second send", head, tx.writes, len(models.boundModels), len(models.streamReqs))
	}
	tx.readErr = nil
	state, _ := sess.readGroup(turn.RequestLLM(ctx, nil))
	if state.Stage != domain.StateStageCompletedSuccess || len(models.streamReqs) != 2 {
		t.Fatalf("retry: state=%s streams=%d", state.Stage, len(models.streamReqs))
	}
}

func TestProviderCachedTurnResumesAfterAutoCompaction(t *testing.T) {
	ctx := t.Context()
	sess := seedProviderPGSession(t, llm.ResponsesConfig{}, "main", "check status")
	firstReply := strings.Repeat("Earlier status detail. ", 200)
	models := sess.newModelStub(256000,
		assistantStopTurn("first", llm.MessagePhaseFinal, firstReply, llm.Usage{}),
		providerStubTurn{err: &llm.ProtocolError{StatusCode: http.StatusBadRequest, ContextWindowExceeded: true}},
		assistantStopTurn("second", llm.MessagePhaseFinal, "Resumed.", llm.Usage{}),
	)
	checked := make(map[int]bool)
	tx := &providerTxProbe{TenantTransactor: sess.pool}
	turn, err := statemachine.New(domain.ProviderTurn{
		TenantID: sess.tenantID, SessionID: sess.sessionID, Fence: sess.fence, EnableTurnCache: true,
		BeforeModelDispatch: func(context.Context) error {
			checked[len(models.streamReqs)] = true
			return nil
		},
	}, tx, sess.store, models, nil)
	if err != nil {
		t.Fatal(err)
	}
	sess.readGroup(turn.RequestLLM(ctx, nil))
	sess.readGroup(turn.Resume(ctx, domain.ResumeReasonUserRequest))
	before := sess.lastIdx
	state, group := sess.readGroup(turn.RequestLLM(ctx, nil))
	if log, ok := group[domain.CommitTypeLogProviderRequest].(domain.ProviderRequestLogPayload); !ok || log.Retries != 1 {
		t.Fatalf("post-compaction request log = %+v (ok=%t), want Retries=1 across window change", group[domain.CommitTypeLogProviderRequest], ok)
	}
	if state.Stage != domain.StateStageCompletedSuccess || sess.lastIdx != before+2 || tx.writes != 4 || len(models.streamReqs) != 3 || len(models.boundModels) != 3 {
		t.Fatalf("state=%s head=%d writes=%d bindings=%d streams=%d, want local compaction and one resumed response", state.Stage, sess.lastIdx, tx.writes, len(models.boundModels), len(models.streamReqs))
	}
	if !checked[0] || !checked[1] || !checked[2] {
		t.Fatalf("coordination check missed inference attempts: %v", checked)
	}
	point := sess.localPoint(before+1, true, "")
	requireHistory(t, point, "check status")
	input := models.streamReqs[2].Input
	assertProjectionMarks(t, inputMarks(input), sess.snapshot(), true, itemMark{string(llm.RoleUser), "check status"})
	if strings.Contains(encoded(t, input), "Earlier status detail.") {
		t.Fatal("resumed request retained evicted history")
	}
}

func TestProviderReloadsSupersededCacheBeforeDispatch(t *testing.T) {
	ctx := t.Context()
	sess := seedProviderPGSession(t, llm.ResponsesConfig{}, "main", "initial")
	turn, models, tx := sess.cachedAfterTool()
	if err := sess.pool.WithinTenantTx(ctx, sess.tenantID, nil, func(ctx context.Context, tx db.Tx) error {
		_, appendErr := sess.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: sess.tenantID, SessionID: sess.sessionID, Fence: sess.fence,
			Commits: statemachine.InputCommits("new-input", "follow-up", "", nil, nil),
		})
		return appendErr
	}); err != nil {
		t.Fatal(err)
	}
	sess.readGroup(turn.RequestLLM(ctx, nil))
	if len(models.boundModels) != 3 || len(models.streamReqs) != 2 || tx.writes != 3 || sess.lastIdx != 5 {
		t.Fatalf("bindings=%d streams=%d writes=%d head=%d; want 3, 2, 3, 5", len(models.boundModels), len(models.streamReqs), tx.writes, sess.lastIdx)
	}
	input := models.streamReqs[1].Input
	if len(input) == 0 {
		t.Fatal("missing replayed history")
	}
	last, ok := input[len(input)-1].(llm.MessageItem)
	if !ok || last.Role != llm.RoleUser || (last.Text != "follow-up" && (len(last.Parts) != 1 || last.Parts[0].Text != "follow-up")) {
		t.Fatalf("request missed the concurrent input: %+v", input)
	}
}

func TestAgentCoreProviderReadOnlyDispatch(t *testing.T) {
	limited := providerStubTurn{err: &llm.ProtocolError{StatusCode: http.StatusTooManyRequests, Retryable: true}}
	expired := providerStubTurn{err: &llm.ProtocolError{StatusCode: http.StatusNotFound, ContinuationExpired: true}}
	overflow := providerStubTurn{err: &llm.ProtocolError{StatusCode: http.StatusBadRequest, ContextWindowExceeded: true}}
	// A coordination error must never be treated as an upstream rejection.
	handoff := errors.Join(domain.ErrDispatchCheckFailed, &llm.ProtocolError{StatusCode: http.StatusBadRequest})
	for _, tc := range []struct {
		name      string
		sent      []providerStubTurn
		stop      error
		committed domain.CommitPayload
	}{
		{name: "initial", stop: domain.ErrDispatchYielded},
		{name: "handoff", stop: handoff},
		{name: "rate_limit_retry", sent: []providerStubTurn{limited}, stop: context.Canceled, committed: domain.RetryLogPayload{}},
		{name: "continuation_replay", sent: []providerStubTurn{expired}, stop: handoff, committed: domain.ContinuationInvalidPayload{}},
		{name: "after_compaction", sent: []providerStubTurn{overflow}, stop: store.ErrTurnLeaseLost, committed: domain.CompactionHandoffPayload{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var cfg llm.ProtocolConfig = llm.ResponsesConfig{}
			firstText := "Done."
			if _, compact := tc.committed.(domain.CompactionHandoffPayload); compact {
				firstText = strings.Repeat("Earlier status detail. ", 200)
			}
			first := assistantStopTurn("first", llm.MessagePhaseFinal, firstText, llm.Usage{})
			if _, replay := tc.committed.(domain.ContinuationInvalidPayload); replay {
				cfg = llm.GeminiInteractionsConfig{}
				first.res.ContinuationID = "previous"
			}
			sess := seedProviderPGSession(t, cfg, "main", "check status")
			models := sess.newModelStub(256000, append([]providerStubTurn{first}, tc.sent...)...)
			tx := &providerTxProbe{TenantTransactor: sess.pool}
			// Let early attempts pass; stop only the pending inference attempt.
			check := func(context.Context) error {
				if len(models.streamReqs) == len(models.turns) {
					return tc.stop
				}
				return nil
			}
			turn, err := statemachine.New(domain.ProviderTurn{
				TenantID: sess.tenantID, SessionID: sess.sessionID, Fence: sess.fence,
				BeforeModelDispatch: check,
			}, tx, sess.store, models, nil)
			if err != nil {
				t.Fatal(err)
			}
			sess.readGroup(turn.RequestLLM(ctx, nil))
			sess.readGroup(turn.Resume(ctx, domain.ResumeReasonUserRequest))
			if tx.writes != 2 {
				t.Fatalf("initial response and resume used %d write transactions, want 2", tx.writes)
			}
			tx.writes = 0
			index, err := turn.RequestLLM(ctx, nil)
			wantBinds := len(models.turns)
			if len(tc.sent) == 0 {
				wantBinds++
			}
			if index != 0 || !errors.Is(err, tc.stop) || len(models.streamReqs) != len(models.turns) || len(models.boundModels) != wantBinds {
				t.Fatalf("dispatch = (%d, %v), bindings=%d (want %d), streams=%d", index, err, len(models.boundModels), wantBinds, len(models.streamReqs))
			}
			head, state := sess.readHead()
			writes := 0
			if tc.committed != nil {
				writes = 1
				_, group := sess.readGroup(sess.lastIdx+1, nil)
				if got := group[tc.committed.CommitType()]; reflect.TypeOf(got) != reflect.TypeOf(tc.committed) {
					t.Fatalf("got %T, want %T before dispatch stopped", got, tc.committed)
				}
				if _, compact := tc.committed.(domain.CompactionHandoffPayload); compact {
					sess.localPoint(sess.lastIdx, true, "")
				}
			}
			if tx.writes != writes || head != sess.lastIdx || state.Stage != domain.StateStageResuming {
				t.Fatalf("writes=%d, head=%d, state=%s; want %d, %d, resuming", tx.writes, head, state.Stage, writes, sess.lastIdx)
			}
		})
	}
}

func TestAgentCoreManualCompactionRejectionLeavesControlUnsettled(t *testing.T) {
	ctx := t.Context()
	sess := seedProviderPGSession(t, llm.ResponsesConfig{}, "main", "check status")
	models := sess.newModelStub(256000,
		assistantStopTurn("first", llm.MessagePhaseFinal, "Done.", llm.Usage{}),
		providerStubTurn{err: &llm.ProtocolError{StatusCode: http.StatusBadRequest, ContextWindowExceeded: true}},
	)
	const source = "control:manual-compact"
	tx := &providerTxProbe{TenantTransactor: sess.pool}
	specFor := func(prefix string, check func(context.Context) error) domain.ProviderTurn {
		return domain.ProviderTurn{
			TenantID: sess.tenantID, SessionID: sess.sessionID, Fence: sess.fence,
			SystemPrompt:        prefix,
			BeforeModelDispatch: check,
		}
	}
	noDispatch := func(context.Context) error {
		t.Fatal("local compaction checked model dispatch")
		return nil
	}
	assertNoReceipt := func() {
		t.Helper()
		if err := sess.pool.WithinTenantRead(ctx, sess.tenantID, func(ctx context.Context, r db.Reader) error {
			_, found, readErr := sess.store.FindInput(ctx, r, sess.tenantID, sess.sessionID, source)
			if found {
				return errors.New("manual compaction recorded a control receipt before command settlement")
			}
			return readErr
		}); err != nil {
			t.Fatal(err)
		}
	}
	reject := func(prefix string, kind apperr.Kind, code string, wantStreams int) {
		t.Helper()
		manual, err := statemachine.New(specFor(prefix, noDispatch), tx, sess.store.WithControl(source), models, nil)
		if err != nil {
			t.Fatal(err)
		}
		index, compactErr := manual.Compact(t.Context(), new(false))
		ae, ok := errors.AsType[*apperr.Error](compactErr)
		if index != 0 || !ok || ae.Kind != kind || ae.Code != code || tx.writes != 0 || len(models.streamReqs) != wantStreams {
			t.Fatalf("manual compaction: index=%d err=%v writes=%d streams=%d; want %s/%s without writes or dispatch", index, compactErr, tx.writes, len(models.streamReqs), kind, code)
		}
		if head, _ := sess.readHead(); head != sess.lastIdx {
			t.Fatalf("rejected compaction advanced history from %d to %d", sess.lastIdx, head)
		}
		assertNoReceipt()
	}
	reject("sys", apperr.KindPrecondition, public.CodeInvalidInput, 0)
	turn, err := statemachine.New(specFor("sys", nil), sess.pool, sess.store, models, nil)
	if err != nil {
		t.Fatal(err)
	}
	sess.readGroup(turn.RequestLLM(ctx, nil))
	oversized := strings.Repeat("fixed prefix ", 100000)
	reject(oversized, apperr.KindPrecondition, llm.CodeContextWindowExceeded, 1)

	// An unshrinkable overflow during automatic compaction still ends inference.
	sess.readGroup(turn.Resume(ctx, domain.ResumeReasonUserRequest))
	failTurn, err := statemachine.New(specFor(oversized, nil), sess.pool, sess.store, models, nil)
	if err != nil {
		t.Fatal(err)
	}
	index, err := failTurn.RequestLLM(ctx, nil)
	if err == nil || index != sess.lastIdx+1 || len(models.streamReqs) != 2 {
		t.Fatalf("automatic compaction: index=%d err=%v streams=%d", index, err, len(models.streamReqs))
	}
	state, group := sess.readGroup(index, nil)
	failure, ok := group[domain.CommitTypeCompletedFailure].(domain.CompletedFailurePayload)
	if !ok || failure.AbortReason != domain.AbortReasonUpstreamFailed || state.Stage != domain.StateStageCompletedFailure {
		t.Fatalf("automatic compaction did not persist the upstream failure: %+v", group)
	}
}

func TestAgentCoreProviderGeminiInteractionsTurn(t *testing.T) {
	ctx := t.Context()
	sess := seedProviderPGSession(t, llm.GeminiInteractionsConfig{}, "gemini-2.5-flash", "check status")

	prefix := "System instructions and catalog."
	toolArgs := `{"id":"srv-1"}`
	turn1Usage := llm.Usage{InputTokens: new(int64(40)), OutputTokens: new(int64(12)), CachedTokens: nil, CacheCreationTokens: new(int64(0)), TotalTokens: new(int64(52))}
	turn2Usage := llm.Usage{InputTokens: new(int64(65)), OutputTokens: new(int64(8)), CachedTokens: new(int64(0)), CacheCreationTokens: nil, TotalTokens: new(int64(73))}
	expiredErr := apperr.Wrap(
		&llm.ProtocolError{
			StatusCode:          http.StatusNotFound,
			Protocol:            llm.ProtocolGeminiInteractions,
			Code:                "previous_interaction_not_found",
			Message:             "expired",
			ContinuationExpired: true,
		},
		apperr.KindPrecondition,
		llm.CodeContinuationExpired,
		"upstream LLM continuation expired or not found",
	)
	models := sess.newModelStub(
		256000,
		providerStubTurn{
			res: llm.StreamResult{ContinuationID: "interaction_1", FinishReason: llm.FinishReasonToolCalls, Usage: turn1Usage},
			events: []llm.StreamEvent{
				llm.ContinuationEvent{ContinuationID: "interaction_1"},
				llm.ToolCallDeltaEvent{CallID: "call_1", ToolName: "lookup", ArgumentsDelta: toolArgs},
				llm.OutputItemEvent{Item: llm.ToolCallItem{
					ID:        "fc_1",
					CallID:    "call_1",
					Name:      "lookup",
					Arguments: jsontext.Value(toolArgs),
				}},
				llm.UsageEvent{Usage: turn1Usage},
				llm.CompletedEvent{FinishReason: llm.FinishReasonToolCalls},
			},
		},
		providerStubTurn{err: expiredErr},
		providerStubTurn{
			res: llm.StreamResult{ContinuationID: "interaction_2", Usage: turn2Usage},
			events: []llm.StreamEvent{
				llm.ContinuationEvent{ContinuationID: "interaction_2"},
				llm.TextDeltaEvent{Text: "All healthy."},
				llm.OutputItemEvent{Item: llm.MessageItem{
					ID:    "msg_final",
					Role:  llm.RoleAssistant,
					Phase: llm.MessagePhaseFinal,
					Text:  "All healthy.",
				}},
				llm.UsageEvent{Usage: turn2Usage},
				llm.CompletedEvent{FinishReason: llm.FinishReasonStop},
			},
		},
	)

	var (
		prefixLoads int
		gotCwd      *domain.WorkspaceCwd
		deltas      []llm.StreamEvent
		baseIndex   int64
	)
	var cache turnprefix.Cache
	prov := sess.openProvider(models, func(spec *domain.ProviderTurn) {
		spec.SystemPrompt = prefix
		spec.LoadPrefix = func(ctx context.Context, c *domain.WorkspaceCwd) (domain.AgentContextPrefix, error) {
			gotCwd = c
			return cache.Load(ctx, c, public.BindingRequest{}, func(_ context.Context, b public.BindingRequest) (public.WorkspaceCapabilities, error) {
				if b.IncludeContext {
					prefixLoads++
				}
				return public.WorkspaceCapabilities{Directory: c.Path, Source: "test"}, nil
			})
		}
	})
	onDelta := func(head int64, ev llm.StreamEvent) error {
		switch ev.(type) {
		case llm.TextDeltaEvent, llm.ToolCallDeltaEvent:
			deltas = append(deltas, ev)
			baseIndex = head
			return nil
		}
		return apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "unexpected non-delta event")
	}

	// 1. Initial tool-calling step persists PendingTools, Continuation, and ProviderRequest log.
	st1, g1 := sess.readGroup(prov.RequestLLM(ctx, onDelta))
	if gotCwd == nil || *gotCwd != *sess.settings.Cwd {
		t.Fatalf("LoadPrefix cwd = %+v, want %+v", gotCwd, sess.settings.Cwd)
	}
	if st1.Stage != domain.StateStageToolPending || len(st1.PendingCalls) != 1 {
		t.Fatalf("post-call state = %+v, want ToolPending with 1 call", st1)
	}
	if pending := st1.PendingCalls[0]; pending.ItemID != "fc_1" || pending.CallID != "call_1" || pending.Name != "lookup" {
		t.Fatalf("pending tool call = %+v, want fc_1/call_1/lookup", pending)
	}
	cont1, okCont := g1[domain.CommitTypeContinuation].(domain.ContinuationGeminiPayload)
	if !okCont || cont1.InteractionID != "interaction_1" || cont1.ProviderID != sess.settings.ProviderID {
		t.Fatalf("continuation #1 = %+v (ok=%v)", cont1, okCont)
	}
	log1, okLog1 := g1[domain.CommitTypeLogProviderRequest].(domain.ProviderRequestLogPayload)
	if !okLog1 || log1.Model != sess.settings.Model || log1.InputTokens == nil || *log1.InputTokens != 40 || log1.OutputTokens == nil || *log1.OutputTokens != 12 {
		t.Fatalf("provider log #1 = %+v (ok=%v)", log1, okLog1)
	}
	if log1.CachedTokens != nil || log1.CacheCreationTokens == nil || *log1.CacheCreationTokens != 0 {
		t.Fatalf("provider log #1 cache counts = (cached=%v, creation=%v), want (nil, 0)", log1.CachedTokens, log1.CacheCreationTokens)
	}

	// 2. CompleteToolCall settles the pending call; RequestLLM tries the continuation,
	// falls back to full replay with ID fidelity on expiry, and commits AssistantFinal + Completed.Success.
	stDone, _ := sess.readGroup(prov.CompleteToolCall(ctx, st1.PendingCalls[0], domain.ToolResult{Output: jsontext.Value(`"healthy"`)}))
	if stDone.Stage != domain.StateStageToolCompleted {
		t.Fatalf("post-tool stage = %s, want %s", stDone.Stage, domain.StateStageToolCompleted)
	}

	st2, g2 := sess.readGroup(prov.RequestLLM(ctx, onDelta))
	if len(models.streamReqs) != 3 {
		t.Fatalf("stream request count = %d, want 3", len(models.streamReqs))
	}
	if len(deltas) != 2 {
		t.Fatalf("provisional delta count = %d, want 2 (%#v)", len(deltas), deltas)
	}
	if _, okD0 := deltas[0].(llm.ToolCallDeltaEvent); !okD0 {
		t.Fatalf("deltas[0] = %#v, want ToolCallDeltaEvent", deltas[0])
	}
	if _, okD1 := deltas[1].(llm.TextDeltaEvent); !okD1 || baseIndex != sess.lastIdx-1 {
		t.Fatalf("deltas[1] = %#v, want TextDeltaEvent based on the rejection at %d", deltas[1], sess.lastIdx-1)
	}

	wantResult := llm.ToolResultItem{CallID: "call_1", Name: "lookup", Output: "healthy"}
	inc := models.streamReqs[1]
	if inc.ContinuationID != "interaction_1" || !reflect.DeepEqual(inc.Input, []llm.InputItem{wantResult}) {
		t.Fatalf("incremental request = (cont=%q, input=%#v), want interaction_1 + only tool result", inc.ContinuationID, inc.Input)
	}

	full := models.streamReqs[2]
	if full.ContinuationID != "" || !strings.HasPrefix(full.SystemPrompt, prefix+"\n") || full.SystemPrompt != models.streamReqs[0].SystemPrompt || !strings.Contains(full.SystemPrompt, gotCwd.Path) || len(full.Input) != 3 {
		t.Fatalf("full replay request = (cont=%q, prompt=%q, len=%d)", full.ContinuationID, full.SystemPrompt, len(full.Input))
	}
	wantUser := llm.MessageItem{Role: llm.RoleUser, Text: "check status"}
	if !reflect.DeepEqual(full.Input[0], wantUser) {
		t.Fatalf("full replay input[0] = %#v, want %#v", full.Input[0], wantUser)
	}
	tc, okTC := full.Input[1].(llm.ToolCallItem)
	if !okTC || tc.ID != "fc_1" || tc.CallID != "call_1" || tc.Name != "lookup" {
		t.Fatalf("full replay input[1] = %#v, want ToolCallItem fc_1/call_1/lookup", full.Input[1])
	}
	if argsErr := tc.Arguments.Compact(); argsErr != nil || string(tc.Arguments) != toolArgs {
		t.Fatalf("full replay tool args = %s (err=%v), want %s", tc.Arguments, argsErr, toolArgs)
	}
	if !reflect.DeepEqual(full.Input[2], wantResult) {
		t.Fatalf("full replay input[2] = %#v, want %#v", full.Input[2], wantResult)
	}

	if st2.Stage != domain.StateStageCompletedSuccess {
		t.Fatalf("final stage = %s, want %s", st2.Stage, domain.StateStageCompletedSuccess)
	}
	finalMsg, okFinal := g2[domain.CommitTypeAssistantMessageFinal].(domain.AssistantFinalPayload)
	if !okFinal || finalMsg.ItemID != "msg_final" || len(finalMsg.Parts) != 1 || finalMsg.Parts[0].Text != "All healthy." {
		t.Fatalf("assistant final payload = %+v (ok=%v)", finalMsg, okFinal)
	}
	if _, okDone := g2[domain.CommitTypeCompletedSuccess].(domain.CompletedSuccessPayload); !okDone {
		t.Fatalf("missing Completed.Success in final group: %+v", g2)
	}
	log2, okLog2 := g2[domain.CommitTypeLogProviderRequest].(domain.ProviderRequestLogPayload)
	if !okLog2 || log2.CachedTokens == nil || *log2.CachedTokens != 0 || log2.CacheCreationTokens != nil {
		t.Fatalf("provider log #2 cache counts = (ok=%v, cached=%v, creation=%v), want (true, 0, nil)", okLog2, log2.CachedTokens, log2.CacheCreationTokens)
	}
	if prefixLoads != 1 {
		t.Fatalf("prefixLoads = %d, want 1", prefixLoads)
	}

	// Local compaction closes the continuation without another billed request.
	st3, g3 := sess.readGroup(prov.Compact(ctx, new(false)))
	if st3.Stage != domain.StateStageCompletedSuccess {
		t.Fatalf("post-compact stage = %s, want %s", st3.Stage, domain.StateStageCompletedSuccess)
	}
	point := sess.localPoint(sess.lastIdx, false, "")
	if len(models.streamReqs) != 3 || g3[domain.CommitTypeLogProviderRequest] != nil || len(point.RetainedItems) != 0 {
		t.Fatalf("local compaction: requests=%d group=%+v", len(models.streamReqs), g3)
	}
	requireHistory(t, point, "check status", "All healthy.")
	if prefixLoads != 1 {
		t.Fatalf("prefixLoads after compact = %d, want 1", prefixLoads)
	}
}

func TestAgentCoreProviderRetryRechecksPrefix(t *testing.T) {
	sess := seedProviderPGSession(t, llm.ResponsesConfig{}, "gpt-test", "hello")
	models := sess.newModelStub(256000,
		providerStubTurn{err: &llm.ProtocolError{StatusCode: http.StatusTooManyRequests, Retryable: true, Protocol: llm.ProtocolResponses}},
		assistantStopTurn("final", llm.MessagePhaseFinal, "done", llm.Usage{}),
	)
	prov := sess.openProvider(models, func(spec *domain.ProviderTurn) {
		spec.LoadPrefix = func(_ context.Context, cwd *domain.WorkspaceCwd) (domain.AgentContextPrefix, error) {
			view := domain.AgentContextPrefix{Cwd: *cwd}
			if len(models.streamReqs) == 0 {
				view.Workspace.Project = &public.WorkspaceContext{Cwd: "/first-target"}
			}
			return view, nil
		}
	})
	_, group := sess.readGroup(prov.RequestLLM(t.Context(), nil))
	log, ok := group[domain.CommitTypeLogProviderRequest].(domain.ProviderRequestLogPayload)
	if !ok || log.Retries != 1 || len(models.streamReqs) != 2 || len(models.boundModels) != 2 {
		t.Fatalf("retry accounting: %+v, %d dispatches, %d bindings", log, len(models.streamReqs), len(models.boundModels))
	}
	if !strings.Contains(models.streamReqs[0].SystemPrompt, "/first-target") || strings.Contains(models.streamReqs[1].SystemPrompt, "/first-target") {
		t.Fatal("retry used stale context")
	}
}

func TestAgentCoreProviderOverBudgetAndTransient5xx(t *testing.T) {
	ctx := t.Context()
	// The immutable prefix alone exhausts even an eligible context window.
	sess := seedProviderPGSession(t, llm.ResponsesConfig{}, "gpt-5.4", "check full repository status thoroughly now")
	transient503 := apperr.Wrap(
		&llm.ProtocolError{
			StatusCode: http.StatusServiceUnavailable,
			Protocol:   llm.ProtocolResponses,
			Code:       "service_unavailable",
			Message:    "temporary outage",
			Retryable:  true,
		},
		apperr.KindDependency,
		llm.CodeUpstreamFailed,
		"upstream LLM request failed",
	).WithRetryable(true)
	models := sess.newModelStub(
		256000,
		providerStubTurn{err: transient503},
		providerStubTurn{err: transient503},
		providerStubTurn{err: transient503},
		providerStubTurn{err: transient503},
		providerStubTurn{err: transient503},
		providerStubTurn{err: transient503},
		providerStubTurn{err: transient503},
		assistantStopTurn(
			"msg_commentary",
			llm.MessagePhaseCommentary,
			"Investigating the service status across every configured host.",
			llm.Usage{InputTokens: new(int64(256000)), OutputTokens: new(int64(16)), TotalTokens: new(int64(256016))},
		),
		assistantStopTurn(
			"msg_final",
			llm.MessagePhaseFinal,
			"Done.",
			llm.Usage{InputTokens: new(int64(40)), OutputTokens: new(int64(6)), TotalTokens: new(int64(46))},
		),
	)
	prov := sess.openProvider(models, func(spec *domain.ProviderTurn) {
		spec.SystemPrompt = strings.Repeat("immutable prefix ", 80000)
		spec.RetryDelay = func(context.Context, time.Duration) error { return nil }
	})

	// 1. Over budget with no consumable original history still retries transient 5xx up to 6 times
	// without persisting Completed.Failure when retries exhaust.
	if idx, err := prov.RequestLLM(ctx, nil); idx != 0 || !llm.IsRetryableProtocolError(err) {
		t.Fatalf("transient 5xx RequestLLM = (%d, %v), want (0, retryable ProtocolError)", idx, err)
	}
	if len(models.streamReqs) != 7 {
		t.Fatalf("after step 1: streamReqs=%d, want 7 (1 initial + 6 retries)", len(models.streamReqs))
	}
	if head, st := sess.readHead(); head != 7 || st.Stage != domain.StateStageUserMessage {
		t.Fatalf("post-5xx head/state = (%d, %s), want (7, %s)", head, st.Stage, domain.StateStageUserMessage)
	}

	// 2. Persist one complete exchange that exceeds the compaction budget on its own.
	if st1, _ := sess.readGroup(prov.RequestLLM(ctx, nil)); st1.Stage != domain.StateStageCompletedSuccess {
		t.Fatalf("step 2 stage = %s, want %s", st1.Stage, domain.StateStageCompletedSuccess)
	}
	sess.readGroup(prov.Resume(ctx, domain.ResumeReasonUserRequest))

	// With no possible savings, a resumed inference commits only its own result.
	before := sess.snapshot()
	st2, g2 := sess.readGroup(prov.RequestLLM(ctx, nil))
	if sess.lastIdx != before.Session.HeadCommitIndex+1 || sess.snapshot().Compaction.CommitIndex != before.Compaction.CommitIndex {
		t.Fatalf("non-reducing inference changed the window: head %d -> %d", before.Session.HeadCommitIndex, sess.lastIdx)
	}
	if len(models.streamReqs) != 9 {
		t.Fatalf("after step 3: streamReqs=%d, want 9", len(models.streamReqs))
	}
	if req := models.streamReqs[8]; req.ContinuationID != "" || req.Store != nil || len(req.Input) != 3 || g2[domain.CommitTypeContinuation] != nil {
		t.Fatalf("expected local replay of the whole Responses exchange, got %+v", req)
	}
	if st2.Stage != domain.StateStageCompletedSuccess {
		t.Fatalf("final stage = %s, want %s", st2.Stage, domain.StateStageCompletedSuccess)
	}
	finalMsg, okFinal := g2[domain.CommitTypeAssistantMessageFinal].(domain.AssistantFinalPayload)
	if !okFinal || finalMsg.ItemID != "msg_final" || len(finalMsg.Parts) != 1 || finalMsg.Parts[0].Text != "Done." {
		t.Fatalf("final assistant payload = %+v (ok=%v)", finalMsg, okFinal)
	}
	if _, okDone := g2[domain.CommitTypeCompletedSuccess].(domain.CompletedSuccessPayload); !okDone {
		t.Fatalf("missing Completed.Success in final group: %+v", g2)
	}
}

func TestAgentCoreProviderDisabledAutoAndSummaryModel(t *testing.T) {
	ctx := t.Context()
	sess := seedProviderPGSession(t, llm.ResponsesConfig{}, "gpt-5.4", "check status")
	const summaryModel = "gpt-5.4-mini"

	contextExceeded := apperr.Wrap(
		&llm.ProtocolError{
			StatusCode:            http.StatusBadRequest,
			Protocol:              llm.ProtocolResponses,
			Code:                  "context_length_exceeded",
			Message:               "too long",
			ContextWindowExceeded: true,
		},
		apperr.KindPrecondition,
		public.CodeInvalidInput,
		"context window exceeded",
	)
	models := sess.newModelStub(
		256000,
		assistantStopTurn(
			"msg_commentary",
			llm.MessagePhaseCommentary,
			"Checking status across every host.",
			llm.Usage{InputTokens: new(int64(12)), OutputTokens: new(int64(8)), TotalTokens: new(int64(20))},
		),
		providerStubTurn{err: contextExceeded},
	)
	models.profile.Compaction = llm.CompactionStrategy{
		Mode:         llm.CompactionStrategyDisabled,
		SummaryModel: summaryModel,
	}
	prov := sess.openProvider(models, func(spec *domain.ProviderTurn) {
		spec.SystemPrompt = "sys"
	})

	if st1, _ := sess.readGroup(prov.RequestLLM(ctx, nil)); st1.Stage != domain.StateStageCompletedSuccess {
		t.Fatalf("step 1 stage = %s, want %s", st1.Stage, domain.StateStageCompletedSuccess)
	}
	sess.readGroup(prov.Resume(ctx, domain.ResumeReasonUserRequest))

	idx, err := prov.RequestLLM(ctx, nil)
	if idx <= sess.lastIdx || err == nil {
		t.Fatalf("disabled auto RequestLLM = (%d, %v), want failure commit > %d", idx, err, sess.lastIdx)
	}
	sess.lastIdx = idx
	if len(models.streamReqs) != 2 {
		t.Fatalf("after disabled context overflow: streamReqs=%d, want 2", len(models.streamReqs))
	}
	if _, st := sess.readHead(); st.Stage != domain.StateStageCompletedFailure {
		t.Fatalf("post-overflow stage = %s, want %s", st.Stage, domain.StateStageCompletedFailure)
	}

	st3, g3 := sess.readGroup(prov.Compact(ctx, new(false)))
	if st3.Stage != domain.StateStageCompletedSuccess {
		t.Fatalf("post-compact stage = %s, want %s", st3.Stage, domain.StateStageCompletedSuccess)
	}
	point := sess.localPoint(sess.lastIdx, false, "")
	requireHistory(t, point, "check status")
	if len(models.streamReqs) != 2 || g3[domain.CommitTypeLogProviderRequest] != nil {
		t.Fatalf("manual compaction dispatched or billed: requests=%d group=%+v", len(models.streamReqs), g3)
	}
	wantBound := []string{sess.settings.Model, sess.settings.Model, sess.settings.Model}
	if !reflect.DeepEqual(models.boundModels, wantBound) {
		t.Fatalf("boundModels = %v, want %v", models.boundModels, wantBound)
	}
}
