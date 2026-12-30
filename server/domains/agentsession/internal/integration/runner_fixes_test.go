package integration_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type singleShotEvalFaultProxy struct {
	addr          string
	upstream      string
	ln            net.Listener
	mu            sync.Mutex
	armed         bool
	targetKeyPart string
	wantArgCount  int
	wantArg8      string
	onRejection   func(keys, argv []string) bool
	onRefresh     func()
	onHandoff     func([]string)
	quietControls atomic.Bool
	injected      atomic.Int32
}

type hookedModelResolver struct {
	mu      sync.Mutex
	profile llm.ModelProfile
	onBind  func(call int) error
	onCall  func(ctx context.Context, call int, req llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error)
	binds   int
	streams int
}

type hookedBoundModel struct {
	owner   *hookedModelResolver
	profile llm.ModelProfile
}

type runnerTxProbe struct {
	db.TenantTransactor
	attempts  atomic.Int32
	beforeTx  func() error
	onAfterTx func()
}

type compactStopCase struct {
	name          string
	completedHead bool
	failClose     bool
	failSeal      bool
	afterConsume  bool
	afterJoin     bool
	reject        bool
}

type succeedingExecConnector struct {
	capabilityConnector
}

func (*succeedingExecConnector) StartExecution(_ context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
	exit := int32(0)
	return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: &exit}, nil
}

func (*succeedingExecConnector) ReadOutput(_ context.Context, req public.ExecutionRequest) (public.OutputResult, error) {
	exit := int32(0)
	return public.OutputResult{
		Execution: public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: &exit},
		Output: public.ClientOutput{
			Stdout: public.ClientOutputRange{EOF: true},
		},
	}, nil
}

func startSingleShotEvalFaultProxy(t *testing.T, upstreamAddr string) *singleShotEvalFaultProxy {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fault proxy: %v", err)
	}
	p := &singleShotEvalFaultProxy{
		addr:     ln.Addr().String(),
		upstream: upstreamAddr,
		ln:       ln,
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			wg.Go(func() { p.handleConn(conn) })
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return p
}

func (p *singleShotEvalFaultProxy) ArmTargetEval(targetKeyPart string, wantArgCount int, wantArg8 string) {
	p.mu.Lock()
	p.armed = true
	p.targetKeyPart = targetKeyPart
	p.wantArgCount = wantArgCount
	p.wantArg8 = wantArg8
	p.mu.Unlock()
}

func (p *singleShotEvalFaultProxy) shouldInject(args []string) bool {
	if len(args) < 4 {
		return false
	}
	if !strings.EqualFold(args[0], "EVALSHA") && !strings.EqualFold(args[0], "EVAL") {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// Hold the client receipt before forwarding it to Redis. StopTurn uses
	// a separate connection while the original delivery is still queued.
	if p.onRejection != nil && args[2] == "6" && len(args) >= 9 && p.onRejection(args[3:9], args[9:]) {
		p.onRejection = nil
		return true
	}
	// Inspect has only the four session keys and no arguments.
	if p.onRefresh != nil && args[2] == "4" && len(args) == 7 {
		p.onRefresh()
		p.onRefresh = nil
		return true
	}
	if p.onHandoff != nil && args[2] == "4" && len(args) >= 7 {
		p.onHandoff(args[7:])
	}
	if !p.armed {
		return false
	}
	if args[2] != "4" {
		return false
	}
	if p.targetKeyPart != "" && args[3] != p.targetKeyPart {
		return false
	}
	if p.wantArgCount > 0 && len(args) != p.wantArgCount {
		return false
	}
	if p.wantArg8 != "" && (len(args) <= 8 || args[8] != p.wantArg8) {
		return false
	}
	p.armed = false
	return true
}

// Let the handoff seal pass without a stop, then use the direct connection
// to stop the owner before forwarding the lease release to Redis.
func (p *singleShotEvalFaultProxy) stopAfterSealLocked(t *testing.T, stop func() error) {
	t.Helper()
	var sealed bool
	p.onHandoff = func(args []string) {
		if len(args) == 4 && args[1] == "" && args[2] == "" && args[3] == "true" {
			sealed = true
		}
		if len(args) != 5 || args[1] != "false" {
			return
		}
		p.onHandoff = nil
		if !sealed || args[3] != "" || args[4] != "" {
			t.Error("expected no compact command delivery at seal and relinquish")
		}
		if err := stop(); err != nil {
			t.Errorf("stop before relinquish: %v", err)
		}
	}
}

func (p *singleShotEvalFaultProxy) handleConn(clientConn net.Conn) {
	defer func() { _ = clientConn.Close() }()
	var d net.Dialer
	upConn, err := d.DialContext(context.Background(), "tcp", p.upstream)
	if err != nil {
		return
	}
	defer func() { _ = upConn.Close() }()

	var writeMu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		responses := bufio.NewReader(upConn)
		for {
			// A channel name can span multiple network reads.
			data, rErr := responses.ReadBytes('\n')
			if len(data) > 0 {
				if p.quietControls.Load() {
					data = bytes.ReplaceAll(data, []byte(":silenced"), []byte(":controls"))
				}
				writeMu.Lock()
				_, wErr := clientConn.Write(data)
				writeMu.Unlock()
				if wErr != nil {
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	reader := bufio.NewReader(clientConn)
	for {
		raw, args, rErr := readRESPCommand(reader)
		if rErr != nil {
			break
		}
		// Route only the subscription to a quiet, equal-length channel so the
		// receipt writer, not the listener, reaches the refresh fault first.
		if p.quietControls.Load() && len(args) == 2 && (strings.EqualFold(args[0], "SUBSCRIBE") || strings.EqualFold(args[0], "UNSUBSCRIBE")) {
			raw = bytes.ReplaceAll(raw, []byte(":controls"), []byte(":silenced"))
		}
		if p.shouldInject(args) {
			p.injected.Add(1)
			writeMu.Lock()
			_, wErr := clientConn.Write([]byte("-ERR simulated transient redis blip\r\n"))
			writeMu.Unlock()
			if wErr != nil {
				break
			}
			continue
		}
		if _, wErr := upConn.Write(raw); wErr != nil {
			break
		}
	}
	_ = upConn.Close()
	<-done
}

func readRESPCommand(r *bufio.Reader) ([]byte, []string, error) {
	line, err := r.ReadBytes('\n')
	if err != nil {
		return nil, nil, err
	}
	if len(line) == 0 || line[0] != '*' {
		return line, nil, nil
	}
	var raw bytes.Buffer
	raw.Write(line)
	count, convErr := strconv.Atoi(strings.TrimSpace(string(line[1:])))
	if convErr != nil {
		return raw.Bytes(), nil, convErr
	}
	if count < 0 {
		return raw.Bytes(), nil, nil
	}
	args := make([]string, 0, count)
	for range count {
		hdr, hErr := r.ReadBytes('\n')
		if hErr != nil {
			return nil, nil, hErr
		}
		raw.Write(hdr)
		if len(hdr) == 0 || hdr[0] != '$' {
			return raw.Bytes(), nil, nil
		}
		n, nErr := strconv.Atoi(strings.TrimSpace(string(hdr[1:])))
		if nErr != nil || n < 0 {
			args = append(args, "")
			continue
		}
		payload := make([]byte, n+2)
		if _, pErr := io.ReadFull(r, payload); pErr != nil {
			return nil, nil, pErr
		}
		raw.Write(payload)
		args = append(args, string(payload[:n]))
	}
	return raw.Bytes(), args, nil
}

func runnerClientEntry(t *testing.T, turns *store.TurnStore, lease store.TurnLease, id string) store.TurnControl {
	t.Helper()
	view, err := turns.Inspect(t.Context(), lease.TurnKey)
	if err != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != id || view.Pending[0].Scope != store.ScopeClient {
		t.Fatalf("expected queued client %q: %+v, %v", id, view, err)
	}
	return view.Pending[0]
}

func enqueueRecoveryViaWatchdog(
	ctx context.Context,
	t *testing.T,
	client *redis.Client,
	turns *store.TurnStore,
	key store.TurnKey,
	ctrl turncontrol.SystemControl,
) store.TurnControl {
	t.Helper()
	enc, _, err := turncontrol.EncodeSystemControl(ctrl)
	if err != nil {
		t.Fatalf("EncodeSystemControl: %v", err)
	}
	now := time.Now().Add(time.Minute)
	makeRecoveryEntryDueNow(ctx, t, client, turns, key, now.Add(-5*time.Second))
	claimRes, err := turns.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{
		Now:      now,
		ClaimTTL: 10 * time.Second,
	})
	if err != nil || claimRes.Claim == nil {
		t.Fatalf("ClaimDueRecovery = (%+v, %v)", claimRes, err)
	}
	applyRes, err := turns.ApplyRecoveryClaim(ctx, *claimRes.Claim, store.RecoveryDecision{
		Action:         store.RecoveryActionWake,
		EnqueueControl: &enc,
		Now:            now,
		BaseBackoff:    5 * time.Second,
		MaxBackoff:     30 * time.Second,
	})
	if err != nil || applyRes.Stale || !applyRes.Wake {
		t.Fatalf("ApplyRecoveryClaim = (%+v, %v), want Wake=true Stale=false", applyRes, err)
	}
	return enc
}

func threeStepCrashModels(
	ctx context.Context,
	t *testing.T,
	client *redis.Client,
	turns *store.TurnStore,
	key store.TurnKey,
	ownerID string,
	followUp store.TurnControl,
	callPrefix string,
	crashed *bool,
) *hookedModelResolver {
	t.Helper()
	return &hookedModelResolver{
		profile: defaultTestProfile(),
		onBind: func(bindIdx int) error {
			if bindIdx == 2 && !*crashed {
				*crashed = true
				deleteSessionLease(ctx, t, client, turns, key)
				return store.ErrTurnLeaseLost
			}
			return nil
		},
		onCall: func(_ context.Context, call int, _ llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
			switch call {
			case 0:
				if _, admErr := turns.AdmitControl(ctx, key, ownerID, followUp); admErr != nil {
					t.Errorf("admit %s: %v", followUp.MessageID, admErr)
				}
				_ = onEvent(llm.TextDeltaEvent{OutputIndex: 0, Text: callPrefix + "1"})
				_ = onEvent(llm.OutputItemEvent{Item: llm.ToolCallItem{
					CallID: callPrefix + "-t1", Name: "spawn_terminal", Arguments: jsontext.Value(`{"cmd":"pwd"}`),
				}})
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonToolCalls}, nil
			case 1:
				_ = onEvent(llm.TextDeltaEvent{OutputIndex: 0, Text: callPrefix + "2"})
				_ = onEvent(llm.OutputItemEvent{Item: llm.ToolCallItem{
					CallID: callPrefix + "-t2", Name: "spawn_terminal", Arguments: jsontext.Value(`{"cmd":"ls"}`),
				}})
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonToolCalls}, nil
			case 2:
				_ = onEvent(llm.TextDeltaEvent{OutputIndex: 0, Text: callPrefix + "3"})
				_ = onEvent(llm.OutputItemEvent{Item: llm.ToolCallItem{
					CallID: callPrefix + "-t3", Name: "spawn_terminal", Arguments: jsontext.Value(`{"cmd":"id"}`),
				}})
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonToolCalls}, nil
			default:
				_ = onEvent(llm.TextDeltaEvent{OutputIndex: 0, Text: callPrefix + "4"})
				_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: callPrefix + "4"}})
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, nil
			}
		},
	}
}

func (m *hookedModelResolver) BindModel(_ context.Context, _ uuid.UUID, _ llm.ProviderID, model string) (llm.BoundModel, error) {
	m.mu.Lock()
	idx := m.binds
	m.binds++
	fn := m.onBind
	p := m.profile
	m.mu.Unlock()
	if model != "" {
		p.Model.ID = model
	}
	if fn != nil {
		if err := fn(idx); err != nil {
			return nil, err
		}
	}
	return &hookedBoundModel{owner: m, profile: p}, nil
}

func (b *hookedBoundModel) Profile() llm.ModelProfile { return b.profile }

func (b *hookedBoundModel) Stream(ctx context.Context, req llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
	b.owner.mu.Lock()
	idx := b.owner.streams
	b.owner.streams++
	fn := b.owner.onCall
	b.owner.mu.Unlock()
	if fn != nil {
		return fn(ctx, idx, req, onEvent)
	}
	if onEvent != nil {
		_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "ok"}})
	}
	return llm.StreamResult{Model: b.profile.Model.ID, FinishReason: llm.FinishReasonStop}, nil
}

func (tx *runnerTxProbe) WithinTenantTx(
	ctx context.Context,
	tenantID uuid.UUID,
	opts *db.TxOptions,
	fn func(context.Context, db.Tx) error,
) error {
	tx.attempts.Add(1)
	if tx.beforeTx != nil {
		if err := tx.beforeTx(); err != nil {
			return err
		}
	}
	err := tx.TenantTransactor.WithinTenantTx(ctx, tenantID, opts, fn)
	if err == nil && tx.onAfterTx != nil {
		tx.onAfterTx()
	}
	return err
}

func readAllStreamEvents(t *testing.T, turns *store.TurnStore, key store.TurnKey, msgID string) ([]op.Event, *store.TurnResult) {
	t.Helper()
	ctx := t.Context()
	var (
		events []op.Event
		after  string
	)
	for {
		page, err := turns.Read(ctx, key, msgID, after)
		if err != nil {
			t.Fatalf("Read(%s): %v", msgID, err)
		}
		for _, f := range page.Frames {
			if decErr := turnview.EmitFrame(f, func(ev op.Event) error {
				events = append(events, ev)
				return nil
			}); decErr != nil {
				t.Fatalf("EmitFrame: %v", decErr)
			}
			after = f.Offset
		}
		if len(page.Frames) == 0 {
			return events, page.Result
		}
	}
}

func runRunnerToCompletion(
	t *testing.T,
	pool db.TenantTransactor,
	st *store.Store,
	models llm.ModelResolver,
	turns *store.TurnStore,
	key store.TurnKey,
	opts ...runner.Option,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	var r *runner.Runner
	wakeCh := make(chan domain.WakeupRequest, 32)
	r = runner.New(pool, st, models, turns, func(_ context.Context, req domain.WakeupRequest) error {
		select {
		case wakeCh <- req:
		default:
		}
		return nil
	}, nil, 4, opts...)
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Stop(context.WithoutCancel(ctx)) }()

	if err := r.Wake(ctx, domain.WakeupRequest{
		TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonSteer,
	}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case req := <-wakeCh:
			_ = r.Wake(ctx, req)
		default:
		}
		view, err := turns.Inspect(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if !view.Running && !view.Active() {
			return
		}
		if !view.Running && view.Active() {
			_ = r.Wake(ctx, domain.WakeupRequest{
				TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonRecovery,
			})
		}
		time.Sleep(15 * time.Millisecond)
	}
	view, _ := turns.Inspect(ctx, key)
	t.Fatalf("timed out waiting for runner completion; final view=%+v", view)
}

func seedEnabledProvider(
	t *testing.T,
	pool db.TenantTransactor,
	st *store.Store,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	protocol llm.Protocol,
	modelID string,
	cfgJSON string,
) {
	t.Helper()
	now := time.Now().UTC()
	modelsJSON := `[{"id":"` + modelID + `","context_window":256000}]`
	if err := pool.WithinTenantTx(t.Context(), tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		_, err := st.CreateProvider(txCtx, tx, store.ProviderRecord{
			ID:          providerID,
			TenantID:    tenantID,
			DisplayName: "test-provider",
			Protocol:    protocol,
			ConfigJSON:  []byte(cfgJSON),
			ModelsJSON:  []byte(modelsJSON),
			AuthMode:    llm.AuthModeNone,
			Enabled:     true,
			CreatedAt:   now,
			UpdatedAt:   now,
		})
		return err
	}); err != nil {
		t.Fatalf("seedEnabledProvider: %v", err)
	}
}

func seedPriorTurnWithResumingUserRequest(
	t *testing.T,
	appPool db.TenantTransactor,
	workerPool db.TenantTransactor,
	st *store.Store,
	key store.TurnKey,
	userEventID string,
) {
	t.Helper()
	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test",
	}
	seedEnabledProvider(t, appPool, st, key.TenantID, settings.ProviderID, llm.ProtocolResponses, "gpt-test", `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
	seedSessionCommits(t, workerPool, st, key, false,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: userEventID, Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "prior turn"}}}}},
		[]store.CommitInput{
			{Payload: domain.AssistantCommentaryPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "old r1"}}}},
			{Payload: domain.ProviderRequestLogPayload{ProviderID: settings.ProviderID, Protocol: llm.ProtocolResponses, Model: "gpt-test"}},
		},
		[]store.CommitInput{
			{Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "old r2"}}}},
			{Payload: domain.CompletedSuccessPayload{}},
			{Payload: domain.ProviderRequestLogPayload{ProviderID: settings.ProviderID, Protocol: llm.ProtocolResponses, Model: "gpt-test"}},
		},
		[]store.CommitInput{{Payload: domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}}},
	)
}

func pairTakeoverModel(model, toolName string, args jsontext.Value) *hookedModelResolver {
	return &hookedModelResolver{profile: defaultTestProfile(), onCall: func(_ context.Context, call int, _ llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
		if call == 0 {
			for _, id := range []string{"left", "right"} {
				if err := emit(llm.OutputItemEvent{Item: llm.ToolCallItem{CallID: id, Name: toolName, Arguments: args}}); err != nil {
					return llm.StreamResult{}, err
				}
			}
			return llm.StreamResult{Model: model, FinishReason: llm.FinishReasonToolCalls}, nil
		}
		err := emit(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "done"}})
		return llm.StreamResult{Model: model, FinishReason: llm.FinishReasonStop}, err
	}}
}

func setupMixedTakeoverSession(
	ctx context.Context,
	t *testing.T,
	pool db.TenantTransactor,
	st *store.Store,
	turns *store.TurnStore,
	cwd *domain.WorkspaceCwd,
) (store.TurnKey, string) {
	t.Helper()
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test", Cwd: cwd,
	}
	request := domain.ProviderRequestLogPayload{ProviderID: settings.ProviderID, Protocol: settings.Protocol, Model: settings.Model}
	deadline := time.Now().UTC().Add(time.Minute)
	// The previous owner committed two requests but lost its lease before
	// publishing frames for the second request's mixed batch.
	seedSessionCommitsContext(ctx, t, pool, st, key, true,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "owner", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "go"}}}}},
		[]store.CommitInput{{Payload: domain.AssistantCommentaryPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "checking"}}}}, {Payload: request}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{
			{InstanceID: "old-tool", CallID: "old", Name: "spawn_terminal", Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"cmd":"pwd"}`)},
			{InstanceID: "wait", CallID: "await", Name: "await_event", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &deadline, Arguments: jsontext.Value(`{"message":"waiting","timeout":60}`)},
		}}}, {Payload: request}},
	)
	lease := wdAcquireAndAckContext(ctx, t, turns, key, store.TurnControl{MessageID: "owner", Payload: `{"text":"go"}`})
	if _, err := turns.AdmitControl(ctx, key, "owner", store.TurnControl{MessageID: "next", ExpectedTurnClock: 1, Payload: `{"text":"continue","predecessor":"owner"}`}); err != nil {
		t.Fatal(err)
	}
	if _, err := turns.Relinquish(ctx, lease, true); err != nil {
		t.Fatal(err)
	}
	return key, settings.Model
}

