package runner

import (
	"context"
	"encoding/json/v2"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/client"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type commentaryRecovery struct {
	domain.AgentStateMachine
	reason domain.ResumeReason
}

func TestRecoveryPreservesDecisions(t *testing.T) {
	t.Parallel()
	for _, reason := range []domain.ResumeReason{"", domain.ResumeReasonUserRequest, domain.ResumeReasonRecovery, domain.ResumeReasonHandoff} {
		state := domain.AgentState{Stage: domain.StateStageResuming, ResumeReason: reason}
		if needsRecovery(state, false) || needsRecovery(state, true) {
			t.Errorf("would replace committed resume %q", reason)
		}
	}
	for _, tc := range []struct {
		stage  domain.StateStage
		queued bool
		want   bool
	}{
		{domain.StateStageToolPending, false, true},
		{domain.StateStageToolPending, true, true},
		{domain.StateStageAwaitPending, false, false},
		{domain.StateStageAssistantCommentary, false, true},
		{domain.StateStageUserMessage, true, false},
		{domain.StateStageToolCompleted, false, true},
		{domain.StateStageCompletedSuccess, false, false},
		{domain.StateStageCompletedFailure, false, false},
	} {
		if got := needsRecovery(domain.AgentState{Stage: tc.stage}, tc.queued); got != tc.want {
			t.Errorf("stage=%s queued=%t: recover=%t, want %t", tc.stage, tc.queued, got, tc.want)
		}
	}
}

func (*commentaryRecovery) State(context.Context) (domain.AgentState, error) {
	return domain.AgentState{Stage: domain.StateStageAssistantCommentary}, nil
}

func (m *commentaryRecovery) Resume(_ context.Context, reason domain.ResumeReason) (int64, error) {
	m.reason = reason
	return 0, context.Canceled // Stop before notifying the queue.
}

