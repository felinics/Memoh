package integration_test

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/redis/rueidis"
	"go.opentelemetry.io/otel/attribute"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	kernelredis "github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type competingWatchdogStore struct {
	*store.TurnStore
	arrivals atomic.Int32
	ready    chan struct{}
}

type wdScriptedModel struct {
	mu      sync.Mutex
	profile llm.ModelProfile
	turns   []providerStubTurn
	calls   int
}

type wdBoundModel struct {
	owner   *wdScriptedModel
	profile llm.ModelProfile
}

type failAfterRealAdvanceStore struct {
	*store.TurnStore
	failKey store.TurnKey
}

type concurrentMutateOnKeysetScanStore struct {
	*store.TurnStore
	failClaimKeys map[store.TurnKey]bool
	onKeysetScan  func(ctx context.Context, call int) error
	calls         int
}

func (m *wdScriptedModel) BindModel(_ context.Context, _ uuid.UUID, _ llm.ProviderID, model string) (llm.BoundModel, error) {
	p := m.profile
	if model != "" {
		p.Model.ID = model
	}
	return &wdBoundModel{owner: m, profile: p}, nil
}

func (b *wdBoundModel) Profile() llm.ModelProfile { return b.profile }

func (b *wdBoundModel) Stream(_ context.Context, _ llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
	b.owner.mu.Lock()
	idx := b.owner.calls
	b.owner.calls++
	var turn providerStubTurn
	if idx < len(b.owner.turns) {
		turn = b.owner.turns[idx]
	} else {
		turn = providerStubTurn{
			events: []llm.StreamEvent{
				llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "done"}},
			},
			res: llm.StreamResult{Model: b.profile.Model.ID, FinishReason: llm.FinishReasonStop},
		}
	}
	b.owner.mu.Unlock()
	for _, ev := range turn.events {
		if onEvent != nil {
			if err := onEvent(ev); err != nil {
				return llm.StreamResult{}, err
			}
		}
	}
	return turn.res, turn.err
}

func defaultTestProfile() llm.ModelProfile {
	const model = "gpt-test"
	cfg := llm.ResponsesConfig{BaseURL: "https://example.invalid/v1", DefaultModel: model}
	return llm.ModelProfile{
		Protocol:       llm.ProtocolResponses,
		Stateful:       false,
		EndpointDigest: "1111111111111111111111111111111111111111111111111111111111111111",
		Model:          llm.ModelSpec{ID: model, ContextWindow: new(int64(256000))},
		Capabilities:   llm.CapabilitiesFor(cfg),
		Compaction:     llm.CompactionStrategy{Mode: llm.CompactionStrategyDisabled},
	}
}

func seedSessionCommits(
	t *testing.T,
	pool db.TenantTransactor,
	st *store.Store,
	key store.TurnKey,
	leaveOpen bool,
	groups ...[]store.CommitInput,
) {
	t.Helper()
	seedSessionCommitsContext(t.Context(), t, pool, st, key, leaveOpen, groups...)
}

func seedSessionCommitsContext(
	ctx context.Context,
	t *testing.T,
	pool db.TenantTransactor,
	st *store.Store,
	key store.TurnKey,
	leaveOpen bool,
	groups ...[]store.CommitInput,
) {
	t.Helper()
	if err := pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := st.CreateSession(txCtx, tx, store.CreateSessionParams{ID: key.SessionID, TenantID: key.TenantID}); err != nil {
			return err
		}
		cur, err := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: key.TenantID, SessionID: key.SessionID})
		if err != nil {
			return err
		}
		for _, grp := range groups {
			hasKeyed := false
			for _, c := range grp {
				if c.SourceEventID != "" {
					hasKeyed = true
					break
				}
			}
			commits := make([]store.CommitInput, len(grp))
			copy(commits, grp)
			if hasKeyed {
				for i := range commits {
					if commits[i].SourceEventID == "" {
						commits[i].SourceEventID = "seed:" + uuid.NewV7().String()
					}
				}
			}
			res, appendErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
				TenantID: key.TenantID, SessionID: key.SessionID, Fence: cur.Fence(),
				Commits: commits,
			})
			if appendErr != nil {
				return appendErr
			}
			cur.HeadCommitIndex = res.CommitIndex
			cur.MainTrackCommitIndex = res.CommitIndex
		}
		if !leaveOpen {
			if _, stopErr := st.StopTurn(txCtx, tx, store.StopTurnParams{TenantID: key.TenantID, SessionID: key.SessionID, Fence: cur.Fence()}); stopErr != nil {
				return stopErr
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seedSessionCommits: %v", err)
	}
}