func TestRunnerToolFramesAfterTakeoverAndAwaitInterruption(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	ctx := t.Context()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	key, model := setupMixedTakeoverSession(ctx, t, pools.Worker, st, turns, &domain.WorkspaceCwd{EnvironmentID: waitWorkspace, Path: "project"})
	models := pairTakeoverModel(model, "spawn_script", jsontext.Value(`{"script":"pwd","name":"Print directory","yield_time_ms":0}`))
	connector := &succeedingExecConnector{capabilityConnector{newDeniedConnector(t)}}
	runRunnerToCompletion(t, pools.Worker, st, models, turns, key, runner.WithWorkspaceOperations(connector))
	events, result := readAllStreamEvents(t, turns, key, "owner")
	if result == nil || result.Code != "" || result.Clock != 2 || len(events) != 7 || models.streams != 2 {
		t.Fatalf("takeover: result=%+v streams=%d events=%+v", result, models.streams, events)
	}
	wait, ok := events[0].Content.(op.Tool)
	if !ok || wait.InstanceID != "wait" || !wait.IsError || wait.ResultJSON == "" || events[0].RequestIndex != 2 {
		t.Fatalf("interrupted await must retain request 2: %+v", events[0])
	}
	for i, want := range map[int]int32{1: 3, 6: 4} {
		if _, committed := events[i].Content.(op.RequestCommitted); !committed || events[i].RequestIndex != want {
			t.Fatalf("frame %d: %+v, want request %d committed", i, events[i], want)
		}
	}
	// Multiple spawn_script calls launch concurrently and settle in a single batch commit.
	batchIndex := events[4].CommitIndex
	if batchIndex <= events[1].CommitIndex || events[5].CommitIndex != batchIndex || events[6].CommitIndex <= batchIndex {
		t.Fatalf("workspace executions did not commit together between requests: %+v", events)
	}
	var group []domain.CommitRecord
	if err := pools.Worker.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		var err error
		group, err = st.GetCommitExact(ctx, r, store.GetCommitExactParams{TenantID: key.TenantID, SessionID: key.SessionID, CommitIndex: batchIndex})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(group) != 3 || group[2].CommitType != domain.CommitTypeSnapshotPendingTools {
		t.Fatalf("batch commit: want two executed tools and one pending snapshot, got %+v", group)
	}
	var previous string
	for i, tc := range []struct {
		id    string
		start int
		end   int
	}{
		{"left", 2, 4},
		{"right", 3, 5},
	} {
		start, started := events[tc.start].Content.(op.Tool)
		end, settled := events[tc.end].Content.(op.Tool)
		tool, committed := group[i].Payload.(domain.CompletedToolPayload)
		if !started || !settled || start.InstanceID == "" || start.InstanceID == previous || start.InstanceID != end.InstanceID ||
			start.ResultJSON != "" || end.ResultJSON == "" || end.IsError || events[tc.start].RequestIndex != 3 || events[tc.end].RequestIndex != 3 ||
			events[tc.start].CommitIndex != 0 || !committed || tool.Call.InstanceID != start.InstanceID || tool.Call.CallID != tc.id || tool.SettlementKind != domain.SettlementExecuted {
			t.Fatalf("expected paired tool frames for %s on request 3: %+v, %+v; commit=%+v", tc.id, events[tc.start], events[tc.end], group[i])
		}
		previous = start.InstanceID
	}
}

func TestRunnerUnsupportedOrdinaryToolBatchFramesAfterTakeover(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	ctx := t.Context()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	key, model := setupMixedTakeoverSession(ctx, t, pools.Worker, st, turns, nil)
	models := pairTakeoverModel(model, "spawn_terminal", jsontext.Value(`{"cmd":"pwd"}`))
	runRunnerToCompletion(t, pools.Worker, st, models, turns, key)
	events, result := readAllStreamEvents(t, turns, key, "owner")
	if result == nil || result.Code != "" || result.Clock != 2 || len(events) != 7 || models.streams != 2 {
		t.Fatalf("takeover: result=%+v streams=%d events=%+v", result, models.streams, events)
	}
	batchIndex := events[4].CommitIndex
	if batchIndex <= events[1].CommitIndex || events[5].CommitIndex != batchIndex || events[6].CommitIndex <= batchIndex {
		t.Fatalf("tool batch did not share a commit between requests: %+v", events)
	}
	var group []domain.CommitRecord
	if err := pools.Worker.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		var err error
		group, err = st.GetCommitExact(ctx, r, store.GetCommitExactParams{TenantID: key.TenantID, SessionID: key.SessionID, CommitIndex: batchIndex})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(group) != 3 || group[2].CommitType != domain.CommitTypeSnapshotPendingTools {
		t.Fatalf("want two settled tools and their pending snapshot, got %+v", group)
	}
	var previous string
	for i, id := range []string{"left", "right"} {
		start, started := events[i+2].Content.(op.Tool)
		end, settled := events[i+4].Content.(op.Tool)
		tool, committed := group[i].Payload.(domain.CompletedToolPayload)
		if !started || !settled || start.InstanceID == "" || start.InstanceID == previous || start.InstanceID != end.InstanceID ||
			start.ResultJSON != "" || !end.IsError || end.ResultJSON == "" || events[i+2].RequestIndex != 3 || events[i+4].RequestIndex != 3 ||
			events[i+2].CommitIndex != 0 || !committed || tool.Call.InstanceID != start.InstanceID || tool.Call.CallID != id || tool.SettlementKind != domain.SettlementExecuted {
			t.Fatalf("expected paired unsupported batch frames for %s on request 3: %+v, %+v; commit=%+v", id, events[i+2], events[i+4], group[i])
		}
		previous = start.InstanceID
	}
}

func TestRunnerStreamSequenceAcrossFollowUpAndTakeover(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	ctx := t.Context()

	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test",
	}

	// Part 1: M1 (Req 1) -> M2 follow-up (Req 2) -> crash before Req 3 -> takeover ->
	// Req 3 & Req 4 succeed with strictly monotonic stream indices [1 2 3 4] and tool
	// frames bound to their generating request_index (1, 2, 3), never 0.
	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	sid, err := turncontrol.SessionID(tenant, actor, conv.String())
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: sid}
	m1Payload, _ := json.Marshal(turncontrol.Input{Actor: actor, Conversation: conv, Text: "m1", Settings: &settings})
	if _, err = turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: "m1", Payload: string(m1Payload)}); err != nil {
		t.Fatal(err)
	}

	crashedOnce := false
	models := threeStepCrashModels(ctx, t, client, turns, key, "m1", store.TurnControl{
		MessageID: "m2", ExpectedTurnClock: 1, Payload: `{"text":"m2 follow-up","predecessor":"m1"}`,
	}, "r", &crashedOnce)

	runRunnerToCompletion(t, pools.Worker, st, models, turns, key)
	if !crashedOnce {
		t.Fatal("expected simulated crash before request 3 to trigger")
	}

	events, res := readAllStreamEvents(t, turns, key, "m1")
	if res == nil || res.Code != "" {
		t.Fatalf("follow-up takeover result = %+v, want empty Code", res)
	}
	var reqCommitted []int32
	toolFrameReqIdx := make(map[string][]int32)
	for _, ev := range events {
		if ev.RequestIndex <= 0 {
			t.Fatalf("customer stream emitted non-positive RequestIndex=%d for %+v", ev.RequestIndex, ev)
		}
		if _, ok := ev.Content.(op.RequestCommitted); ok {
			reqCommitted = append(reqCommitted, ev.RequestIndex)
		}
		if tc, ok := ev.Content.(op.Tool); ok {
			var parsed struct {
				Cmd string `json:"cmd"`
			}
			if unmErr := json.Unmarshal([]byte(tc.ArgumentsJSON), &parsed); unmErr == nil && parsed.Cmd != "" {
				toolFrameReqIdx[parsed.Cmd] = append(toolFrameReqIdx[parsed.Cmd], ev.RequestIndex)
			}
		}
	}
	if !slices.Equal(reqCommitted, []int32{1, 2, 3, 4}) {
		t.Fatalf("stream RequestCommitted indices = %v, want strictly monotonic [1 2 3 4]", reqCommitted)
	}
	for cmdName, wantReq := range map[string]int32{"pwd": 1, "ls": 2, "id": 3} {
		got := toolFrameReqIdx[cmdName]
		if len(got) == 0 {
			t.Fatalf("missing tool frames for cmd=%s (all=%v)", cmdName, toolFrameReqIdx)
		}
		for _, rIdx := range got {
			if rIdx != wantReq {
				t.Fatalf("tool cmd=%s emitted RequestIndex=%d, want generating request %d", cmdName, rIdx, wantReq)
			}
		}
	}

	// Part 2: Only the resumed inference dispatches a model request.
	kComp := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedEnabledProvider(t, pools.App, st, kComp.TenantID, settings.ProviderID, llm.ProtocolResponses, "gpt-test", `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
	seedSessionCommits(t, pools.Worker, st, kComp, false,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "cmp-u1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "older question"}}}}},
		[]store.CommitInput{
			{Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "older answer"}}}},
			{Payload: domain.CompletedSuccessPayload{}},
			{Payload: domain.ProviderRequestLogPayload{ProviderID: settings.ProviderID, Protocol: llm.ProtocolResponses, Model: "gpt-test"}},
		},
		[]store.CommitInput{{SourceEventID: "cmp-u2", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "second question"}}}}},
		[]store.CommitInput{
			{Payload: domain.AssistantCommentaryPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "partial"}}}},
			{Payload: domain.ProviderRequestLogPayload{ProviderID: settings.ProviderID, Protocol: llm.ProtocolResponses, Model: "gpt-test"}},
		},
	)
	_, _ = turns.AdmitControl(ctx, kComp, "", store.TurnControl{
		MessageID: "cmd-compact-resume", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"compact","resume":true}}`,
	})
	compProfile := defaultTestProfile()
	compProfile.Compaction = llm.CompactionStrategy{Mode: llm.CompactionStrategyAuto}
	compModels := &hookedModelResolver{
		profile: compProfile,
		onCall: func(_ context.Context, _ int, _ llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
			emitErr := onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "resumed answer"}})
			return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, emitErr
		},
	}
	runRunnerToCompletion(t, pools.Worker, st, compModels, turns, kComp)
	_, compRes := readAllStreamEvents(t, turns, kComp, "cmd-compact-resume")
	if compRes == nil || compRes.Code != "" || compRes.Clock != 2 || compModels.streams != 1 {
		t.Fatalf("standalone Compact(resume=true): res=%+v streams=%d, want one resumed request", compRes, compModels.streams)
	}
	if err = pools.Worker.WithinTenantRead(ctx, kComp.TenantID, func(rCtx context.Context, r db.Reader) error {
		cp, found, cpErr := st.GetLatestCommitByType(rCtx, r, store.GetLatestCommitByTypeParams{
			TenantID: kComp.TenantID, SessionID: kComp.SessionID, CommitType: domain.CommitTypeCompactionPoint,
		})
		if cpErr != nil || !found {
			return errors.New("missing local compaction checkpoint")
		}
		if hp, ok := cp.Payload.(domain.CompactionHandoffPayload); !ok || hp.Prefix == nil || hp.Summary != "" {
			t.Errorf("unexpected compaction payload: %+v", cp.Payload)
		}
		group, gErr := st.GetCommitExact(rCtx, r, store.GetCommitExactParams{
			TenantID: kComp.TenantID, SessionID: kComp.SessionID, CommitIndex: cp.CommitIndex,
		})
		if gErr != nil {
			return gErr
		}
		var sawResume bool
		for _, rec := range group {
			if rec.CommitType == domain.CommitTypeLogProviderRequest {
				t.Errorf("local Compact wrote unexpected provider request log: %+v", rec)
			}
			if rp, ok := rec.Payload.(domain.ResumePayload); ok && rp.Reason == domain.ResumeReasonUserRequest {
				sawResume = true
			}
		}
		if !sawResume {
			t.Errorf("missing user-request Resume in local Compact group: %+v", group)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Part 3a (Runner low-level invariant): Given an already-admitted mid-stream follow-up under a
	// no-op customer CommandResume stream (streamAnchor==0) on a session with 2 earlier requests in
	// PG from a prior turn, takeover restores requestIndex strictly from the stream's own tail +
	// opening commit anchor (never prior-turn requests).
	// Formal sessionoperator append rejection on a command owner is verified separately in Part 3d.
	kNoop := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedPriorTurnWithResumingUserRequest(t, pools.App, pools.Worker, st, kNoop, "np-old-u1")
	if _, err = turns.AdmitControl(ctx, kNoop, "", store.TurnControl{
		MessageID: "noop-res", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"resume"}}`,
	}); err != nil {
		t.Fatal(err)
	}

	crashedNoop := false
	noopModels := threeStepCrashModels(ctx, t, client, turns, kNoop, "noop-res", store.TurnControl{
		MessageID: "noop-m2", ExpectedTurnClock: 2, Payload: `{"text":"reset budget mid-stream","predecessor":"noop-res"}`,
	}, "nr", &crashedNoop)
	runRunnerToCompletion(t, pools.Worker, st, noopModels, turns, kNoop)
	if !crashedNoop {
		t.Fatal("expected simulated crash on noop-res before request 3")
	}
	noopEvents, noopRes := readAllStreamEvents(t, turns, kNoop, "noop-res")
	if noopRes == nil || noopRes.Code != "" {
		t.Fatalf("no-op Resume takeover result = %+v, want empty Code", noopRes)
	}
	var noopReqIndices []int32
	noopToolIdx := make(map[string][]int32)
	for _, ev := range noopEvents {
		if _, ok := ev.Content.(op.RequestCommitted); ok {
			noopReqIndices = append(noopReqIndices, ev.RequestIndex)
		}
		if tc, ok := ev.Content.(op.Tool); ok {
			var parsed struct {
				Cmd string `json:"cmd"`
			}
			if unmErr := json.Unmarshal([]byte(tc.ArgumentsJSON), &parsed); unmErr == nil && parsed.Cmd != "" {
				noopToolIdx[parsed.Cmd] = append(noopToolIdx[parsed.Cmd], ev.RequestIndex)
			}
		}
	}
	if !slices.Equal(noopReqIndices, []int32{1, 2, 3, 4}) {
		t.Fatalf("no-op Resume stream RequestCommitted indices = %v, want strictly monotonic [1 2 3 4]", noopReqIndices)
	}
	for cmdName, wantReq := range map[string]int32{"pwd": 1, "ls": 2, "id": 3} {
		got := noopToolIdx[cmdName]
		if len(got) == 0 {
			t.Fatalf("noop-res missing tool frames for cmd=%s", cmdName)
		}
		for _, rIdx := range got {
			if rIdx != wantReq {
				t.Fatalf("noop-res tool cmd=%s emitted RequestIndex=%d, want %d", cmdName, rIdx, wantReq)
			}
		}
	}

	// Part 3b: Tool-only pre-RequestCommitted-frame crash window under streamAnchor==0:
	// Req 1 emits TextDelta + tool (RequestCommitted(1) written to Redis), M2 resets budget,
	// Req 2 returns ONLY a tool call (zero text deltas) and crashes AFTER PG commitOutput commits
	// LogProviderRequest BEFORE streamReply writes RequestCommitted(2) to Redis!
	// Takeover must still count Req 2 (tailCommitIdx + PG requests after tailCommitIdx) and emit
	// RequestIndex=3 on the next request (never colliding with 2).
	kPreFrame := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedPriorTurnWithResumingUserRequest(t, pools.App, pools.Worker, st, kPreFrame, "pf-old-u1")
	if _, err = turns.AdmitControl(ctx, kPreFrame, "", store.TurnControl{
		MessageID: "pf-res", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"resume"}}`,
	}); err != nil {
		t.Fatal(err)
	}
	var pfReq2Started, pfCrashedBeforeFrame atomic.Bool
	pfTx := &runnerTxProbe{
		TenantTransactor: pools.Worker,
		onAfterTx: func() {
			// The first write after the tool-only response commits its output before streamReply emits the frame.
			if pfReq2Started.Load() && pfCrashedBeforeFrame.CompareAndSwap(false, true) {
				deleteSessionLease(ctx, t, client, turns, kPreFrame)
			}
		},
	}
	pfModels := &hookedModelResolver{
		profile: defaultTestProfile(),
		onCall: func(_ context.Context, call int, _ llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
			switch call {
			case 0:
				if _, admErr := turns.AdmitControl(ctx, kPreFrame, "pf-res", store.TurnControl{
					MessageID: "pf-m2", ExpectedTurnClock: 2, Payload: `{"text":"reset budget","predecessor":"pf-res"}`,
				}); admErr != nil {
					t.Errorf("admit pf-m2: %v", admErr)
				}
				_ = onEvent(llm.TextDeltaEvent{OutputIndex: 0, Text: "pf1"})
				_ = onEvent(llm.OutputItemEvent{Item: llm.ToolCallItem{CallID: "pf-t1", Name: "spawn_terminal", Arguments: jsontext.Value(`{"cmd":"pwd"}`)}})
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonToolCalls}, nil
			case 1:
				// Tool-only response with ZERO text deltas; pfTx deletes lease right after PG commitOutput!
				pfReq2Started.Store(true)
				_ = onEvent(llm.OutputItemEvent{Item: llm.ToolCallItem{CallID: "pf-t2", Name: "spawn_terminal", Arguments: jsontext.Value(`{"cmd":"ls"}`)}})
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonToolCalls}, nil
			case 2:
				_ = onEvent(llm.TextDeltaEvent{OutputIndex: 0, Text: "pf3"})
				_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "pf3"}})
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, nil
			default:
				t.Errorf("unexpected 4th call on pf-res")
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, nil
			}
		},
	}
	runRunnerToCompletion(t, pfTx, st, pfModels, turns, kPreFrame)
	if !pfCrashedBeforeFrame.Load() {
		t.Fatal("expected simulated crash right after Req 2 PG commit before RequestCommitted frame")
	}
	pfEvents, pfRes := readAllStreamEvents(t, turns, kPreFrame, "pf-res")
	if pfRes == nil || pfRes.Code != "" {
		t.Fatalf("pre-frame crash recovery result = %+v, want empty Code", pfRes)
	}
	var pfCommitted []int32
	for _, ev := range pfEvents {
		if _, ok := ev.Content.(op.RequestCommitted); ok {
			pfCommitted = append(pfCommitted, ev.RequestIndex)
		}
	}
	// Req 2 never emitted RequestCommitted before crashing, yet Req 3 MUST emit RequestIndex=3!
	if !slices.Equal(pfCommitted, []int32{1, 3}) {
		t.Fatalf("pre-frame crash RequestCommitted indices = %v, want [1 3] (Req 2 committed PG without frame, Req 3 = 3)", pfCommitted)
	}

	// Part 3c: Empty-stream pre-first-frame crash under streamAnchor==0 (relying strictly on
	// stream_start_commit_index recorded on Ack): Req 1 is tool-only with zero deltas and crashes
	// right after PG commitOutput before writing ANY frame to Redis -> takeover emits RequestIndex=2
	// (never 1 and never inflated by prior turn's 2 requests).
	kEmptyFrame := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedPriorTurnWithResumingUserRequest(t, pools.App, pools.Worker, st, kEmptyFrame, "ef-old-u1")
	if _, err = turns.AdmitControl(ctx, kEmptyFrame, "", store.TurnControl{
		MessageID: "ef-res", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"resume"}}`,
	}); err != nil {
		t.Fatal(err)
	}
	var efReq1Started, efCrashedBeforeFirstFrame atomic.Bool
	efTx := &runnerTxProbe{
		TenantTransactor: pools.Worker,
		onAfterTx: func() {
			if efReq1Started.Load() && efCrashedBeforeFirstFrame.CompareAndSwap(false, true) {
				deleteSessionLease(ctx, t, client, turns, kEmptyFrame)
			}
		},
	}
	efModels := &hookedModelResolver{
		profile: defaultTestProfile(),
		onCall: func(_ context.Context, call int, _ llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
			if call == 0 {
				efReq1Started.Store(true)
				_ = onEvent(llm.OutputItemEvent{Item: llm.ToolCallItem{CallID: "ef-t1", Name: "spawn_terminal", Arguments: jsontext.Value(`{"cmd":"pwd"}`)}})
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonToolCalls}, nil
			}
			_ = onEvent(llm.TextDeltaEvent{OutputIndex: 0, Text: "ef2"})
			_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "ef2"}})
			return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, nil
		},
	}
	runRunnerToCompletion(t, efTx, st, efModels, turns, kEmptyFrame)
	if !efCrashedBeforeFirstFrame.Load() {
		t.Fatal("expected simulated crash right after Req 1 PG commit before any Redis frame")
	}
	efEvents, efRes := readAllStreamEvents(t, turns, kEmptyFrame, "ef-res")
	if efRes == nil || efRes.Code != "" {
		t.Fatalf("empty-stream pre-first-frame crash result = %+v, want empty Code", efRes)
	}
	var efCommitted []int32
	for _, ev := range efEvents {
		if _, ok := ev.Content.(op.RequestCommitted); ok {
			efCommitted = append(efCommitted, ev.RequestIndex)
		}
	}
	if !slices.Equal(efCommitted, []int32{2}) {
		t.Fatalf("empty-stream pre-first-frame RequestCommitted indices = %v, want [2]", efCommitted)
	}

	// Part 3d: Formal sessionoperator boundary — customer input may join an active turn owned
	// by a no-op CommandResume, keeping that owner as the queued predecessor.
	tenantOp, actorOp, convOp := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	sidOp, err := turncontrol.SessionID(tenantOp, actorOp, convOp.String())
	if err != nil {
		t.Fatal(err)
	}
	kOp := store.TurnKey{TenantID: tenantOp, SessionID: sidOp}
	opSettings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test",
	}
	seedEnabledProvider(t, pools.App, st, kOp.TenantID, opSettings.ProviderID, llm.ProtocolResponses, "gpt-test", `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
	seedSessionCommits(t, pools.Worker, st, kOp, true,
		[]store.CommitInput{{Payload: opSettings}, {SourceEventID: "op-u1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hi"}}}}},
		[]store.CommitInput{{Payload: domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}}},
	)
	opNoopResID := uuid.NewV7().String()
	if _, err = turns.AdmitControl(ctx, kOp, "", store.TurnControl{
		MessageID: opNoopResID, ExpectedTurnClock: 1, Payload: `{"command":{"kind":"resume"}}`,
	}); err != nil {
		t.Fatal(err)
	}
	lOp, okOp, err := turns.Acquire(ctx, kOp)
	if err != nil || !okOp {
		t.Fatalf("Acquire kOp = (%t, %v)", okOp, err)
	}
	if _, err = turns.AckAndInspect(ctx, lOp, runnerClientEntry(t, turns, lOp, opNoopResID), 2); err != nil {
		t.Fatal(err)
	}
	chatOp := sessionoperator.New(pools.Worker, st, turns, func(context.Context, domain.WakeupRequest) error { return nil }, nil)
	acOp := authctxtest.Customer(actorOp, tenantOp, public.PermChatUse, public.PermProvidersRead)
	followID := uuid.NewV7().String()
	got, appendErr := chatOp.SubmitControl(authctx.WithContext(ctx, acOp), op.Submission{
		TenantID: tenantOp, ActorID: actorOp, ConversationID: convOp.String(), MessageID: followID,
		ExpectedTurnClock: 1,
		Action:            &op.InputCommand{Text: "follow-up accepted on command owner"},
	})
	if appendErr != nil || got.ConversationID != convOp.String() || got.MessageID != followID {
		t.Fatalf("Operator SubmitControl append onto no-op CommandResume owner = %+v, %v", got, appendErr)
	}
	view, inspectErr := turns.Inspect(ctx, kOp)
	if inspectErr != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != followID {
		t.Fatalf("queued follow-up = %+v, %v", view, inspectErr)
	}
	in, system, decodeErr := turncontrol.DecodeTurnControl(view.Pending[0])
	if decodeErr != nil || system || !in.IsFollowUp() || in.Predecessor != opNoopResID {
		t.Fatalf("follow-up predecessor = %+v, %v", in, decodeErr)
	}
}