func TestRejectedProgressDoesNotSuppressRecovery(t *testing.T) {
	t.Parallel()
	worker := turn{messageID: "user", session: domain.Session{TurnClock: 2, TurnOpen: true}}
	progress := store.TurnControl{MessageID: "note", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"progress","text":"working"}}`}
	freshNote := progress
	freshNote.ExpectedTurnClock = worker.session.TurnClock
	followUp := store.TurnControl{MessageID: "next", ExpectedTurnClock: 1, Payload: `{"text":"follow up","predecessor":"user"}`}
	create := store.TurnControl{MessageID: "ask", ExpectedTurnClock: 1, Payload: `{"command":{"kind":"create_ask","create_ask":{"expected_revert_clock":0,"form":{"questions":[{"id":"q","question":"Which region?"}]}}}}`}
	answer := store.TurnControl{MessageID: "answer", ExpectedTurnClock: 1, Payload: `{"answer":{"ask_id":1,"expected_revert_clock":0,"expected_turn_clock":1,"response":{"answers":{"q":{"user_note":"North"}}}},"predecessor":"user"}`}
	if askInput, system, err := turncontrol.DecodeTurnControl(create); err != nil || system || askInput.Command == nil || askInput.Command.Kind != turncontrol.CommandCreateAsk || askInput.Command.CreateAsk == nil {
		t.Fatalf("expected a valid form creation: %v", err)
	}
	if answerInput, system, err := turncontrol.DecodeTurnControl(answer); err != nil || system || answerInput.Answer == nil || !answerInput.IsFollowUp() {
		t.Fatalf("expected a valid follow-up answer: %v", err)
	}
	var in turncontrol.Input
	if err := json.Unmarshal([]byte(progress.Payload), &in); err != nil || !worker.staleCommand(progress, in) {
		t.Fatalf("expected stale progress: %v", err)
	}
	if code, join := staleReceipt(*in.Command, nil); code != public.CodeClockConflict || join {
		t.Fatal("uncommitted progress must be rejected on its own stream")
	}
	for _, tc := range []struct {
		pending []store.TurnControl
		want    domain.ResumeReason
	}{
		{nil, domain.ResumeReasonRecovery},
		{[]store.TurnControl{progress}, domain.ResumeReasonRecovery},
		{[]store.TurnControl{freshNote}, domain.ResumeReasonRecovery},
		{[]store.TurnControl{progress, followUp}, ""},
		{[]store.TurnControl{create}, domain.ResumeReasonRecovery},
		{[]store.TurnControl{create, answer}, ""},
	} {
		worker.mirror.Pending = tc.pending
		m := &commentaryRecovery{}
		state, stateErr := m.State(t.Context())
		if stateErr != nil {
			t.Fatal(stateErr)
		}
		err := worker.runRecoveryStep(t.Context(), m, state.AtSafePoint())
		if m.reason != tc.want || (tc.want != "" && !errors.Is(err, context.Canceled)) || (tc.want == "" && err != nil) {
			t.Errorf("pending=%d: Resume(%q), err=%v; want %q", len(tc.pending), m.reason, err, tc.want)
		}
	}
}

func TestRecoveryCountsLoggedRequests(t *testing.T) {
	t.Parallel()
	records := []domain.CommitRecord{
		{CommitIndex: 2, CommitType: domain.CommitTypeLogProviderRequest},
		{CommitIndex: 3, CommitType: domain.CommitTypeCompactionPoint},
		{CommitIndex: 3, CommitType: domain.CommitTypeResume},
		{CommitIndex: 3, CommitType: domain.CommitTypeLogProviderRequest},
		{CommitIndex: 4, CommitType: domain.CommitTypeLogProviderRequest},
		{CommitIndex: 5, CommitType: domain.CommitTypeWorkCompletedTool, Payload: domain.CompletedToolPayload{Result: domain.ToolResult{IsError: true}}},
		{CommitIndex: 6, CommitType: domain.CommitTypeWorkCompletedTool},
		{CommitIndex: 6, CommitType: domain.CommitTypeWorkCompletedTool},
		{CommitIndex: 6, CommitType: domain.CommitTypeResume},
		{CommitIndex: 7, CommitType: domain.CommitTypeWorkCompletedTool},
		{CommitIndex: 7, CommitType: domain.CommitTypeCompletedFailure},
	}
	var acc progressAccumulator
	acc.consumeRecords(records)
	if acc.streamRequests != 2 {
		t.Fatalf("same anchor: got stream=%d; want 2", acc.streamRequests)
	}
	// A joined follow-up user message never rewinds stream request indices.
	acc = progressAccumulator{streamAnchor: 1}
	acc.consumeRecords(records[:4])
	acc.consumeRecords([]domain.CommitRecord{{CommitIndex: 3, CommitType: domain.CommitTypeIndexEventSteer, Payload: domain.UserMessagePayload{}}})
	acc.consumeRecords(records[4:])
	if acc.streamRequests != 2 {
		t.Fatalf("split anchors: got stream=%d; want 2", acc.streamRequests)
	}
	// Without an anchor or stream tail/start commit, restoredStreamSequence stays 0.
	acc = progressAccumulator{}
	acc.consumeRecords(records[4:])
	if seq := acc.restoredStreamSequence(streamTailInfo{}); seq != 0 {
		t.Fatalf("unanchored stream: got %d; want 0", seq)
	}
}

func TestWakeAtCapacityKeepsJob(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(t.Context()) })
	rec := metrics.New(mp, nil)
	t.Cleanup(func() { _ = rec.Close() })

	r := New(nil, nil, nil, nil, nil, nil, 1, WithMetrics(rec))
	r.acceptCtx = t.Context()
	r.turnCtx = t.Context()
	r.slots <- struct{}{}
	if err := r.Wake(t.Context(), domain.WakeupRequest{}); !kerneljobs.IsSnooze(err) {
		t.Fatalf("busy worker returned %v, want snooze", err)
	}
	if r.ActiveTurns() != 1 || r.MaxTurns() != 1 || r.Draining() {
		t.Fatalf("unexpected runner snapshot: active=%d max=%d draining=%v", r.ActiveTurns(), r.MaxTurns(), r.Draining())
	}

	got := collectRunnerMetrics(t, reader)
	assertRunnerCounterAttr(t, got[metrics.MetricWorkerSlotsSaturated], "source", string(metrics.SaturationSourceRiver), 1)
	assertRunnerGaugeValue(t, got[metrics.MetricWorkerTurnsActive], 1)
	assertRunnerGaugeValue(t, got[metrics.MetricWorkerTurnsLimit], 1)
	assertRunnerGaugeValue(t, got[metrics.MetricWorkerDraining], 0)
}

func TestRunnerStopRespectsContextDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := New(nil, nil, nil, nil, nil, nil, 1)
		acceptCtx, acceptCancel := context.WithCancel(t.Context())
		turnCtx, turnCancel := context.WithCancel(t.Context())
		r.acceptCtx, r.acceptCancel = acceptCtx, acceptCancel
		r.turnCtx, r.turnCancel = turnCtx, turnCancel
		release := make(chan struct{})
		defer close(release)
		r.wg.Go(func() {
			<-release
		})

		stopCtx, stopCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer stopCancel()
		err := r.Stop(stopCtx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Stop(stopCtx) = %v, want context.DeadlineExceeded", err)
		}
		if acceptCtx.Err() == nil || turnCtx.Err() == nil || !r.Draining() {
			t.Fatalf("Stop did not cancel accept/turn contexts or mark draining: accept=%v turn=%v draining=%v", acceptCtx.Err(), turnCtx.Err(), r.Draining())
		}
	})
}

func TestRunnerDrainIdleReturnsImmediately(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := New(nil, nil, nil, nil, nil, nil, 4)
		acceptCtx, acceptCancel := context.WithCancel(t.Context())
		turnCtx, turnCancel := context.WithCancel(t.Context())
		defer turnCancel()
		r.acceptCtx, r.acceptCancel = acceptCtx, acceptCancel
		r.turnCtx, r.turnCancel = turnCtx, turnCancel

		start := time.Now()
		softCtx, softCancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer softCancel()
		if err := r.Drain(softCtx); err != nil {
			t.Fatalf("Drain(idle) = %v, want nil", err)
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("idle Drain elapsed = %v, want 0ms", elapsed)
		}
		if !r.Draining() || acceptCtx.Err() == nil {
			t.Fatalf("Drain must mark draining and cancel acceptCtx: draining=%v acceptErr=%v", r.Draining(), acceptCtx.Err())
		}
		if turnCtx.Err() == nil {
			t.Fatal("clean Drain must cancel turnCtx after all turns complete")
		}
		if err := r.Wake(t.Context(), domain.WakeupRequest{}); err == nil || kerneljobs.IsSnooze(err) {
			t.Fatalf("Wake after completed Drain = %v, want non-snooze stopping error", err)
		}
	})
}

func TestRunnerSoftDrainAllowsTurnCompletionAndSnoozesWake(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { _ = mp.Shutdown(t.Context()) }()
		rec := metrics.New(mp, nil)
		defer func() { _ = rec.Close() }()

		r := New(nil, nil, nil, nil, nil, nil, 2, WithMetrics(rec))
		acceptCtx, acceptCancel := context.WithCancel(t.Context())
		turnCtx, turnCancel := context.WithCancel(t.Context())
		defer turnCancel()
		r.acceptCtx, r.acceptCancel = acceptCtx, acceptCancel
		r.turnCtx, r.turnCancel = turnCtx, turnCancel

		// Simulate an in-flight turn that renews its 5s lease heartbeat and finishes at 6s.
		var renewals atomic.Int32
		r.slots <- struct{}{}
		r.wg.Go(func() {
			defer func() { <-r.slots }()
			tick := time.NewTicker(heartbeat)
			defer tick.Stop()
			finish := time.NewTimer(6 * time.Second)
			defer finish.Stop()
			for {
				select {
				case <-turnCtx.Done():
					t.Errorf("turnCtx cancelled prematurely during soft drain: %v", turnCtx.Err())
					return
				case <-tick.C:
					renewals.Add(1)
				case <-finish.C:
					return
				}
			}
		})

		// BeginDrain is idempotent, cancels acceptCtx, keeps turnCtx alive, and makes Wake return Snooze
		// without recording slot saturation.
		r.BeginDrain(t.Context())
		r.BeginDrain(t.Context())
		if !r.Draining() || acceptCtx.Err() == nil || turnCtx.Err() != nil {
			t.Fatalf("unexpected state after BeginDrain: draining=%v accept=%v turn=%v", r.Draining(), acceptCtx.Err(), turnCtx.Err())
		}
		if err := r.Wake(t.Context(), domain.WakeupRequest{}); !kerneljobs.IsSnooze(err) {
			t.Fatalf("Wake during soft drain = %v, want Snooze", err)
		}
		midMetrics := collectRunnerMetrics(t, reader)
		if _, saturated := midMetrics[metrics.MetricWorkerSlotsSaturated]; saturated {
			t.Fatal("Wake snooze during draining must not increment slots.saturated")
		}
		assertRunnerGaugeValue(t, midMetrics[metrics.MetricWorkerDraining], 1)
		assertRunnerGaugeValue(t, midMetrics[metrics.MetricWorkerTurnsActive], 1)

		start := time.Now()
		softCtx, softCancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer softCancel()
		if err := r.Drain(softCtx); err != nil {
			t.Fatalf("Drain(10s) = %v, want nil", err)
		}
		if elapsed := time.Since(start); elapsed != 6*time.Second {
			t.Fatalf("Drain elapsed = %v, want 6s", elapsed)
		}
		if renewals.Load() != 1 {
			t.Fatalf("expected 1 heartbeat renewal during 6s soft drain, got %d", renewals.Load())
		}
		if turnCtx.Err() == nil {
			t.Fatal("clean Drain must cancel turnCtx once all in-flight turns finish")
		}
		if r.ActiveTurns() != 0 {
			t.Fatalf("ActiveTurns after Drain = %d, want 0", r.ActiveTurns())
		}
		if err := r.Wake(t.Context(), domain.WakeupRequest{}); err == nil || kerneljobs.IsSnooze(err) {
			t.Fatalf("Wake after completed Drain = %v, want non-snooze stopping error", err)
		}
	})
}

func TestRunnerSoftDrainTimeoutFallsBackToHardStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := New(nil, nil, nil, nil, nil, nil, 1, WithHandoffTimeout(2*time.Second))
		acceptCtx, acceptCancel := context.WithCancel(t.Context())
		turnCtx, turnCancel := context.WithCancel(t.Context())
		r.acceptCtx, r.acceptCancel = acceptCtx, acceptCancel
		r.turnCtx, r.turnCancel = turnCtx, turnCancel

		var cancelledAt time.Duration
		start := time.Now()
		r.slots <- struct{}{}
		r.wg.Go(func() {
			defer func() { <-r.slots }()
			<-turnCtx.Done()
			cancelledAt = time.Since(start)
			time.Sleep(150 * time.Millisecond)
		})

		softCtx, softCancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer softCancel()
		if err := r.Drain(softCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Drain(3s) = %v, want context.DeadlineExceeded", err)
		}
		if turnCtx.Err() != nil {
			t.Fatalf("turnCtx must stay alive when soft Drain times out, got %v", turnCtx.Err())
		}

		hardCtx, hardCancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer hardCancel()
		if err := r.Stop(hardCtx); err != nil {
			t.Fatalf("Stop(5s) = %v, want nil", err)
		}
		if cancelledAt != 3*time.Second {
			t.Fatalf("turn cancelled at %v, want 3s", cancelledAt)
		}
		if r.ActiveTurns() != 0 {
			t.Fatalf("ActiveTurns after Stop = %d, want 0", r.ActiveTurns())
		}
		if err := r.Wake(t.Context(), domain.WakeupRequest{}); err == nil || kerneljobs.IsSnooze(err) {
			t.Fatalf("Wake after hard Stop = %v, want non-snooze stopping error", err)
		}
	})
}

func TestRunnerTurnOutcomeClassificationAndPanicMetrics(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		failure domain.CompletedFailurePayload
		want    metrics.TurnOutcome
	}{
		{
			name:    "cancelled_failure_kind",
			failure: domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled},
			want:    metrics.TurnOutcomeCancelled,
		},
		{
			name:    "interrupted_abort_reason",
			failure: domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, AbortReason: domain.AbortReasonInterrupted},
			want:    metrics.TurnOutcomeInterrupted,
		},
		{
			name:    "upstream_failed",
			failure: domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, AbortReason: domain.AbortReasonUpstreamFailed},
			want:    metrics.TurnOutcomeFailed,
		},
		{
			name:    "deadline_exceeded",
			failure: domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, AbortReason: domain.AbortReasonDeadlineExceeded},
			want:    metrics.TurnOutcomeFailed,
		},
	} {
		if got := failureTurnOutcome(tc.failure); got != tc.want {
			t.Errorf("%s: failureTurnOutcome(%+v) = %q, want %q", tc.name, tc.failure, got, tc.want)
		}
	}
	if got := commandTurnOutcome(""); got != metrics.TurnOutcomeCompleted {
		t.Errorf("commandTurnOutcome(empty) = %q, want %q", got, metrics.TurnOutcomeCompleted)
	}
	if got := commandTurnOutcome(public.CodeClockConflict); got != metrics.TurnOutcomeFailed {
		t.Errorf("commandTurnOutcome(conflict) = %q, want %q", got, metrics.TurnOutcomeFailed)
	}

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(t.Context()) })
	rec := metrics.New(mp, nil)
	t.Cleanup(func() { _ = rec.Close() })

	// 1. Pre-cancelled context records handoff outcome and releases slot without panicking.
	r := New(nil, nil, nil, nil, nil, nil, 1, WithMetrics(rec))
	r.stopDeadline = time.Unix(0, 0) // Skip Redis Relinquish inside unit test without Redis.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	r.slots <- struct{}{}
	handoffKey := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	r.runTurn(canceledCtx, store.TurnLease{TurnKey: handoffKey}, nil)
	if r.ActiveTurns() != 0 {
		t.Fatalf("ActiveTurns after handoff runTurn = %d, want 0", r.ActiveTurns())
	}

	// 2. Panic inside run() (nil TurnStore dereference) is recovered, releases slot, and records panicked outcome.
	r.slots <- struct{}{}
	panicKey := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	r.runTurn(t.Context(), store.TurnLease{TurnKey: panicKey}, nil)
	if r.ActiveTurns() != 0 {
		t.Fatalf("ActiveTurns after panicked runTurn = %d, want 0", r.ActiveTurns())
	}

	got := collectRunnerMetrics(t, reader)
	assertRunnerCounterAttr(t, got[metrics.MetricWorkerTurnsOutcomes], "outcome", string(metrics.TurnOutcomeHandoff), 1)
	assertRunnerCounterAttr(t, got[metrics.MetricWorkerTurnsOutcomes], "outcome", string(metrics.TurnOutcomePanicked), 1)
	assertRunnerHistogramAttrCount(t, got[metrics.MetricWorkerTurnsDuration], "outcome", string(metrics.TurnOutcomeHandoff), 1)
	assertRunnerHistogramAttrCount(t, got[metrics.MetricWorkerTurnsDuration], "outcome", string(metrics.TurnOutcomePanicked), 1)
}

func TestRunnerNudgeSaturationAndDrainIsolation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { _ = mp.Shutdown(t.Context()) }()
		rec := metrics.New(mp, nil)
		defer func() { _ = rec.Close() }()

		r := New(nil, nil, nil, nil, nil, nil, 1, WithMetrics(rec))
		acceptCtx, acceptCancel := context.WithCancel(t.Context())
		turnCtx, turnCancel := context.WithCancel(t.Context())
		defer turnCancel()
		r.acceptCtx, r.acceptCancel = acceptCtx, acceptCancel
		r.turnCtx, r.turnCancel = turnCtx, turnCancel

		// Fill capacity so both drainNudges and tryWake record SaturationSourceNudge.
		r.slots <- struct{}{}
		r.drainNudges(acceptCtx)
		if r.tryWake(acceptCtx, store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}) {
			t.Fatal("tryWake at capacity must return false")
		}
		got := collectRunnerMetrics(t, reader)
		assertRunnerCounterAttr(t, got[metrics.MetricWorkerSlotsSaturated], "source", string(metrics.SaturationSourceNudge), 2)

		// Simulate watchNudges bound to acceptCtx exiting on BeginDrain before an in-flight turn completes.
		var nudgeExited atomic.Bool
		r.nudgeWG.Go(func() {
			<-acceptCtx.Done()
			nudgeExited.Store(true)
		})
		r.wg.Go(func() {
			defer func() { <-r.slots }()
			time.Sleep(time.Second)
		})

		// During draining, drainNudges and tryWake must short-circuit without incrementing slots.saturated.
		r.BeginDrain(t.Context())
		r.drainNudges(t.Context())
		if r.tryWake(t.Context(), store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}) {
			t.Fatal("tryWake while draining must return false")
		}
		gotAfterDrain := collectRunnerMetrics(t, reader)
		assertRunnerCounterAttr(t, gotAfterDrain[metrics.MetricWorkerSlotsSaturated], "source", string(metrics.SaturationSourceNudge), 2)

		softCtx, softCancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer softCancel()
		if err := r.Drain(softCtx); err != nil {
			t.Fatalf("Drain = %v, want nil", err)
		}
		if !nudgeExited.Load() {
			t.Fatal("expected watchNudges goroutine bound to acceptCtx to exit before Drain returned")
		}
	})
}

func collectRunnerMetrics(t *testing.T, reader *sdkmetric.ManualReader) map[string]metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	out := make(map[string]metricdata.Metrics)
	for _, sm := range rm.ScopeMetrics {
		if sm.Scope.Name != metrics.MeterScope {
			continue
		}
		for _, m := range sm.Metrics {
			out[m.Name] = m
		}
	}
	return out
}

func assertRunnerGaugeValue(t *testing.T, m metricdata.Metrics, want int64) {
	t.Helper()
	g, ok := m.Data.(metricdata.Gauge[int64])
	if !ok || len(g.DataPoints) != 1 || g.DataPoints[0].Value != want {
		t.Fatalf("%s = %+v, want gauge value %d", m.Name, m.Data, want)
	}
}

func assertRunnerCounterAttr(t *testing.T, m metricdata.Metrics, key, val string, want int64) {
	t.Helper()
	sum, ok := m.Data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("%s: expected Int64 Sum, got %T", m.Name, m.Data)
	}
	for _, dp := range sum.DataPoints {
		if got, exists := dp.Attributes.Value(attribute.Key(key)); exists && got.AsString() == val {
			if dp.Value != want {
				t.Fatalf("%s[%s=%q] = %d, want %d", m.Name, key, val, dp.Value, want)
			}
			return
		}
	}
	t.Fatalf("%s missing data point for %s=%q", m.Name, key, val)
}

func assertRunnerHistogramAttrCount(t *testing.T, m metricdata.Metrics, key, val string, want uint64) {
	t.Helper()
	hist, ok := m.Data.(metricdata.Histogram[float64])
	if !ok {
		t.Fatalf("%s: expected Float64 Histogram, got %T", m.Name, m.Data)
	}
	for _, dp := range hist.DataPoints {
		if got, exists := dp.Attributes.Value(attribute.Key(key)); exists && got.AsString() == val {
			if dp.Count != want {
				t.Fatalf("%s[%s=%q] count = %d, want %d", m.Name, key, val, dp.Count, want)
			}
			return
		}
	}
	t.Fatalf("%s missing histogram point for %s=%q", m.Name, key, val)
}

func TestRunnerStopReportsFailedHandoff(t *testing.T) {
	ctx := t.Context()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	control := store.TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"hi"}`}
	if _, err := turns.AdmitControl(ctx, key, "", control); err != nil {
		t.Fatal(err)
	}
	unavailable := errors.New("dispatch unavailable")
	var attempts atomic.Int32
	dispatch := func(_ context.Context, req domain.WakeupRequest) error {
		attempts.Add(1)
		if req.TenantID != key.TenantID || req.SessionID != key.SessionID || req.Reason != domain.WakeupReasonHandoff {
			t.Errorf("unexpected handoff request: %+v", req)
		}
		return unavailable
	}
	r := New(dbtest.NewFakeTransactor(), store.New(), client.New(client.Dependencies{}), turns, dispatch, nil, 1)
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// The River job returned, but the lease owner has not started executing yet.
	r.launch = func(lease store.TurnLease, expected *domain.PendingToolCall) {
		r.wg.Go(func() {
			<-r.turnCtx.Done()
			r.runTurn(r.turnCtx, lease, expected)
		})
	}
	if err := r.Wake(ctx, domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonSteer}); err != nil {
		t.Fatal(err)
	}
	stop, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for range 2 {
		if err := r.Stop(stop); !errors.Is(err, unavailable) {
			t.Errorf("Stop = %v, want failed dispatch on every wait", err)
		}
	}
	if r.HandedOff() {
		t.Error("failed dispatch counted as handed off")
	}
	view, err := turns.Inspect(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Pending) != 1 || view.Pending[0].MessageID != control.MessageID || view.Running || attempts.Load() != 1 {
		t.Fatalf("pending=%v running=%v attempts=%d", view.Pending, view.Running, attempts.Load())
	}
}