func makeRecoveryEntryDueNow(ctx context.Context, t *testing.T, client *kernelredis.Client, turns *store.TurnStore, key store.TurnKey, score time.Time) {
	t.Helper()
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	recKey, err := turns.RecoveryKey(store.RecoveryBucketFor(key))
	if err != nil {
		t.Fatal(err)
	}
	member, err := store.EncodeRecoveryMember(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Do(ctx, raw.B().Zadd().Key(recKey).ScoreMember().ScoreMember(float64(score.UnixMilli()), member).Build()).Error(); err != nil {
		t.Fatalf("ZADD recovery due: %v", err)
	}
}

func recoveryScoreMillis(ctx context.Context, t *testing.T, client *kernelredis.Client, turns *store.TurnStore, key store.TurnKey) (int64, bool, error) {
	t.Helper()
	raw, err := client.Raw(ctx)
	if err != nil {
		return 0, false, err
	}
	recKey, err := turns.RecoveryKey(store.RecoveryBucketFor(key))
	if err != nil {
		return 0, false, err
	}
	member, err := store.EncodeRecoveryMember(key)
	if err != nil {
		return 0, false, err
	}
	score, err := raw.Do(ctx, raw.B().Zscore().Key(recKey).Member(member).Build()).AsFloat64()
	if err != nil {
		if rueidis.IsRedisNil(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	return int64(score), true, nil
}

func isInRecoveryIndex(ctx context.Context, t *testing.T, client *kernelredis.Client, turns *store.TurnStore, key store.TurnKey) bool {
	t.Helper()
	_, ok, err := recoveryScoreMillis(ctx, t, client, turns, key)
	if err != nil {
		t.Fatalf("ZSCORE recovery index: %v", err)
	}
	return ok
}

func deleteSessionLease(ctx context.Context, t *testing.T, client *kernelredis.Client, turns *store.TurnStore, key store.TurnKey) {
	t.Helper()
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base, err := turns.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Do(ctx, raw.B().Del().Key(base+":lease").Build()).Error(); err != nil {
		t.Fatalf("DEL lease: %v", err)
	}
}

func wdAcquireAndAck(t *testing.T, turns *store.TurnStore, key store.TurnKey, control store.TurnControl) store.TurnLease {
	t.Helper()
	return wdAcquireAndAckContext(t.Context(), t, turns, key, control)
}

func wdAcquireAndAckContext(ctx context.Context, t *testing.T, turns *store.TurnStore, key store.TurnKey, control store.TurnControl) store.TurnLease {
	t.Helper()
	if _, err := turns.AdmitControl(ctx, key, "", control); err != nil {
		t.Fatal(err)
	}
	lease, acquired, err := turns.Acquire(ctx, key)
	if err != nil || !acquired {
		t.Fatalf("acquire %s: acquired=%t err=%v", control.MessageID, acquired, err)
	}
	view, err := turns.Inspect(ctx, key)
	if err != nil || !view.Running || len(view.Pending) != 1 {
		t.Fatalf("inspect before ack: view=%+v err=%v", view, err)
	}
	entry := view.Pending[0]
	if entry.MessageID != control.MessageID || entry.Payload != control.Payload || entry.Corrupted ||
		(entry.Scope == store.ScopeSystem) != (control.Scope == store.ScopeSystem) ||
		entry.Index != 0 || entry.Version != view.Version || entry.Version <= 0 || entry.Raw == "" {
		t.Fatalf("unexpected admission: entry=%+v control=%+v version=%d", entry, control, view.Version)
	}
	owner, err := turns.AckAndInspect(ctx, lease, entry, -1)
	if err != nil || owner.MessageID != entry.MessageID || owner.Scope != entry.Scope || len(owner.Pending) != 0 || owner.Version != view.Version+1 {
		t.Fatalf("owner after ack: view=%+v err=%v", owner, err)
	}
	return lease
}

func wdRecoveryControl(t *testing.T, clock, head int64) store.TurnControl {
	t.Helper()
	ctrl, err := turncontrol.NewRecoveryResumeControl(0, clock, head)
	if err != nil {
		t.Fatal(err)
	}
	entry, reason, err := turncontrol.EncodeSystemControl(ctrl)
	if err != nil || entry.Scope != store.ScopeSystem || reason != domain.WakeupReasonRecovery {
		t.Fatalf("encode recovery: entry=%+v reason=%s err=%v", entry, reason, err)
	}
	return entry
}

// No River worker or fallback scanner runs in these fixtures. The parking
// transaction must leave exactly one live job at the original deadline.
func requireParkedTimeout(t *testing.T, primary *dbtest.TestDatabase, key store.TurnKey, instance string, deadline time.Time) {
	t.Helper()
	var live, scheduled int
	err := primary.OpenMigrator(t).QueryRow(t.Context(), `SELECT count(*),
		count(*) FILTER (WHERE state = 'scheduled' AND scheduled_at = $4
			AND (args->>'timeout_at')::timestamptz = $4 AND args->>'instance_id' = $5)
		FROM await_river_jobs.river_job
		WHERE kind = $1 AND args->>'tenant_id' = $2 AND args->>'session_id' = $3 AND finalized_at IS NULL`,
		domain.AwaitTimeoutJobKind, key.TenantID.String(), key.SessionID.String(), deadline, instance).Scan(&live, &scheduled)
	if err != nil || live != 1 || scheduled != 1 {
		t.Fatalf("timeout for %s at %v: live=%d scheduled=%d err=%v", instance, deadline, live, scheduled, err)
	}
}

func runSingleTurnSync(
	parent context.Context,
	t *testing.T,
	pool db.TenantTransactor,
	st *store.Store,
	models llm.ModelResolver,
	turns *store.TurnStore,
	key store.TurnKey,
	wakeups *[]domain.WakeupRequest,
	opts ...runner.Option,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	var mu sync.Mutex
	r := runner.New(pool, st, models, turns, func(_ context.Context, req domain.WakeupRequest) error {
		mu.Lock()
		*wakeups = append(*wakeups, req)
		mu.Unlock()
		return nil
	}, nil, 4, opts...)
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := r.Stop(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	}()
	if err := r.Wake(ctx, domain.WakeupRequest{
		TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonRecovery,
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		view, err := turns.Inspect(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if !view.Running && view.MessageID == "" && view.Cancel == nil && len(view.Pending) == 0 {
			return
		}
		if !view.Running && view.MessageID == "" && view.Cancel == nil && len(view.Pending) > 0 {
			// A handoff leaves the next input for a separate lease owner.
			mu.Lock()
			gotWake := len(*wakeups) > 0
			mu.Unlock()
			if gotWake {
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("runner did not settle or hand off session %s", key.SessionID)
}

func interruptWorkerStream(t *testing.T, pool *db.Pool, st *store.Store, client *kernelredis.Client, turns *store.TurnStore, key store.TurnKey, owner store.TurnControl) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if queued, err := turns.AdmitControl(ctx, key, "", owner); err != nil || !queued {
		t.Fatalf("admit owner: queued=%t err=%v", queued, err)
	}
	streaming := make(chan struct{})
	model := &hookedModelResolver{profile: defaultTestProfile()}
	model.onCall = func(ctx context.Context, _ int, _ llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
		if err := emit(llm.TextDeltaEvent{Text: "unfinished"}); err != nil {
			return llm.StreamResult{}, err
		}
		close(streaming)
		<-ctx.Done()
		return llm.StreamResult{}, ctx.Err()
	}
	worker := runner.New(pool, st, model, turns, func(_ context.Context, req domain.WakeupRequest) error {
		t.Errorf("lost owner requested a handoff: %+v", req)
		return nil
	}, nil, 1)
	if err := worker.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := worker.Stop(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	}()
	if err := worker.Wake(ctx, domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonSteer}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-streaming:
	case <-ctx.Done():
		t.Fatal("worker never streamed a delta")
	}
	view, err := turns.Inspect(ctx, key)
	if err != nil || !view.Running || view.MessageID != owner.MessageID || view.Scope != store.ScopeClient || len(view.Pending) != 0 {
		t.Fatalf("expected an acknowledged owner during inference: %+v, %v", view, err)
	}
	if page, err := turns.Read(ctx, key, owner.MessageID, ""); err != nil || page.Result != nil || len(page.Frames) != 1 {
		t.Fatalf("expected a provisional delta without a receipt: %+v, %v", page, err)
	}
	// Revoke ownership before cancelling Stream so shutdown cannot hand off the lease.
	deleteSessionLease(ctx, t, client, turns, key)
}

func dropStreamRecoveryKeys(t *testing.T, client *kernelredis.Client, turns *store.TurnStore, key store.TurnKey, owner string) {
	t.Helper()
	ctx := t.Context()
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base, err := turns.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	index, err := turns.RecoveryKey(store.RecoveryBucketFor(key))
	if err != nil {
		t.Fatal(err)
	}
	// The test prefix contains just this session; the owner has already acknowledged its input.
	keys := []string{base, base + ":receipt:" + owner, base + ":stream:" + owner, index}
	if n, err := raw.Do(ctx, raw.B().Del().Key(keys...).Build()).AsInt64(); err != nil || n != int64(len(keys)) {
		t.Fatalf("expected to lose all session keys: deleted=%d err=%v", n, err)
	}
}

func TestWatchdogRecoversLostWorkerDuringStream(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		redisLost bool
		resuming  bool
	}{
		{name: "Redis/NeedsResume"},
		{name: "Redis/Resuming", resuming: true},
		{name: "LostIndex/NeedsResume", redisLost: true},
		{name: "LostIndex/Resuming", redisLost: true, resuming: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			_, pools, st := openTestEnv(t)
			client := redistest.Connect(t).NewClient(t)
			turns := store.NewTurnStore(client)
			key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
			settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}
			seedEnabledProvider(t, pools.App, st, key.TenantID, settings.ProviderID, settings.Protocol, settings.Model, `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
			seedSessionCommits(t, pools.Worker, st, key, false, []store.CommitInput{
				{Payload: settings},
				{Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "original task"}}}},
			}, []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}})
			owner := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: `{"text":"next task"}`}
			wantReason, wantHead := domain.ResumeReasonRecovery, int64(5)
			wantInput := "next task"
			if tc.resuming {
				owner.Payload = `{"command":{"kind":"resume"}}`
				wantReason, wantHead = domain.ResumeReasonUserRequest, 4
				wantInput = "original task"
			}
			interruptWorkerStream(t, pools.Worker, st, client, turns, key, owner)
			checkRecoveryHead(t, pools.Worker, st, key, 2, 3, true)
			due, tracked, err := recoveryScoreMillis(ctx, t, client, turns, key)
			if err != nil || !tracked {
				t.Fatalf("lost recovery index during inference: tracked=%t err=%v", tracked, err)
			}
			if tc.redisLost {
				dropStreamRecoveryKeys(t, client, turns, key, owner.MessageID)
			}

			var wakes []domain.WakeupRequest
			wd := watchdog.New(turns, watchdog.NewSessionInspector(pools.Worker, turns), func(_ context.Context, req domain.WakeupRequest) error {
				wakes = append(wakes, req)
				return nil
			}, watchdog.Config{Now: func() time.Time { return time.UnixMilli(due) }})
			before := pools.Worker.RawPool().Stat().AcquireCount()
			report, err := wd.Sweep(ctx)
			if tc.redisLost {
				if err != nil || report != (watchdog.SweepReport{}) || len(wakes) != 0 || pools.Worker.RawPool().Stat().AcquireCount() != before {
					t.Fatalf("unexpected discovery after Redis loss: %+v, wakes=%v err=%v", report, wakes, err)
				}
				checkRecoveryHead(t, pools.Worker, st, key, 2, 3, true)
				if page, readErr := turns.Read(ctx, key, owner.MessageID, ""); !hasErrCode(readErr, public.CodeSessionNotFound) {
					t.Fatalf("recreated a lost client stream: %+v, %v", page, readErr)
				}
				return
			}
			wantWake := domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonRecovery}
			if err != nil || report != (watchdog.SweepReport{Scanned: 1, Woken: 1}) || len(wakes) != 1 || wakes[0] != wantWake {
				t.Fatalf("recovery sweep: %+v wakes=%+v err=%v", report, wakes, err)
			}
			checkRecoveryHead(t, pools.Worker, st, key, 2, 3, true)
			view, err := turns.Inspect(ctx, key)
			if err != nil || view.Running || view.Cancel != nil || view.MessageID != owner.MessageID {
				t.Fatalf("unexpected ownership after sweep: %+v, %v", view, err)
			}
			recovery := wdRecoveryControl(t, 2, 3)
			needControl := !tc.resuming
			if needControl {
				if len(view.Pending) != 1 || view.Pending[0].Scope != store.ScopeSystem || view.Pending[0].MessageID != recovery.MessageID || view.Pending[0].Payload != recovery.Payload {
					t.Fatalf("expected one control for the interrupted head: %+v", view.Pending)
				}
			} else if len(view.Pending) != 0 {
				t.Fatalf("a user resume with its owner needs no extra control: %+v", view.Pending)
			}

			successor := &hookedModelResolver{profile: defaultTestProfile()}
			successor.onCall = func(_ context.Context, _ int, req llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
				if !slices.ContainsFunc(req.Input, func(item llm.InputItem) bool {
					msg, ok := item.(llm.MessageItem)
					return ok && msg.Role == llm.RoleUser && msg.Text == wantInput
				}) {
					t.Errorf("recovered inference missing %q: %+v", wantInput, req.Input)
				}
				err := emit(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "done"}})
				return llm.StreamResult{Model: settings.Model, FinishReason: llm.FinishReasonStop}, err
			}
			var handoffs []domain.WakeupRequest
			runSingleTurnSync(ctx, t, pools.Worker, st, successor, turns, key, &handoffs)
			if needControl {
				if receipt, err := turns.CheckAdmission(ctx, key, recovery); err != nil || !receipt.Admitted || !receipt.Consumed {
					t.Fatalf("system recovery receipt: %+v, %v", receipt, err)
				}
			}
			events, receipt := readAllStreamEvents(t, turns, key, owner.MessageID)
			if receipt == nil || *receipt != (store.TurnResult{Clock: 3}) || len(events) != 2 ||
				events[0].RequestIndex != 1 || events[0].CommitIndex != 0 || events[1].RequestIndex != 2 || events[1].CommitIndex != wantHead {
				t.Fatalf("expected a provisional delta then a committed successor reply: events=%+v receipt=%+v", events, receipt)
			}
			if queued, err := turns.AdmitControl(ctx, key, "", owner); err != nil || queued {
				t.Fatalf("duplicate input after recovery: queued=%t err=%v", queued, err)
			}
			// Redelivering the wake must not start another turn or append another reply.
			runSingleTurnSync(ctx, t, pools.Worker, st, successor, turns, key, &handoffs)
			checkRecoveredReply(t, pools.Worker, st, key, 3, wantHead, wantReason)
			if successor.streams != 1 || len(handoffs) != 0 || isInRecoveryIndex(ctx, t, client, turns, key) {
				t.Fatalf("expected one settled takeover: streams=%d handoffs=%+v", successor.streams, handoffs)
			}
		})
	}
}

func TestWatchdogEndToEndFiveBranchesAndTurnOpenFence(t *testing.T) {
	t.Parallel()
	testDB, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	worker, trace := traceSessionQueries(t, pools.Worker)
	inspector := watchdog.NewSessionInspector(worker, turns)
	ctx := t.Context()

	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(),
		Protocol:   llm.ProtocolResponses,
		Model:      "gpt-test",
	}

	var woken []domain.WakeupRequest
	var wakeMu sync.Mutex
	enq := func(_ context.Context, req domain.WakeupRequest) error {
		wakeMu.Lock()
		woken = append(woken, req)
		wakeMu.Unlock()
		return nil
	}
	popWakeups := func() []domain.WakeupRequest {
		wakeMu.Lock()
		defer wakeMu.Unlock()
		out := woken
		woken = nil
		return out
	}

	now := time.Now().Add(time.Minute)
	wd := watchdog.New(turns, inspector, enq, watchdog.Config{
		Now:         func() time.Time { return now },
		BaseBackoff: 5 * time.Second,
		MaxBackoff:  30 * time.Second,
	})
	past := now.Add(-10 * time.Second)

	// 1. Branch 1 (unpersisted cancel): preserve cancel & owner, NO synthetic Resume, Runner commits once with CancelID.
	k1 := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, k1, true, []store.CommitInput{
		{Payload: settings},
		{SourceEventID: "m1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hi"}}}},
	}, []store.CommitInput{
		{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
			InstanceID: "i1", CallID: "c1", Name: "spawn_terminal", Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"cmd":"pwd"}`),
		}}}},
	})
	wdAcquireAndAck(t, turns, k1, store.TurnControl{MessageID: "m1", Payload: `{"text":"hi"}`})
	if err := turns.Cancel(ctx, k1, "m1", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled, Message: "user abort"}); err != nil {
		t.Fatal(err)
	}
	deleteSessionLease(ctx, t, client, turns, k1)
	makeRecoveryEntryDueNow(ctx, t, client, turns, k1, past)

	rep, err := wd.Sweep(ctx)
	if err != nil || rep.Woken != 1 {
		t.Fatalf("branch 1 sweep = (%+v, %v), want Woken=1", rep, err)
	}
	view1, err := turns.Inspect(ctx, k1)
	if err != nil || view1.MessageID != "m1" || view1.Scope == store.ScopeSystem || view1.Cancel == nil ||
		view1.Cancel.TargetMessageID != "m1" || view1.Cancel.TargetScope == store.ScopeSystem || view1.Cancel.StopID == "" || len(view1.Pending) != 0 {
		t.Fatalf("branch 1 must preserve owner/cancel and not enqueue Resume: %+v, %v", view1, err)
	}
	if w := popWakeups(); len(w) != 1 || w[0].SessionID != k1.SessionID || w[0].Reason != domain.WakeupReasonRecovery {
		t.Fatalf("branch 1 wakeups = %+v", w)
	}
	var runnerWakes []domain.WakeupRequest
	runSingleTurnSync(ctx, t, pools.Worker, st, &wdScriptedModel{profile: defaultTestProfile()}, turns, k1, &runnerWakes)
	if err = pools.Worker.WithinTenantRead(ctx, k1.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, getErr := st.GetSession(rCtx, r, k1.TenantID, k1.SessionID)
		if getErr != nil {
			return getErr
		}
		if sess.TurnOpen {
			t.Fatalf("branch 1 session still open after Runner cancel")
		}
		rec, found, latestErr := st.GetLatestCommitByType(rCtx, r, store.GetLatestCommitByTypeParams{
			TenantID: k1.TenantID, SessionID: k1.SessionID, CommitType: domain.CommitTypeCompletedFailure,
			UpToCommitIndex: &sess.HeadCommitIndex, ExpectedRevertClock: &sess.RevertClock,
		})
		if latestErr != nil || !found {
			t.Fatalf("branch 1 CompletedFailure missing: found=%t err=%v", found, latestErr)
		}
		failPayload, okCast := rec.Payload.(domain.CompletedFailurePayload)
		if !okCast || failPayload.Kind != domain.FailureKindCancelled || failPayload.Message != "user abort" || failPayload.CancelID != view1.Cancel.StopID {
			t.Fatalf("branch 1 failure mismatch: %+v vs stopID=%q", failPayload, view1.Cancel.StopID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Prior historical Completed.Failure must NOT mark a newer turn's stopID as persisted.
	kHist := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, kHist, true,
		[]store.CommitInput{
			{Payload: settings},
			{SourceEventID: "old-m", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "old"}}}},
		},
		[]store.CommitInput{
			{SourceEventID: "stop:Completed.Failure:old-stop", Payload: domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled, StopCommandID: "old-stop", CancelID: "old-stop"}},
		},
		[]store.CommitInput{
			{SourceEventID: "new-m", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "new"}}}},
		},
	)
	wdAcquireAndAck(t, turns, kHist, store.TurnControl{MessageID: "new-m", Payload: `{"text":"new"}`})
	if err = turns.Cancel(ctx, kHist, "new-m", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	deleteSessionLease(ctx, t, client, turns, kHist)
	makeRecoveryEntryDueNow(ctx, t, client, turns, kHist, past)
	if rep, err = wd.Sweep(ctx); err != nil || rep.Woken != 1 || rep.Removed != 0 {
		t.Fatalf("historical failure must not clear new cancel: rep=%+v err=%v", rep, err)
	}
	if v, _ := turns.Inspect(ctx, kHist); v.Cancel == nil {
		t.Fatal("historical failure wrongly cleared new cancel")
	}
	_ = popWakeups()

	// A closed session only needs its outstanding client receipt settled.
	// An open timer must first return to a runner to schedule its deadline.
	kParkedIdle := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, kParkedIdle, false,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "p1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "done"}}}}},
		[]store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
	)
	makeRecoveryEntryDueNow(ctx, t, client, turns, kParkedIdle, past)

	kParkedOwner := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, kParkedOwner, false,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "po1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "done"}}}}},
		[]store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
	)
	wdAcquireAndAck(t, turns, kParkedOwner, store.TurnControl{MessageID: "po1", Payload: `{"text":"done"}`})
	deleteSessionLease(ctx, t, client, turns, kParkedOwner)
	makeRecoveryEntryDueNow(ctx, t, client, turns, kParkedOwner, past)

	kOpenAwait := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	awaitDeadline := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	seedSessionCommits(t, pools.Worker, st, kOpenAwait, true,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "oa1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "wait"}}}}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
			InstanceID: "aw1", CallID: "aw-c1", Name: "await_event", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &awaitDeadline, Arguments: jsontext.Value(`{"message":"wait","timeout":10}`),
		}}}}},
	)
	makeRecoveryEntryDueNow(ctx, t, client, turns, kOpenAwait, past)
	makeRecoveryEntryDueNow(ctx, t, client, turns, kHist, now.Add(time.Hour))

	rep, err = wd.Sweep(ctx)
	if err != nil || rep.Removed != 1 || rep.Woken != 2 {
		t.Fatalf("branch 2 sweep = (%+v, %v), want Removed=1 Woken=2", rep, err)
	}
	if isInRecoveryIndex(ctx, t, client, turns, kParkedIdle) {
		t.Fatal("parked idle session should be removed from recovery ZSET")
	}
	if !isInRecoveryIndex(ctx, t, client, turns, kOpenAwait) || !isInRecoveryIndex(ctx, t, client, turns, kParkedOwner) {
		t.Fatal("lost the open timer or unsettled client owner")
	}
	w := popWakeups()
	if len(w) != 2 || !slices.Contains(w, domain.WakeupRequest{TenantID: kParkedOwner.TenantID, SessionID: kParkedOwner.SessionID, Reason: domain.WakeupReasonRecovery}) ||
		!slices.Contains(w, domain.WakeupRequest{TenantID: kOpenAwait.TenantID, SessionID: kOpenAwait.SessionID, Reason: domain.WakeupReasonRecovery}) {
		t.Fatalf("parked wakeups = %+v, want the client receipt and open timer", w)
	}
	checkRecoveryHead(t, pools.Worker, st, kOpenAwait, 1, 2, true)
	if view, inspectErr := turns.Inspect(ctx, kOpenAwait); inspectErr != nil || len(view.Pending) != 1 ||
		view.Pending[0].Scope != store.ScopeSystem || view.Pending[0].Payload != wdRecoveryControl(t, 1, 2).Payload {
		t.Fatalf("missing fenced timer recovery: view=%+v err=%v", view, inspectErr)
	}
	parkedModel := &wdScriptedModel{profile: defaultTestProfile()}
	runSingleTurnSync(ctx, t, pools.Worker, st, parkedModel, turns, kParkedOwner, &runnerWakes)
	if page, readErr := turns.Read(ctx, kParkedOwner, "po1", ""); readErr != nil || page.Result == nil || page.Result.Clock != 1 || page.Result.Code != "" {
		t.Fatalf("kParkedOwner customer receipt = (%+v, %v), want Clock=1", page.Result, readErr)
	}
	if parkedModel.calls != 0 {
		t.Fatalf("settling a parked receipt invoked model %d times, want 0", parkedModel.calls)
	}
	scheduler := newAwaitRiverEnqueuer(t, dualTestEnv{PrimaryDB: testDB, PrimaryPools: pools})
	var timerWakes []domain.WakeupRequest
	runSingleTurnSync(ctx, t, pools.Worker, st, parkedModel, turns, kOpenAwait, &timerWakes, runner.WithAwaitSupport(nil, scheduler, nil))
	if parkedModel.calls != 0 || len(timerWakes) != 0 || isInRecoveryIndex(ctx, t, client, turns, kOpenAwait) {
		t.Fatalf("parking retried inference or left work: calls=%d wakes=%v", parkedModel.calls, timerWakes)
	}
	if view, inspectErr := turns.Inspect(ctx, kOpenAwait); inspectErr != nil || view.Active() {
		t.Fatalf("await still active after parking: view=%+v err=%v", view, inspectErr)
	}
	requireParkedTimeout(t, testDB, kOpenAwait, "aw1", awaitDeadline)
	if err = pools.Worker.WithinTenantRead(ctx, kOpenAwait.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, getErr := st.GetSession(rCtx, r, kOpenAwait.TenantID, kOpenAwait.SessionID)
		if getErr != nil {
			return getErr
		}
		state, stErr := turncontrol.StateAtHead(rCtx, st, r, sess)
		if stErr != nil {
			return stErr
		}
		if sess.TurnOpen || sess.TurnClock != 1 || sess.HeadCommitIndex != 2 || state.AtSafePoint().Stage != domain.StateStageAwaitPending {
			t.Fatalf("runner must park the await without changing history: session=%+v stage=%s", sess, state.AtSafePoint().Stage)
		}
		if sess.NextAwaitTimeoutAt == nil || !sess.NextAwaitTimeoutAt.Equal(awaitDeadline) {
			t.Fatalf("parked timer deadline = %v, want %v", sess.NextAwaitTimeoutAt, awaitDeadline)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Branch 3 (persisted cancel on internal owner with queued follow-up): clears cancel & owner, retains follow-up, wakes.
	kCleared := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, kCleared, false,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "c-in", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hi"}}}}},
		[]store.CommitInput{{SourceEventID: "stop:Completed.Failure:stop-persisted", Payload: domain.CompletedFailurePayload{
			Kind: domain.FailureKindCancelled, StopCommandID: "stop-persisted", CancelID: "stop-persisted",
		}}},
	)
	internal := wdRecoveryControl(t, 1, 1)
	wdAcquireAndAck(t, turns, kCleared, internal)
	internalOwner := internal.MessageID
	if _, err = turns.AdmitControl(ctx, kCleared, internalOwner, store.TurnControl{
		MessageID: "follow-1", ExpectedTurnClock: 1, Payload: `{"text":"after cancel"}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err = turns.Cancel(ctx, kCleared, internalOwner, domain.CompletedFailurePayload{
		Kind: domain.FailureKindCancelled, StopCommandID: "stop-persisted",
	}); err != nil {
		t.Fatal(err)
	}
	if v, inspectErr := turns.Inspect(ctx, kCleared); inspectErr != nil || v.Cancel == nil || v.Cancel.TargetScope != store.ScopeSystem || v.Cancel.TargetMessageID != internalOwner {
		t.Fatalf("cancel lost system owner: view=%+v err=%v", v, inspectErr)
	}
	deleteSessionLease(ctx, t, client, turns, kCleared)
	makeRecoveryEntryDueNow(ctx, t, client, turns, kCleared, past)
	clear(trace.calls)
	rep, err = wd.Sweep(ctx)
	if err != nil || rep.Woken != 1 {
		t.Fatalf("branch 3 clear+wake = (%+v, %v), want Woken=1", rep, err)
	}
	if trace.calls["GetLatestCommitByType"] != 1 || trace.calls["GetSessionRevertClock"] != 0 {
		t.Fatalf("expected one stop lookup under the session lock: %v", trace.calls)
	}
	vCleared, err := turns.Inspect(ctx, kCleared)
	if err != nil || vCleared.Cancel != nil || vCleared.MessageID != "" || len(vCleared.Pending) != 1 || vCleared.Pending[0].MessageID != "follow-1" {
		t.Fatalf("branch 3 must clear cancel+internal owner and retain follow-1: %+v, %v", vCleared, err)
	}
	_ = popWakeups()
	makeRecoveryEntryDueNow(ctx, t, client, turns, kCleared, now.Add(time.Hour))

	// 5. Branch 4 (missing PG session): idle removes ZSET; queued first-turn input preserved and woken without Recovery.
	kMissingIdle := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	makeRecoveryEntryDueNow(ctx, t, client, turns, kMissingIdle, past)

	kMissingQueued := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	if _, err = turns.AdmitControl(ctx, kMissingQueued, "", store.TurnControl{MessageID: "first-1", Payload: `{"text":"hello"}`}); err != nil {
		t.Fatal(err)
	}
	makeRecoveryEntryDueNow(ctx, t, client, turns, kMissingQueued, past)
	rep, err = wd.Sweep(ctx)
	if err != nil || rep.Removed != 1 || rep.Woken != 1 {
		t.Fatalf("branch 4 sweep = (%+v, %v), want Removed=1 Woken=1", rep, err)
	}
	if isInRecoveryIndex(ctx, t, client, turns, kMissingIdle) {
		t.Fatal("missing idle session should be removed")
	}
	if v, _ := turns.Inspect(ctx, kMissingQueued); len(v.Pending) != 1 || v.Pending[0].MessageID != "first-1" {
		t.Fatalf("missing session with first-turn input must stay intact: %+v", v)
	}
	_ = popWakeups()
	makeRecoveryEntryDueNow(ctx, t, client, turns, kMissingQueued, now.Add(time.Hour))

	// 6. Branch 5: ToolPending + Steer enqueues RecoveryResume -> Runner cancels tool ONCE (zero double Resume), then consumes Steer.
	kToolSteer := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, kToolSteer, true,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "ts-owner", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "start"}}}}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
			InstanceID: "tp1", CallID: "tp-c1", Name: "spawn_terminal", Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"cmd":"pwd"}`),
		}}}}},
	)
	wdAcquireAndAck(t, turns, kToolSteer, store.TurnControl{MessageID: "ts-owner", Payload: `{"text":"start"}`})
	if _, err = turns.AdmitControl(ctx, kToolSteer, "ts-owner", store.TurnControl{
		MessageID: "ts-steer", ExpectedTurnClock: 1, Payload: `{"text":"steer after crash","predecessor":"ts-owner"}`,
	}); err != nil {
		t.Fatal(err)
	}
	deleteSessionLease(ctx, t, client, turns, kToolSteer)
	makeRecoveryEntryDueNow(ctx, t, client, turns, kToolSteer, past)
	if rep, err = wd.Sweep(ctx); err != nil || rep.Woken != 1 {
		t.Fatalf("branch 5 ToolPending+Steer sweep = (%+v, %v), want Woken=1", rep, err)
	}
	vTS, err := turns.Inspect(ctx, kToolSteer)
	if err != nil || len(vTS.Pending) != 2 || vTS.Pending[0].MessageID != "ts-steer" || vTS.Pending[0].Scope == store.ScopeSystem ||
		vTS.Pending[1].Scope != store.ScopeSystem || vTS.Pending[1].Payload != wdRecoveryControl(t, 1, 2).Payload {
		t.Fatalf("expected RecoveryResume appended behind Steer, got %+v err=%v", vTS.Pending, err)
	}
	_ = popWakeups()
	runSingleTurnSync(ctx, t, pools.Worker, st, &wdScriptedModel{profile: defaultTestProfile()}, turns, kToolSteer, &runnerWakes)
	if err = pools.Worker.WithinTenantRead(ctx, kToolSteer.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, getErr := st.GetSession(rCtx, r, kToolSteer.TenantID, kToolSteer.SessionID)
		if getErr != nil {
			return getErr
		}
		if sess.TurnOpen {
			t.Fatalf("kToolSteer still open after recovery")
		}
		recs, _, listErr := st.ListCommitPage(rCtx, r, store.ListCommitsRangeParams{
			TenantID: kToolSteer.TenantID, SessionID: kToolSteer.SessionID, GroupLimit: 64,
			ExpectedRevertClock: &sess.RevertClock,
			Range:               store.CommitRange{AfterCommitIndex: 0, UpToCommitIndex: &sess.HeadCommitIndex},
		})
		if listErr != nil {
			return listErr
		}
		resumeCount := 0
		cancelledTools := 0
		steerFound := false
		for _, rec := range recs {
			if rec.CommitType == domain.CommitTypeResume {
				resumeCount++
			}
			if rec.CommitType == domain.CommitTypeWorkCompletedTool {
				if p, okCast := rec.Payload.(domain.CompletedToolPayload); okCast && p.SettlementKind == domain.SettlementCancelled {
					cancelledTools++
				}
			}
			if rec.SourceEventID == "ts-steer" {
				steerFound = true
			}
		}
		if resumeCount != 1 || cancelledTools != 1 || !steerFound {
			t.Fatalf("ToolPending+Steer recovery commits: resumeCount=%d cancelledTools=%d steerFound=%t, want (1, 1, true)",
				resumeCount, cancelledTools, steerFound)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A committed user resume already carries the intent to continue.
	kResuming := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, kResuming, true,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "ur-1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hi"}}}}},
		[]store.CommitInput{{Payload: domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}}},
	)
	wdAcquireAndAck(t, turns, kResuming, store.TurnControl{MessageID: "ur-1", Payload: `{"text":"hi"}`})
	deleteSessionLease(ctx, t, client, turns, kResuming)
	makeRecoveryEntryDueNow(ctx, t, client, turns, kResuming, past)
	if rep, err = wd.Sweep(ctx); err != nil || rep.Woken != 1 {
		t.Fatalf("Resuming(UserRequest) sweep = (%+v, %v), want Woken=1", rep, err)
	}
	if vUR, inspectErr := turns.Inspect(ctx, kResuming); inspectErr != nil || vUR.MessageID != "ur-1" || len(vUR.Pending) != 0 {
		t.Fatalf("Resuming(UserRequest) must retain just the owner: %+v, %v", vUR, inspectErr)
	}
	if w := popWakeups(); len(w) != 1 || w[0].SessionID != kResuming.SessionID {
		t.Fatalf("user resume wakeups = %+v", w)
	}
	model := &wdScriptedModel{profile: defaultTestProfile()}
	runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, kResuming, &runnerWakes)
	if model.calls != 1 {
		t.Fatalf("user resume dispatched %d times", model.calls)
	}
	checkRecoveredReply(t, pools.Worker, st, kResuming, 2, 3, domain.ResumeReasonUserRequest)
}