// Forward only a real handoff, after inspecting the departing owner's state.
// A yield must run to completion on the same lease, without any wakeup.
func runRunnerDispatch(
	t *testing.T,
	pool db.TenantTransactor,
	st *store.Store,
	models llm.ModelResolver,
	runnerTurns *store.TurnStore,
	observerTurns *store.TurnStore,
	key store.TurnKey,
	onHandoff func(),
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	wakeCh := make(chan domain.WakeupRequest, 1)
	r := runner.New(pool, st, models, runnerTurns, func(_ context.Context, req domain.WakeupRequest) error {
		select {
		case wakeCh <- req:
		default:
			t.Errorf("duplicate wakeup: %+v", req)
		}
		return nil
	}, nil, 1)
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Stop(context.WithoutCancel(ctx)) }()

	if err := r.Wake(ctx, domain.WakeupRequest{
		TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonSteer,
	}); err != nil {
		t.Fatal(err)
	}

	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case req := <-wakeCh:
			if onHandoff == nil || req.Reason != domain.WakeupReasonHandoff || req.TenantID != key.TenantID || req.SessionID != key.SessionID {
				t.Fatalf("unexpected wakeup: %+v", req)
			}
			onHandoff()
			onHandoff = nil
			if wakeErr := r.Wake(ctx, req); wakeErr != nil {
				t.Fatalf("forward production wakeup %+v: %v", req, wakeErr)
			}
		case <-ctx.Done():
			t.Fatal("dispatch did not settle")
		case <-tick.C:
		}
		view, err := observerTurns.Inspect(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if !view.Running && !view.Active() {
			if onHandoff != nil {
				t.Fatal("turn settled without a handoff")
			}
			return
		}
	}
}

func toolThenReplyModel(
	turns *store.TurnStore,
	key store.TurnKey,
	ownerID string,
	admitOnFirstCall []store.TurnControl,
	callID string,
	finalText string,
) *hookedModelResolver {
	return &hookedModelResolver{
		profile: defaultTestProfile(),
		onCall: func(ctx context.Context, call int, _ llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
			if call == 0 {
				for _, ctrl := range admitOnFirstCall {
					_, _ = turns.AdmitControl(ctx, key, ownerID, ctrl)
				}
				_ = onEvent(llm.OutputItemEvent{Item: llm.ToolCallItem{
					CallID: callID, Name: "spawn_terminal", Arguments: jsontext.Value(`{"cmd":"pwd"}`),
				}})
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonToolCalls}, nil
			}
			_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: finalText}})
			return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, nil
		},
	}
}