func TestRunnerDrainReportsWakeFailureAfterFinish(t *testing.T) {
	ctx := t.Context()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	lease := acquirePendingTurn(t, turns)
	view, err := turns.Inspect(ctx, lease.TurnKey)
	if err != nil || len(view.Pending) != 1 {
		t.Fatalf("initial pending controls: %v, %v", view.Pending, err)
	}
	current := view.Pending[0].MessageID
	view, err = turns.AckAndInspect(ctx, lease, view.Pending[0], 0)
	if err != nil {
		t.Fatal(err)
	}
	next := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: `{"text":"next"}`}
	if _, err = turns.AdmitControl(ctx, lease.TurnKey, current, next); err != nil {
		t.Fatal(err)
	}
	total, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	wantDeadline, _ := total.Deadline()
	dispatchErr := errors.New("follow-up wakeup unavailable")
	calls := 0
	r := New(nil, nil, nil, turns, func(wakeCtx context.Context, req domain.WakeupRequest) error {
		calls++
		if dl, ok := wakeCtx.Deadline(); !ok || dl.After(wantDeadline) || req.Reason != domain.WakeupReasonSteer {
			t.Errorf("follow-up wakeup deadline=%v reason=%s", dl, req.Reason)
		}
		return dispatchErr
	}, nil, 1)
	r.BeginDrain(total)
	owner := turn{turns: turns, lease: lease, messageID: current, scope: view.Scope, mirror: view, wakePending: r.wakePending}
	if err = owner.release(ctx, store.TurnResult{}); err != nil {
		t.Fatalf("Finish succeeded; the released lease must not enter handoff: %v", err)
	}
	if err = r.Drain(total); !errors.Is(err, dispatchErr) {
		t.Errorf("Drain = %v, want follow-up dispatch failure", err)
	}
	view, err = turns.Inspect(ctx, lease.TurnKey)
	if err != nil || view.Running || len(view.Pending) != 1 || view.Pending[0].MessageID != next.MessageID || calls != 1 || r.HandedOff() {
		t.Fatalf("after Finish: view=%+v calls=%d handedOff=%v err=%v", view, calls, r.HandedOff(), err)
	}
}