func TestWatchdogEdgeRecoveryQueueFullClosingAndCrashBeforeAck(t *testing.T) {
	t.Parallel()
	testDB, pools, st := openTestEnv(t)
	scheduler := newAwaitRiverEnqueuer(t, dualTestEnv{PrimaryDB: testDB, PrimaryPools: pools})
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	inspector := watchdog.NewSessionInspector(pools.Worker, turns)
	ctx := t.Context()

	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test",
	}
	now := time.Now().Add(time.Minute)
	past := now.Add(-10 * time.Second)
	var woken []domain.WakeupRequest
	wd := watchdog.New(turns, inspector, func(_ context.Context, req domain.WakeupRequest) error {
		woken = append(woken, req)
		return nil
	}, watchdog.Config{Now: func() time.Time { return now }, BaseBackoff: 5 * time.Second, MaxBackoff: 30 * time.Second})

	// 1. Full 64-item customer queue + ToolPending crash -> Watchdog enqueues internal Recovery via reserved headroom and wakes Runner.
	kFull := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, kFull, true,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "full-owner", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "go"}}}}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
			InstanceID: "ft1", CallID: "fc1", Name: "spawn_terminal", Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"cmd":"pwd"}`),
		}}}}},
	)
	wdAcquireAndAck(t, turns, kFull, store.TurnControl{MessageID: "full-owner", Payload: `{"text":"go"}`})
	for i := range 64 {
		if _, err := turns.AdmitControl(ctx, kFull, "full-owner", store.TurnControl{
			MessageID: "q-" + strconv.Itoa(i), ExpectedTurnClock: 1, Payload: `{"text":"steer ` + strconv.Itoa(i) + `","predecessor":"full-owner"}`,
		}); err != nil {
			t.Fatalf("admit %d: %v", i, err)
		}
	}
	// Customer 65th control is still rejected by customer queue cap.
	if _, err := turns.AdmitControl(ctx, kFull, "full-owner", store.TurnControl{
		MessageID: "q-overflow", ExpectedTurnClock: 1, Payload: `{"text":"overflow"}`,
	}); !errors.Is(err, store.ErrTurnQueueFull) {
		t.Fatalf("65th customer control err = %v, want ErrTurnQueueFull", err)
	}
	deleteSessionLease(ctx, t, client, turns, kFull)
	makeRecoveryEntryDueNow(ctx, t, client, turns, kFull, past)
	rep, err := wd.Sweep(ctx)
	if err != nil || rep.Woken != 1 || rep.ProbeErrors != 0 {
		t.Fatalf("full-queue ToolPending sweep = (%+v, %v), want Woken=1 ProbeErrors=0", rep, err)
	}
	vFull, err := turns.Inspect(ctx, kFull)
	if err != nil || len(vFull.Pending) != 65 || vFull.Pending[64].Scope != store.ScopeSystem || vFull.Pending[64].Payload != wdRecoveryControl(t, 1, 2).Payload {
		t.Fatalf("expected internal recovery appended at slot 65, got len=%d err=%v", len(vFull.Pending), err)
	}
	for i, entry := range vFull.Pending[:64] {
		if entry.MessageID != "q-"+strconv.Itoa(i) || entry.Scope == store.ScopeSystem || entry.Index != i || entry.Version != vFull.Version {
			t.Fatalf("recovery changed client control %d: %+v", i, entry)
		}
	}
	makeRecoveryEntryDueNow(ctx, t, client, turns, kFull, now.Add(time.Hour))

	// 2. closing=1 Watchdog claim & enqueue takeover (does not unseal closing before runner claims PG).
	kClosing := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, kClosing, true,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "cl-owner", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "go"}}}}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
			InstanceID: "ct1", CallID: "cc1", Name: "spawn_terminal", Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"cmd":"pwd"}`),
		}}}}},
	)
	lCl := wdAcquireAndAck(t, turns, kClosing, store.TurnControl{MessageID: "cl-owner", Payload: `{"text":"go"}`})
	if _, err = turns.SealForClose(ctx, lCl, store.CancelCommand{}, false); err != nil {
		t.Fatal(err)
	}
	deleteSessionLease(ctx, t, client, turns, kClosing)
	makeRecoveryEntryDueNow(ctx, t, client, turns, kClosing, past)
	if rep, err = wd.Sweep(ctx); err != nil || rep.Woken != 1 {
		t.Fatalf("closing=1 sweep = (%+v, %v), want Woken=1", rep, err)
	}
	// Customer admission must STILL be blocked by closing=1 after Watchdog enqueued internal Recovery.
	if _, err = turns.AdmitControl(ctx, kClosing, "cl-owner", store.TurnControl{
		MessageID: "cl-late", ExpectedTurnClock: 1, Payload: `{"text":"blocked"}`,
	}); !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("closing=1 unsealed prematurely by Watchdog: err=%v", err)
	}
	makeRecoveryEntryDueNow(ctx, t, client, turns, kClosing, now.Add(time.Hour))

	// Crash between BeginTurn and the exact ACK of a previously queued recovery.
	kCrashPreAck := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	awaitDL := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	seedSessionCommits(t, pools.Worker, st, kCrashPreAck, true,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "pa-1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "wait"}}}}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
			InstanceID: "pa-aw", CallID: "pa-c", Name: "await_event", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &awaitDL, Arguments: jsontext.Value(`{"message":"wait","timeout":10}`),
		}}}}},
	)
	preAck := wdRecoveryControl(t, 1, 2)
	if _, err = turns.AdmitControl(ctx, kCrashPreAck, "", preAck); err != nil {
		t.Fatal(err)
	}
	if _, acquired, acquireErr := turns.Acquire(ctx, kCrashPreAck); acquireErr != nil || !acquired {
		t.Fatalf("acquire before crash: acquired=%t err=%v", acquired, acquireErr)
	}
	if err = pools.Worker.WithinTenantTx(ctx, kCrashPreAck.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		_, bErr := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: kCrashPreAck.TenantID, SessionID: kCrashPreAck.SessionID})
		return bErr
	}); err != nil {
		t.Fatal(err)
	}
	deleteSessionLease(ctx, t, client, turns, kCrashPreAck)
	makeRecoveryEntryDueNow(ctx, t, client, turns, kCrashPreAck, past)
	if rep, err = wd.Sweep(ctx); err != nil || rep.Woken != 1 || rep.Removed != 0 {
		t.Fatalf("pre-ack crash sweep = (%+v, %v), want Woken=1 Removed=0", rep, err)
	}
	if view, inspectErr := turns.Inspect(ctx, kCrashPreAck); inspectErr != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != preAck.MessageID || view.Pending[0].Scope != store.ScopeSystem {
		t.Fatalf("lost or duplicated recovery before ack: view=%+v err=%v", view, inspectErr)
	}
	checkRecoveryHead(t, pools.Worker, st, kCrashPreAck, 2, 2, true)
	var preAckWakes []domain.WakeupRequest
	preAckModel := &wdScriptedModel{profile: defaultTestProfile()}
	runSingleTurnSync(ctx, t, pools.Worker, st, preAckModel, turns, kCrashPreAck, &preAckWakes, runner.WithAwaitSupport(nil, scheduler, nil))
	if preAckModel.calls != 0 || len(preAckWakes) != 0 || isInRecoveryIndex(ctx, t, client, turns, kCrashPreAck) {
		t.Fatalf("stale recovery retried inference or left work: calls=%d wakes=%v", preAckModel.calls, preAckWakes)
	}
	requireParkedTimeout(t, testDB, kCrashPreAck, "pa-aw", awaitDL)
	if err = pools.Worker.WithinTenantRead(ctx, kCrashPreAck.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, getErr := st.GetSession(rCtx, r, kCrashPreAck.TenantID, kCrashPreAck.SessionID)
		if getErr != nil {
			return getErr
		}
		if sess.TurnOpen || sess.TurnClock != 2 || sess.HeadCommitIndex != 2 ||
			sess.NextAwaitTimeoutAt == nil || !sess.NextAwaitTimeoutAt.Equal(awaitDL) {
			t.Fatalf("runner did not park the exact pre-ack turn: %+v", sess)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A second crash after ACK and SealForClose must not cost the next input a turn.
	sealAndSweep := func(key store.TurnKey, clock int64, follow store.TurnControl) {
		t.Helper()
		owner := wdRecoveryControl(t, clock, 2)
		lease := wdAcquireAndAckContext(ctx, t, turns, key, owner)
		if _, admitErr := turns.AdmitControl(ctx, key, owner.MessageID, follow); admitErr != nil {
			t.Fatal(admitErr)
		}
		if _, sealErr := turns.SealForClose(ctx, lease, store.CancelCommand{}, false); sealErr != nil {
			t.Fatal(sealErr)
		}
		deleteSessionLease(ctx, t, client, turns, key)
		makeRecoveryEntryDueNow(ctx, t, client, turns, key, past)
		woken = nil
		report, sweepErr := wd.Sweep(ctx)
		if sweepErr != nil || report.Woken != 1 || report.Removed != 0 || len(woken) != 1 || woken[0].SessionID != key.SessionID || woken[0].Reason != domain.WakeupReasonRecovery {
			t.Fatalf("sweep with concurrent input: report=%+v wakeups=%+v err=%v", report, woken, sweepErr)
		}
		view, inspectErr := turns.Inspect(ctx, key)
		if inspectErr != nil || view.Running || len(view.Pending) != 1 || view.Pending[0].Scope == store.ScopeSystem ||
			view.Pending[0].MessageID != follow.MessageID || view.Pending[0].ExpectedTurnClock != follow.ExpectedTurnClock || view.Pending[0].Payload != follow.Payload {
			t.Fatalf("sweep changed concurrent client input: view=%+v err=%v", view, inspectErr)
		}
		if view.MessageID != owner.MessageID || view.Scope != store.ScopeSystem {
			t.Fatalf("unexpected owner after sweep: %+v", view)
		}
		// Only the runner closes an answered turn or a wait.
		checkRecoveryHeadContext(ctx, t, pools.Worker, st, key, clock, 2, true)
		var handoffs []domain.WakeupRequest
		model := &wdScriptedModel{profile: defaultTestProfile()}
		runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, key, &handoffs, runner.WithAwaitSupport(nil, scheduler, nil))
		next, nextErr := turns.Inspect(ctx, key)
		if nextErr != nil || next.MessageID != "" || len(next.Pending) != 1 || next.Pending[0].Raw != view.Pending[0].Raw ||
			model.calls != 0 || len(handoffs) != 1 || handoffs[0].SessionID != key.SessionID {
			t.Fatalf("system owner did not hand off client input: view=%+v calls=%d wakes=%+v err=%v", next, model.calls, handoffs, nextErr)
		}
	}

	// Sealing preserves the current clock without making the preceding clock valid.
	for _, tc := range []struct {
		id    string
		clock int64
		calls int
		code  string
	}{
		{"cust-resume-n", 2, 1, ""},
		{"cust-resume-stale", 1, 0, public.CodeClockConflict},
	} {
		key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
		cfg := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}
		seedEnabledProvider(t, pools.App, st, key.TenantID, cfg.ProviderID, cfg.Protocol, cfg.Model, `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
		seedSessionCommits(t, pools.Worker, st, key, false,
			[]store.CommitInput{{Payload: cfg}, {SourceEventID: "first", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "done"}}}}},
			[]store.CommitInput{
				{Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "answer"}}}},
				{Payload: domain.CompletedSuccessPayload{}},
			},
		)
		if err = pools.Worker.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
			_, beginErr := st.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: key.TenantID, SessionID: key.SessionID})
			return beginErr
		}); err != nil {
			t.Fatal(err)
		}
		sealAndSweep(key, 2, store.TurnControl{MessageID: tc.id, ExpectedTurnClock: tc.clock, Payload: `{"command":{"kind":"resume"}}`})
		checkRecoveryHead(t, pools.Worker, st, key, 2, 2, false)
		model := &wdScriptedModel{profile: defaultTestProfile()}
		var handoffs []domain.WakeupRequest
		runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, key, &handoffs)
		page, readErr := turns.Read(ctx, key, tc.id, "")
		if readErr != nil || page.Result == nil || page.Result.Code != tc.code || model.calls != tc.calls {
			t.Fatalf("%s: receipt=%+v err=%v calls=%d, want code=%q calls=%d", tc.id, page.Result, readErr, model.calls, tc.code, tc.calls)
		}
		if tc.code != "" {
			checkRecoveryHead(t, pools.Worker, st, key, 2, 2, false)
			continue
		}
		checkRecoveryHead(t, pools.Worker, st, key, 3, 4, false)
		if err = pools.Worker.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
			rec, found, getErr := st.GetLatestCommitByType(ctx, r, store.GetLatestCommitByTypeParams{
				TenantID: key.TenantID, SessionID: key.SessionID, CommitType: domain.CommitTypeResume,
			})
			if resume, ok := rec.Payload.(domain.ResumePayload); !found || !ok || resume.Reason != domain.ResumeReasonUserRequest || rec.CommitIndex != 3 {
				t.Errorf("expected a single user resume before the reply: %+v", rec)
			}
			return getErr
		}); err != nil {
			t.Fatal(err)
		}
	}

	// A queued steer interrupts the await only after the old turn has been sealed.
	kAwait := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	coAwaitSettings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test",
	}
	seedEnabledProvider(t, pools.App, st, kAwait.TenantID, coAwaitSettings.ProviderID, llm.ProtocolResponses, "gpt-test", `{"base_url":"https://example.invalid/v1","default_model":"gpt-test"}`)
	seedSessionCommits(t, pools.Worker, st, kAwait, true,
		[]store.CommitInput{{Payload: coAwaitSettings}, {SourceEventID: "co-1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "wait"}}}}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
			InstanceID: "co-aw", CallID: "co-c", Name: "await_event", Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &awaitDL, Arguments: jsontext.Value(`{"message":"wait","timeout":10}`),
		}}}}},
	)
	sealAndSweep(kAwait, 1, store.TurnControl{
		MessageID: "cust-steer-aw", ExpectedTurnClock: 1, Payload: `{"text":"interrupt after sealing"}`,
	})
	requireParkedTimeout(t, testDB, kAwait, "co-aw", awaitDL)
	if err = pools.Worker.WithinTenantRead(ctx, kAwait.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, getErr := st.GetSession(rCtx, r, kAwait.TenantID, kAwait.SessionID)
		if getErr != nil {
			return getErr
		}
		state, sErr := turncontrol.StateAtHead(rCtx, st, r, sess)
		if sErr != nil {
			return sErr
		}
		if sess.TurnOpen || sess.TurnClock != 1 || sess.HeadCommitIndex != 2 || state.AtSafePoint().Stage != domain.StateStageAwaitPending ||
			sess.NextAwaitTimeoutAt == nil || !sess.NextAwaitTimeoutAt.Equal(awaitDL) {
			t.Fatalf("expected sealed await before steer: session=%+v stage=%s", sess, state.AtSafePoint().Stage)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var coSuccWakes []domain.WakeupRequest
	coModel := &wdScriptedModel{profile: defaultTestProfile()}
	runSingleTurnSync(ctx, t, pools.Worker, st, coModel, turns, kAwait, &coSuccWakes)
	if page, readErr := turns.Read(ctx, kAwait, "cust-steer-aw", ""); readErr != nil || page.Result == nil || page.Result.Code != "" {
		t.Fatalf("successor cust-steer-aw receipt = (%+v, %v), want empty Code", page.Result, readErr)
	}

	// An empty open session with only a system owner needs no worker or failure commit.
	kEmpty := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, kEmpty, true)
	wdAcquireAndAck(t, turns, kEmpty, wdRecoveryControl(t, 1, 0))
	deleteSessionLease(ctx, t, client, turns, kEmpty)
	makeRecoveryEntryDueNow(ctx, t, client, turns, kEmpty, past)
	woken = nil
	if rep, err = wd.Sweep(ctx); err != nil || rep.Removed != 1 || rep.Woken != 0 || len(woken) != 0 || isInRecoveryIndex(ctx, t, client, turns, kEmpty) {
		t.Fatalf("empty session should be retired by sweep: report=%+v wakes=%+v err=%v", rep, woken, err)
	}
	if v, inspectErr := turns.Inspect(ctx, kEmpty); inspectErr != nil || v.Active() || v.Running {
		t.Fatalf("empty session retained work: view=%+v err=%v", v, inspectErr)
	}
	if err = pools.Worker.WithinTenantRead(ctx, kEmpty.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, getErr := st.GetSession(rCtx, r, kEmpty.TenantID, kEmpty.SessionID)
		if getErr != nil {
			return getErr
		}
		state, stateErr := turncontrol.StateAtHead(rCtx, st, r, sess)
		if stateErr != nil || sess.TurnOpen || sess.TurnClock != 1 || sess.HeadCommitIndex != 0 || state.AtSafePoint().Stage != domain.StateStageEmpty {
			t.Fatalf("empty turn after sweep: session=%+v stage=%s err=%v", sess, state.AtSafePoint().Stage, stateErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWatchdogClaimCASInvalidationAndTrueABAGuard(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	now := time.Now().Add(time.Minute)
	past := now.Add(-5 * time.Second)

	cases := []struct {
		name   string
		mutate func(t *testing.T, key store.TurnKey, claim store.RecoveryClaim)
	}{
		{
			name: "concurrent_acquire",
			mutate: func(t *testing.T, key store.TurnKey, _ store.RecoveryClaim) {
				t.Helper()
				if _, ok, err := turns.Acquire(ctx, key); err != nil || !ok {
					t.Fatalf("Acquire: ok=%t err=%v", ok, err)
				}
			},
		},
		{
			name: "concurrent_cancel",
			mutate: func(t *testing.T, key store.TurnKey, _ store.RecoveryClaim) {
				t.Helper()
				if err := turns.Cancel(ctx, key, "owner", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
					t.Fatalf("Cancel: %v", err)
				}
			},
		},
		{
			name: "concurrent_admit_control",
			mutate: func(t *testing.T, key store.TurnKey, _ store.RecoveryClaim) {
				t.Helper()
				if _, err := turns.AdmitControl(ctx, key, "owner", store.TurnControl{
					MessageID: "late-steer", ExpectedTurnClock: 1, Payload: `{"text":"late"}`,
				}); err != nil {
					t.Fatalf("AdmitControl: %v", err)
				}
			},
		},
		{
			name: "true_aba_same_score_same_version_relies_on_wd_claim",
			mutate: func(t *testing.T, key store.TurnKey, claim store.RecoveryClaim) {
				t.Helper()
				l, ok, err := turns.Acquire(ctx, key)
				if err != nil || !ok {
					t.Fatalf("Acquire ABA: ok=%t err=%v", ok, err)
				}
				if _, err = turns.Relinquish(ctx, l, false); err != nil {
					t.Fatalf("Relinquish ABA: %v", err)
				}
				// Explicitly restore the ZSET score back to the EXACT original ExpectedDeadlineMS!
				// Now lease is gone, version/current/controls/score all match A — ONLY wd_claim distinguishes B from A.
				makeRecoveryEntryDueNow(ctx, t, client, turns, key, time.UnixMilli(claim.ExpectedDeadlineMS))
				view, err := turns.Inspect(ctx, key)
				if err != nil || view.Running || view.MessageID != claim.Current || view.Scope != claim.CurrentScope || view.Version != claim.Version || !slices.Equal(view.Pending, claim.Pending) {
					t.Fatalf("failed to restore identical ABA snapshot: view=%+v claim=%+v err=%v", view, claim, err)
				}
			},
		},
		{
			name: "concurrent_exact_resume_consumption",
			mutate: func(t *testing.T, key store.TurnKey, _ store.RecoveryClaim) {
				t.Helper()
				l, ok, err := turns.Acquire(ctx, key)
				if err != nil || !ok {
					t.Fatalf("acquire for consumption: acquired=%t err=%v", ok, err)
				}
				steer := store.TurnControl{MessageID: "s1", ExpectedTurnClock: 1, Payload: `{"text":"s1"}`}
				res := store.TurnControl{MessageID: "r1", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"resume"}}`}
				for _, entry := range []store.TurnControl{steer, res} {
					if _, err = turns.AdmitControl(ctx, key, "owner", entry); err != nil {
						t.Fatal(err)
					}
				}
				view, err := turns.Inspect(ctx, key)
				if err != nil || len(view.Pending) != 2 || view.Pending[0].MessageID != steer.MessageID || view.Pending[1].MessageID != res.MessageID {
					t.Fatalf("before exact consumption: view=%+v err=%v", view, err)
				}
				if err = turns.Consume(ctx, l, view.Pending[1], store.TurnResult{Clock: 1}); err != nil {
					t.Fatal(err)
				}
				if err = turns.Join(ctx, l, view.Pending[0]); !errors.Is(err, store.ErrTurnConflict) {
					t.Fatalf("join with stale version = %v, want conflict", err)
				}
				after, err := turns.Inspect(ctx, key)
				if err != nil || after.Version != view.Version+1 || len(after.Pending) != 1 || after.Pending[0].Raw != view.Pending[0].Raw {
					t.Fatalf("consuming a non-head entry changed its neighbor: view=%+v err=%v", after, err)
				}
				if _, err := turns.Relinquish(ctx, l, false); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
			wdAcquireAndAckContext(ctx, t, turns, key, store.TurnControl{MessageID: "owner", Payload: `{"text":"hi"}`})
			deleteSessionLease(ctx, t, client, turns, key)
			makeRecoveryEntryDueNow(ctx, t, client, turns, key, past)

			claimRes, err := turns.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{
				Now:      now,
				ClaimTTL: 10 * time.Second,
			})
			if err != nil || claimRes.Claim == nil {
				t.Fatalf("ClaimDueRecovery = (%+v, %v)", claimRes, err)
			}

			tc.mutate(t, key, *claimRes.Claim)
			if valid, verifyErr := turns.VerifyRecoveryClaim(ctx, *claimRes.Claim); verifyErr != nil || valid {
				t.Fatalf("claim survived mutation: valid=%t err=%v", valid, verifyErr)
			}

			applyRes, err := turns.ApplyRecoveryClaim(ctx, *claimRes.Claim, store.RecoveryDecision{
				Action:      store.RecoveryActionWake,
				Now:         now,
				BaseBackoff: 5 * time.Second,
				MaxBackoff:  30 * time.Second,
			})
			if err != nil || !applyRes.Stale || applyRes.Wake {
				t.Fatalf("%s: ApplyRecoveryClaim = (%+v, %v), want Stale=true Wake=false", tc.name, applyRes, err)
			}
		})
	}
}