func TestRunnerDirectWakePreservesClientBehindParkedSystemOwner(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	ctx := t.Context()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}
	seedEnabledProvider(t, pools.App, st, key.TenantID, settings.ProviderID, llm.ProtocolResponses, settings.Model, `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
	seedSessionCommits(t, pools.Worker, st, key, true,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "first", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "first"}}}}},
		[]store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
	)
	system := wdRecoveryControl(t, 1, 2)
	system.MessageID = uuid.NewV7().String()
	lease := wdAcquireAndAck(t, turns, key, system)
	resume := store.TurnControl{MessageID: system.MessageID, ExpectedTurnClock: 1, Payload: `{"command":{"kind":"resume"}}`}
	bad := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: `{"command":{"kind":"invalid"}}`}
	for _, input := range []store.TurnControl{resume, bad} {
		if _, err := turns.AdmitControl(ctx, key, system.MessageID, input); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := turns.Relinquish(ctx, lease, true); err != nil {
		t.Fatal(err)
	}
	models := &hookedModelResolver{profile: defaultTestProfile()}
	runRunnerToCompletion(t, pools.Worker, st, models, turns, key)
	events, result := readAllStreamEvents(t, turns, key, resume.MessageID)
	if result == nil || result.Clock != 2 || result.Code != "" || len(events) == 0 || events[0].RequestIndex != 1 || models.streams != 1 {
		t.Fatalf("client successor: result=%+v events=%+v requests=%d", result, events, models.streams)
	}
	if page, err := turns.Read(ctx, key, bad.MessageID, ""); err != nil || page.Result == nil || page.Result.Code != public.CodeInvalidPayload || len(page.Frames) != 0 {
		t.Fatalf("invalid delivery receipt: %+v, %v", page, err)
	}
	if !runnerHasDecision(ctx, t, pools.Worker, st, key, resume.MessageID) || runnerHasDecision(ctx, t, pools.Worker, st, key, bad.MessageID) {
		t.Fatal("only the client resume may create a durable control decision")
	}
	for _, input := range []store.TurnControl{system, resume} {
		if prior, err := turns.CheckAdmission(ctx, key, input); err != nil || !prior.Admitted || !prior.Consumed {
			t.Fatalf("scope %q lost its receipt: %+v, %v", input.Scope, prior, err)
		}
	}
}

func runnerHasDecision(ctx context.Context, t *testing.T, pool db.TenantTransactor, st *store.Store, key store.TurnKey, id string) bool {
	t.Helper()
	var found bool
	err := pool.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		var err error
		_, found, err = st.FindInput(ctx, r, key.TenantID, key.SessionID, "control:"+id)
		return err
	})
	if err != nil {
		t.Error(err)
	}
	return found
}

func TestRunnerToolPendingSafePointSelectionAndRecoveryCombinations(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	ctx := t.Context()

	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test",
	}

	// A non-head receipt must match the version, index and original delivery.
	kLua := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	_, _ = turns.AdmitControl(ctx, kLua, "", store.TurnControl{MessageID: "owner", Payload: `{"text":"o"}`})
	lease, ok, err := turns.Acquire(ctx, kLua)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if _, err = turns.AckAndInspect(ctx, lease, runnerClientEntry(t, turns, lease, "owner"), -1); err != nil {
		t.Fatal(err)
	}
	s1 := store.TurnControl{MessageID: "s1", ExpectedTurnClock: 1, Payload: `{"text":"s1"}`}
	s2 := store.TurnControl{MessageID: "s2", ExpectedTurnClock: 1, Payload: `{"text":"s2"}`}
	r1 := store.TurnControl{MessageID: "r1", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"resume"}}`}
	_, _ = turns.AdmitControl(ctx, kLua, "owner", s1)
	_, _ = turns.AdmitControl(ctx, kLua, "owner", s2)
	_, _ = turns.AdmitControl(ctx, kLua, "owner", r1)
	snap, err := turns.Inspect(ctx, kLua)
	if err != nil || len(snap.Pending) != 3 || snap.Pending[2].MessageID != r1.MessageID {
		t.Fatalf("queue before selection: %+v, %v", snap, err)
	}
	stale, misplaced, altered := snap.Pending[2], snap.Pending[2], snap.Pending[2]
	stale.Version--
	misplaced.Index--
	altered.Raw += " "
	for _, wrong := range []store.TurnControl{stale, misplaced, altered} {
		if err = turns.Join(ctx, lease, wrong); !errors.Is(err, store.ErrTurnConflict) {
			t.Fatalf("join mismatched delivery %+v = %v, want conflict", wrong, err)
		}
	}
	if err = turns.Join(ctx, lease, snap.Pending[2]); err != nil {
		t.Fatal(err)
	}
	after, err := turns.Inspect(ctx, kLua)
	if err != nil || after.Version != snap.Version+1 || len(after.Pending) != 2 || after.Pending[0].Raw != snap.Pending[0].Raw || after.Pending[1].Raw != snap.Pending[1].Raw {
		t.Fatalf("exact join changed neighboring deliveries: %+v, %v", after, err)
	}
	if err = turns.Cancel(ctx, kLua, "owner", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	if err = turns.VerifyRunning(ctx, lease); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled owner can still run: %v", err)
	}

	// Select the resume without moving either entry. A concurrent append after
	// the PG commit must not repeat the resume or lose the new delivery.
	kPromo := admitRunnerInputWith(t, turns, "promo-owner", "go", settings)

	promoModels := toolThenReplyModel(turns, kPromo, "promo-owner", []store.TurnControl{
		{MessageID: "promo-steer", ExpectedTurnClock: 1, Payload: `{"text":"deferred steer","predecessor":"promo-owner"}`},
		{MessageID: "promo-resume", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"resume"}}`},
	}, "pc-1", "done after promote")
	var appended atomic.Bool
	concurrent := &runnerTxProbe{TenantTransactor: pools.Worker}
	concurrent.onAfterTx = func() {
		if appended.Load() || !runnerHasDecision(ctx, t, pools.Worker, st, kPromo, "promo-resume") {
			return
		}
		v, inspectErr := turns.Inspect(ctx, kPromo)
		if inspectErr != nil || len(v.Pending) != 2 || v.Pending[0].MessageID != "promo-steer" || v.Pending[1].MessageID != "promo-resume" {
			t.Errorf("queue changed before exact ACK: %+v, %v", v, inspectErr)
			return
		}
		appended.Store(true)
		if _, appendErr := turns.AdmitControl(ctx, kPromo, "promo-owner", store.TurnControl{
			MessageID: "late-note", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"progress","text":"running"}}`,
		}); appendErr != nil {
			t.Error(appendErr)
		}
	}
	runRunnerToCompletion(t, concurrent, st, promoModels, turns, kPromo)
	if page, readErr := turns.Read(ctx, kPromo, "late-note", ""); !appended.Load() || readErr != nil || page.Result == nil || page.Result.Code != "" {
		t.Fatalf("receipt of concurrent input: %+v, %v", page.Result, readErr)
	}
	if err = pools.Worker.WithinTenantRead(ctx, kPromo.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, _ := st.GetSession(rCtx, r, kPromo.TenantID, kPromo.SessionID)
		recs, _, _ := st.ListCommitPage(rCtx, r, store.ListCommitsRangeParams{
			TenantID: kPromo.TenantID, SessionID: kPromo.SessionID, GroupLimit: 64,
			ExpectedRevertClock: &sess.RevertClock,
			Range:               store.CommitRange{AfterCommitIndex: 0, UpToCommitIndex: &sess.HeadCommitIndex},
		})
		var cancelIdx, steerIdx int64
		var resumeCount int
		for _, rec := range recs {
			if rec.CommitType == domain.CommitTypeResume {
				resumeCount++
			}
			if rec.CommitType == domain.CommitTypeWorkCompletedTool {
				if p, okCast := rec.Payload.(domain.CompletedToolPayload); okCast && p.SettlementKind == domain.SettlementCancelled {
					cancelIdx = rec.CommitIndex
				}
			}
			if rec.SourceEventID == "promo-steer" {
				steerIdx = rec.CommitIndex
			}
		}
		if cancelIdx == 0 || steerIdx == 0 || cancelIdx >= steerIdx || resumeCount != 1 || sess.TurnClock != 1 {
			t.Fatalf("expected one resume before steer on the same clock: cancelIdx=%d steerIdx=%d resumes=%d clock=%d", cancelIdx, steerIdx, resumeCount, sess.TurnClock)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Lose the lease after PG committed the non-head resume but before Redis ACK.
	kPromoCrash := admitRunnerInputWith(t, turns, "pc-owner", "go", settings)

	var crashedAfterCommit atomic.Bool
	promoCrashTx := &runnerTxProbe{TenantTransactor: pools.Worker}
	promoCrashTx.onAfterTx = func() {
		if crashedAfterCommit.Load() || !runnerHasDecision(ctx, t, pools.Worker, st, kPromoCrash, "pc-resume") {
			return
		}
		v, inspectErr := turns.Inspect(ctx, kPromoCrash)
		if inspectErr == nil && len(v.Pending) == 2 && v.Pending[0].MessageID == "pc-steer" && v.Pending[1].MessageID == "pc-resume" {
			crashedAfterCommit.Store(true)
			deleteSessionLease(ctx, t, client, turns, kPromoCrash)
		}
	}
	promoCrashModels := toolThenReplyModel(turns, kPromoCrash, "pc-owner", []store.TurnControl{
		{MessageID: "pc-steer", ExpectedTurnClock: 1, Payload: `{"text":"steer after promote crash","predecessor":"pc-owner"}`},
		{MessageID: "pc-resume", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"resume"}}`},
	}, "pcc-1", "done after crash")
	runRunnerToCompletion(t, promoCrashTx, st, promoCrashModels, turns, kPromoCrash)
	if !crashedAfterCommit.Load() {
		t.Fatal("expected simulated lease loss between PG commit and Redis ACK")
	}
	if err = pools.Worker.WithinTenantRead(ctx, kPromoCrash.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, _ := st.GetSession(rCtx, r, kPromoCrash.TenantID, kPromoCrash.SessionID)
		recs, _, _ := st.ListCommitPage(rCtx, r, store.ListCommitsRangeParams{
			TenantID: kPromoCrash.TenantID, SessionID: kPromoCrash.SessionID, GroupLimit: 64,
			ExpectedRevertClock: &sess.RevertClock,
			Range:               store.CommitRange{AfterCommitIndex: 0, UpToCommitIndex: &sess.HeadCommitIndex},
		})
		var steers, cancellations, resumes int
		for _, rec := range recs {
			if rec.CommitType == domain.CommitTypeResume {
				resumes++
			}
			if rec.CommitType == domain.CommitTypeWorkCompletedTool {
				if p, okCast := rec.Payload.(domain.CompletedToolPayload); okCast && p.SettlementKind == domain.SettlementCancelled {
					cancellations++
				}
			}
			if rec.SourceEventID == "pc-steer" {
				steers++
			}
		}
		if cancellations != 1 || steers != 1 || resumes != 1 || sess.TurnOpen {
			t.Fatalf("post-crash state = (cancelled=%d steer=%d resumes=%d open=%t), want (1, 1, 1, false)", cancellations, steers, resumes, sess.TurnOpen)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Part 3: Live ordinary tool + user Steer -> ordinary tool executes first (SettlementExecuted) before Steer commits;
	// and Stop during deferred Steer cancels the current turn and leaves Steer unconsumed for the successor turn.
	kLive := admitRunnerInputWith(t, turns, "live-1", "go", settings)

	liveModels := toolThenReplyModel(turns, kLive, "live-1", []store.TurnControl{
		{MessageID: "live-steer", ExpectedTurnClock: 1, Payload: `{"text":"steer during tool","predecessor":"live-1"}`},
	}, "tc-1", "after steer")
	runRunnerToCompletion(t, pools.Worker, st, liveModels, turns, kLive)
	if err = pools.Worker.WithinTenantRead(ctx, kLive.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, _ := st.GetSession(rCtx, r, kLive.TenantID, kLive.SessionID)
		recs, _, _ := st.ListCommitPage(rCtx, r, store.ListCommitsRangeParams{
			TenantID: kLive.TenantID, SessionID: kLive.SessionID, GroupLimit: 64,
			ExpectedRevertClock: &sess.RevertClock,
			Range:               store.CommitRange{AfterCommitIndex: 0, UpToCommitIndex: &sess.HeadCommitIndex},
		})
		var toolIdx, steerIdx int64
		for _, rec := range recs {
			if rec.CommitType == domain.CommitTypeWorkCompletedTool {
				p, okCast := rec.Payload.(domain.CompletedToolPayload)
				if !okCast || p.SettlementKind != domain.SettlementExecuted {
					t.Fatalf("executed tool SettlementKind = %q, want executed", p.SettlementKind)
				}
				toolIdx = rec.CommitIndex
			}
			if rec.SourceEventID == "live-steer" {
				steerIdx = rec.CommitIndex
			}
		}
		if toolIdx == 0 || steerIdx == 0 || toolIdx >= steerIdx {
			t.Fatalf("ToolPending safe point violated: toolIdx=%d steerIdx=%d", toolIdx, steerIdx)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Part 3b: Stop arriving while Steer is deferred behind ToolPending cancels current turn
	// and leaves the deferred Steer untouched in Redis for the successor turn!
	kStopDefer := admitRunnerInputWith(t, turns, "sd-owner", "go", settings)
	seedEnabledProvider(t, pools.App, st, kStopDefer.TenantID, settings.ProviderID, llm.ProtocolResponses, "gpt-test", `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)

	stopSentDuringDefer := false
	sdModels := toolThenReplyModel(turns, kStopDefer, "sd-owner", []store.TurnControl{
		{MessageID: "sd-steer", ExpectedTurnClock: 1, Payload: `{"text":"deferred then successor"}`},
	}, "sd-t1", "successor completed")
	sdTx := &runnerTxProbe{TenantTransactor: pools.Worker}
	sdTx.beforeTx = func() error {
		if stopSentDuringDefer {
			return nil
		}
		// Once PendingToolsSnapshot is committed and sd-steer is waiting in Redis Pending, inject Stop on sd-owner!
		var isToolPending bool
		_ = pools.Worker.WithinTenantRead(ctx, kStopDefer.TenantID, func(rCtx context.Context, r db.Reader) error {
			sess, getErr := st.GetSession(rCtx, r, kStopDefer.TenantID, kStopDefer.SessionID)
			if getErr != nil {
				return getErr
			}
			state, sErr := turncontrol.StateAtHead(rCtx, st, r, sess)
			if sErr == nil && state.Stage == domain.StateStageToolPending {
				isToolPending = true
			}
			return nil
		})
		if isToolPending {
			stopSentDuringDefer = true
			_ = turns.Cancel(ctx, kStopDefer, "sd-owner", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled})
		}
		return nil
	}
	runRunnerToCompletion(t, sdTx, st, sdModels, turns, kStopDefer)
	if !stopSentDuringDefer {
		t.Fatal("expected Stop to arrive while Steer was deferred under ToolPending")
	}
	_, ownerSDRes := readAllStreamEvents(t, turns, kStopDefer, "sd-owner")
	if ownerSDRes == nil || ownerSDRes.Code != apperr.CodeRPCCanceled {
		t.Fatalf("sd-owner result = %+v, want %s", ownerSDRes, apperr.CodeRPCCanceled)
	}
	_, steerSDRes := readAllStreamEvents(t, turns, kStopDefer, "sd-steer")
	if steerSDRes == nil || steerSDRes.Code != "" {
		t.Fatalf("deferred sd-steer must run cleanly as successor turn after Stop, got %+v", steerSDRes)
	}

	// Part 4a: Real Watchdog-enqueued [Steer(clock=1), Progress(clock=1), Recovery]
	// under ToolPending takeover: assert exact 3-element queue before Runner starts, verify strictly
	// ONE Resume(Recovery), tool cancelled, Steer committed, and pre-crash Progress settled as stale.
	kSPR := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, kSPR, true,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "spr-owner", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "start"}}}}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
			InstanceID: "spr-t1", CallID: "spr-c1", Name: "spawn_terminal", Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"cmd":"pwd"}`),
		}}}}},
	)
	if _, err = turns.AdmitControl(ctx, kSPR, "", store.TurnControl{MessageID: "spr-owner", Payload: `{"text":"start"}`}); err != nil {
		t.Fatal(err)
	}
	lSPR, okSPR, err := turns.Acquire(ctx, kSPR)
	if err != nil || !okSPR {
		t.Fatalf("Acquire kSPR = (%t, %v)", okSPR, err)
	}
	if _, err = turns.AckAndInspect(ctx, lSPR, runnerClientEntry(t, turns, lSPR, "spr-owner"), -1); err != nil {
		t.Fatal(err)
	}
	if _, err = turns.AdmitControl(ctx, kSPR, "spr-owner", store.TurnControl{
		MessageID: "spr-steer", ExpectedTurnClock: 1, Payload: `{"text":"follow","predecessor":"spr-owner"}`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = turns.AdmitControl(ctx, kSPR, "spr-owner", store.TurnControl{
		MessageID: "spr-prog", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"progress","text":"status"}}`,
	}); err != nil {
		t.Fatal(err)
	}
	deleteSessionLease(ctx, t, client, turns, kSPR)
	sprRec, err := turncontrol.NewRecoveryResumeControl(0, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	encSPR := enqueueRecoveryViaWatchdog(ctx, t, client, turns, kSPR, sprRec)
	preSPR, err := turns.Inspect(ctx, kSPR)
	if err != nil || len(preSPR.Pending) != 3 ||
		preSPR.Pending[0].MessageID != "spr-steer" ||
		preSPR.Pending[1].MessageID != "spr-prog" ||
		preSPR.Pending[2].MessageID != encSPR.MessageID {
		t.Fatalf("expected [spr-steer spr-prog %s] before Runner, got (%+v, %v)", encSPR.MessageID, preSPR.Pending, err)
	}
	runRunnerToCompletion(t, pools.Worker, st, &wdScriptedModel{profile: defaultTestProfile()}, turns, kSPR)
	if err = pools.Worker.WithinTenantRead(ctx, kSPR.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, getErr := st.GetSession(rCtx, r, kSPR.TenantID, kSPR.SessionID)
		if getErr != nil {
			return getErr
		}
		recs, _, listErr := st.ListCommitPage(rCtx, r, store.ListCommitsRangeParams{
			TenantID: kSPR.TenantID, SessionID: kSPR.SessionID, GroupLimit: 64,
			ExpectedRevertClock: &sess.RevertClock,
			Range:               store.CommitRange{AfterCommitIndex: 0, UpToCommitIndex: &sess.HeadCommitIndex},
		})
		if listErr != nil {
			return listErr
		}
		resumes := 0
		sawSteer := false
		for _, rec := range recs {
			if rec.CommitType == domain.CommitTypeResume {
				resumes++
			}
			if rec.SourceEventID == "spr-steer" {
				sawSteer = true
			}
		}
		if resumes != 1 || !sawSteer {
			t.Fatalf("[Steer, Progress, Recovery] resumes=%d sawSteer=%t, want (1, true)", resumes, sawSteer)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if page, readErr := turns.Read(ctx, kSPR, "spr-prog", ""); readErr != nil || page.Result == nil || page.Result.Code != public.CodeClockConflict {
		t.Fatalf("pre-crash spr-prog(clock=1) receipt = (%+v, %v), want stale %s", page.Result, readErr, public.CodeClockConflict)
	}

	// Part 4b-i: Real Watchdog-enqueued [Config(clock=1 before crash), Recovery]
	// settles pre-crash Config via staleCommand without double-resume or hang.
	kCROld := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	crOldSettings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test",
	}
	seedEnabledProvider(t, pools.App, st, kCROld.TenantID, crOldSettings.ProviderID, llm.ProtocolResponses, "gpt-test", `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
	seedSessionCommits(t, pools.Worker, st, kCROld, true,
		[]store.CommitInput{{Payload: crOldSettings}, {SourceEventID: "cro-owner", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "start"}}}}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
			InstanceID: "cro-t1", CallID: "cro-c1", Name: "spawn_terminal", Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"cmd":"pwd"}`),
		}}}}},
	)
	if _, err = turns.AdmitControl(ctx, kCROld, "", store.TurnControl{MessageID: "cro-owner", Payload: `{"text":"start"}`}); err != nil {
		t.Fatal(err)
	}
	lCRO, okCRO, err := turns.Acquire(ctx, kCROld)
	if err != nil || !okCRO {
		t.Fatalf("Acquire kCROld = (%t, %v)", okCRO, err)
	}
	if _, err = turns.AckAndInspect(ctx, lCRO, runnerClientEntry(t, turns, lCRO, "cro-owner"), -1); err != nil {
		t.Fatal(err)
	}
	if _, err = turns.AdmitControl(ctx, kCROld, "cro-owner", store.TurnControl{
		MessageID: "cro-cfg", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"config","service_tier":"default","resume":false}}`,
	}); err != nil {
		t.Fatal(err)
	}
	deleteSessionLease(ctx, t, client, turns, kCROld)
	crOldRec, err := turncontrol.NewRecoveryResumeControl(0, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	encCROld := enqueueRecoveryViaWatchdog(ctx, t, client, turns, kCROld, crOldRec)
	preCROld, err := turns.Inspect(ctx, kCROld)
	if err != nil || len(preCROld.Pending) != 2 || preCROld.Pending[0].MessageID != "cro-cfg" || preCROld.Pending[1].MessageID != encCROld.MessageID {
		t.Fatalf("expected [cro-cfg %s] before Runner, got (%+v, %v)", encCROld.MessageID, preCROld.Pending, err)
	}
	runRunnerToCompletion(t, pools.Worker, st, &wdScriptedModel{profile: defaultTestProfile()}, turns, kCROld)
	if page, readErr := turns.Read(ctx, kCROld, "cro-cfg", ""); readErr != nil || page.Result == nil || page.Result.Code != public.CodeClockConflict {
		t.Fatalf("pre-crash cro-cfg(clock=1) receipt = (%+v, %v), want stale %s", page.Result, readErr, public.CodeClockConflict)
	}

	// Part 4b-ii: Config legitimately admitted at the takeover turn's new clock (clock=2) right after
	// BeginTurn commits, before ToolPending recovery runs -> Runner settles abandoned tool FIRST so
	// the legal Config succeeds (empty Code, never rejected with CodePendingTools).
	kCR := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	crSettings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test",
	}
	seedEnabledProvider(t, pools.App, st, kCR.TenantID, crSettings.ProviderID, llm.ProtocolResponses, "gpt-test", `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
	seedSessionCommits(t, pools.Worker, st, kCR, true,
		[]store.CommitInput{{Payload: crSettings}, {SourceEventID: "cr-owner", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "start"}}}}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
			InstanceID: "cr-t1", CallID: "cr-c1", Name: "spawn_terminal", Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"cmd":"pwd"}`),
		}}}}},
	)
	if _, err = turns.AdmitControl(ctx, kCR, "", store.TurnControl{MessageID: "cr-owner", Payload: `{"text":"start"}`}); err != nil {
		t.Fatal(err)
	}
	lCR, okCR, err := turns.Acquire(ctx, kCR)
	if err != nil || !okCR {
		t.Fatalf("Acquire kCR = (%t, %v)", okCR, err)
	}
	if _, err = turns.AckAndInspect(ctx, lCR, runnerClientEntry(t, turns, lCR, "cr-owner"), -1); err != nil {
		t.Fatal(err)
	}
	deleteSessionLease(ctx, t, client, turns, kCR)

	var injectedCfg atomic.Bool
	crTx := &runnerTxProbe{
		TenantTransactor: pools.Worker,
		onAfterTx: func() {
			if injectedCfg.Load() {
				return
			}
			var clock int64
			_ = pools.Worker.WithinTenantRead(ctx, kCR.TenantID, func(rCtx context.Context, r db.Reader) error {
				sess, getErr := st.GetSession(rCtx, r, kCR.TenantID, kCR.SessionID)
				if getErr == nil {
					clock = sess.TurnClock
				}
				return getErr
			})
			if clock == 2 && injectedCfg.CompareAndSwap(false, true) {
				if _, admErr := turns.AdmitControl(ctx, kCR, "cr-owner", store.TurnControl{
					MessageID: "cr-cfg-live", ExpectedTurnClock: 2, Payload: `{"command":{"kind":"config","service_tier":"default","resume":false}}`,
				}); admErr != nil {
					t.Errorf("admit post-takeover cr-cfg-live(clock=2): %v", admErr)
				}
			}
		},
	}
	runRunnerToCompletion(t, crTx, st, &wdScriptedModel{profile: defaultTestProfile()}, turns, kCR)
	if !injectedCfg.Load() {
		t.Fatal("expected post-takeover cr-cfg-live(clock=2) to be admitted right after BeginTurn")
	}
	if page, readErr := turns.Read(ctx, kCR, "cr-cfg-live", ""); readErr != nil || page.Result == nil || page.Result.Code != "" {
		t.Fatalf("post-takeover [Config(clock=2), ToolPending recovery] receipt = (%+v, %v), want accepted (empty Code)", page.Result, readErr)
	}

	// Part 5: AppendUserTx on AwaitPending atomically settles pending await with SettlementInterrupted!
	kAwait := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	awaitSettings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test",
	}
	seedEnabledProvider(t, pools.App, st, kAwait.TenantID, awaitSettings.ProviderID, llm.ProtocolResponses, "gpt-test", `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
	awaitTimeout := time.Now().UTC().Add(time.Minute)
	seedSessionCommits(t, pools.Worker, st, kAwait, false,
		[]store.CommitInput{{Payload: awaitSettings}, {SourceEventID: "aw-m1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "wait"}}}}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
			InstanceID: "aw-inst", CallID: "aw-call", Name: "await_event", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &awaitTimeout, Arguments: jsontext.Value(`{"message":"waiting","timeout":10}`),
		}}}}},
	)
	_, _ = turns.AdmitControl(ctx, kAwait, "", store.TurnControl{
		MessageID: "aw-m2", ExpectedTurnClock: 1, Payload: `{"text":"interrupt await"}`,
	})
	runRunnerToCompletion(t, pools.Worker, st, &wdScriptedModel{profile: defaultTestProfile()}, turns, kAwait)
	if err = pools.Worker.WithinTenantRead(ctx, kAwait.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, _ := st.GetSession(rCtx, r, kAwait.TenantID, kAwait.SessionID)
		recs, _, _ := st.ListCommitPage(rCtx, r, store.ListCommitsRangeParams{
			TenantID: kAwait.TenantID, SessionID: kAwait.SessionID, GroupLimit: 64,
			ExpectedRevertClock: &sess.RevertClock,
			Range:               store.CommitRange{AfterCommitIndex: 0, UpToCommitIndex: &sess.HeadCommitIndex},
		})
		var interruptedIdx, userIdx int64
		for _, rec := range recs {
			if rec.CommitType == domain.CommitTypeWorkCompletedTool {
				if p, okCast := rec.Payload.(domain.CompletedToolPayload); okCast && p.SettlementKind == domain.SettlementInterrupted {
					interruptedIdx = rec.CommitIndex
				}
			}
			if rec.SourceEventID == "aw-m2" {
				userIdx = rec.CommitIndex
			}
		}
		if interruptedIdx == 0 || interruptedIdx != userIdx {
			t.Fatalf("await interruption must commit atomically with user message: interruptedIdx=%d userIdx=%d", interruptedIdx, userIdx)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerStructuredToolSettlementKinds(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	ctx := t.Context()

	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test",
	}

	// 1. Mixed [ordinary + await] crash recovery cancels the ordinary tool with SettlementCancelled
	// without emitting Resume, parks the remaining await cleanly, and after settling the await with
	// SettlementInterrupted and resuming via internal Recovery executes subsequent tools with SettlementExecuted.
	k1 := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	awaitT1 := time.Now().UTC().Add(time.Minute)
	awaitCall := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "c-aw", Name: "await_event", Kind: domain.PendingCallKindAwaitEvent,
		TimeoutAt: &awaitT1, Arguments: jsontext.Value(`{"message":"wait","timeout":10}`),
	}
	seedSessionCommits(t, pools.Worker, st, k1, true,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "b1-owner", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "go"}}}}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{
			{InstanceID: "ord1", CallID: "c-ord", Name: "spawn_terminal", Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"cmd":"pwd"}`)},
			awaitCall,
		}}}},
	)
	_, _ = turns.AdmitControl(ctx, k1, "", store.TurnControl{MessageID: "b1-owner", Payload: `{"text":"go"}`})
	l1, _, _ := turns.Acquire(ctx, k1)
	if _, err := turns.AckAndInspect(ctx, l1, runnerClientEntry(t, turns, l1, "b1-owner"), -1); err != nil {
		t.Fatal(err)
	}
	deleteSessionLease(ctx, t, client, turns, k1)

	runRunnerToCompletion(t, pools.Worker, st, &wdScriptedModel{profile: defaultTestProfile()}, turns, k1,
		runner.WithAwaitSupport(nil, new(recordingTimeoutScheduler), nil))

	var headAfterPark domain.Session
	if err := pools.Worker.WithinTenantRead(ctx, k1.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, _ := st.GetSession(rCtx, r, k1.TenantID, k1.SessionID)
		headAfterPark = sess
		recs, _, _ := st.ListCommitPage(rCtx, r, store.ListCommitsRangeParams{
			TenantID: k1.TenantID, SessionID: k1.SessionID, GroupLimit: 64,
			ExpectedRevertClock: &sess.RevertClock,
			Range:               store.CommitRange{AfterCommitIndex: 0, UpToCommitIndex: &sess.HeadCommitIndex},
		})
		foundCancelled := false
		for _, rec := range recs {
			if rec.CommitType == domain.CommitTypeWorkCompletedTool {
				if p, okCast := rec.Payload.(domain.CompletedToolPayload); okCast && p.SettlementKind == domain.SettlementCancelled {
					foundCancelled = true
				}
			}
			if rec.CommitType == domain.CommitTypeResume {
				t.Fatalf("mixed ordinary+await recovery should park on AwaitPending without Resume")
			}
		}
		if !foundCancelled || sess.TurnOpen || sess.NextAwaitTimeoutAt == nil {
			t.Fatalf("expected cancelled ordinary tool and parked closed await: foundCancelled=%t open=%t nextAwait=%v", foundCancelled, sess.TurnOpen, sess.NextAwaitTimeoutAt)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if isInRecoveryIndex(ctx, t, client, turns, k1) {
		t.Fatal("parked await must be removed from recovery index")
	}

	// Settle the await with SettlementInterrupted and resume via internal RecoveryResume;
	// both emitted real tools must settle with SettlementExecuted and complete the turn.
	var afterSettle domain.Session
	if err := pools.Worker.WithinTenantTx(ctx, k1.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		cur, bErr := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: k1.TenantID, SessionID: k1.SessionID})
		if bErr != nil {
			return bErr
		}
		if _, sErr := st.SettlePendingTools(txCtx, tx, store.SettlePendingToolsParams{
			TenantID: k1.TenantID, SessionID: k1.SessionID, Fence: cur.Fence(),
			Settlements: []store.PendingToolSettlement{{
				ExpectedCall:   awaitCall,
				Result:         domain.ToolResult{Output: jsontext.Value(`"event arrived"`)},
				SettlementKind: domain.SettlementInterrupted,
			}},
		}); sErr != nil {
			return sErr
		}
		cur, sErr := st.StopTurn(txCtx, tx, store.StopTurnParams{TenantID: k1.TenantID, SessionID: k1.SessionID, Fence: cur.Fence()})
		afterSettle = cur
		return sErr
	}); err != nil {
		t.Fatal(err)
	}
	// Settling the stored wait alone must not wake the parked turn. Only the
	// recovery control below may resume it, with its original budget.
	if _, acquired, acquireErr := turns.Acquire(ctx, k1); acquireErr != nil || acquired {
		t.Fatalf("parked turn before recovery: acquired=%t, err=%v", acquired, acquireErr)
	}
	_ = headAfterPark
	recAfterAwait, err := turncontrol.NewRecoveryResumeControl(afterSettle.RevertClock, afterSettle.TurnClock, afterSettle.MainTrackCommitIndex)
	if err != nil {
		t.Fatal(err)
	}
	encRecAfterAwait, _, err := turncontrol.EncodeSystemControl(recAfterAwait)
	if err != nil {
		t.Fatal(err)
	}
	encRecAfterAwait.ExpectedTurnClock = afterSettle.TurnClock
	if _, err = turns.AdmitControl(ctx, k1, "", encRecAfterAwait); err != nil {
		t.Fatalf("AdmitControl(recAfterAwait): %v", err)
	}

	toolCallsExecuted := 0
	sameAnchorModels := twoToolThenStopModel([2]llm.ToolCallItem{
		{CallID: "real-1", Name: "spawn_terminal", Arguments: jsontext.Value(`{"cmd":"pwd"}`)},
		{CallID: "real-2", Name: "spawn_terminal", Arguments: jsontext.Value(`{"cmd":"ls"}`)},
	}, "all done")
	runRunnerToCompletion(t, pools.Worker, st, sameAnchorModels, turns, k1)
	if err := pools.Worker.WithinTenantRead(ctx, k1.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, _ := st.GetSession(rCtx, r, k1.TenantID, k1.SessionID)
		recs, _, _ := st.ListCommitPage(rCtx, r, store.ListCommitsRangeParams{
			TenantID: k1.TenantID, SessionID: k1.SessionID, GroupLimit: 64,
			ExpectedRevertClock: &sess.RevertClock,
			Range:               store.CommitRange{AfterCommitIndex: 0, UpToCommitIndex: &sess.HeadCommitIndex},
		})
		for _, rec := range recs {
			if rec.CommitType == domain.CommitTypeWorkCompletedTool {
				if p, okCast := rec.Payload.(domain.CompletedToolPayload); okCast && p.SettlementKind == domain.SettlementExecuted {
					toolCallsExecuted++
				}
			}
			if rec.CommitType == domain.CommitTypeCompletedFailure {
				t.Fatalf("unexpected failure commit: %+v", rec.Payload)
			}
		}
		if toolCallsExecuted != 2 {
			t.Fatalf("same-anchor executed tools = %d, want 2", toolCallsExecuted)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Executed tools returning IsError=true record SettlementExecuted and let the turn complete cleanly.
	tenant2, actor2, conv2 := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	sid2, _ := turncontrol.SessionID(tenant2, actor2, conv2.String())
	k2 := store.TurnKey{TenantID: tenant2, SessionID: sid2}
	in2, _ := json.Marshal(turncontrol.Input{Actor: actor2, Conversation: conv2, Text: "err tool", Settings: &settings})
	_, _ = turns.AdmitControl(ctx, k2, "", store.TurnControl{MessageID: "b2-owner", Payload: string(in2)})

	errToolModels := twoToolThenStopModel([2]llm.ToolCallItem{
		{CallID: "err-1", Name: "spawn_terminal", Arguments: jsontext.Value(`{}`)},
		{CallID: "ok-2", Name: "spawn_terminal", Arguments: jsontext.Value(`{"cmd":"pwd"}`)},
	}, "handled")
	runRunnerToCompletion(t, pools.Worker, st, errToolModels, turns, k2)
	_, res2 := readAllStreamEvents(t, turns, k2, "b2-owner")
	if res2 == nil || res2.Code != "" {
		t.Fatalf("IsError executed tool batch result = %+v, want empty Code", res2)
	}
	assertNoRunnerFailure(t, pools.Worker, st, k2, "error_tool_batch")
}

func assertNoRunnerFailure(t *testing.T, pool db.TenantTransactor, st *store.Store, key store.TurnKey, label string) {
	t.Helper()
	ctx := t.Context()
	if err := pool.WithinTenantRead(ctx, key.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, getErr := st.GetSession(rCtx, r, key.TenantID, key.SessionID)
		if getErr != nil {
			return getErr
		}
		_, foundFail, fErr := st.GetLatestCommitByType(rCtx, r, store.GetLatestCommitByTypeParams{
			TenantID: key.TenantID, SessionID: key.SessionID, CommitType: domain.CommitTypeCompletedFailure,
			UpToCommitIndex: &sess.HeadCommitIndex, ExpectedRevertClock: &sess.RevertClock,
		})
		if fErr != nil {
			return fErr
		}
		if foundFail {
			t.Fatalf("%s: unexpected Completed.Failure committed in PG", label)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func runnerFaultStores(t *testing.T) (*store.TurnStore, *store.TurnStore, *singleShotEvalFaultProxy) {
	t.Helper()
	cfg := redistest.Connect(t).NewConfig()
	direct, err := redis.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = direct.Close() })
	proxy := startSingleShotEvalFaultProxy(t, cfg.Addrs[0])
	cfg.Addrs = []string{proxy.addr}
	proxied, err := redis.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxied.Close() })
	return store.NewTurnStore(direct), store.NewTurnStore(proxied), proxy
}

func admitRunnerInput(t *testing.T, turns *store.TurnStore, id string) store.TurnKey {
	t.Helper()
	settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}
	return admitRunnerInputWith(t, turns, id, "start", settings)
}

func admitRunnerInputWith(t *testing.T, turns *store.TurnStore, id, text string, settings domain.LlmSettingsSnapshotPayload) store.TurnKey {
	t.Helper()
	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	sid, err := turncontrol.SessionID(tenant, actor, conv.String())
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: sid}
	payload, err := json.Marshal(turncontrol.Input{Actor: actor, Conversation: conv, Text: text, Settings: &settings})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = turns.AdmitControl(t.Context(), key, "", store.TurnControl{MessageID: id, Payload: string(payload)}); err != nil {
		t.Fatal(err)
	}
	return key
}

func TestRunnerStopDuringQueuedCompact(t *testing.T) {
	t.Parallel()
	for _, tc := range []compactStopCase{
		{name: "Binding"},
		{name: "HandoffAfterFailedClose", completedHead: true, failClose: true},
		{name: "HandoffAfterFailedSealForClose", completedHead: true, failSeal: true},
		{name: "StopAfterConsumeBeforeRefresh", afterConsume: true},
		{name: "StopAfterJoinBeforeRefresh", afterJoin: true},
		{name: "StopBeforeRejectionReceipt", reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) { testStopDuringQueuedCompact(t, tc) })
	}
}

func testStopDuringQueuedCompact(t *testing.T, tc compactStopCase) {
	t.Helper()
	_, pools, st := openTestEnv(t)
	var turns, workerTurns *store.TurnStore
	var proxy *singleShotEvalFaultProxy
	if tc.reject || tc.failSeal || tc.afterConsume || tc.afterJoin {
		turns, workerTurns, proxy = runnerFaultStores(t)
		proxy.quietControls.Store(tc.afterConsume || tc.afterJoin)
	} else {
		turns = store.NewTurnStore(redistest.Connect(t).NewClient(t))
		workerTurns = turns
	}
	tenant, actor, conversation := uuid.NewV7(), uuid.NewV7(), uuid.NewV7().String()
	sid, err := turncontrol.SessionID(tenant, actor, conversation)
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: sid}
	ctx := authctx.WithContext(t.Context(), authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead))
	chat := sessionoperator.New(pools.App, st, turns, func(context.Context, domain.WakeupRequest) error { return nil }, nil)
	submit := func(id string, clock int64, action op.Command) error {
		_, err := chat.SubmitControl(ctx, op.Submission{
			TenantID: tenant, ActorID: actor, ConversationID: conversation, MessageID: id, ExpectedTurnClock: clock, Action: action,
		})
		return err
	}
	// Complete one exchange so local compaction has closed history to replace.
	provider := llm.NewProviderID()
	seedEnabledProvider(t, pools.App, st, tenant, provider, llm.ProtocolResponses, "gpt-test", `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
	if err := submit(uuid.NewV7().String(), 0, &op.InputCommand{Text: "prior question", ProviderID: provider}); err != nil {
		t.Fatal(err)
	}
	runRunnerToCompletion(t, pools.Worker, st, &hookedModelResolver{profile: defaultTestProfile()}, turns, key)
	ownerClock, stopHead := int64(2), int64(4)
	if tc.reject {
		// Pre-compact the prior exchange so the queued Compact has no fresh closed history.
		if err := submit(uuid.NewV7().String(), 1, &op.CompactCommand{Resume: new(false)}); err != nil {
			t.Fatal(err)
		}
		runRunnerToCompletion(t, pools.Worker, st, &hookedModelResolver{profile: defaultTestProfile()}, turns, key)
		ownerClock, stopHead = 3, 5
	}
	owner, compact, next := uuid.NewV7().String(), uuid.NewV7().String(), uuid.NewV7().String()
	if err := submit(owner, ownerClock-1, &op.InputCommand{Text: "new question"}); err != nil {
		t.Fatal(err)
	}
	stopBind := 1
	if tc.completedHead {
		// Config already completed the owner. Stop must not append a second
		// terminal group for a local Compact that has not committed.
		stopBind++
	}
	if tc.afterJoin {
		stopHead++ // The handoff checkpoint and resume were committed before the stop.
	}
	configID := uuid.NewV7().String()
	var configGroup []domain.CommitRecord
	stops := make(chan store.TurnSnapshot, 1)
	stop := func() error {
		if tc.completedHead {
			if err := pools.Worker.WithinTenantRead(ctx, tenant, func(rCtx context.Context, r db.Reader) error {
				session, err := st.GetSession(rCtx, r, tenant, sid)
				if err != nil {
					return err
				}
				if session.HeadCommitIndex != stopHead {
					return errors.New("unexpected head before late stop")
				}
				group, err := st.GetCommitExact(rCtx, r, store.GetCommitExactParams{
					TenantID: tenant, SessionID: sid, CommitIndex: session.HeadCommitIndex, ExpectedRevertClock: &session.RevertClock,
				})
				if err != nil {
					return err
				}
				source := domain.ControlSourceID(configID)
				if len(group) < 2 || group[0].SourceEventID != source {
					return errors.New("missing config group before stop")
				}
				settings, configured := group[0].Payload.(domain.LlmSettingsSnapshotPayload)
				last := group[len(group)-1]
				terminal, cancelled := last.Payload.(domain.CompletedFailurePayload)
				if !configured || settings.ServiceTier != llm.ServiceTierDefault || !cancelled ||
					!strings.HasPrefix(last.SourceEventID, source+":") || terminal.Kind != domain.FailureKindCancelled ||
					terminal.AbortReason != domain.AbortReasonCancelled || terminal.StopCommandID != "" || terminal.CancelID != "" {
					return errors.New("expected a cancellation owned by the config command")
				}
				configGroup = group
				return nil
			}); err != nil {
				return err
			}
		}
		if err := chat.StopTurn(ctx, tenant, actor, conversation, owner, nil); err != nil {
			return err
		}
		view, err := turns.Inspect(ctx, key)
		stops <- view
		return err
	}
	var rejectedRaw string
	if tc.reject {
		stateKey, keyErr := turns.StateKey(key)
		if keyErr != nil {
			t.Fatal(keyErr)
		}
		proxy.mu.Lock()
		proxy.onRejection = func(keys, argv []string) bool {
			// Consume puts the code in ARGV[12], after the exact delivery
			// and result clock. The notice and system digest follow it.
			if len(argv) < 13 || keys[0] != stateKey || keys[4] != stateKey+":receipt:"+compact ||
				argv[5] != string(store.ScopeClient) || argv[6] != compact || argv[11] != public.CodeInvalidInput {
				return false
			}
			rejectedRaw = argv[4]
			if err := stop(); err != nil {
				t.Errorf("stop during rejection: %v", err)
			}
			return true
		}
		proxy.mu.Unlock()
	}
	models := &hookedModelResolver{profile: defaultTestProfile()}
	models.onBind = func(call int) error {
		switch call {
		case 0:
			// The input is acknowledged. Its first binding yields to queued commands.
			if tc.completedHead {
				// Switching without resuming completes the current work before Compact runs.
				if err := submit(configID, ownerClock, &op.ConfigCommand{ServiceTier: new(llm.ServiceTierDefault), Resume: new(false)}); err != nil {
					return err
				}
			}
			if err := submit(compact, ownerClock, &op.CompactCommand{Resume: new(tc.afterJoin)}); err != nil {
				return err
			}
			return submit(next, ownerClock, &op.ProgressCommand{Text: "still pending"})
		case stopBind:
			if tc.afterConsume || tc.afterJoin {
				proxy.mu.Lock()
				proxy.onRefresh = func() {
					page, err := turns.Read(ctx, key, compact, "")
					if tc.afterJoin {
						if err != nil || page.StreamID != owner || page.Result != nil {
							t.Errorf("expected a joined, unsettled stream before refresh: %+v, %v", page, err)
						}
						proxy.stopAfterSealLocked(t, stop)
						return
					}
					if err != nil || page.Result == nil || *page.Result != (store.TurnResult{}) {
						t.Errorf("expected successful receipt before StopTurn: %+v, %v", page.Result, err)
					}
					if err := stop(); err != nil {
						t.Errorf("stop after consumption: %v", err)
					}
				}
				proxy.mu.Unlock()
				return nil
			}
			if tc.reject {
				return nil
			}
			if tc.failSeal {
				stateKey, err := turns.StateKey(key)
				if err != nil {
					return err
				}
				// SealForClose takes four keys, the token, command ID, raw delivery and handoff flag.
				proxy.ArmTargetEval(stateKey, 11, "")
			}
			return stop()
		}
		return nil
	}
	models.onCall = func(_ context.Context, call int, req llm.StreamRequest, _ func(llm.StreamEvent) error) (llm.StreamResult, error) {
		t.Errorf("unexpected model stream during local Compact: call=%d tools=%d", call, len(req.Tools))
		return llm.StreamResult{}, &llm.ProtocolError{StatusCode: http.StatusBadRequest}
	}
	runOne := func() {
		t.Helper()
		var wakes []domain.WakeupRequest
		runSingleTurnSync(t.Context(), t, pools.Worker, st, models, workerTurns, key, &wakes)
	}
	if tc.afterJoin {
		runUntilCompactWake(t, pools.Worker, st, models, workerTurns, key, domain.WakeupReasonHandoff)
		view, err := turns.Inspect(ctx, key)
		if err != nil || view.Running || view.MessageID != owner || view.Cancel == nil || view.Cancel.CommandID != "" ||
			len(view.Pending) != 1 || view.Pending[0].MessageID != next || view.Pending[0].ExpectedTurnClock != ownerClock {
			t.Fatalf("unexpected cancellation after join and handoff: %+v, %v", view, err)
		}
		checkRecoveryHead(t, pools.Worker, st, key, ownerClock, stopHead-1, true)
	}
	if tc.failClose || tc.failSeal {
		tx := &runnerTxProbe{TenantTransactor: pools.Worker, beforeTx: func() error {
			if tc.failClose && len(stops) != 0 {
				return errors.New("injected close failure")
			}
			return nil
		}}
		runUntilCompactWake(t, tx, st, models, workerTurns, key, domain.WakeupReasonHandoff)
		claim, err := turns.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{})
		if err != nil || claim.Claim == nil || claim.Claim.Cancel == nil || claim.Claim.Cancel.CommandID != "" || claim.Claim.Cancel.TargetMessageID != owner {
			t.Fatalf("unexpected cancel binding in recovery claim: %+v, %v", claim.Claim, err)
		}
		snap, err := watchdog.NewSessionInspector(pools.Worker, turns)(ctx, *claim.Claim)
		if err != nil || snap.StopPersisted || !snap.Session.TurnOpen || snap.Session.TurnClock != ownerClock || snap.Session.HeadCommitIndex != stopHead {
			t.Fatalf("watchdog closed an unsettled turn: %+v, %v", snap, err)
		}
		if applied, err := turns.ApplyRecoveryClaim(ctx, *claim.Claim, store.RecoveryDecision{Action: store.RecoveryActionWake}); err != nil || !applied.Wake {
			t.Fatalf("wake after failed close: %+v, %v", applied, err)
		}
	}
	if tc.afterConsume {
		var checked bool
		tx := &runnerTxProbe{TenantTransactor: pools.Worker, beforeTx: func() error {
			if len(stops) != 0 {
				view, err := turns.Inspect(ctx, key)
				if err != nil || view.Cancel == nil || view.Cancel.CommandID != "" {
					t.Errorf("consumed compact bound at seal: %+v, %v", view.Cancel, err)
				}
				checked = true
			}
			return nil
		}}
		runUntilCompactWake(t, tx, st, models, workerTurns, key, domain.WakeupReasonSteer)
		if !checked {
			t.Fatal("missing close transaction after refresh fault")
		}
	} else {
		runOne()
	}
	if proxy != nil && proxy.injected.Load() != 1 {
		t.Fatalf("injected Redis fault count = %d, want 1", proxy.injected.Load())
	}
	var accepted store.TurnSnapshot
	select {
	case accepted = <-stops:
	default:
		t.Fatal("StopTurn was not accepted")
	}
	if accepted.MessageID != owner || accepted.Scope != store.ScopeClient || accepted.Phase != "compacting" ||
		accepted.Cancel == nil || accepted.Cancel.StopID == "" || accepted.Cancel.TargetMessageID != owner || accepted.Cancel.CommandID != "" {
		t.Fatalf("stop was not accepted cleanly for the active owner during Compact: %+v", accepted)
	}
	if tc.afterConsume || tc.afterJoin {
		if len(accepted.Pending) != 1 || accepted.Pending[0].MessageID != next {
			t.Fatalf("expected only progress after consumption: %+v", accepted.Pending)
		}
	} else if len(accepted.Pending) != 2 || accepted.Pending[0].MessageID != compact || accepted.Pending[1].MessageID != next {
		t.Fatalf("expected pending compact and progress: %+v", accepted.Pending)
	}
	if tc.reject && (rejectedRaw == "" || accepted.Pending[0].Raw != rejectedRaw || accepted.Pending[0].Scope != store.ScopeClient || accepted.Pending[0].Corrupted) {
		t.Fatalf("rejection did not target the pending client delivery: %+v", accepted.Pending[0])
	}
	assertPending := func(want []store.TurnControl) {
		t.Helper()
		view, err := turns.Inspect(ctx, key)
		if err != nil || view.Running || view.MessageID != "" || view.Cancel != nil || len(view.Pending) != len(want) {
			t.Fatalf("expected a released lease with %d pending controls: %+v, %v", len(want), view, err)
		}
		for i, control := range want {
			if control.Raw == "" || view.Pending[i].Raw != control.Raw {
				t.Fatalf("pending control %d changed: %+v, want %+v", i, view.Pending[i], control)
			}
			if page, err := turns.Read(ctx, key, control.MessageID, ""); err != nil || page.Result != nil || len(page.Frames) != 0 {
				t.Fatalf("premature receipt for %s: %+v, %v", control.MessageID, page, err)
			}
		}
	}
	assertPending(accepted.Pending)
	events, result := readAllStreamEvents(t, turns, key, owner)
	if tc.afterConsume {
		if len(events) != 0 || result == nil || result.Clock != ownerClock || result.Code != "" {
			t.Fatalf("completed owner: events=%v result=%+v", events, result)
		}
		checkRecoveryHead(t, pools.Worker, st, key, ownerClock, stopHead, false)
		assertNoRunnerFailure(t, pools.Worker, st, key, "consumed compact")
		if err := pools.Worker.WithinTenantRead(ctx, tenant, func(ctx context.Context, r db.Reader) error {
			group, err := st.GetCommitExact(ctx, r, store.GetCommitExactParams{TenantID: tenant, SessionID: sid, CommitIndex: stopHead})
			if err != nil {
				return err
			}
			if len(group) != 2 || group[0].SourceEventID != domain.ControlSourceID(compact) || group[1].CommitType != domain.CommitTypeCompletedSuccess {
				return errors.New("missing successful local compact decision")
			}
			if point, ok := group[0].Payload.(domain.CompactionHandoffPayload); !ok || point.Prefix == nil || point.Summary != "" {
				return errors.New("missing committed local handoff")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		runOne()
		assertPending(nil)
		checkRecoveryHead(t, pools.Worker, st, key, ownerClock+1, stopHead+1, false)
		if _, progress := readAllStreamEvents(t, turns, key, next); progress == nil || progress.Code != "" {
			t.Fatalf("pending progress failed: %+v", progress)
		}
		events, result = readAllStreamEvents(t, turns, key, compact)
		if len(events) != 0 || result == nil || *result != (store.TurnResult{}) || models.streams != 0 || models.binds != stopBind+1 {
			t.Fatalf("lost successful compact: events=%v receipt=%+v calls=%d binds=%d", events, result, models.streams, models.binds)
		}
		return
	}
	if len(events) != 0 || result == nil || result.Clock != ownerClock || result.Code != apperr.CodeRPCCanceled {
		t.Fatalf("owner: events=%v result=%+v", events, result)
	}
	checkRecoveryHead(t, pools.Worker, st, key, ownerClock, stopHead, false)
	if err := db.WithinTenantReadOpts(ctx, pools.Worker, tenant, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
		session, err := st.GetSession(ctx, r, tenant, sid)
		if err != nil {
			return err
		}
		state, err := turncontrol.StateAtHead(ctx, st, r, session)
		if err != nil {
			return err
		}
		record, found, err := turncontrol.ResolveStopRecordLocked(ctx, st, r, session, state, accepted.Cancel)
		if err != nil {
			return err
		}
		if tc.completedHead {
			if found || state.Stage != domain.StateStageCompletedFailure || !state.FailureCancelled || session.HeadCommitIndex != stopHead {
				t.Fatalf("late stop altered config terminal state: stage=%s cancelled=%t head=%d wantHead=%d stop=%+v", state.Stage, state.FailureCancelled, session.HeadCommitIndex, stopHead, record)
			}
			after, readErr := st.GetCommitExact(ctx, r, store.GetCommitExactParams{
				TenantID: tenant, SessionID: sid, CommitIndex: stopHead, ExpectedRevertClock: &session.RevertClock,
			})
			if readErr != nil {
				return readErr
			}
			if len(configGroup) == 0 || !reflect.DeepEqual(after, configGroup) {
				t.Fatalf("late stop changed config terminal group: after=%+v before=%+v", after, configGroup)
			}
			return nil
		}
		prior, err := st.GetStateAt(ctx, r, store.GetStateAtParams{
			TenantID: tenant, SessionID: sid, UpToCommitIndex: new(stopHead - 1), ExpectedRevertClock: &session.RevertClock,
		})
		if err != nil {
			return err
		}
		if turncontrol.Completed(prior.AtSafePoint()) || tc.afterJoin && prior.AtSafePoint().Stage != domain.StateStageResuming {
			t.Errorf("unexpected state before cancellation: %s, joined=%t", prior.Stage, tc.afterJoin)
		}
		wantID := accepted.Cancel.StopID
		if !found || record.CommitIndex != stopHead || record.SourceEventID != "stop:Completed.Failure:"+wantID {
			t.Fatalf("expected stop %q at %d, got %+v", wantID, stopHead, record)
		}
		failure, ok := record.Payload.(domain.CompletedFailurePayload)
		if !ok || failure.StopCommandID != wantID || failure.Kind != domain.FailureKindCancelled || failure.CancelID != accepted.Cancel.StopID {
			t.Errorf("stop failure=%+v, want command=%q cancel=%q", record.Payload, wantID, accepted.Cancel.StopID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if tc.afterJoin {
		events, result = readAllStreamEvents(t, turns, key, compact)
		if len(events) != 0 || result == nil || result.Code != apperr.CodeRPCCanceled || result.Clock != ownerClock || models.streams != 0 || models.binds != stopBind+1 {
			t.Fatalf("joined Compact replay: events=%v result=%+v streams=%d binds=%d", events, result, models.streams, models.binds)
		}
		checkRecoveryHead(t, pools.Worker, st, key, ownerClock, stopHead, false)
		runOne()
		assertPending(nil)
		events, result = readAllStreamEvents(t, turns, key, next)
		if len(events) != 0 || result == nil || result.Code != "" || models.streams != 0 {
			t.Fatalf("next control: events=%v result=%+v streams=%d", events, result, models.streams)
		}
		checkRecoveryHead(t, pools.Worker, st, key, ownerClock+1, stopHead+1, false)
		if err := pools.Worker.WithinTenantRead(ctx, tenant, func(ctx context.Context, r db.Reader) error {
			note, found, err := st.FindInput(ctx, r, tenant, sid, "progress:"+next)
			if err == nil && (!found || note.CommitIndex != stopHead+1 || note.Payload != (domain.ProgressNotePayload{Message: "still pending"})) {
				t.Errorf("missing independent progress commit: %+v", note)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return
	}

	// Uncommitted or rejected Compact is never attributed to the owner's stop.
	// It runs independently on the next lease and advances the turn clock.
	runOne()
	assertPending(accepted.Pending[1:])
	events, result = readAllStreamEvents(t, turns, key, compact)
	wantCompactCode := ""
	if tc.reject {
		wantCompactCode = public.CodeInvalidInput
	}
	if len(events) != 0 || result == nil || result.Code != wantCompactCode || result.Clock != 0 || models.streams != 0 || models.binds != stopBind+2 {
		t.Fatalf("Compact replay: events=%v result=%+v wantCode=%q streams=%d binds=%d", events, result, wantCompactCode, models.streams, models.binds)
	}
	checkRecoveryHead(t, pools.Worker, st, key, ownerClock+1, stopHead+1, false)
	if err := pools.Worker.WithinTenantRead(ctx, tenant, func(ctx context.Context, r db.Reader) error {
		group, err := st.GetCommitExact(ctx, r, store.GetCommitExactParams{TenantID: tenant, SessionID: sid, CommitIndex: stopHead + 1})
		if err != nil {
			return err
		}
		if tc.reject {
			if len(group) != 1 || group[0].SourceEventID != domain.ControlSourceID(compact) {
				return errors.New("missing standalone compact rejection commit")
			}
			if diag, ok := group[0].Payload.(domain.DiagnosticLogPayload); !ok || diag.Code != public.CodeInvalidInput {
				t.Errorf("unexpected compact rejection payload: %+v", group[0].Payload)
			}
			return nil
		}
		if len(group) != 2 || group[0].SourceEventID != domain.ControlSourceID(compact) || group[1].CommitType != domain.CommitTypeCompletedSuccess {
			return errors.New("missing standalone local compact commit")
		}
		if point, ok := group[0].Payload.(domain.CompactionHandoffPayload); !ok || point.Prefix == nil || point.Summary != "" {
			t.Errorf("unexpected standalone local compact payload: %+v", group[0].Payload)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	runOne()
	assertPending(nil)
	events, result = readAllStreamEvents(t, turns, key, next)
	if len(events) != 0 || result == nil || result.Code != public.CodeClockConflict || models.streams != 0 {
		t.Fatalf("stale progress control: events=%v result=%+v streams=%d, want %s", events, result, models.streams, public.CodeClockConflict)
	}
	checkRecoveryHead(t, pools.Worker, st, key, ownerClock+1, stopHead+1, false)
	if err := pools.Worker.WithinTenantRead(ctx, tenant, func(ctx context.Context, r db.Reader) error {
		note, found, err := st.FindInput(ctx, r, tenant, sid, "progress:"+next)
		if err == nil && found {
			t.Errorf("stale progress unexpectedly committed: %+v", note)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func runUntilCompactWake(t *testing.T, pool db.TenantTransactor, st *store.Store, models llm.ModelResolver, turns *store.TurnStore, key store.TurnKey, reason domain.WakeupReason) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	wakes := make(chan domain.WakeupRequest, 1)
	r := runner.New(pool, st, models, turns, func(_ context.Context, req domain.WakeupRequest) error {
		wakes <- req
		return nil
	}, nil, 1)
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Stop(context.WithoutCancel(ctx)) }()
	if err := r.Wake(ctx, domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonSteer}); err != nil {
		t.Fatal(err)
	}
	select {
	case req := <-wakes:
		if req.Reason != reason || req.SessionID != key.SessionID || req.TenantID != key.TenantID {
			t.Fatalf("expected a %s wakeup, got %+v", reason, req)
		}
	case <-ctx.Done():
		t.Fatalf("missing %s wakeup", reason)
	}
}

func TestRunnerRecoversCommittedCompactAfterLateStop(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key := admitRunnerInput(t, turns, "prior")
	runRunnerToCompletion(t, pools.Worker, st, &hookedModelResolver{profile: defaultTestProfile()}, turns, key)
	cmd := store.TurnControl{MessageID: "compact", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"compact","resume":false}}`}
	if queued, err := turns.AdmitControl(ctx, key, "", cmd); err != nil || !queued {
		t.Fatalf("admit compact: queued=%t err=%v", queued, err)
	}
	tx := &runnerTxProbe{TenantTransactor: pools.Worker}
	tx.onAfterTx = func() {
		switch tx.attempts.Load() {
		case 2: // Local handoff committed, but the command still owns the queue head.
			if err := turns.Cancel(ctx, key, cmd.MessageID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
				t.Errorf("late stop: %v", err)
			}
		case 3: // Lose the lease after the close transaction, before Finish.
			view, err := turns.Inspect(ctx, key)
			if err != nil || view.Cancel == nil || view.Cancel.CommandID != "" ||
				view.Cancel.TargetScope != store.ScopeClient || view.Cancel.TargetMessageID != cmd.MessageID {
				t.Errorf("unexpected cancel binding on late stop: %+v, %v", view.Cancel, err)
			}
			deleteSessionLease(ctx, t, client, turns, key)
		}
	}
	model := &hookedModelResolver{
		profile: defaultTestProfile(),
		onCall: func(_ context.Context, call int, _ llm.StreamRequest, _ func(llm.StreamEvent) error) (llm.StreamResult, error) {
			t.Errorf("unexpected model stream during local Compact: call=%d", call)
			return llm.StreamResult{}, &llm.ProtocolError{StatusCode: http.StatusBadRequest}
		},
	}
	runRunnerToCompletion(t, tx, st, model, turns, key)
	events, receipt := readAllStreamEvents(t, turns, key, cmd.MessageID)
	if model.streams != 0 || tx.attempts.Load() != 4 || len(events) != 0 || receipt == nil || *receipt != (store.TurnResult{}) {
		t.Fatalf("recovered compact: streams=%d transactions=%d events=%v receipt=%+v", model.streams, tx.attempts.Load(), events, receipt)
	}
	checkRecoveryHead(t, pools.Worker, st, key, 2, 3, false)
	assertNoRunnerFailure(t, pools.Worker, st, key, "committed compact")
	if err := pools.Worker.WithinTenantRead(ctx, key.TenantID, func(rCtx context.Context, r db.Reader) error {
		group, err := st.GetCommitExact(rCtx, r, store.GetCommitExactParams{TenantID: key.TenantID, SessionID: key.SessionID, CommitIndex: 3})
		if err != nil {
			return err
		}
		if len(group) != 2 || group[0].SourceEventID != domain.ControlSourceID(cmd.MessageID) || group[1].CommitType != domain.CommitTypeCompletedSuccess {
			return errors.New("missing committed local compact group")
		}
		if point, ok := group[0].Payload.(domain.CompactionHandoffPayload); !ok || point.Prefix == nil || point.Summary != "" {
			t.Errorf("unexpected committed local handoff: %+v", group[0].Payload)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerReplaysStandaloneCompactRejection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedPriorTurnWithResumingUserRequest(t, pools.App, pools.Worker, st, key, "prior")
	model := &hookedModelResolver{
		profile: defaultTestProfile(),
		onCall: func(_ context.Context, call int, _ llm.StreamRequest, _ func(llm.StreamEvent) error) (llm.StreamResult, error) {
			t.Errorf("unexpected model stream during local Compact: call=%d", call)
			return llm.StreamResult{}, &llm.ProtocolError{StatusCode: http.StatusBadRequest}
		},
	}
	// Run one real local Compact so the second Compact genuinely rejects with no new history.
	if queued, err := turns.AdmitControl(ctx, key, "", store.TurnControl{
		MessageID: "compact-seed", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"compact","resume":false}}`,
	}); err != nil || !queued {
		t.Fatalf("admit seed compact: queued=%t err=%v", queued, err)
	}
	runRunnerToCompletion(t, pools.Worker, st, model, turns, key)
	cmd := store.TurnControl{MessageID: "compact", ExpectedTurnClock: 2, Payload: `{"command":{"kind":"compact","resume":false}}`}
	if queued, err := turns.AdmitControl(ctx, key, "", cmd); err != nil || !queued {
		t.Fatalf("admit compact: queued=%t err=%v", queued, err)
	}
	// Lose the lease after the rejection and close commit, before Redis Finish.
	tx := &runnerTxProbe{TenantTransactor: pools.Worker}
	tx.onAfterTx = func() {
		if tx.attempts.Load() == 2 {
			deleteSessionLease(ctx, t, client, turns, key)
		}
	}
	runRunnerToCompletion(t, tx, st, model, turns, key)
	events, receipt := readAllStreamEvents(t, turns, key, cmd.MessageID)
	if model.streams != 0 || tx.attempts.Load() != 3 || len(events) != 0 || receipt == nil || receipt.Code != public.CodeInvalidInput {
		t.Fatalf("replayed rejection: streams=%d transactions=%d events=%v receipt=%+v", model.streams, tx.attempts.Load(), events, receipt)
	}
	checkRecoveryHead(t, pools.Worker, st, key, 3, 6, false)
	assertNoRunnerFailure(t, pools.Worker, st, key, "standalone compact")
	if err := pools.Worker.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		record, found, err := st.FindInput(ctx, r, key.TenantID, key.SessionID, domain.ControlSourceID(cmd.MessageID))
		if err != nil {
			return err
		}
		if !found || record == nil || record.CommitIndex != 6 {
			return errors.New("missing compact decision")
		}
		if diag, ok := record.Payload.(domain.DiagnosticLogPayload); !ok || diag.Code != receipt.Code {
			t.Errorf("unexpected compact decision: %+v", record)
		}
		cp, foundCP, err := st.GetLatestCommitByType(ctx, r, store.GetLatestCommitByTypeParams{
			TenantID: key.TenantID, SessionID: key.SessionID, CommitType: domain.CommitTypeCompactionPoint,
		})
		if err != nil || !foundCP || cp.CommitIndex != 5 {
			t.Errorf("unexpected compaction checkpoint after rejection: found=%t cp=%+v err=%v", foundCP, cp, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerDispatchCheckFailureHandoff(t *testing.T) {
	t.Parallel()
	t.Run("VerifyDispatch", func(t *testing.T) { testDispatchCheckHandoff(t, false) })
	t.Run("CompactVerifyRunning", func(t *testing.T) { testDispatchCheckHandoff(t, true) })
}

func testDispatchCheckHandoff(t *testing.T, compact bool) {
	t.Helper()
	_, pools, st := openTestEnv(t)
	direct, proxied, proxy := runnerFaultStores(t)
	ctx := t.Context()
	var key store.TurnKey
	profile := defaultTestProfile()
	if compact {
		key = store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
		settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}
		seedEnabledProvider(t, pools.App, st, key.TenantID, settings.ProviderID, llm.ProtocolResponses, "gpt-test", `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
		seedSessionCommits(t, pools.Worker, st, key, false,
			[]store.CommitInput{{Payload: settings}, {SourceEventID: "prior", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "older question"}}}}},
			[]store.CommitInput{
				{Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "older answer"}}}},
				{Payload: domain.CompletedSuccessPayload{}},
			},
		)
		if _, err := direct.AdmitControl(ctx, key, "", store.TurnControl{
			MessageID: "first", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"compact","resume":false}}`,
		}); err != nil {
			t.Fatal(err)
		}
		profile.Compaction = llm.CompactionStrategy{Mode: llm.CompactionStrategyAuto}
	} else {
		key = admitRunnerInput(t, direct, "first")
	}
	stateKey, err := direct.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	tx := &runnerTxProbe{TenantTransactor: pools.Worker}
	models := &hookedModelResolver{
		profile: profile,
		onBind: func(call int) error {
			if call != 0 {
				return nil
			}
			// Binding follows the step-level check. VerifyRunning guards the local
			// checkpoint transaction; VerifyDispatch also checks the live queue version.
			if compact {
				proxy.ArmTargetEval(stateKey, 8, "")
				return nil
			}
			snap, inspectErr := direct.Inspect(ctx, key)
			if inspectErr != nil {
				return inspectErr
			}
			proxy.ArmTargetEval(stateKey, 9, strconv.FormatInt(snap.Version, 10))
			return nil
		},
		onCall: func(_ context.Context, call int, _ llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
			if compact {
				t.Errorf("unexpected model stream during local Compact: call=%d", call)
				return llm.StreamResult{}, &llm.ProtocolError{StatusCode: http.StatusBadRequest}
			}
			if onEvent != nil {
				_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "ok"}})
			}
			return llm.StreamResult{Model: profile.Model.ID, FinishReason: llm.FinishReasonStop}, nil
		},
	}
	const pendingClock, pendingHead = 2, 2
	runRunnerDispatch(t, tx, st, models, proxied, direct, key, func() {
		// The opening transaction is the only write allowed before takeover.
		if proxy.injected.Load() != 1 || models.streams != 0 || tx.attempts.Load() != 1 {
			t.Fatalf("before retry: injected=%d streams=%d write transactions=%d, want 1, 0, 1", proxy.injected.Load(), models.streams, tx.attempts.Load())
		}
		view, inspectErr := direct.Inspect(t.Context(), key)
		if inspectErr != nil || view.Running {
			t.Fatalf("lease not released at handoff: %+v, %v", view, inspectErr)
		}
		if compact {
			if view.MessageID != "" || len(view.Pending) != 1 || view.Pending[0].MessageID != "first" {
				t.Fatalf("lost pending Compact: %+v", view)
			}
			checkRecoveryHead(t, pools.Worker, st, key, pendingClock, pendingHead, true)
		} else {
			if view.MessageID != "first" || len(view.Pending) != 0 {
				t.Fatalf("lost acknowledged input: %+v", view)
			}
			checkRecoveryHead(t, pools.Worker, st, key, 1, 1, true)
		}
		if page, readErr := direct.Read(t.Context(), key, "first", ""); readErr != nil || page.Result != nil || len(page.Frames) != 0 {
			t.Fatalf("unsent request published output: %+v, %v", page, readErr)
		}
		assertNoRunnerFailure(t, pools.Worker, st, key, "before retry")
	})
	events, result := readAllStreamEvents(t, direct, key, "first")
	wantStreams := 1
	if compact {
		wantStreams = 0
	}
	if models.streams != wantStreams || result == nil || result.Code != "" {
		t.Fatalf("after retry: streams=%d want=%d result=%+v events=%+v", models.streams, wantStreams, result, events)
	}
	assertNoRunnerFailure(t, pools.Worker, st, key, "after retry")
	if !compact {
		if len(events) != 1 || events[0].RequestIndex != 1 {
			t.Fatalf("expected only the first committed request: %+v", events)
		}
		if _, ok := events[0].Content.(op.RequestCommitted); !ok {
			t.Fatalf("expected RequestCommitted, got %T", events[0].Content)
		}
		return
	}
	// A new owner opens a new fence and commits exactly one local checkpoint.
	checkRecoveryHead(t, pools.Worker, st, key, pendingClock+1, pendingHead+1, false)
	if err := pools.Worker.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		cp, found, err := st.GetLatestCommitByType(ctx, r, store.GetLatestCommitByTypeParams{
			TenantID: key.TenantID, SessionID: key.SessionID, CommitType: domain.CommitTypeCompactionPoint,
		})
		if err != nil {
			return err
		}
		if !found || cp.CommitIndex != pendingHead+1 {
			return errors.New("missing or duplicated CompactionPoint after handoff")
		}
		if hp, ok := cp.Payload.(domain.CompactionHandoffPayload); !ok || hp.Prefix == nil || hp.Summary != "" {
			t.Errorf("unexpected local compaction payload: %+v", cp.Payload)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerPreDispatchVerificationYieldErrorHandoffAndStopPrecedence(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	ctx := t.Context()

	// Check precedence on real Redis, including a cancellation with a stale version.
	kVD := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	_, _ = turns.AdmitControl(ctx, kVD, "", store.TurnControl{MessageID: "vd-owner", Payload: `{"text":"hi"}`})
	lVD, _, _ := turns.Acquire(ctx, kVD)
	if _, err := turns.AckAndInspect(ctx, lVD, runnerClientEntry(t, turns, lVD, "vd-owner"), -1); err != nil {
		t.Fatal(err)
	}
	snapVD, _ := turns.Inspect(ctx, kVD)
	if st1, err := turns.VerifyDispatch(ctx, lVD, snapVD.Version); err != nil || st1 != store.DispatchReady {
		t.Fatalf("VerifyDispatch ready = (%d, %v), want DispatchReady", st1, err)
	}
	_, _ = turns.AdmitControl(ctx, kVD, "vd-owner", store.TurnControl{MessageID: "vd-late", ExpectedTurnClock: 1, Payload: `{"text":"late"}`})
	if st2, err := turns.VerifyDispatch(ctx, lVD, snapVD.Version); err != nil || st2 != store.DispatchControlsChanged {
		t.Fatalf("VerifyDispatch changed = (%d, %v), want DispatchControlsChanged", st2, err)
	}
	_ = turns.Cancel(ctx, kVD, "vd-owner", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled})
	if st3, err := turns.VerifyDispatch(ctx, lVD, snapVD.Version); err != nil || st3 != store.DispatchCancelling {
		t.Fatalf("VerifyDispatch cancelling = (%d, %v), want DispatchCancelling", st3, err)
	}
	deleteSessionLease(ctx, t, client, turns, kVD)
	if st4, err := turns.VerifyDispatch(ctx, lVD, snapVD.Version); err != nil || st4 != store.DispatchLeaseLost {
		t.Fatalf("VerifyDispatch lost = (%d, %v), want DispatchLeaseLost", st4, err)
	}

	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test",
	}

	// A control arriving after the step-level check must supersede the bound request.
	kYield := admitRunnerInput(t, turns, "y1")
	yieldTx := &runnerTxProbe{TenantTransactor: pools.Worker}
	yieldModels := &hookedModelResolver{
		profile: defaultTestProfile(),
		onBind: func(call int) error {
			if call != 0 {
				return nil
			}
			_, err := turns.AdmitControl(ctx, kYield, "y1", store.TurnControl{
				MessageID: "y2-steer", ExpectedTurnClock: 1, Payload: `{"text":"urgent steer","predecessor":"y1"}`,
			})
			return err
		},
		onCall: func(_ context.Context, _ int, req llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
			if got := yieldTx.attempts.Load(); got != 2 {
				t.Errorf("write transactions before Stream = %d, want only opening and steer", got)
			}
			sawSteer := false
			for _, it := range req.Input {
				if msg, ok := it.(llm.MessageItem); ok && msg.Text == "urgent steer" {
					sawSteer = true
				}
			}
			if !sawSteer {
				t.Errorf("model.Stream invoked without yielded steer in input: %+v", req.Input)
			}
			_ = onEvent(llm.TextDeltaEvent{OutputIndex: 0, Text: "ok"})
			_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "ok"}})
			return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, nil
		},
	}
	runRunnerDispatch(t, yieldTx, st, yieldModels, turns, turns, kYield, nil)
	if yieldModels.binds != 2 || yieldModels.streams != 1 {
		t.Fatalf("yield: binds=%d streams=%d, want 2, 1", yieldModels.binds, yieldModels.streams)
	}
	checkRecoveryHead(t, pools.Worker, st, kYield, 1, 3, false)
	eventsY, resY := readAllStreamEvents(t, turns, kYield, "y1")
	if resY == nil || resY.Code != "" {
		t.Fatalf("yielded turn failed: %+v", resY)
	}
	committedIndices := make([]int32, 0, 1)
	for _, ev := range eventsY {
		if _, ok := ev.Content.(op.RequestCommitted); ok {
			committedIndices = append(committedIndices, ev.RequestIndex)
		}
	}
	if !slices.Equal(committedIndices, []int32{1}) {
		t.Fatalf("yielded turn RequestCommitted indices = %v, want exactly [1]", committedIndices)
	}
	assertNoRunnerFailure(t, pools.Worker, st, kYield, "dispatch yield")

	// A control received during HTTP 429 backoff must precede the retry.
	tenant429, actor429, conv429 := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	sid429, _ := turncontrol.SessionID(tenant429, actor429, conv429.String())
	k429 := store.TurnKey{TenantID: tenant429, SessionID: sid429}
	in429, _ := json.Marshal(turncontrol.Input{Actor: actor429, Conversation: conv429, Text: "first", Settings: &settings})
	_, _ = turns.AdmitControl(ctx, k429, "", store.TurnControl{MessageID: "r429-1", Payload: string(in429)})

	models429 := &hookedModelResolver{
		profile: defaultTestProfile(),
		onCall: func(_ context.Context, call int, req llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
			if call == 0 {
				_, _ = turns.AdmitControl(ctx, k429, "r429-1", store.TurnControl{
					MessageID: "r429-steer", ExpectedTurnClock: 1, Payload: `{"text":"steer during 429","predecessor":"r429-1"}`,
				})
				return llm.StreamResult{}, &llm.ProtocolError{StatusCode: http.StatusTooManyRequests, Retryable: true, Message: "rate limited"}
			}
			sawSteer := false
			for _, it := range req.Input {
				if msg, ok := it.(llm.MessageItem); ok && msg.Text == "steer during 429" {
					sawSteer = true
				}
			}
			if !sawSteer {
				t.Errorf("429 retry dispatched without yielded steer: %+v", req.Input)
			}
			_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "recovered"}})
			return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, nil
		},
	}
	runRunnerToCompletion(t, pools.Worker, st, models429, turns, k429)
	if models429.streams != 2 {
		t.Fatalf("429 yield streams = %d, want 2", models429.streams)
	}
	assertNoRunnerFailure(t, pools.Worker, st, k429, "429_retry_yield")

	// A rejected continuation must not replay ahead of a new control.
	tenantCont, actorCont, convCont := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	sidCont, _ := turncontrol.SessionID(tenantCont, actorCont, convCont.String())
	kCont := store.TurnKey{TenantID: tenantCont, SessionID: sidCont}
	gemCfg := llm.GeminiInteractionsConfig{BaseURL: "https://example.invalid", DefaultModel: "gemini-test"}
	gemSettings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolGeminiInteractions, Model: "gemini-test",
	}
	seedEnabledProvider(t, pools.App, st, kCont.TenantID, gemSettings.ProviderID, llm.ProtocolGeminiInteractions, "gemini-test", `{"base_url":"https://example.invalid","default_model":"gemini-test"}`)
	contProfile := llm.ModelProfile{
		Protocol:       llm.ProtocolGeminiInteractions,
		Stateful:       true,
		EndpointDigest: "2222222222222222222222222222222222222222222222222222222222222222",
		Model:          llm.ModelSpec{ID: "gemini-test", ContextWindow: new(int64(256000))},
		Capabilities:   llm.CapabilitiesFor(gemCfg),
		Compaction:     llm.CompactionStrategy{Mode: llm.CompactionStrategyDisabled},
	}
	inCont1, _ := json.Marshal(turncontrol.Input{Actor: actorCont, Conversation: convCont, Text: "first", Settings: &gemSettings})
	_, _ = turns.AdmitControl(ctx, kCont, "", store.TurnControl{MessageID: "cont-m1", Payload: string(inCont1)})
	modelsCont := &hookedModelResolver{
		profile: contProfile,
		onCall: func(_ context.Context, call int, req llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
			switch call {
			case 0:
				_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "reply 1"}})
				return llm.StreamResult{Model: "gemini-test", ContinuationID: "cont-expired-1", FinishReason: llm.FinishReasonStop}, nil
			case 1:
				if req.ContinuationID != "cont-expired-1" {
					t.Errorf("call 1 ContinuationID = %q, want cont-expired-1", req.ContinuationID)
				}
				_, _ = turns.AdmitControl(ctx, kCont, "cont-m2", store.TurnControl{
					MessageID: "cont-steer", ExpectedTurnClock: 2, Payload: `{"text":"steer during replay","predecessor":"cont-m2"}`,
				})
				return llm.StreamResult{}, &llm.ProtocolError{StatusCode: http.StatusBadRequest, ContinuationExpired: true, Message: "expired"}
			default:
				sawSteer := false
				for _, it := range req.Input {
					if msg, ok := it.(llm.MessageItem); ok && msg.Text == "steer during replay" {
						sawSteer = true
					}
				}
				if !sawSteer {
					t.Errorf("continuation replay dispatched without yielded steer: %+v", req.Input)
				}
				_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "replayed"}})
				return llm.StreamResult{Model: "gemini-test", FinishReason: llm.FinishReasonStop}, nil
			}
		},
	}
	runRunnerToCompletion(t, pools.Worker, st, modelsCont, turns, kCont)
	_, _ = turns.AdmitControl(ctx, kCont, "", store.TurnControl{MessageID: "cont-m2", ExpectedTurnClock: 1, Payload: `{"text":"second"}`})
	runRunnerToCompletion(t, pools.Worker, st, modelsCont, turns, kCont)
	if modelsCont.streams != 3 {
		t.Fatalf("continuation replay yield streams = %d, want 3", modelsCont.streams)
	}
	assertNoRunnerFailure(t, pools.Worker, st, kCont, "continuation_replay_yield")

	// Inference after automatic compaction must include controls received when the overflow rejected.
	kCompact := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedEnabledProvider(t, pools.App, st, kCompact.TenantID, settings.ProviderID, llm.ProtocolResponses, "gpt-test", `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
	// Make the closed exchange strictly larger than the replacement guidance while staying inside the window.
	olderUser := strings.Repeat("older history turn one ", 200)
	olderAnswer := strings.Repeat("older answer ", 200)
	seedSessionCommits(t, pools.Worker, st, kCompact, false,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "cmp-m1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: olderUser}}}}},
		[]store.CommitInput{
			{Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: olderAnswer}}}},
			{Payload: domain.CompletedSuccessPayload{}},
		},
	)
	_, _ = turns.AdmitControl(ctx, kCompact, "", store.TurnControl{MessageID: "cmp-m2", ExpectedTurnClock: 1, Payload: `{"text":"trigger auto compact"}`})
	compactProfile := defaultTestProfile()
	compactProfile.Compaction = llm.CompactionStrategy{Mode: llm.CompactionStrategyAuto}
	modelsCompact := &hookedModelResolver{
		profile: compactProfile,
		onCall: func(_ context.Context, call int, req llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
			if call == 0 {
				if _, admErr := turns.AdmitControl(ctx, kCompact, "cmp-m2", store.TurnControl{
					MessageID: "cmp-steer", ExpectedTurnClock: 2, Payload: `{"text":"steer during compact","predecessor":"cmp-m2"}`,
				}); admErr != nil {
					t.Errorf("admit steer during overflow: %v", admErr)
				}
				return llm.StreamResult{}, &llm.ProtocolError{StatusCode: http.StatusBadRequest, ContextWindowExceeded: true, Message: "too long"}
			}
			sawSteer := false
			for _, it := range req.Input {
				if msg, ok := it.(llm.MessageItem); ok && msg.Text == "steer during compact" {
					sawSteer = true
				}
			}
			if !sawSteer {
				t.Errorf("post-auto-compact inference dispatched without yielded steer: %+v", req.Input)
			}
			_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "after compact"}})
			return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, nil
		},
	}
	runRunnerToCompletion(t, pools.Worker, st, modelsCompact, turns, kCompact)
	if modelsCompact.streams != 2 {
		t.Fatalf("auto-compact yield streams = %d, want 2", modelsCompact.streams)
	}
	assertNoRunnerFailure(t, pools.Worker, st, kCompact, "auto_compact_yield")
	if err := pools.Worker.WithinTenantRead(ctx, kCompact.TenantID, func(rCtx context.Context, r db.Reader) error {
		cp, found, err := st.GetLatestCommitByType(rCtx, r, store.GetLatestCommitByTypeParams{
			TenantID: kCompact.TenantID, SessionID: kCompact.SessionID, CommitType: domain.CommitTypeCompactionPoint,
		})
		if err != nil {
			return err
		}
		if !found {
			return errors.New("missing auto-compact CompactionPoint")
		}
		if hp, ok := cp.Payload.(domain.CompactionHandoffPayload); !ok || hp.Prefix == nil || hp.Summary != "" {
			t.Errorf("unexpected auto-compact payload: %+v", cp.Payload)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Stop wins both alone and when the control version changed during binding.
	for _, tc := range []struct {
		name  string
		steer bool
	}{{"Stop", false}, {"SteerThenStop", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			key := admitRunnerInput(t, turns, "stop-owner")
			models := &hookedModelResolver{profile: defaultTestProfile(), onBind: func(call int) error {
				if call != 0 {
					return nil
				}
				if tc.steer {
					if _, err := turns.AdmitControl(ctx, key, "stop-owner", store.TurnControl{
						MessageID: "late", ExpectedTurnClock: 1, Payload: `{"text":"late","predecessor":"stop-owner"}`,
					}); err != nil {
						return err
					}
				}
				return turns.Cancel(ctx, key, "stop-owner", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled})
			}}
			runRunnerToCompletion(t, pools.Worker, st, models, turns, key)
			events, result := readAllStreamEvents(t, turns, key, "stop-owner")
			if models.binds != 1 || models.streams != 0 || len(events) != 0 || result == nil || result.Code != apperr.CodeRPCCanceled {
				t.Fatalf("stop before dispatch: binds=%d streams=%d events=%+v result=%+v", models.binds, models.streams, events, result)
			}
		})
	}
}

func countMatchingCommits(
	t *testing.T,
	pool db.TenantTransactor,
	st *store.Store,
	key store.TurnKey,
	commitType domain.CommitType,
	match func(domain.CommitRecord) bool,
) int {
	t.Helper()
	var n int
	if err := pool.WithinTenantRead(t.Context(), key.TenantID, func(rCtx context.Context, r db.Reader) error {
		page := store.ListCommitsRangeParams{
			TenantID: key.TenantID, SessionID: key.SessionID, GroupLimit: 32,
			Range: store.CommitRange{CommitTypes: []domain.CommitType{commitType}},
		}
		for {
			recs, next, err := st.ListCommitPage(rCtx, r, page)
			if err != nil {
				return err
			}
			for _, rec := range recs {
				if match(rec) {
					n++
				}
			}
			if next == nil {
				return nil
			}
			page.Range = *next
		}
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRunnerNoDouble429BackoffOnTakeoverAndProgressYield(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	rateLimit := func() *llm.ProtocolError {
		return &llm.ProtocolError{StatusCode: http.StatusTooManyRequests, Retryable: true, Message: "rate limited"}
	}
	assertSingleBackoff := func(t *testing.T, key store.TurnKey, msgID string, models *hookedModelResolver) {
		t.Helper()
		_, res := readAllStreamEvents(t, turns, key, msgID)
		retryLogs := countMatchingCommits(t, pools.Worker, st, key, domain.CommitTypeLogOther, func(rec domain.CommitRecord) bool {
			p, ok := rec.Payload.(domain.RetryLogPayload)
			return ok && p.RecoveryScope == ""
		})
		if models.streams != 7 || retryLogs != 6 || res == nil || res.Code == "" {
			t.Fatalf("repeated 429 backoff: streams=%d retryLogs=%d res=%+v", models.streams, retryLogs, res)
		}
	}
	retryModel := func(onBind func(int) error, onFirst func(context.Context)) *hookedModelResolver {
		return &hookedModelResolver{
			profile: defaultTestProfile(),
			onBind:  onBind,
			onCall: func(ctx context.Context, call int, _ llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
				if call == 0 && onFirst != nil {
					onFirst(ctx)
				}
				if call <= 6 {
					return llm.StreamResult{}, rateLimit()
				}
				_ = emit(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "unexpected retry"}})
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, nil
			},
		}
	}

	t.Run("takeover_resuming", func(t *testing.T) {
		settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}
		reqLog := domain.ProviderRequestLogPayload{ProviderID: settings.ProviderID, Protocol: settings.Protocol, Model: settings.Model}
		key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
		seedEnabledProvider(t, pools.App, st, key.TenantID, settings.ProviderID, llm.ProtocolResponses, "gpt-test", `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
		seedSessionCommits(t, pools.Worker, st, key, true,
			[]store.CommitInput{{Payload: settings}, {SourceEventID: "owner", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "go"}}}}},
			[]store.CommitInput{
				{Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "prior"}}}},
				{Payload: domain.CompletedSuccessPayload{}},
				{Payload: reqLog},
			},
			[]store.CommitInput{{Payload: domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}}},
		)
		lease := wdAcquireAndAck(t, turns, key, store.TurnControl{MessageID: "owner", Payload: `{"text":"go"}`})
		if _, err := turns.Relinquish(t.Context(), lease, true); err != nil {
			t.Fatal(err)
		}
		crashed := false
		models := retryModel(func(bindIdx int) error {
			if bindIdx == 1 && !crashed {
				crashed = true
				deleteSessionLease(t.Context(), t, client, turns, key)
				return store.ErrTurnLeaseLost
			}
			return nil
		}, nil)
		runRunnerToCompletion(t, pools.Worker, st, models, turns, key, runner.WithRetryDelay(func(context.Context, time.Duration) error { return nil }))
		if !crashed {
			t.Fatal("expected simulated crash on retry bind")
		}
		assertSingleBackoff(t, key, "owner", models)
	})

	t.Run("progress_yield", func(t *testing.T) {
		settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}
		key := admitRunnerInputWith(t, turns, "p429-1", "first", settings)
		models := retryModel(nil, func(ctx context.Context) {
			if _, admErr := turns.AdmitControl(ctx, key, "p429-1", store.TurnControl{
				MessageID: "p429-note", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"progress","text":"still working"}}`,
			}); admErr != nil {
				t.Errorf("admit progress note: %v", admErr)
			}
		})
		runRunnerToCompletion(t, pools.Worker, st, models, turns, key, runner.WithRetryDelay(func(context.Context, time.Duration) error { return nil }))
		var sawNote bool
		if err := pools.Worker.WithinTenantRead(t.Context(), key.TenantID, func(rCtx context.Context, r db.Reader) error {
			var readErr error
			_, sawNote, readErr = st.FindInput(rCtx, r, key.TenantID, key.SessionID, domain.ProgressSourceID("p429-note"))
			return readErr
		}); err != nil {
			t.Fatal(err)
		}
		if !sawNote {
			t.Fatal("expected queued progress note commit before retry")
		}
		assertSingleBackoff(t, key, "p429-1", models)
	})
}

func TestRunnerExceedsLegacyRequestAndToolLimits(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))

	const (
		toolSteps    = 9
		toolsPerStep = 4
		wantRequests = toolSteps + 1            // 10 > legacy defaultMaxRequests (8)
		wantTools    = toolSteps * toolsPerStep // 36 > legacy defaultMaxCalls (32)
	)
	key := admitRunnerInput(t, turns, "long-turn")
	models := &hookedModelResolver{
		profile: defaultTestProfile(),
		onCall: func(_ context.Context, call int, _ llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
			if call < toolSteps {
				for j := range toolsPerStep {
					stepStr := strconv.Itoa(call + 1)
					toolStr := strconv.Itoa(j + 1)
					callID := "step-" + stepStr + "-tool-" + toolStr
					args := `{"cmd":"step-` + stepStr + `-` + toolStr + `"}`
					_ = onEvent(llm.OutputItemEvent{Item: llm.ToolCallItem{
						CallID: callID, Name: "spawn_terminal", Arguments: jsontext.Value(args),
					}})
				}
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonToolCalls}, nil
			}
			_ = onEvent(llm.TextDeltaEvent{OutputIndex: 0, Text: "completed 10 requests and 36 tools"})
			_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "completed 10 requests and 36 tools"}})
			return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, nil
		},
	}

	runRunnerToCompletion(t, pools.Worker, st, models, turns, key)
	if models.streams != wantRequests {
		t.Fatalf("models.streams = %d, want %d", models.streams, wantRequests)
	}
	events, res := readAllStreamEvents(t, turns, key, "long-turn")
	if res == nil || res.Code != "" {
		t.Fatalf("long turn result = %+v, want empty Code", res)
	}
	var reqIndices []int32
	settledTools := 0
	for _, ev := range events {
		if ev.RequestIndex <= 0 {
			t.Fatalf("non-positive RequestIndex in event %+v", ev)
		}
		if _, ok := ev.Content.(op.RequestCommitted); ok {
			reqIndices = append(reqIndices, ev.RequestIndex)
		}
		if tc, ok := ev.Content.(op.Tool); ok && tc.ResultJSON != "" {
			settledTools++
		}
	}
	wantIndices := make([]int32, wantRequests)
	for i := range wantIndices {
		wantIndices[i] = int32(i + 1)
	}
	if !slices.Equal(reqIndices, wantIndices) {
		t.Fatalf("RequestCommitted indices = %v, want %v", reqIndices, wantIndices)
	}
	if settledTools != wantTools {
		t.Fatalf("settled tool frames = %d, want %d", settledTools, wantTools)
	}
	assertNoRunnerFailure(t, pools.Worker, st, key, "long_turn_no_limits")
}

func twoToolThenStopModel(calls [2]llm.ToolCallItem, finalText string) *hookedModelResolver {
	return &hookedModelResolver{
		profile: defaultTestProfile(),
		onCall: func(_ context.Context, call int, _ llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
			if call == 0 {
				_ = onEvent(llm.OutputItemEvent{Item: calls[0]})
				_ = onEvent(llm.OutputItemEvent{Item: calls[1]})
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonToolCalls}, nil
			}
			_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: finalText}})
			return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, nil
		},
	}
}

func TestRunnerTransientInfraErrorsHandoffInsteadOfFailingTurn(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)

	t.Run("BatchToolSettlementPGFault", func(t *testing.T) {
		t.Parallel()
		turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
		key := admitRunnerInput(t, turns, "batch-pg-fault")
		// Attempt 1: createFirstTurn; Attempt 2: commitOutput (2 tools); Attempt 3: CompleteToolCalls in settleToolBatch.
		tx := &runnerTxProbe{TenantTransactor: pools.Worker}
		tx.beforeTx = func() error {
			if tx.attempts.Load() == 3 {
				return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "transient pg error")
			}
			return nil
		}
		models := twoToolThenStopModel([2]llm.ToolCallItem{
			{CallID: "t1", Name: "spawn_terminal", Arguments: jsontext.Value(`{"cmd":"a"}`)},
			{CallID: "t2", Name: "spawn_terminal", Arguments: jsontext.Value(`{"cmd":"b"}`)},
		}, "recovered after batch fault")
		runRunnerToCompletion(t, tx, st, models, turns, key)
		_, res := readAllStreamEvents(t, turns, key, "batch-pg-fault")
		if res == nil || res.Code != "" {
			t.Fatalf("BatchToolSettlementPGFault result = %+v, want empty Code", res)
		}
		assertNoRunnerFailure(t, pools.Worker, st, key, "batch_pg_fault")
	})

	t.Run("StreamAppendPostCommitRedisFault", func(t *testing.T) {
		t.Parallel()
		direct, proxied, proxy := runnerFaultStores(t)
		key := admitRunnerInput(t, direct, "post-commit-emit-fault")
		// Inject a single Redis fault on AppendBatch when writing the RequestCommitted frame for call 0.
		proxy.mu.Lock()
		proxy.onRejection = func(_, argv []string) bool {
			return len(argv) >= 3 && argv[1] == "post-commit-emit-fault" && strings.Contains(argv[2], `"commit"`)
		}
		proxy.mu.Unlock()
		models := &hookedModelResolver{
			profile: defaultTestProfile(),
			onCall: func(_ context.Context, call int, _ llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
				if call == 0 {
					_ = onEvent(llm.OutputItemEvent{Item: llm.ToolCallItem{CallID: "t1", Name: "spawn_terminal", Arguments: jsontext.Value(`{"cmd":"a"}`)}})
					return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonToolCalls}, nil
				}
				_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "recovered after emit fault"}})
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, nil
			},
		}
		runRunnerDispatch(t, pools.Worker, st, models, proxied, direct, key, func() {
			assertNoRunnerFailure(t, pools.Worker, st, key, "post_commit_emit_before_takeover")
		})
		events, res := readAllStreamEvents(t, direct, key, "post-commit-emit-fault")
		if res == nil || res.Code != "" || models.streams != 2 {
			t.Fatalf("StreamAppendPostCommitRedisFault: res=%+v streams=%d events=%+v", res, models.streams, events)
		}
		var committed []int32
		for _, ev := range events {
			if _, ok := ev.Content.(op.RequestCommitted); ok {
				committed = append(committed, ev.RequestIndex)
			}
		}
		if !slices.Equal(committed, []int32{2}) {
			t.Fatalf("post-commit emit fault RequestCommitted = %v, want [2]", committed)
		}
		assertNoRunnerFailure(t, pools.Worker, st, key, "post_commit_emit_after_takeover")
	})

	t.Run("StreamAppendMidStreamRedisFault", func(t *testing.T) {
		t.Parallel()
		direct, proxied, proxy := runnerFaultStores(t)
		key := admitRunnerInput(t, direct, "mid-stream-emit-fault")
		// Inject a single Redis fault on AppendBatch when writing the first TextDelta frame.
		proxy.mu.Lock()
		proxy.onRejection = func(_, argv []string) bool {
			return len(argv) >= 3 && argv[1] == "mid-stream-emit-fault" && strings.Contains(argv[2], `"text"`)
		}
		proxy.mu.Unlock()
		models := &hookedModelResolver{
			profile: defaultTestProfile(),
			onCall: func(_ context.Context, _ int, _ llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
				if err := onEvent(llm.TextDeltaEvent{OutputIndex: 0, Text: "hello"}); err != nil {
					return llm.StreamResult{}, &domain.ConsumerError{Err: err}
				}
				_ = onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "hello"}})
				return llm.StreamResult{Model: "gpt-test", FinishReason: llm.FinishReasonStop}, nil
			},
		}
		runRunnerDispatch(t, pools.Worker, st, models, proxied, direct, key, func() {
			assertNoRunnerFailure(t, pools.Worker, st, key, "mid_stream_emit_before_takeover")
		})
		_, res := readAllStreamEvents(t, direct, key, "mid-stream-emit-fault")
		if res == nil || res.Code != "" || models.streams != 2 {
			t.Fatalf("StreamAppendMidStreamRedisFault: res=%+v streams=%d", res, models.streams)
		}
		assertNoRunnerFailure(t, pools.Worker, st, key, "mid_stream_emit_after_takeover")
	})
}