func TestRunnerDrainTracksOnlyOverlappingHandoffs(t *testing.T) {
	ctx := t.Context()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	past := errors.New("past failure")
	first := errors.New("dispatch failure during drain")
	second := errors.New("another dispatch failure")
	var attempts int
	dispatch := func(context.Context, domain.WakeupRequest) error {
		attempts++
		return []error{past, first, second, nil}[attempts-1]
	}
	r := New(nil, nil, nil, turns, dispatch, nil, 1)
	r.handoff(ctx, acquirePendingTurn(t, turns))
	r.BeginDrain(ctx)
	r.handoff(ctx, acquirePendingTurn(t, turns))
	r.handoff(ctx, acquirePendingTurn(t, turns))
	if r.HandedOff() {
		t.Fatal("no handoff has succeeded yet")
	}
	lease := acquirePendingTurn(t, turns)
	r.handoff(ctx, lease)
	r.handoff(ctx, lease) // No longer the lease owner: no extra dispatch or error.
	for _, err := range []error{r.Drain(ctx), r.Stop(ctx)} {
		if errors.Is(err, past) || !errors.Is(err, first) || !errors.Is(err, second) {
			t.Fatalf("drain result = %v, want both current errors and no earlier failure", err)
		}
	}
	if !r.HandedOff() || attempts != 4 {
		t.Fatalf("handedOff=%v attempts=%d", r.HandedOff(), attempts)
	}
}