func TestWatchdogFailureRetentionExactBackoffAndReceiptTTL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}

	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	if _, err = turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: "m1", Payload: `{"text":"hi"}`}); err != nil {
		t.Fatal(err)
	}
	baseKey, err := turns.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	// Active lease with high backoff score must NOT have its ZSET score shortened by ClaimDueRecovery.
	lActive, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatal(err)
	}
	baseNow := time.Now().Add(2 * time.Minute).Truncate(time.Millisecond)
	highScore := baseNow.Add(120 * time.Second)
	makeRecoveryEntryDueNow(ctx, t, client, turns, key, highScore)
	// Before highScore: returns Skipped without shortening score.
	if skipRes, skipErr := turns.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{Now: baseNow, ClaimTTL: 5 * time.Second}); skipErr != nil || !skipRes.Skipped {
		t.Fatalf("future active-lease claim = (%+v, %v), want Skipped=true", skipRes, skipErr)
	}
	if gotScore, okScore, scoreErr := recoveryScoreMillis(ctx, t, client, turns, key); scoreErr != nil || !okScore || gotScore != highScore.UnixMilli() {
		t.Fatalf("future active-lease score mutated to (%d, %t, %v), want preserved %d", gotScore, okScore, scoreErr, highScore.UnixMilli())
	}
	// Even when checkNow == highScore while lease is active (20s PTTL), targetDue stays >= highScore!
	if activeRes, activeErr := turns.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{Now: highScore, ClaimTTL: 5 * time.Second}); activeErr != nil || !activeRes.LeaseActive {
		t.Fatalf("due active-lease claim = (%+v, %v), want LeaseActive=true", activeRes, activeErr)
	}
	if gotScore, okScore, scoreErr := recoveryScoreMillis(ctx, t, client, turns, key); scoreErr != nil || !okScore || gotScore < highScore.UnixMilli() {
		t.Fatalf("active-lease claim shortened score from %d to (%d, %t, %v)", highScore.UnixMilli(), gotScore, okScore, scoreErr)
	}
	_ = lActive
	deleteSessionLease(ctx, t, client, turns, key)

	curNow := baseNow
	makeRecoveryEntryDueNow(ctx, t, client, turns, key, curNow.Add(-time.Second))
	// Shorten customer receipt TTL to 30s to prove Watchdog backoff refreshes customer receipts.
	if err = raw.Do(ctx, raw.B().Expire().Key(baseKey+":receipt:m1").Seconds(30).Build()).Error(); err != nil {
		t.Fatal(err)
	}

	failInspect := true
	failRiver := false
	wakes := 0
	wd := watchdog.New(
		turns,
		func(_ context.Context, claim store.RecoveryClaim) (watchdog.RecoverySnapshot, error) {
			if failInspect {
				return watchdog.RecoverySnapshot{}, errors.New("pg timeout")
			}
			return watchdog.RecoverySnapshot{
				Exists:  true,
				Session: domain.Session{TenantID: claim.TenantID, ID: claim.SessionID, TurnClock: 1, TurnOpen: true, MainTrackCommitIndex: 2},
				State:   domain.AgentState{Stage: domain.StateStageToolPending},
			}, nil
		},
		func(_ context.Context, _ domain.WakeupRequest) error {
			if failRiver {
				return apperr.New(apperr.KindDependency, public.CodeStoreFailed, "river down")
			}
			wakes++
			return nil
		},
		watchdog.Config{
			Now:          func() time.Time { return curNow },
			BaseBackoff:  10 * time.Second,
			MaxBackoff:   25 * time.Second,
			ProbeTimeout: 2 * time.Second,
			ClaimTTL:     5 * time.Second,
		},
	)

	// Sweep 1: inspect error -> wd_attempts=1, exact ZSET score = curNow + 10s, receipt TTL refreshed > 7000s!
	rep, err := wd.Sweep(ctx)
	if err != nil || rep.InspectErrors != 1 || !isInRecoveryIndex(ctx, t, client, turns, key) {
		t.Fatalf("inspect error sweep = (%+v, %v)", rep, err)
	}
	score1, okScore1, scoreErr1 := recoveryScoreMillis(ctx, t, client, turns, key)
	wantScore1 := curNow.Add(10 * time.Second).UnixMilli()
	if scoreErr1 != nil || !okScore1 || score1 != wantScore1 {
		t.Fatalf("sweep 1 ZSCORE = (%d, %t, %v), want exact %d (+10s)", score1, okScore1, scoreErr1, wantScore1)
	}
	att1, _ := raw.Do(ctx, raw.B().Hget().Key(baseKey).Field("wd_attempts").Build()).AsInt64()
	if att1 != 1 {
		t.Fatalf("sweep 1 wd_attempts = %d, want 1", att1)
	}
	if ttl1, _ := raw.Do(ctx, raw.B().Ttl().Key(baseKey+":receipt:m1").Build()).AsInt64(); ttl1 <= 7000 {
		t.Fatalf("customer receipt TTL after Watchdog backoff = %d, want refreshed > 7000s", ttl1)
	}
	// 1ms before due must NOT be claimable!
	if earlyRes, earlyErr := turns.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{Now: time.UnixMilli(wantScore1 - 1), ClaimTTL: 5 * time.Second}); earlyErr != nil || !earlyRes.Skipped {
		t.Fatalf("claim 1ms before backoff deadline = (%+v, %v), want Skipped=true", earlyRes, earlyErr)
	}

	// Sweep 2 at exact due time (+10s): River fails transiently -> wd_attempts=2 (NOT reset by RecoveryResume enqueue!), exact score = curNow + 20s!
	curNow = time.UnixMilli(wantScore1)
	failInspect = false
	failRiver = true
	rep, err = wd.Sweep(ctx)
	if err != nil || rep.TransientErrors != 1 {
		t.Fatalf("river failure sweep = (%+v, %v)", rep, err)
	}
	score2, okScore2, scoreErr2 := recoveryScoreMillis(ctx, t, client, turns, key)
	wantScore2 := curNow.Add(20 * time.Second).UnixMilli()
	if scoreErr2 != nil || !okScore2 || score2 != wantScore2 {
		t.Fatalf("sweep 2 ZSCORE = (%d, %t, %v), want exact %d (+20s)", score2, okScore2, scoreErr2, wantScore2)
	}
	att2, _ := raw.Do(ctx, raw.B().Hget().Key(baseKey).Field("wd_attempts").Build()).AsInt64()
	if att2 != 2 {
		t.Fatalf("sweep 2 wd_attempts = %d, want 2 (Watchdog RecoveryResume must not reset wd_attempts)", att2)
	}

	// Sweep 3 at exact due time (+20s): River recovers -> wd_attempts=3, capped at MaxBackoff (+25s)!
	curNow = time.UnixMilli(wantScore2)
	failRiver = false
	rep, err = wd.Sweep(ctx)
	if err != nil || rep.Woken != 1 || wakes != 1 {
		t.Fatalf("recovery sweep = (%+v, %v) wakes=%d", rep, err, wakes)
	}
	score3, okScore3, scoreErr3 := recoveryScoreMillis(ctx, t, client, turns, key)
	wantScore3 := curNow.Add(25 * time.Second).UnixMilli()
	if scoreErr3 != nil || !okScore3 || score3 != wantScore3 {
		t.Fatalf("sweep 3 ZSCORE = (%d, %t, %v), want capped %d (+25s MaxBackoff)", score3, okScore3, scoreErr3, wantScore3)
	}

	// Crash after ClaimDueRecovery without Apply: rediscovered after ClaimTTL (5s).
	curNow = time.UnixMilli(wantScore3)
	claimRes, err := turns.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{Now: curNow, ClaimTTL: 5 * time.Second})
	if err != nil || claimRes.Claim == nil {
		t.Fatalf("simulated crash claim = (%+v, %v)", claimRes, err)
	}
	if rep, err := wd.Sweep(ctx); err != nil || rep.Woken != 0 {
		t.Fatalf("within ClaimTTL sweep = (%+v, %v), want Woken=0", rep, err)
	}
	curNow = curNow.Add(5 * time.Second)
	if rep, err := wd.Sweep(ctx); err != nil || rep.Woken != 1 || wakes != 2 {
		t.Fatalf("post-ClaimTTL rediscovery = (%+v, %v) wakes=%d, want Woken=1 wakes=2", rep, err, wakes)
	}
	if res, applyErr := turns.ApplyRecoveryClaim(ctx, *claimRes.Claim, store.RecoveryDecision{Action: store.RecoveryActionWake, Now: curNow}); applyErr != nil || !res.Stale || res.Wake {
		t.Fatalf("expired claimant applied after takeover: result=%+v err=%v", res, applyErr)
	}
}

