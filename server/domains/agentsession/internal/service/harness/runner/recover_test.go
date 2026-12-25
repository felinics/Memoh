package runner

import (
	"context"
	"encoding/json/v2"
	"errors"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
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
	followUp := store.TurnControl{MessageID: "next", ExpectedTurnClock: 1, Payload: `{"text":"follow up","predecessor":"user"}`}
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
		{[]store.TurnControl{progress, followUp}, ""},
	} {
		worker.mirror.Pending = tc.pending
		m := &commentaryRecovery{}
		err := worker.resumeAfterLoss(t.Context(), m)
		if m.reason != tc.want || (tc.want != "" && !errors.Is(err, context.Canceled)) || (tc.want == "" && err != nil) {
			t.Errorf("pending=%d: Resume(%q), err=%v; want %q", len(tc.pending), m.reason, err, tc.want)
		}
	}
}

func TestRecoveryCountsExecutedSteps(t *testing.T) {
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
	if requests, tools := completedSteps(records); requests != 2 || tools != 1 {
		t.Fatalf("got %d generations, %d tools; want 2 generations and one executed tool", requests, tools)
	}
}

func TestWakeAtCapacityKeepsJob(t *testing.T) {
	r := New(nil, nil, nil, nil, nil, nil, 1)
	r.ctx = t.Context()
	r.slots <- struct{}{}
	if err := r.Wake(t.Context(), domain.WakeupRequest{}); !kerneljobs.IsSnooze(err) {
		t.Fatalf("busy worker returned %v, want snooze", err)
	}
}

func TestRunnerStopRespectsContextDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := New(nil, nil, nil, nil, nil, nil, 1)
		workerCtx, cancel := context.WithCancel(t.Context())
		r.ctx, r.cancel = workerCtx, cancel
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
		if workerCtx.Err() == nil {
			t.Fatal("Stop did not cancel runner context")
		}
	})
}

func TestHandoffSharesSingleBoundedBudgetWithWake(t *testing.T) {
	ctx := t.Context()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"hi"}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %v, %v", ok, err)
	}
	var wakeRemaining time.Duration
	r := New(nil, nil, nil, turns, func(dCtx context.Context, _ domain.WakeupRequest) error {
		dl, has := dCtx.Deadline()
		if !has {
			t.Fatal("handoff wake missing deadline")
		}
		wakeRemaining = time.Until(dl)
		return nil
	}, nil, 1)

	before := time.Now()
	stopping, cancel := context.WithCancel(ctx)
	cancel()
	r.handoff(stopping, lease)
	if wakeRemaining <= 0 || wakeRemaining > heartbeat {
		t.Fatalf("handoff wake remaining = %v, want in (0, %v]", wakeRemaining, heartbeat)
	}
	if elapsed := time.Since(before); elapsed+wakeRemaining > heartbeat+200*time.Millisecond {
		t.Fatalf("handoff stacked timeouts: elapsed=%v remaining=%v budget=%v", elapsed, wakeRemaining, heartbeat)
	}
}

func TestRunnerStopBoundsHandoffCleanupToStopDeadline(t *testing.T) {
	ctx := t.Context()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: uuid.NewV7().String(), Payload: `{"text":"hi"}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %v, %v", ok, err)
	}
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
		if err != nil || view.Running || len(view.Pending) != 1 || view.Pending[0] != control {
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