func TestRunnerRecoveryHonorsEarlierDrainDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := New(nil, nil, nil, nil, nil, nil, 1)
		early, cancelEarly := r.cleanupContext(t.Context(), false)
		defer cancelEarly()
		drain, cancelDrain := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancelDrain()
		r.BeginDrain(drain)
		tighter, cancelTighter := context.WithTimeout(t.Context(), time.Second)
		defer cancelTighter()
		r.BeginDrain(tighter)
		r.BeginDrain(drain)
		late, cancelLate := r.cleanupContext(t.Context(), true)
		defer cancelLate()
		start := time.Now()
		<-early.Done()
		<-late.Done()
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("cleanup elapsed = %v, want earliest deadline at 1s", elapsed)
		}
		// No Redis client: a late handoff must fail before touching storage.
		r.handoff(t.Context(), store.TurnLease{})
		if err := r.Stop(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired handoff = %v, want deadline exceeded", err)
		}
	})
}

func acquirePendingTurn(t *testing.T, turns *store.TurnStore) store.TurnLease {
	t.Helper()
	ctx := t.Context()
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"hi"}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %v, %v", ok, err)
	}
	return lease
}

func TestHandoffSharesSingleBoundedBudgetWithWake(t *testing.T) {
	for _, tc := range []struct {
		name       string
		shutdown   bool
		configured time.Duration
		want       time.Duration
	}{
		{"ordinary recovery", false, 250 * time.Millisecond, 5 * time.Second},
		{"short shutdown", true, 2 * time.Second, 2 * time.Second},
		{"long shutdown", true, 9 * time.Second, 9 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkHandoffBudget(t, tc.shutdown, tc.configured, tc.want)
		})
	}
}