// Both replicas must observe the same due member before either can run the real claim script.
func (s *competingWatchdogStore) ClaimDueRecovery(ctx context.Context, key store.TurnKey, opts store.RecoveryClaimOptions) (store.RecoveryClaimResult, error) {
	if s.arrivals.Add(1) == 2 {
		close(s.ready)
	}
	select {
	case <-s.ready:
		return s.TurnStore.ClaimDueRecovery(ctx, key, opts)
	case <-ctx.Done():
		return store.RecoveryClaimResult{}, ctx.Err()
	}
}

func TestWatchdogReplicasCompeteForOneClaimAndDrainIndependently(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	now := time.Now().Truncate(time.Millisecond)
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: "input", Payload: `{"text":"hi"}`}); err != nil {
		t.Fatal(err)
	}
	makeRecoveryEntryDueNow(ctx, t, client, turns, key, now)
	shared := &competingWatchdogStore{TurnStore: turns, ready: make(chan struct{})}
	var probes, wakes atomic.Int32
	inspect := func(_ context.Context, claim store.RecoveryClaim) (watchdog.RecoverySnapshot, error) {
		probes.Add(1)
		if claim.TurnKey != key || len(claim.Pending) != 1 || claim.Pending[0].MessageID != "input" {
			return watchdog.RecoverySnapshot{}, errors.New("unexpected recovery claim")
		}
		return watchdog.RecoverySnapshot{Exists: true, Session: domain.Session{TenantID: key.TenantID, ID: key.SessionID}}, nil
	}
	enqueue := func(_ context.Context, req domain.WakeupRequest) error {
		if req.TenantID != key.TenantID || req.SessionID != key.SessionID || req.Reason != domain.WakeupReasonRecovery {
			return errors.New("unexpected recovery wakeup")
		}
		wakes.Add(1)
		return nil
	}
	newReplica := func(m *telemetrytest.Providers) *watchdog.Watchdog {
		return watchdog.New(shared, inspect, enqueue, watchdog.Config{
			Interval: 50 * time.Millisecond, Now: func() time.Time { return now }, MeterProvider: m.MeterProvider,
		})
	}
	ma, mb := telemetrytest.NewProviders(t), telemetrytest.NewProviders(t)
	a, b := newReplica(ma), newReplica(mb)
	var reports [2]watchdog.SweepReport
	var errs [2]error
	var sweep sync.WaitGroup
	for i, replica := range []*watchdog.Watchdog{a, b} {
		sweep.Go(func() { reports[i], errs[i] = replica.Sweep(ctx) })
	}
	sweep.Wait()
	if errs[0] != nil || errs[1] != nil || reports[0].Scanned != 1 || reports[1].Scanned != 1 ||
		reports[0].Woken+reports[1].Woken != 1 || reports[0].Skipped+reports[1].Skipped != 1 ||
		shared.arrivals.Load() != 2 || probes.Load() != 1 || wakes.Load() != 1 {
		t.Fatalf("two claims must produce one inspection and wake: reports=%+v errors=%v arrivals=%d probes=%d wakes=%d", reports, errs, shared.arrivals.Load(), probes.Load(), wakes.Load())
	}
	for _, replica := range []*watchdog.Watchdog{a, b} {
		if replica.Ready() {
			t.Fatal("a manual sweep must not mark a stopped loop ready")
		}
		if err := replica.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = replica.Stop(context.WithoutCancel(ctx)) })
	}
	deadline := time.Now().Add(3 * time.Second)
	bothSwept := func() bool {
		return a.Ready() && b.Ready() && ma.CounterInt64(t, "agentsession.watchdog.sweeps") >= 2 && mb.CounterInt64(t, "agentsession.watchdog.sweeps") >= 2
	}
	for time.Now().Before(deadline) && !bothSwept() {
		time.Sleep(10 * time.Millisecond)
	}
	if !bothSwept() {
		t.Fatalf("both background loops must sweep: a=%+v b=%+v", ma.CollectMetrics(t), mb.CollectMetrics(t))
	}
	stop := func(replica *watchdog.Watchdog) {
		t.Helper()
		if err := replica.Stop(ctx); err != nil || replica.Ready() {
			t.Fatalf("stop: ready=%t err=%v", replica.Ready(), err)
		}
		select {
		case <-replica.Done():
		default:
			t.Fatal("Stop returned before the loop exited")
		}
	}
	stop(a)
	woken := func() int64 {
		return mb.CounterInt64(t, "agentsession.watchdog.entries", attribute.String("outcome", "woken"))
	}
	before := woken()
	makeRecoveryEntryDueNow(ctx, t, client, turns, key, now)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && woken() == before {
		time.Sleep(10 * time.Millisecond)
	}
	if !b.Ready() || woken() != before+1 || probes.Load() != 2 || wakes.Load() != 2 {
		t.Fatalf("surviving replica failed to wake the next due entry: b=%d probes=%d wakes=%d", woken(), probes.Load(), wakes.Load())
	}
	stop(b)
}

func TestWatchdogTwoTenantForceRLSRealRiverAndRedisCluster(t *testing.T) {
	t.Parallel()
	testDB, pools, st := openTestEnv(t)
	ctx := t.Context()

	// Real isolated River schema migration + production agentjobs.WakeupEnqueuer under role_worker.
	wakeCfg := agentsession.DefaultWakeupConfig()
	wakeCfg.WakeupRiverSchema = public.DefaultWakeupRiverSchema
	if err := jobs.MigrateWithConfig(ctx, migrateConfigFor(testDB), wakeCfg.RiverMigrateOptions(app.IsolatedWorkerRiverMigrateOptions())); err != nil {
		t.Fatal(err)
	}
	rawEnqueuer, err := jobs.NewEnqueuer(pools.Worker, jobs.WithSchema(wakeCfg.WakeupRiverSchema))
	if err != nil {
		t.Fatal(err)
	}
	riverEnqueuer := agentjobs.NewWakeupEnqueuer(rawEnqueuer, wakeCfg.WakeupMaxAttempts)

	// Connect to real 3-master Redis 8 Cluster (with per-prefix cleanup registered in NewClient).
	clusterClient := redistest.ConnectCluster(t).NewClient(t)
	turns := store.NewTurnStore(clusterClient)
	raw, err := clusterClient.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}

	tenantA, tenantB := uuid.NewV7(), uuid.NewV7()
	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test",
	}

	kA := store.TurnKey{TenantID: tenantA, SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, kA, false,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "a1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "a"}}}}},
		[]store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
	)
	kB := store.TurnKey{TenantID: tenantB, SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, kB, true,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "b1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "b"}}}}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
			InstanceID: "bi1", CallID: "bc1", Name: "spawn_terminal", Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"cmd":"pwd"}`),
		}}}}},
	)

	// True PostgreSQL FORCE RLS test: set PG transaction tenant GUC to tenantA, while deliberately
	// querying SQL WHERE tenant_id = tenantB AND id = kB.SessionID. Only FORCE RLS blocks this read!
	if err = pools.Worker.WithinTenantRead(ctx, tenantA, func(rCtx context.Context, r db.Reader) error {
		_, getErr := st.GetSession(rCtx, r, tenantB, kB.SessionID)
		if !turncontrol.MissingSession(getErr) {
			t.Fatalf("FORCE RLS failed to block tenantB read inside tenantA tx: err=%v", getErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().Add(time.Minute)
	past := now.Add(-10 * time.Second)
	makeRecoveryEntryDueNow(ctx, t, clusterClient, turns, kA, past)
	makeRecoveryEntryDueNow(ctx, t, clusterClient, turns, kB, past)

	inspector := watchdog.NewSessionInspector(pools.Worker, turns)
	wd := watchdog.New(turns, inspector, riverEnqueuer.Dispatch, watchdog.Config{
		Now:         func() time.Time { return now },
		BaseBackoff: 5 * time.Second,
		MaxBackoff:  30 * time.Second,
		ClaimTTL:    15 * time.Second,
	})

	// Sweep 1: removes kA, enqueues kB wakeup directly into real isolated River schema table!
	rep, err := wd.Sweep(ctx)
	if err != nil || rep.Removed != 1 || rep.Woken != 1 {
		t.Fatalf("Redis Cluster + River sweep = (%+v, %v), want Removed=1 Woken=1", rep, err)
	}
	// Trigger a second sweep after backoff while River worker is stopped to verify real River deduplication (still 1 row!).
	now = now.Add(10 * time.Second)
	if rep2, rep2Err := wd.Sweep(ctx); rep2Err != nil || rep2.Woken != 1 {
		t.Fatalf("2nd sweep for River dedup = (%+v, %v), want Woken=1", rep2, rep2Err)
	}
	var jobCount int
	if err = pools.Worker.RawPool().QueryRow(ctx, `SELECT count(*) FROM agentcore_jobs.river_job WHERE kind = $1`, public.WakeupJobKind).Scan(&jobCount); err != nil {
		t.Fatalf("query river_job table: %v", err)
	}
	if jobCount != 1 {
		t.Fatalf("real River job row count after 2 Watchdog sweeps = %d, want 1 (deduplicated)", jobCount)
	}

	// Verify bucket recovery ZSET on the real 3-master cluster has persistent TTL (-1).
	recKeyB, err := turns.RecoveryKey(store.RecoveryBucketFor(kB))
	if err != nil {
		t.Fatal(err)
	}
	ttlB, err := raw.Do(ctx, raw.B().Ttl().Key(recKeyB).Build()).AsInt64()
	if err != nil || ttlB != -1 {
		t.Fatalf("cluster recovery ZSET TTL(%s) = (%d, %v), want (-1, nil)", recKeyB, ttlB, err)
	}

	// Consume the coalesced job from the same schema and check its durable effects.
	r := runner.New(pools.Worker, st, &wdScriptedModel{profile: defaultTestProfile()}, turns, riverEnqueuer.Dispatch, nil, 4)
	if err = r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop(context.WithoutCancel(ctx)) })

	reg := jobs.NewRegistry()
	agentjobs.RegisterWakeupWorkers(reg, agentjobs.WakeupWorkerOptions{
		Workers: 2,
		Timeout: 10 * time.Second,
		Handler: r.Wake,
	})
	wCfg := jobs.DefaultWorkerConfig()
	wCfg.Schema = wakeCfg.WakeupRiverSchema
	wCfg.PeriodicSchedulerDisabled = true
	wCfg.FetchOnlyKnownKinds = true
	wCfg.QueueWorkers = map[string]int{public.WakeupQueueName: 2}
	riverClient, err := jobs.NewWorkerClient(pools.Worker, reg, wCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = riverClient.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = riverClient.Stop(context.WithoutCancel(ctx)) })

	// Wait for real River consumer -> Runner -> PG completion of kB without swallowing read errors.
	deadline := time.Now().Add(10 * time.Second)
	recovered := false
	var lastReadErr error
	for time.Now().Before(deadline) {
		var (
			found bool
			open  bool
		)
		readErr := pools.Worker.WithinTenantRead(ctx, tenantB, func(rCtx context.Context, rd db.Reader) error {
			sess, getErr := st.GetSession(rCtx, rd, tenantB, kB.SessionID)
			if getErr != nil {
				return getErr
			}
			found = true
			open = sess.TurnOpen
			return nil
		})
		if readErr != nil {
			lastReadErr = readErr
			time.Sleep(25 * time.Millisecond)
			continue
		}
		lastReadErr = nil
		if found && !open {
			recovered = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !recovered {
		t.Fatalf("real River worker did not recover and close kB within 10s (lastReadErr=%v)", lastReadErr)
	}
	// Verify PG persisted exact recovery commits (SettlementCancelled + Resume(Recovery) + CompletedSuccess).
	if err = pools.Worker.WithinTenantRead(ctx, tenantB, func(rCtx context.Context, rd db.Reader) error {
		sess, getErr := st.GetSession(rCtx, rd, tenantB, kB.SessionID)
		if getErr != nil {
			return getErr
		}
		if sess.TurnOpen {
			t.Fatal("expected kB TurnOpen=false after River recovery")
		}
		recs, _, listErr := st.ListCommitPage(rCtx, rd, store.ListCommitsRangeParams{
			TenantID: tenantB, SessionID: kB.SessionID, GroupLimit: 64,
			ExpectedRevertClock: &sess.RevertClock,
			Range:               store.CommitRange{AfterCommitIndex: 0, UpToCommitIndex: &sess.HeadCommitIndex},
		})
		if listErr != nil {
			return listErr
		}
		var sawCancelled, sawRecoveryResume, sawCompleted bool
		for _, rec := range recs {
			switch rec.CommitType {
			case domain.CommitTypeWorkCompletedTool:
				if p, okCast := rec.Payload.(domain.CompletedToolPayload); okCast && p.SettlementKind == domain.SettlementCancelled {
					sawCancelled = true
				}
			case domain.CommitTypeResume:
				if p, okCast := rec.Payload.(domain.ResumePayload); okCast && p.Reason == domain.ResumeReasonRecovery {
					sawRecoveryResume = true
				}
			case domain.CommitTypeCompletedSuccess:
				sawCompleted = true
			default:
			}
		}
		if !sawCancelled || !sawRecoveryResume || !sawCompleted {
			t.Fatalf("River recovery commits incomplete: cancelled=%t resume=%t completed=%t", sawCancelled, sawRecoveryResume, sawCompleted)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Verify Redis coordination state and recovery index are fully cleaned up after Finish.
	redisCleaned := false
	var lastCleanErr error
	cleanDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(cleanDeadline) {
		vB, inspErr := turns.Inspect(ctx, kB)
		if inspErr != nil {
			lastCleanErr = inspErr
			time.Sleep(25 * time.Millisecond)
			continue
		}
		_, inRec, recErr := recoveryScoreMillis(ctx, t, clusterClient, turns, kB)
		if recErr != nil {
			lastCleanErr = recErr
			time.Sleep(25 * time.Millisecond)
			continue
		}
		lastCleanErr = nil
		if !vB.Running && vB.MessageID == "" && len(vB.Pending) == 0 && vB.Cancel == nil && !inRec {
			redisCleaned = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !redisCleaned {
		vB, inspErr := turns.Inspect(ctx, kB)
		_, inRec, recErr := recoveryScoreMillis(ctx, t, clusterClient, turns, kB)
		t.Fatalf("kB Redis state not cleaned after River recovery: view=%+v inspErr=%v inRecovery=%t recErr=%v lastErr=%v",
			vB, inspErr, inRec, recErr, lastCleanErr)
	}
	if err := wd.Stop(ctx); err != nil {
		t.Fatalf("Watchdog Stop on cluster: %v", err)
	}
}

func TestWatchdogHasNoQueueInjection(t *testing.T) {
	t.Parallel()
	deps := reflect.TypeFor[agentsession.WatchdogDependencies]()
	for field := range deps.Fields() {
		switch field.Name {
		case "Redis", "Logger", "MeterProvider", "Now":
		default:
			t.Fatalf("unexpected standalone watchdog dependency: %s", field.Name)
		}
	}
	if _, configurable := reflect.TypeFor[agentsession.WatchdogConfig]().FieldByName("WakeupRiverSchema"); configurable {
		t.Fatal("the standalone watchdog must not accept a River schema override")
	}
	if ttl := agentsession.DefaultWatchdogConfig().ClaimTTL; ttl != 15*time.Second {
		t.Fatalf("default claim TTL = %s, want 15s", ttl)
	}
}

func TestDecoupledStandaloneWatchdogWakesStandaloneAgentWorker(t *testing.T) {
	t.Parallel()
	testDB, pools, st := openTestEnv(t)
	ctx := t.Context()

	shared := app.IsolatedWorkerRiverMigrateOptions()
	if err := jobs.MigrateWithConfig(ctx, migrateConfigFor(testDB), shared); err != nil {
		t.Fatalf("migrate public River schema: %v", err)
	}
	wakeCfg := agentsession.DefaultWakeupConfig()
	wakeCfg.WakeupRiverSchema = public.DefaultWakeupRiverSchema
	wakeCfg.WakeupWorkers = 2
	if err := jobs.MigrateWithConfig(ctx, migrateConfigFor(testDB), wakeCfg.RiverMigrateOptions(shared)); err != nil {
		t.Fatalf("migrate isolated River schema: %v", err)
	}
	rawEnqueuer, err := jobs.NewEnqueuer(pools.Worker, jobs.WithSchema(wakeCfg.WakeupRiverSchema))
	if err != nil {
		t.Fatalf("create isolated River enqueuer: %v", err)
	}

	redisClient := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(redisClient)
	rawRedis, err := redisClient.Raw(ctx)
	if err != nil {
		t.Fatalf("redis raw client: %v", err)
	}

	tenantID := uuid.NewV7()
	k := store.TurnKey{TenantID: tenantID, SessionID: public.NewSessionID()}
	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test",
	}
	// The model result is durable, but the worker crashed before closing the turn and settling the client.
	seedSessionCommits(t, pools.Worker, st, k, true,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "u1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hi"}}}}},
		[]store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
	)
	wdAcquireAndAck(t, turns, k, store.TurnControl{MessageID: "u1", Payload: `{"text":"hi"}`})
	deleteSessionLease(ctx, t, redisClient, turns, k)
	var clockBefore, headBefore int64
	if err = pools.Worker.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, rd db.Reader) error {
		sess, getErr := st.GetSession(rCtx, rd, tenantID, k.SessionID)
		if getErr != nil {
			return getErr
		}
		clockBefore = sess.TurnClock
		headBefore = sess.HeadCommitIndex
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	stateKey, err := turns.StateKey(k)
	if err != nil {
		t.Fatalf("state key: %v", err)
	}
	dueAt := time.Now().Add(-10 * time.Second)
	makeRecoveryEntryDueNow(ctx, t, redisClient, turns, k, dueAt)

	// The worker consumes River jobs but does not scan the Redis recovery index.
	workerMod := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
		Pool:           pools.Worker,
		Redis:          redisClient,
		Worker:         true,
		WakeupConfig:   wakeCfg,
		WakeupEnqueuer: rawEnqueuer,
	})
	t.Cleanup(func() { _ = workerMod.Close() })

	baseWorkerCfg := jobs.DefaultWorkerConfig()
	baseWorkerCfg.FetchPollInterval = 40 * time.Millisecond
	baseWorkerCfg.FetchCooldown = 10 * time.Millisecond
	baseWorkerCfg.DrainTimeout = 5 * time.Second
	workerDrainer, err := workerMod.StartWakeupWorker(ctx, baseWorkerCfg)
	if err != nil {
		t.Fatalf("StartWakeupWorker: %v", err)
	}
	t.Cleanup(func() { _ = workerDrainer.Wait(context.WithoutCancel(ctx)) })

	time.Sleep(250 * time.Millisecond)
	var preJobs int
	if err = pools.Worker.RawPool().QueryRow(ctx, `SELECT count(*) FROM agentcore_jobs.river_job WHERE kind = $1`, public.WakeupJobKind).Scan(&preJobs); err != nil {
		t.Fatalf("count pre-watchdog river jobs: %v", err)
	}
	if preJobs != 0 {
		t.Fatalf("standalone agent-worker enqueued %d wakeup jobs without Watchdog; expected 0", preJobs)
	}
	if score, inRec, recErr := recoveryScoreMillis(ctx, t, redisClient, turns, k); recErr != nil || !inRec || score != dueAt.UnixMilli() {
		t.Fatalf("expected overdue recovery score untouched before Watchdog starts: score=%d inRec=%t err=%v want=%d", score, inRec, recErr, dueAt.UnixMilli())
	}
	if claimVal, claimErr := rawRedis.Do(ctx, rawRedis.B().Hget().Key(stateKey).Field("wd_claim").Build()).ToString(); !rueidis.IsRedisNil(claimErr) {
		t.Fatalf("expected no wd_claim written by standalone agent-worker, got val=%q err=%v", claimVal, claimErr)
	}
	if view, inspectErr := turns.Inspect(ctx, k); inspectErr != nil || view.Running || view.MessageID != "u1" || view.Scope == store.ScopeSystem || len(view.Pending) != 0 {
		t.Fatalf("worker touched abandoned owner before wakeup: view=%+v err=%v", view, inspectErr)
	}
	if page, readErr := turns.Read(ctx, k, "u1", ""); readErr != nil || page.Result != nil {
		t.Fatalf("expected unsettled client receipt before wakeup: page=%+v err=%v", page, readErr)
	}
	if err = pools.Worker.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, rd db.Reader) error {
		sess, getErr := st.GetSession(rCtx, rd, tenantID, k.SessionID)
		if getErr != nil {
			return getErr
		}
		if !sess.TurnOpen {
			t.Fatal("expected session TurnOpen=true before standalone Watchdog starts")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Phase 2: Start standalone least-privilege WatchdogModule (zero LLM config, zero Runner, zero River consumer).
	wdCfg := agentsession.DefaultWatchdogConfig()
	wdCfg.Interval = 50 * time.Millisecond
	wdCfg.ProbeTimeout = 5 * time.Second
	wdMod, err := agentsession.NewWatchdog(wdCfg, pools.Worker, agentsession.WatchdogDependencies{
		Redis: redisClient,
	})
	if err != nil {
		t.Fatalf("NewWatchdog: %v", err)
	}
	t.Cleanup(func() { _ = wdMod.Close() })
	if !wdMod.Configured() || wdMod.Ready() {
		t.Fatal("watchdog should be configured but not ready before Start")
	}
	wdDrainer, err := wdMod.Start(ctx, 5*time.Second)
	if err != nil {
		t.Fatalf("WatchdogModule.Start: %v", err)
	}

	// A sealed PostgreSQL turn alone does not prove the worker received a job.
	deadline := time.Now().Add(10 * time.Second)
	recovered := false
	var lastErr error
	for time.Now().Before(deadline) {
		var open bool
		var clock, head int64
		readErr := pools.Worker.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, rd db.Reader) error {
			sess, getErr := st.GetSession(rCtx, rd, tenantID, k.SessionID)
			if getErr != nil {
				return getErr
			}
			open = sess.TurnOpen
			clock = sess.TurnClock
			head = sess.HeadCommitIndex
			return nil
		})
		if readErr != nil {
			lastErr = readErr
			time.Sleep(25 * time.Millisecond)
			continue
		}
		lastErr = nil
		if !open && wdMod.Ready() {
			if clock != clockBefore || head != headBefore {
				t.Fatalf("recovery changed clock or history: got (%d, %d), want (%d, %d)", clock, head, clockBefore, headBefore)
			}
			recovered = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !recovered {
		t.Fatalf("decoupled Watchdog -> River -> agent-worker did not close turn within 10s (lastErr=%v)", lastErr)
	}

	// Check the actual queue and arguments, not just the existence of a River row.
	jobDeadline := time.Now().Add(3 * time.Second)
	var completedJobs int
	for time.Now().Before(jobDeadline) {
		if err = pools.Worker.RawPool().QueryRow(
			ctx,
			`SELECT count(*) FROM agentcore_jobs.river_job
			 WHERE kind = $1 AND queue = $2 AND state = 'completed'
			 AND args->>'tenant_id' = $3 AND args->>'session_id' = $4 AND args->>'reason' = $5`,
			public.WakeupJobKind, public.WakeupQueueName, tenantID.String(), k.SessionID.String(), string(domain.WakeupReasonRecovery),
		).Scan(&completedJobs); err != nil {
			t.Fatalf("query completed river_job rows: %v", err)
		}
		if completedJobs >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	var publicJobs, isolatedJobs int
	if err = testDB.OpenMigrator(t).QueryRow(ctx, `SELECT
		(SELECT count(*) FROM public.river_job WHERE kind = $1),
		(SELECT count(*) FROM agentcore_jobs.river_job WHERE kind = $1)`, public.WakeupJobKind).Scan(&publicJobs, &isolatedJobs); err != nil {
		t.Fatal(err)
	}
	if completedJobs != 1 || isolatedJobs != 1 || publicJobs != 0 {
		t.Fatalf("watchdog wakeups: public=%d agentcore_jobs=%d matching completed=%d, want 0, 1, 1", publicJobs, isolatedJobs, completedJobs)
	}

	// Verify Redis recovery entry and state are cleaned up after finish.
	cleanDeadline := time.Now().Add(3 * time.Second)
	redisCleaned := false
	for time.Now().Before(cleanDeadline) {
		v, inspErr := turns.Inspect(ctx, k)
		_, inRec, recErr := recoveryScoreMillis(ctx, t, redisClient, turns, k)
		if inspErr == nil && recErr == nil && !v.Running && !v.Active() && !inRec {
			redisCleaned = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !redisCleaned {
		t.Fatal("expected Redis state and recovery index to be cleaned after decoupled recovery")
	}

	if page, readErr := turns.Read(ctx, k, "u1", ""); readErr != nil || page.Result == nil || page.Result.Code != "" || page.Result.Clock != clockBefore {
		t.Fatalf("standalone worker failed to settle client receipt: page=%+v err=%v", page, readErr)
	}

	// Drain the producer before stopping the worker.
	if err := wdDrainer.Wait(ctx); err != nil {
		t.Fatalf("wdDrainer.Wait: %v", err)
	}
	select {
	case <-wdMod.Done():
	default:
		t.Fatal("expected WatchdogModule.Done() closed immediately after wdDrainer.Wait returned")
	}
	if wdMod.Ready() {
		t.Fatal("watchdog still ready after drain")
	}
	if exists, exErr := rawRedis.Do(ctx, rawRedis.B().Hexists().Key(stateKey).Field("wd_claim").Build()).AsInt64(); exErr != nil || exists != 0 {
		t.Fatalf("unexpected residual claim after drain: exists=%d err=%v", exists, exErr)
	}
	if err := wdMod.Close(); err != nil {
		t.Fatalf("idempotent wdMod.Close after drain: %v", err)
	}
	if err := workerDrainer.Wait(ctx); err != nil {
		t.Fatalf("workerDrainer.Wait: %v", err)
	}
}

func recoveryKeyInBucket(tenantID uuid.UUID, bucket uint8) store.TurnKey {
	for {
		k := store.TurnKey{TenantID: tenantID, SessionID: public.NewSessionID()}
		if store.RecoveryBucketFor(k) == bucket {
			return k
		}
	}
}

func seedRecoveryTail(t *testing.T, pool *db.Pool, st *store.Store, key store.TurnKey) {
	t.Helper()
	settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}
	seedSessionCommits(t, pool, st, key, true,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "tail", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hi"}}}}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
			InstanceID: "i1", CallID: "c1", Name: "bash", Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"cmd":"true"}`),
		}}}}},
	)
}