func checkHandoffBudget(t *testing.T, shutdown bool, configured, want time.Duration) {
	t.Helper()
	ctx := t.Context()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	lease := acquirePendingTurn(t, turns)
	var wakeDeadline time.Time
	r := New(nil, nil, nil, turns, func(dCtx context.Context, _ domain.WakeupRequest) error {
		wakeDeadline, _ = dCtx.Deadline()
		return nil
	}, nil, 1, WithHandoffTimeout(configured))
	if shutdown {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		cancel()
	}
	before := time.Now()
	r.handoff(ctx, lease)
	if wakeDeadline.Before(before.Add(want)) || wakeDeadline.After(time.Now().Add(want)) {
		t.Fatalf("wake deadline offset = %v, want one shared %v budget", wakeDeadline.Sub(before), want)
	}
}

func TestRunnerStopBoundsHandoffCleanupToStopDeadline(t *testing.T) {
	ctx := t.Context()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	lease := acquirePendingTurn(t, turns)
	var wakeDeadline time.Time
	r := New(nil, nil, nil, turns, func(dCtx context.Context, _ domain.WakeupRequest) error {
		dl, has := dCtx.Deadline()
		if !has {
			t.Fatal("handoff wake missing deadline")
		}
		wakeDeadline = dl
		return nil
	}, nil, 1)

	stopCtx, stopCancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer stopCancel()
	wantDeadline, _ := stopCtx.Deadline()
	if err := r.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	stopping, cancel := context.WithCancel(ctx)
	cancel()
	r.handoff(stopping, lease)
	if wakeDeadline.IsZero() || wakeDeadline.After(wantDeadline) {
		t.Fatalf("handoff wake deadline = %v, want <= Stop deadline %v", wakeDeadline, wantDeadline)
	}
}