// Only discovery is wrapped for fault injection. Inspect and apply against the real stores.
func sweepRecoveryPages(t *testing.T, pool *db.Pool, turns *store.TurnStore, index watchdog.RecoveryStore, now time.Time, limit int) (watchdog.SweepReport, []public.SessionID) {
	t.Helper()
	var woken []public.SessionID
	wd := watchdog.New(index, watchdog.NewSessionInspector(pool, turns), func(_ context.Context, req domain.WakeupRequest) error {
		woken = append(woken, req.SessionID)
		return nil
	}, watchdog.Config{Now: func() time.Time { return now }, PerBucketLimit: limit})
	report, err := wd.Sweep(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return report, woken
}

func TestWatchdogCorruptPrefixNeverStarvesHealthyEntry(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	ctx := t.Context()

	redisClient := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(redisClient)
	raw, err := redisClient.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}

	tenantID := uuid.NewV7()
	const targetBucket uint8 = 11
	baseNow := time.Now().Add(time.Minute)
	corruptDue := baseNow.Add(-20 * time.Second)
	healthyDue := baseNow.Add(-10 * time.Second)

	// The first page contains only unreadable control envelopes.
	corruptKeys := make([]store.TurnKey, watchdog.DefaultPerBucketLimit)
	for i := range corruptKeys {
		k := recoveryKeyInBucket(tenantID, targetBucket)
		stateKey, skErr := turns.StateKey(k)
		if skErr != nil {
			t.Fatal(skErr)
		}
		if rpushErr := raw.Do(ctx, raw.B().Rpush().Key(stateKey+":controls").Element("broken-single-element").Build()).Error(); rpushErr != nil {
			t.Fatal(rpushErr)
		}
		makeRecoveryEntryDueNow(ctx, t, redisClient, turns, k, corruptDue)
		corruptKeys[i] = k
	}

	healthyKey := recoveryKeyInBucket(tenantID, targetBucket)
	seedRecoveryTail(t, pools.Worker, st, healthyKey)
	makeRecoveryEntryDueNow(ctx, t, redisClient, turns, healthyKey, healthyDue)

	rep, wokenKeys := sweepRecoveryPages(t, pools.Worker, turns, turns, baseNow, watchdog.DefaultPerBucketLimit)
	total := len(corruptKeys) + 1
	if rep != (watchdog.SweepReport{Scanned: total, Woken: total}) {
		t.Fatalf("corrupt prefix sweep = %+v, want all %d woken without errors or deferrals", rep, total)
	}
	if len(wokenKeys) != total || wokenKeys[len(corruptKeys)] != healthyKey.SessionID {
		t.Fatalf("woken sessions = %v, want healthy session %s last", wokenKeys, healthyKey.SessionID)
	}

	// Each wake retains the ordinary retry deadline until a worker consumes the exact entry.
	for i, ck := range corruptKeys {
		if !slices.Contains(wokenKeys, ck.SessionID) {
			t.Fatalf("corrupt[%d] was not woken: %s", i, ck.SessionID)
		}
		view, inspectErr := turns.Inspect(ctx, ck)
		if inspectErr != nil || len(view.Pending) != 1 || !view.Pending[0].Corrupted || view.Pending[0].Raw != "broken-single-element" {
			t.Fatalf("corrupt[%d] not preserved for the runner: view=%+v err=%v", i, view, inspectErr)
		}
		score, inRec, recErr := recoveryScoreMillis(ctx, t, redisClient, turns, ck)
		if recErr != nil || !inRec || score != baseNow.Add(15*time.Second).UnixMilli() {
			t.Fatalf("corrupt[%d] score = (%d, inRec=%t, err=%v), want normal wake deadline", i, score, inRec, recErr)
		}
		stateKey, skErr := turns.StateKey(ck)
		if skErr != nil {
			t.Fatal(skErr)
		}
		attempts, attErr := raw.Do(ctx, raw.B().Hget().Key(stateKey).Field("wd_attempts").Build()).ToString()
		if attErr != nil || attempts != "1" {
			t.Fatalf("corrupt[%d] wd_attempts = (%q, %v), want (\"1\", nil)", i, attempts, attErr)
		}
	}
	var handoffs []domain.WakeupRequest
	model := &wdScriptedModel{profile: defaultTestProfile()}
	runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, corruptKeys[0], &handoffs)
	if model.calls != 0 || len(handoffs) != 0 || isInRecoveryIndex(ctx, t, redisClient, turns, corruptKeys[0]) {
		t.Fatalf("unidentifiable entry was not retired cleanly: calls=%d handoffs=%+v", model.calls, handoffs)
	}
}

func (f *failAfterRealAdvanceStore) ClaimDueRecovery(ctx context.Context, key store.TurnKey, opts store.RecoveryClaimOptions) (store.RecoveryClaimResult, error) {
	res, err := f.TurnStore.ClaimDueRecovery(ctx, key, opts)
	if key == f.failKey {
		return store.RecoveryClaimResult{}, errors.New("simulated lost reply after real Lua score advance")
	}
	return res, err
}