func TestInterruptedTurnHandoff(t *testing.T) {
	ctx := t.Context()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	control := store.TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"hello"}`}
	if _, err := turns.AdmitControl(ctx, key, "", control); err != nil {
		t.Fatal(err)
	}
	pool := dbtest.NewFakeTransactor()
	pool.InjectError = errors.New("initial transaction unavailable")
	var wakes []domain.WakeupRequest
	dispatch := func(_ context.Context, req domain.WakeupRequest) error {
		wakes = append(wakes, req)
		return nil
	}
	r := New(pool, store.New(), client.New(client.Dependencies{}), turns, dispatch, nil, 1)
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Stop(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	})
	req := domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonSteer}
	for attempt := 1; attempt <= 2; attempt++ {
		if err := r.Wake(ctx, req); err != nil {
			t.Fatal(err)
		}
		r.wg.Wait()
		req.Reason = domain.WakeupReasonHandoff
		if len(pool.ReadCalls) != attempt || len(pool.WriteCalls) != 0 || len(wakes) != 1 || wakes[0] != req {
			t.Fatalf("attempt %d: reads=%d writes=%d wakeups=%v", attempt, len(pool.ReadCalls), len(pool.WriteCalls), wakes)
		}
		view, err := turns.Inspect(ctx, key)
		if err != nil || view.Running || len(view.Pending) != 1 || view.Pending[0].Raw == "" || view.Pending[0].Version != view.Version || view.Pending[0].Scope != store.ScopeClient {
			t.Fatalf("interrupted turn snapshot: %+v, %v", view, err)
		}
		control.Scope, control.Raw, control.Version = store.ScopeClient, view.Pending[0].Raw, view.Version
		if view.Pending[0] != control {
			t.Fatalf("interrupted turn: %+v, %v", view, err)
		}
	}

	old, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire after failure: %v, %v", ok, err)
	}
	stopping, cancel := context.WithCancel(ctx)
	cancel()
	r.handoff(stopping, old)
	if len(wakes) != 2 || wakes[1] != req {
		t.Fatalf("shutdown handoff: %v", wakes)
	}
	next, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("takeover: %v, %v", ok, err)
	}
	r.handoff(ctx, old)
	if err := turns.Verify(ctx, next); err != nil || len(wakes) != 2 {
		t.Fatalf("late handoff disturbed successor: %v, wakeups=%v", err, wakes)
	}
}