func TestWatchdogCorruptPayloadAndPostAdvanceErrorNeverSkipHealthyEntry(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	ctx := t.Context()

	redisClient := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(redisClient)
	raw, err := redisClient.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}

	tenantID := uuid.NewV7()
	const targetBucket uint8 = 12
	baseNow := time.Now().Add(time.Minute)
	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test",
	}

	nextBucketKey := func() store.TurnKey { return recoveryKeyInBucket(tenantID, targetBucket) }
	seedParked := func(client *kernelredis.Client, queue *store.TurnStore, due time.Time) store.TurnKey {
		t.Helper()
		k := nextBucketKey()
		seedSessionCommits(t, pools.Worker, st, k, false,
			[]store.CommitInput{{Payload: settings}, {SourceEventID: "p-in", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "done"}}}}},
			[]store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
		)
		makeRecoveryEntryDueNow(t.Context(), t, client, queue, k, due)
		return k
	}

	// Fill the first page with one removed entry, two damaged controls and a damaged stop.
	const pageSize = 4
	seedParked(redisClient, turns, baseNow.Add(-9*time.Second))
	badClockKey := nextBucketKey()
	if _, err = turns.AdmitControl(ctx, badClockKey, "", store.TurnControl{MessageID: "m-bad-clock", ExpectedTurnClock: 1, Payload: `{"text":"x"}`}); err != nil {
		t.Fatal(err)
	}
	badClockState, err := turns.StateKey(badClockKey)
	if err != nil {
		t.Fatal(err)
	}
	admitted, err := turns.Inspect(ctx, badClockKey)
	if err != nil || len(admitted.Pending) != 1 {
		t.Fatalf("inspect admitted clock: view=%+v err=%v", admitted, err)
	}
	// Preserve the delivery identity so the worker can settle the original receipt.
	damaged := strings.Replace(admitted.Pending[0].Raw, "\x001\x00", "\x00not-an-int\x00", 1)
	if err = raw.Do(ctx, raw.B().Lset().Key(badClockState+":controls").Index(0).Element(damaged).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	makeRecoveryEntryDueNow(ctx, t, redisClient, turns, badClockKey, baseNow.Add(-8*time.Second))

	badKindKey := nextBucketKey()
	seedSessionCommits(t, pools.Worker, st, badKindKey, true,
		[]store.CommitInput{{Payload: settings}, {SourceEventID: "resume-input", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "continue"}}}}},
	)
	if _, err = turns.AdmitControl(ctx, badKindKey, "", store.TurnControl{
		MessageID: "m-bad-kind", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"invalid_op"}}`,
	}); err != nil {
		t.Fatal(err)
	}
	makeRecoveryEntryDueNow(ctx, t, redisClient, turns, badKindKey, baseNow.Add(-7*time.Second))

	badCancelKey := nextBucketKey()
	badCancelState, err := turns.StateKey(badCancelKey)
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Hset().Key(badCancelState).FieldValue().FieldValue("cancel", `{"kind":"cancelled","abort_reason":"bogus_reason"}`).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	makeRecoveryEntryDueNow(ctx, t, redisClient, turns, badCancelKey, baseNow.Add(-6*time.Second))

	healthyKeyA := nextBucketKey()
	seedRecoveryTail(t, pools.Worker, st, healthyKeyA)
	makeRecoveryEntryDueNow(ctx, t, redisClient, turns, healthyKeyA, baseNow.Add(-5*time.Second))

	repA, wokenA := sweepRecoveryPages(t, pools.Worker, turns, turns, baseNow, pageSize)
	if repA != (watchdog.SweepReport{Scanned: pageSize + 1, Removed: 1, Woken: 3, Deferred: 1}) {
		t.Fatalf("mixed sweep = %+v", repA)
	}
	if want := []public.SessionID{badClockKey.SessionID, badKindKey.SessionID, healthyKeyA.SessionID}; !slices.Equal(wokenA, want) {
		t.Fatalf("mixed sweep wakeups = %v, want %v", wokenA, want)
	}
	if stop, readErr := raw.Do(ctx, raw.B().Hget().Key(badCancelState).Field("cancel").Build()).ToString(); readErr != nil || stop != `{"kind":"cancelled","abort_reason":"bogus_reason"}` {
		t.Fatalf("sweep changed the stop fence: stop=%q err=%v", stop, readErr)
	}
	for name, ck := range map[string]store.TurnKey{
		"badClock":  badClockKey,
		"badKind":   badKindKey,
		"badCancel": badCancelKey,
	} {
		score, inRec, recErr := recoveryScoreMillis(ctx, t, redisClient, turns, ck)
		if recErr != nil || !inRec || score <= baseNow.UnixMilli() {
			t.Fatalf("%s score = (%d, inRec=%t, err=%v), want > %d", name, score, inRec, recErr, baseNow.UnixMilli())
		}
		sk, skErr := turns.StateKey(ck)
		if skErr != nil {
			t.Fatal(skErr)
		}
		if wdClaim, cErr := raw.Do(ctx, raw.B().Hexists().Key(sk).Field("wd_claim").Build()).AsInt64(); cErr != nil || wdClaim != 0 {
			t.Fatalf("%s must not leave wd_claim set: exists=%d err=%v", name, wdClaim, cErr)
		}
		if attempts, aErr := raw.Do(ctx, raw.B().Hget().Key(sk).Field("wd_attempts").Build()).ToString(); aErr != nil || attempts != "1" {
			t.Fatalf("%s wd_attempts = (%q, %v), want (\"1\", nil)", name, attempts, aErr)
		}
	}

	for _, tc := range []struct {
		key        store.TurnKey
		id         string
		structural bool
		modelCalls int
	}{
		{badClockKey, "m-bad-clock", true, 0},
		{badKindKey, "m-bad-kind", false, 1},
	} {
		view, inspectErr := turns.Inspect(ctx, tc.key)
		if inspectErr != nil || len(view.Pending) != 1+tc.modelCalls || view.Pending[0].MessageID != tc.id || view.Pending[0].Corrupted != tc.structural {
			t.Fatalf("%s: unexpected control snapshot: view=%+v err=%v", tc.id, view, inspectErr)
		}
		if _, _, decodeErr := turncontrol.DecodeTurnControl(view.Pending[0]); decodeErr == nil {
			t.Fatalf("%s unexpectedly decoded as a valid control", tc.id)
		}
		if tc.structural && view.Pending[0].Raw != damaged {
			t.Fatal("watchdog rewrote the damaged entry")
		}
		if !tc.structural && (view.Pending[1].Scope != store.ScopeSystem || view.Pending[1].Payload != wdRecoveryControl(t, 1, 1).Payload) {
			t.Fatalf("invalid command masked recovery: %+v", view.Pending)
		}
		var handoffs []domain.WakeupRequest
		model := &wdScriptedModel{profile: defaultTestProfile()}
		runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, tc.key, &handoffs)
		if page, readErr := turns.Read(ctx, tc.key, tc.id, ""); readErr != nil || page.Result == nil || page.Result.Code != public.CodeInvalidPayload {
			t.Fatalf("%s: invalid control receipt = %+v err=%v", tc.id, page, readErr)
		}
		if model.calls != tc.modelCalls || len(handoffs) != 0 || isInRecoveryIndex(ctx, t, redisClient, turns, tc.key) {
			t.Fatalf("%s: runner did not drain queued work: calls=%d handoffs=%+v", tc.id, model.calls, handoffs)
		}
	}

	// Lose the reply to the last claim on page one after Redis has moved its score.
	redisClientB := redistest.Connect(t).NewClient(t)
	turnsB := store.NewTurnStore(redisClientB)
	for range pageSize - 1 {
		seedParked(redisClientB, turnsB, baseNow.Add(-7*time.Second))
	}
	lostReplyKey := seedParked(redisClientB, turnsB, baseNow.Add(-6*time.Second))
	healthyKeyB := nextBucketKey()
	seedRecoveryTail(t, pools.Worker, st, healthyKeyB)
	makeRecoveryEntryDueNow(ctx, t, redisClientB, turnsB, healthyKeyB, baseNow.Add(-5*time.Second))

	index := &failAfterRealAdvanceStore{TurnStore: turnsB, failKey: lostReplyKey}
	repB, wokenB := sweepRecoveryPages(t, pools.Worker, turnsB, index, baseNow, pageSize)
	if repB != (watchdog.SweepReport{Scanned: pageSize + 1, Removed: pageSize - 1, ProbeErrors: 1, Woken: 1}) {
		t.Fatalf("sweep after lost claim reply = %+v", repB)
	}
	if due, ok, err := recoveryScoreMillis(ctx, t, redisClientB, turnsB, lostReplyKey); err != nil || !ok || due <= baseNow.UnixMilli() {
		t.Fatalf("lost reply did not advance the real claim: score=%d tracked=%t err=%v", due, ok, err)
	}
	if len(wokenB) != 1 || wokenB[0] != healthyKeyB.SessionID {
		t.Fatalf("woken after lost claim reply = %v, want [%s]", wokenB, healthyKeyB.SessionID)
	}
}

func (s *concurrentMutateOnKeysetScanStore) ClaimDueRecovery(
	ctx context.Context,
	key store.TurnKey,
	opts store.RecoveryClaimOptions,
) (store.RecoveryClaimResult, error) {
	if s.failClaimKeys[key] {
		return store.RecoveryClaimResult{}, errors.New("simulated in-place claim error")
	}
	return s.TurnStore.ClaimDueRecovery(ctx, key, opts)
}

func (s *concurrentMutateOnKeysetScanStore) ScanBucketDueRecoveryAfter(
	ctx context.Context,
	bucket uint8,
	now time.Time,
	cursor *store.RecoveryCursor,
	limit int,
) ([]store.RecoveryDueEntry, error) {
	s.calls++
	if s.onKeysetScan != nil {
		if err := s.onKeysetScan(ctx, s.calls); err != nil {
			return nil, err
		}
	}
	return s.TurnStore.ScanBucketDueRecoveryAfter(ctx, bucket, now, cursor, limit)
}

func TestWatchdogKeysetCursorConcurrentRemovalNeverSkipsHealthyEntry(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)

	const pageSize = watchdog.DefaultPerBucketLimit
	cases := []struct {
		name        string
		bucket      uint8
		tiedScore   bool
		removeIndex int
		hardDelete  bool
	}{
		{name: "acquire_interior", bucket: 13, removeIndex: pageSize / 2},
		{name: "acquire_cursor_tied_score", bucket: 14, tiedScore: true, removeIndex: pageSize - 1},
		{name: "remove_cursor_tied_score", bucket: 15, tiedScore: true, removeIndex: pageSize - 1, hardDelete: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			redisClient := redistest.Connect(t).NewClient(t)
			turns := store.NewTurnStore(redisClient)
			subCtx := t.Context()

			tenantID := uuid.NewV7()
			baseNow := time.Now()

			// Sort by canonical member to match Redis ordering for tied scores.
			keys := make([]store.TurnKey, pageSize+1)
			for i := range keys {
				keys[i] = recoveryKeyInBucket(tenantID, tc.bucket)
			}
			slices.SortFunc(keys, func(a, b store.TurnKey) int {
				ma, _ := store.EncodeRecoveryMember(a)
				mb, _ := store.EncodeRecoveryMember(b)
				return cmp.Compare(ma, mb)
			})

			failKeys := make(map[store.TurnKey]bool, pageSize)
			for i := range pageSize {
				failKeys[keys[i]] = true
				if i == tc.removeIndex && !tc.hardDelete {
					if _, err := turns.AdmitControl(subCtx, keys[i], "", store.TurnControl{
						MessageID: "concurrent-owner",
						Payload:   `{"text":"concurrent worker acquire"}`,
					}); err != nil {
						t.Fatalf("AdmitControl(removeKey): %v", err)
					}
				}
				dueAt := baseNow.Add(-time.Duration(pageSize+6-i) * time.Second)
				if tc.tiedScore {
					dueAt = baseNow.Add(-10 * time.Second)
				}
				makeRecoveryEntryDueNow(subCtx, t, redisClient, turns, keys[i], dueAt)
			}

			healthyKey := keys[pageSize]
			seedRecoveryTail(t, pools.Worker, st, healthyKey)
			healthyDue := baseNow.Add(-5 * time.Second)
			if tc.tiedScore {
				healthyDue = baseNow.Add(-10 * time.Second)
			}
			makeRecoveryEntryDueNow(subCtx, t, redisClient, turns, healthyKey, healthyDue)

			removeKey := keys[tc.removeIndex]
			mutated := false
			wrappedStore := &concurrentMutateOnKeysetScanStore{
				TurnStore:     turns,
				failClaimKeys: failKeys,
				onKeysetScan: func(callCtx context.Context, call int) error {
					if call != 1 || mutated {
						return nil
					}
					mutated = true
					if tc.hardDelete {
						member, encErr := store.EncodeRecoveryMember(removeKey)
						if encErr != nil {
							return encErr
						}
						return turns.RemoveRecoveryMember(callCtx, tc.bucket, member)
					}
					// Real concurrent worker Acquire pushes removeKey's ZSET score ~20s into the future (> baseNow).
					if _, acquired, err := turns.Acquire(callCtx, removeKey); err != nil || !acquired {
						return errors.New("failed to acquire concurrent session before keyset scan")
					}
					return nil
				},
			}

			rep, woken := sweepRecoveryPages(t, pools.Worker, turns, wrappedStore, baseNow, pageSize)
			if !mutated || wrappedStore.calls != 1 {
				t.Fatalf("%s: expected one forward page after concurrent mutation, got %d (mutated=%t)", tc.name, wrappedStore.calls, mutated)
			}
			if rep != (watchdog.SweepReport{Scanned: len(keys), ProbeErrors: pageSize, Woken: 1}) {
				t.Fatalf("Sweep(%s) = %+v, want one failed page and one wake", tc.name, rep)
			}
			if len(woken) != 1 || woken[0] != healthyKey.SessionID {
				t.Fatalf("Sweep(%s) woken = %v, want [%s]", tc.name, woken, healthyKey.SessionID)
			}
		})
	}
}

func TestWatchdogEmptyMemberZREMAndForwardOnlyBucketIsolation(t *testing.T) {
	t.Parallel()
	_, pools, _ := openTestEnv(t)
	ctx := t.Context()

	redisClient := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(redisClient)
	raw, err := redisClient.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Direct real Redis verification: ZADD empty-string member "" and confirm
	// RemoveRecoveryMember genuinely executes ZREM rather than silently skipping it.
	const directBucket uint8 = 19
	directRecKey, err := turns.RecoveryKey(directBucket)
	if err != nil {
		t.Fatal(err)
	}
	baseNow := time.Now()
	if err = raw.Do(ctx, raw.B().Zadd().Key(directRecKey).ScoreMember().ScoreMember(float64(baseNow.Add(-5*time.Second).UnixMilli()), "").Build()).Error(); err != nil {
		t.Fatalf("ZADD empty member: %v", err)
	}
	if err = turns.RemoveRecoveryMember(ctx, directBucket, ""); err != nil {
		t.Fatalf("RemoveRecoveryMember(empty): %v", err)
	}
	if _, scoreErr := raw.Do(ctx, raw.B().Zscore().Key(directRecKey).Member("").Build()).ToString(); !rueidis.IsRedisNil(scoreErr) {
		t.Fatalf("expected empty-string member removed from real Redis ZSET, got err=%v", scoreErr)
	}

	// Visit a healthy tail after 2,049 failed claims and clean the other bucket in one sweep.
	const (
		bucketA uint8 = 20
		bucketB uint8 = 21
	)
	recKeyA, err := turns.RecoveryKey(bucketA)
	if err != nil {
		t.Fatal(err)
	}
	recKeyB, err := turns.RecoveryKey(bucketB)
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Zadd().Key(recKeyB).ScoreMember().ScoreMember(float64(baseNow.Add(-10*time.Second).UnixMilli()), "").Build()).Error(); err != nil {
		t.Fatalf("ZADD empty member into bucket B: %v", err)
	}
	// Also seed a non-canonical uppercase tenant UUID member in bucket B to confirm real Redis
	// ZREM cleanup rejects non-canonical encodings instead of entering Skipped.
	var upperSampleKey store.TurnKey
	for {
		k := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
		if store.RecoveryBucketFor(k) == bucketB && strings.ToUpper(k.TenantID.String()) != k.TenantID.String() {
			upperSampleKey = k
			break
		}
	}
	canonicalB, err := store.EncodeRecoveryMember(upperSampleKey)
	if err != nil {
		t.Fatal(err)
	}
	tPart, sPart, _ := strings.Cut(canonicalB, ":")
	upperMemberB := strings.ToUpper(tPart) + ":" + sPart
	if err = raw.Do(ctx, raw.B().Zadd().Key(recKeyB).ScoreMember().ScoreMember(float64(baseNow.Add(-9*time.Second).UnixMilli()), upperMemberB).Build()).Error(); err != nil {
		t.Fatalf("ZADD uppercase member into bucket B: %v", err)
	}

	tenantID := uuid.NewV7()
	const failingCount = 2049
	failKeys := make(map[store.TurnKey]bool, failingCount)
	zaddCmd := raw.B().Zadd().Key(recKeyA).ScoreMember()
	for len(failKeys) < failingCount {
		k := recoveryKeyInBucket(tenantID, bucketA)
		member, encErr := store.EncodeRecoveryMember(k)
		if encErr != nil {
			t.Fatal(encErr)
		}
		score := float64(baseNow.Add(-time.Duration(failingCount+10-len(failKeys)) * time.Millisecond).UnixMilli())
		zaddCmd = zaddCmd.ScoreMember(score, member)
		failKeys[k] = true
	}
	if err = raw.Do(ctx, zaddCmd.Build()).Error(); err != nil {
		t.Fatalf("ZADD 2049 entries into bucket A: %v", err)
	}

	tail := recoveryKeyInBucket(tenantID, bucketA)
	for failKeys[tail] {
		tail = recoveryKeyInBucket(tenantID, bucketA)
	}
	if _, err = turns.AdmitControl(ctx, tail, "", store.TurnControl{MessageID: "tail", Payload: `{"text":"hi"}`}); err != nil {
		t.Fatal(err)
	}
	makeRecoveryEntryDueNow(ctx, t, redisClient, turns, tail, baseNow)
	wrapped := &concurrentMutateOnKeysetScanStore{TurnStore: turns, failClaimKeys: failKeys}
	rep, woken := sweepRecoveryPages(t, pools.Worker, turns, wrapped, baseNow, watchdog.DefaultPerBucketLimit)
	if rep.MalformedRemoved != 2 || rep.Scanned != failingCount+3 || rep.ProbeErrors != failingCount ||
		rep.Woken != 1 || len(woken) != 1 || woken[0] != tail.SessionID || wrapped.calls != failingCount/watchdog.DefaultPerBucketLimit {
		t.Fatalf("expected a single forward traversal and only the healthy tail woken: report=%+v wakeups=%v pages=%d", rep, woken, wrapped.calls)
	}
	if due, countErr := raw.Do(ctx, raw.B().Zcount().Key(recKeyA).Min("-inf").Max(strconv.FormatInt(baseNow.UnixMilli(), 10)).Build()).AsInt64(); countErr != nil || due != failingCount {
		t.Fatalf("remaining due entries = %d, want %d failed claims, err=%v", due, failingCount, countErr)
	}
	if _, scoreErr := raw.Do(ctx, raw.B().Zscore().Key(recKeyB).Member("").Build()).ToString(); !rueidis.IsRedisNil(scoreErr) {
		t.Fatalf("expected bucket B empty-string member genuinely removed from Redis, got err=%v", scoreErr)
	}
	if _, scoreErr := raw.Do(ctx, raw.B().Zscore().Key(recKeyB).Member(upperMemberB).Build()).ToString(); !rueidis.IsRedisNil(scoreErr) {
		t.Fatalf("expected bucket B non-canonical uppercase member genuinely removed from Redis, got err=%v", scoreErr)
	}
}
