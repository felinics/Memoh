package watchdog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

// Test double for ordered pages, with deterministic mutation at page boundaries.
type recoveryIndex struct {
	entries              []store.RecoveryDueEntry
	scanErr              error
	scans, continuations int
	read                 func(context.Context, bool) error
	beforeNext           func()
	claim                func(store.TurnKey) (store.RecoveryClaimResult, error)
	apply                func(store.RecoveryClaim, store.RecoveryDecision) (store.RecoveryApplyResult, error)
	removed              []store.TurnKey
	malformed            []string
}

type recoveringIndex struct {
	*recoveryIndex
	recovered atomic.Bool
}

func makeTestKey() store.TurnKey {
	return store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
}

func TestDecideRecoveryFiveBranchesAndFences(t *testing.T) {
	t.Parallel()
	key := makeTestKey()
	steer := store.TurnControl{MessageID: "steer", ExpectedTurnClock: 2, Payload: `{"text":"follow up"}`}
	stale := store.TurnControl{MessageID: "stale", ExpectedTurnClock: 1, Payload: `{"text":"stale"}`}
	note := store.TurnControl{MessageID: "note", ExpectedTurnClock: 2, Payload: `{"command":{"kind":"progress","text":"note"}}`}
	stop := &store.TurnCancel{StopID: "stop-1", TargetMessageID: steer.MessageID}
	for _, tc := range []struct {
		name            string
		stage           domain.StateStage
		claim           store.RecoveryClaim
		open, persisted bool
		want            store.RecoveryAction
		recovery        bool
	}{
		{"missing", "", store.RecoveryClaim{}, false, false, store.RecoveryActionRemove, false},
		{"first input", "", store.RecoveryClaim{Pending: []store.TurnControl{steer}}, false, false, store.RecoveryActionWake, false},
		{"empty", domain.StateStageEmpty, store.RecoveryClaim{}, false, false, store.RecoveryActionRemove, false},
		{"cancel before settlement", domain.StateStageToolPending, store.RecoveryClaim{Cancel: stop, Current: steer.MessageID}, true, false, store.RecoveryActionWake, false},
		{"settled cancellation", domain.StateStageCompletedFailure, store.RecoveryClaim{Cancel: stop, Pending: []store.TurnControl{note}}, false, true, store.RecoveryActionClearCancel, false},
		{"cancel needs receipt", domain.StateStageCompletedFailure, store.RecoveryClaim{Cancel: stop, Current: steer.MessageID}, false, true, store.RecoveryActionWake, false},
		{"cancel before ack", domain.StateStageCompletedFailure, store.RecoveryClaim{Cancel: stop, Pending: []store.TurnControl{steer}}, false, true, store.RecoveryActionWake, false},
		{"completed needs receipt", domain.StateStageCompletedSuccess, store.RecoveryClaim{Current: "customer"}, false, false, store.RecoveryActionWake, false},
		{"completed system owner", domain.StateStageCompletedSuccess, store.RecoveryClaim{Current: "customer", CurrentScope: store.ScopeSystem}, false, false, store.RecoveryActionRemove, false},
		{"pending tools", domain.StateStageToolPending, store.RecoveryClaim{Current: "owner", Pending: []store.TurnControl{steer}}, true, false, store.RecoveryActionWake, true},
		{"runnable input", domain.StateStageAssistantCommentary, store.RecoveryClaim{Pending: []store.TurnControl{steer}}, true, false, store.RecoveryActionWake, false},
		{"stale and progress", domain.StateStageAssistantCommentary, store.RecoveryClaim{Pending: []store.TurnControl{stale, note}}, true, false, store.RecoveryActionWake, true},
		{"resuming", domain.StateStageResuming, store.RecoveryClaim{Current: "owner"}, true, false, store.RecoveryActionWake, false},
		{"resuming after eviction", domain.StateStageResuming, store.RecoveryClaim{}, true, false, store.RecoveryActionWake, true},
		{"unanswered input after eviction", domain.StateStageUserMessage, store.RecoveryClaim{}, true, false, store.RecoveryActionWake, true},
		{"unanswered input with owner", domain.StateStageUserMessage, store.RecoveryClaim{Current: "owner"}, true, false, store.RecoveryActionWake, true},
		{"completed tool without reply", domain.StateStageToolCompleted, store.RecoveryClaim{}, true, false, store.RecoveryActionWake, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := RecoverySnapshot{
				Exists: tc.stage != "", StopPersisted: tc.persisted,
				Session: domain.Session{TenantID: key.TenantID, ID: key.SessionID, TurnOpen: tc.open, RevertClock: 1, TurnClock: 2, MainTrackCommitIndex: 7},
				State:   domain.AgentState{Stage: tc.stage, ResumeReason: domain.ResumeReasonUserRequest},
			}
			claim := tc.claim
			claim.TurnKey = key
			dec, err := decideRecovery(claim, snap)
			if err != nil || dec.Action != tc.want || (dec.EnqueueControl != nil) != tc.recovery {
				t.Fatalf("decision = %+v, %v; want %s recovery=%t", dec, err, tc.want, tc.recovery)
			}
			if dec.Action != store.RecoveryActionWake && (dec.SettledRevertClock != 1 || dec.SettledTurnClock != 2) {
				t.Fatalf("wrong settlement clocks: %+v", dec)
			}
			if !tc.recovery {
				return
			}
			in, system, err := turncontrol.DecodeTurnControl(*dec.EnqueueControl)
			want := turncontrol.RecoveryResumeControl{RevertClock: 1, InterruptedTurnClock: 2, MainTrackCommitIndex: 7}
			if err != nil || !system || in.System == nil || in.System.RecoveryResume == nil || *in.System.RecoveryResume != want {
				t.Fatalf("unexpected recovery frontier: %+v, %v", in, err)
			}
			claim.Pending = append(claim.Pending, *dec.EnqueueControl)
			if retry, err := decideRecovery(claim, snap); err != nil || retry.Action != store.RecoveryActionWake || retry.EnqueueControl != nil {
				t.Fatalf("duplicate recovery: %+v, %v", retry, err)
			}
		})
	}
	executionWait := RecoverySnapshot{
		Exists:  true,
		Session: domain.Session{TurnOpen: true, RevertClock: 1, TurnClock: 6, MainTrackCommitIndex: 9},
		State: domain.AgentState{
			Stage: domain.StateStageAwaitPending,
			PendingCalls: []domain.PendingToolCall{{
				InstanceID: "wait", DispatchID: "dispatch", Kind: domain.PendingCallKindAwaitExecution, TimeoutAt: new(time.Now().Add(time.Minute)),
				WorkspaceID: "wks_01h455vb4pex5vsknk084sn02q", ExecutionID: "exec_01jzj5f4esed2rrhxjb06pnpfm",
			}},
		},
	}
	for owner, want := range map[string]store.RecoveryAction{"sys:owner": store.RecoveryActionWake, "": store.RecoveryActionRemove} {
		claim := store.RecoveryClaim{Current: owner, CurrentScope: store.ScopeSystem}
		got, err := decideRecovery(claim, executionWait)
		if err != nil || got.Action != want || got.EnqueueControl != nil {
			t.Fatalf("execution wait owner=%q: %+v, %v; want %s", owner, got, err, want)
		}
		if want == store.RecoveryActionRemove && (got.SettledRevertClock != 0 || got.SettledTurnClock != 0) {
			t.Fatalf("vacant open execution wait must not advance settlement clocks: %+v", got)
		}
	}
	zeroDeadlineWait := RecoverySnapshot{
		Exists:  true,
		Session: domain.Session{TurnOpen: true, RevertClock: 1, TurnClock: 6, MainTrackCommitIndex: 9},
		State: domain.AgentState{
			Stage: domain.StateStageAwaitPending,
			PendingCalls: []domain.PendingToolCall{{
				InstanceID: "wait", DispatchID: "dispatch", Kind: domain.PendingCallKindAwaitExecution,
				WorkspaceID: "wks_01h455vb4pex5vsknk084sn02q", ExecutionID: "exec_01jzj5f4esed2rrhxjb06pnpfm",
			}},
		},
	}
	if got, err := decideRecovery(store.RecoveryClaim{}, zeroDeadlineWait); err != nil || got.Action != store.RecoveryActionWake || got.EnqueueControl == nil {
		t.Fatalf("vacant zero-deadline wait must enqueue recovery resume: %+v, %v", got, err)
	}
	for _, claim := range []store.RecoveryClaim{
		{Current: "sys:owner", CurrentScope: store.ScopeSystem},
		{Pending: []store.TurnControl{steer}},
	} {
		if got, err := decideRecovery(claim, zeroDeadlineWait); err != nil || got.Action != store.RecoveryActionWake || got.EnqueueControl != nil {
			t.Fatalf("zero-deadline wait with existing work must only wake: %+v, %v", got, err)
		}
	}
	// Neither an execution deadline nor a closed turn waits for a runner to close it.
	deferred := executionWait
	deferred.Session.CompletionResetPending = true
	if got, err := decideRecovery(store.RecoveryClaim{}, deferred); err != nil || got.Action != store.RecoveryActionRemove || got.EnqueueControl != nil {
		t.Fatalf("execution wait owing a reset must keep its own recovery: %+v, %v", got, err)
	}
	for _, stage := range []domain.StateStage{domain.StateStageCompletedSuccess, domain.StateStageCompletedFailure} {
		owed := RecoverySnapshot{Exists: true, State: domain.AgentState{Stage: stage}, Session: domain.Session{RevertClock: 1, TurnClock: 2, MainTrackCommitIndex: 7, CompletionResetPending: true}}
		if got, err := decideRecovery(store.RecoveryClaim{}, owed); err != nil || got.Action != store.RecoveryActionRemove {
			t.Fatalf("closed %s: %+v, %v", stage, got, err)
		}
		owed.Session.TurnOpen = true
		got, err := decideRecovery(store.RecoveryClaim{}, owed)
		if err != nil || got.Action != store.RecoveryActionWake || got.EnqueueControl == nil {
			t.Fatalf("open %s owing a completion must enqueue recovery resume: %+v, %v", stage, got, err)
		}
		in, _, err := turncontrol.DecodeTurnControl(*got.EnqueueControl)
		want := turncontrol.RecoveryResumeControl{RevertClock: 1, InterruptedTurnClock: 2, MainTrackCommitIndex: 7}
		if err != nil || in.System == nil || in.System.RecoveryResume == nil || *in.System.RecoveryResume != want {
			t.Fatalf("unexpected recovery frontier: %+v, %v", in, err)
		}
		if got, err = decideRecovery(store.RecoveryClaim{Pending: []store.TurnControl{steer}}, owed); err != nil || got.Action != store.RecoveryActionWake || got.EnqueueControl != nil {
			t.Fatalf("open %s with queued input must only wake: %+v, %v", stage, got, err)
		}
	}
	for _, stage := range []domain.StateStage{domain.StateStageCompletedSuccess, domain.StateStageCompletedFailure, domain.StateStageAwaitPending} {
		for _, open := range []bool{false, true} {
			snap := RecoverySnapshot{Exists: true, State: domain.AgentState{Stage: stage}, Session: domain.Session{TurnOpen: open}}
			want := store.RecoveryActionRemove
			if open {
				want = store.RecoveryActionBackoff
			}
			if got, err := decideRecovery(store.RecoveryClaim{}, snap); err != nil || got.Action != want || got.EnqueueControl != nil {
				t.Fatalf("stage=%s open=%t: %+v, %v; want %s", stage, open, got, err, want)
			}
		}
	}
}

func (s *recoveryIndex) ScanDueRecovery(ctx context.Context, _ time.Time, limit int) ([]store.RecoveryDueEntry, error) {
	s.scans++
	if s.read != nil {
		if err := s.read(ctx, false); err != nil {
			return nil, err
		}
	}
	var sizes [store.RecoveryBucketCount]int
	var out []store.RecoveryDueEntry
	for _, e := range s.entries {
		if sizes[e.Bucket] < limit {
			out = append(out, e)
			sizes[e.Bucket]++
		}
	}
	return out, s.scanErr
}

func (s *recoveryIndex) ScanBucketDueRecoveryAfter(ctx context.Context, bucket uint8, _ time.Time, cursor *store.RecoveryCursor, limit int) ([]store.RecoveryDueEntry, error) {
	s.continuations++
	if s.read != nil {
		if err := s.read(ctx, true); err != nil {
			return nil, err
		}
	}
	if s.beforeNext != nil {
		s.beforeNext()
	}
	var out []store.RecoveryDueEntry
	for _, e := range s.entries {
		if e.Bucket == bucket && e.Cursor().After(*cursor) {
			out = append(out, e)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

func (s *recoveryIndex) ClaimDueRecovery(_ context.Context, key store.TurnKey, _ store.RecoveryClaimOptions) (store.RecoveryClaimResult, error) {
	if s.claim != nil {
		return s.claim(key)
	}
	return store.RecoveryClaimResult{Claim: &store.RecoveryClaim{TurnKey: key}}, nil
}

func (s *recoveryIndex) ApplyRecoveryClaim(_ context.Context, claim store.RecoveryClaim, dec store.RecoveryDecision) (store.RecoveryApplyResult, error) {
	if s.apply != nil {
		return s.apply(claim, dec)
	}
	if dec.Action == store.RecoveryActionRemove {
		s.removed = append(s.removed, claim.TurnKey)
		s.remove(claim.TurnKey)
		return store.RecoveryApplyResult{Removed: true}, nil
	}
	return store.RecoveryApplyResult{Wake: true}, nil
}

func (s *recoveryIndex) RemoveRecoveryMember(_ context.Context, bucket uint8, member string) error {
	s.malformed = append(s.malformed, fmt.Sprintf("%d:%s", bucket, member))
	s.entries = slices.DeleteFunc(s.entries, func(e store.RecoveryDueEntry) bool { return e.Bucket == bucket && e.Member == member })
	return nil
}

func (s *recoveryIndex) remove(key store.TurnKey) {
	s.entries = slices.DeleteFunc(s.entries, func(e store.RecoveryDueEntry) bool { return e.Valid && e.Key == key })
}

func makeEntries(count int, tied bool) []store.RecoveryDueEntry {
	entries := make([]store.RecoveryDueEntry, count)
	for i := range entries {
		entries[i] = store.RecoveryDueEntry{Bucket: 7, Member: fmt.Sprintf("%08d", i), Valid: true, Key: makeTestKey()}
		if !tied {
			entries[i].Score = float64(i + 1)
		}
	}
	return entries
}

func parked(context.Context, store.RecoveryClaim) (RecoverySnapshot, error) {
	return RecoverySnapshot{Exists: true, State: domain.AgentState{Stage: domain.StateStageCompletedSuccess}}, nil
}

func enqueue(context.Context, domain.WakeupRequest) error { return nil }

func TestWatchdogSweepErrorPaths(t *testing.T) {
	t.Parallel()
	entries := makeEntries(6, false)
	inspect, stale, permanent, transient, lost, full := entries[0].Key, entries[1].Key, entries[2].Key, entries[3].Key, entries[4].Key, entries[5].Key
	index := &recoveryIndex{entries: entries}
	index.claim = func(k store.TurnKey) (store.RecoveryClaimResult, error) {
		return store.RecoveryClaimResult{Claim: &store.RecoveryClaim{TurnKey: k, Current: "owner"}}, nil
	}
	var attempts []store.RecoveryAction
	index.apply = func(c store.RecoveryClaim, d store.RecoveryDecision) (store.RecoveryApplyResult, error) {
		attempts = append(attempts, d.Action)
		switch c.TurnKey {
		case inspect:
			return store.RecoveryApplyResult{BackedOff: true}, nil
		case stale:
			return store.RecoveryApplyResult{Stale: true}, nil
		case full:
			if d.EnqueueControl != nil {
				return store.RecoveryApplyResult{}, store.ErrTurnQueueFull
			}
		case lost:
			t.Fatal("must not apply a stale PG baseline")
		}
		return store.RecoveryApplyResult{Wake: true, Attempts: highAttemptsWarnThreshold}, nil
	}
	meters := telemetrytest.NewProviders(t)
	w := New(index, func(_ context.Context, c store.RecoveryClaim) (RecoverySnapshot, error) {
		switch c.TurnKey {
		case inspect:
			return RecoverySnapshot{}, errors.New("PG unavailable")
		case lost:
			return RecoverySnapshot{}, store.ErrTurnLeaseLost
		}
		return RecoverySnapshot{Exists: true, State: domain.AgentState{Stage: domain.StateStageToolPending}}, nil
	}, func(_ context.Context, req domain.WakeupRequest) error {
		if req.Reason != domain.WakeupReasonRecovery {
			t.Fatalf("wrong wakeup reason: %v", req)
		}
		switch req.SessionID {
		case permanent.SessionID:
			return apperr.New(apperr.KindInvalidInput, public.CodeInvalidInput, "invalid arguments")
		case transient.SessionID:
			return apperr.New(apperr.KindDependency, public.CodeStoreFailed, "unavailable")
		case full.SessionID:
			return nil
		default:
			t.Fatalf("unexpected wakeup: %v", req)
			return nil
		}
	}, Config{MeterProvider: meters.MeterProvider})
	rep, err := w.Sweep(t.Context())
	want := SweepReport{Scanned: 6, InspectErrors: 1, ProbeErrors: 1, Skipped: 2, Stale: 2, Woken: 1, PermanentRejections: 1, TransientErrors: 1}
	if err != nil || rep != want || len(attempts) != 6 || attempts[0] != store.RecoveryActionBackoff || attempts[4] != store.RecoveryActionWake || attempts[5] != store.RecoveryActionWake {
		t.Fatalf("sweep: %+v, %v; attempts: %v", rep, err, attempts)
	}
	// The report includes stale claims in Skipped, but each metric has one outcome.
	for outcome, count := range map[string]int64{"inspect_error": 1, "probe_error": 0, "stale": 2, "skipped": 0, "woken": 1} {
		if got := meters.CounterInt64(t, "agentsession.watchdog.entries", attribute.String("outcome", outcome)); got != count {
			t.Errorf("entries %s: got %d, want %d", outcome, got, count)
		}
	}
	for _, class := range []string{"permanent", "transient"} {
		if got := meters.CounterInt64(t, "agentsession.watchdog.wakeup_failures", attribute.String("error_class", class)); got != 1 {
			t.Errorf("wakeup failures %s: got %d, want 1", class, got)
		}
	}
	if got := meters.CounterInt64(t, "agentsession.watchdog.sweeps", attribute.String("outcome", "partial")); got != 1 {
		t.Errorf("partial sweeps: got %d, want 1", got)
	}
}

func (s *recoveringIndex) ScanDueRecovery(ctx context.Context, now time.Time, limit int) ([]store.RecoveryDueEntry, error) {
	if s.recovered.Load() {
		s.claim = nil
		s.scanErr = nil
	}
	return s.recoveryIndex.ScanDueRecovery(ctx, now, limit)
}

func TestWatchdogReadinessAndDrain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		index := &recoveringIndex{recoveryIndex: &recoveryIndex{entries: makeEntries(2048, true), scanErr: errors.New("bucket unavailable")}}
		index.entries = append(index.entries, store.RecoveryDueEntry{Bucket: 8}, store.RecoveryDueEntry{Bucket: 8, Valid: true, Key: makeTestKey()})
		healthy := index.entries[len(index.entries)-1].Key
		index.claim = func(k store.TurnKey) (store.RecoveryClaimResult, error) {
			if k == healthy {
				return store.RecoveryClaimResult{Claim: &store.RecoveryClaim{TurnKey: k}}, nil
			}
			return store.RecoveryClaimResult{}, errors.New("unavailable")
		}
		meters := telemetrytest.NewProviders(t)
		w := New(index, parked, enqueue, Config{Interval: time.Second, MeterProvider: meters.MeterProvider})
		entries := func(outcome string) int64 {
			return meters.CounterInt64(t, "agentsession.watchdog.entries", attribute.String("outcome", outcome))
		}
		if w.Ready() {
			t.Fatal("ready before first discovery")
		}
		if err := w.Start(ctx); err != nil {
			t.Fatal(err)
		}
		if err := w.Start(ctx); !errors.Is(err, errAlreadyStarted) {
			t.Fatalf("double start: %v", err)
		}
		synctest.Wait()
		time.Sleep(999 * time.Millisecond)
		synctest.Wait()
		if w.Ready() || meters.CounterInt64(t, "agentsession.watchdog.sweeps") != 1 || entries("probe_error") != 2048 || entries("removed") != 1 || entries("malformed") != 1 {
			t.Fatalf("unexpected retry or bucket isolation: %+v", meters.CollectMetrics(t))
		}
		index.recovered.Store(true)
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if !w.Ready() || meters.CounterInt64(t, "agentsession.watchdog.sweeps") != 2 || entries("removed") != 2049 {
			t.Fatalf("failed to recover: %+v", meters.CollectMetrics(t))
		}
		cancel()
		<-w.Done()
		if index.scans != 2 || len(index.entries) != 0 || !slices.Equal(index.malformed, []string{"8:"}) {
			t.Fatalf("unexpected scan state after shutdown: %+v", index.recoveryIndex)
		}
		if w.Ready() {
			t.Fatal("loop exit must make probe fail")
		}
		if err := w.Start(t.Context()); !errors.Is(err, ErrStopped) {
			t.Fatalf("start after exit: %v", err)
		}
	})
}

func TestStopWaitsAgainAfterTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		w := New(&recoveryIndex{entries: makeEntries(1, false)}, func(context.Context, store.RecoveryClaim) (RecoverySnapshot, error) {
			<-gate
			return RecoverySnapshot{}, context.Canceled
		}, enqueue, Config{})
		if err := w.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		for range 2 {
			stop, cancel := context.WithTimeout(t.Context(), time.Second)
			err := w.Stop(stop)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || w.Ready() {
				t.Fatalf("stop returned %v before loop drained", err)
			}
		}
		close(gate)
		if err := w.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		select {
		case <-w.Done():
		default:
			t.Fatal("Stop did not wait for loop exit")
		}
		if err := w.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		neverStarted := New(&recoveryIndex{}, parked, enqueue, Config{})
		if err := neverStarted.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := neverStarted.Start(t.Context()); !errors.Is(err, ErrStopped) {
			t.Fatalf("start after Stop: %v", err)
		}
	})
}

func TestSweepFullBuckets(t *testing.T) {
	t.Parallel()
	const page = DefaultPerBucketLimit
	const backlog = 32 * page
	for _, tc := range []struct {
		name                                    string
		count, failures, skipped, lost, corrupt int
		partial                                 bool
	}{
		{"three pages", 2*page + 1, 0, 0, 0, 0, false},
		{"stuck page", page, page, 0, 0, 0, false},
		{"in place", page + 1, 1, 0, 0, 0, false},
		{"reply lost", page + 1, 0, 0, 1, 0, false},
		{"damaged controls", page + 1, 0, 0, 0, page, false},
		{"stuck prefix", page + 1, page, 0, 0, 0, false},
		{"large", 2100, 0, 0, 0, 0, false},
		{"large failing prefix", backlog + 1, backlog, 0, 0, 0, false},
		{"other bucket unavailable", backlog + 1, backlog, 0, 0, 0, true},
		{"all skipped", backlog + 1, 0, backlog + 1, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := makeEntries(tc.count, true)
			index := &recoveryIndex{entries: slices.Clone(entries)}
			if tc.partial {
				index.scanErr = errors.New("another bucket unavailable")
			}
			n := 0
			index.claim = func(key store.TurnKey) (store.RecoveryClaimResult, error) {
				if n >= len(entries) || key != entries[n].Key {
					t.Fatalf("out of order or duplicated entry at %d", n)
				}
				n++
				switch {
				case n == page && tc.lost > 0:
					index.remove(key)
					return store.RecoveryClaimResult{}, errors.New("response lost after advancing")
				case n <= tc.failures:
					return store.RecoveryClaimResult{}, errors.New("unavailable")
				case n <= tc.skipped:
					return store.RecoveryClaimResult{Skipped: true}, nil
				}
				claim := &store.RecoveryClaim{TurnKey: key}
				if n <= tc.corrupt {
					claim.Pending = []store.TurnControl{{Corrupted: true}}
				}
				return store.RecoveryClaimResult{Claim: claim}, nil
			}
			w := New(index, parked, enqueue, Config{})
			rep, err := w.Sweep(t.Context())
			want := SweepReport{Scanned: tc.count, ProbeErrors: tc.failures + tc.lost, Skipped: tc.skipped, Woken: tc.corrupt, Removed: tc.count - tc.failures - tc.lost - tc.skipped - tc.corrupt}
			if rep != want || !errors.Is(err, index.scanErr) || index.scans != 1 || index.continuations != tc.count/DefaultPerBucketLimit {
				t.Fatalf("got %+v, %v; scans=%d, seeks=%d; want %+v", rep, err, index.scans, index.continuations, want)
			}
			if len(index.entries) != tc.failures+tc.skipped+tc.corrupt {
				t.Fatalf("unexpected remaining entries: %d", len(index.entries))
			}
			if tc.failures != 0 {
				index.claim = nil
				if rep, err = w.Sweep(t.Context()); !errors.Is(err, index.scanErr) || rep.Removed != tc.failures || len(index.entries) != 0 {
					t.Fatalf("recovered prefix not drained in one sweep: %+v, %v", rep, err)
				}
			}
		})
	}
}

func TestWatchdogKeysetCursorConcurrentRemovalUnit(t *testing.T) {
	t.Parallel()
	const page = DefaultPerBucketLimit
	for _, tied := range []bool{false, true} {
		for _, pos := range []int{page / 2, page - 1} {
			entries := makeEntries(page+1, tied)
			tail := entries[page].Key
			index := &recoveryIndex{entries: entries}
			index.claim = func(key store.TurnKey) (store.RecoveryClaimResult, error) {
				if key != tail {
					return store.RecoveryClaimResult{}, errors.New("stuck")
				}
				return store.RecoveryClaimResult{Claim: &store.RecoveryClaim{TurnKey: key}}, nil
			}
			index.beforeNext = func() { index.remove(entries[pos].Key) }
			w := New(index, parked, enqueue, Config{})
			rep, err := w.Sweep(t.Context())
			if err != nil || rep.Scanned != page+1 || rep.ProbeErrors != page || rep.Removed != 1 || index.continuations != 1 || !slices.Equal(index.removed, []store.TurnKey{tail}) || len(index.entries) != page-1 {
				t.Fatalf("concurrent removal pos=%d tied=%t: %+v, %v", pos, tied, rep, err)
			}
		}
	}
}

func TestMalformedMembersAreIsolatedByBucket(t *testing.T) {
	t.Parallel()
	key := makeTestKey()
	member, err := store.EncodeRecoveryMember(key)
	if err != nil {
		t.Fatal(err)
	}
	tenant, session, _ := strings.Cut(member, ":")
	upper := strings.ToUpper(tenant) + ":" + session
	if _, parseErr := store.ParseRecoveryMember(upper); parseErr == nil {
		t.Fatalf("accepted noncanonical member %s", upper)
	}
	index := &recoveryIndex{entries: []store.RecoveryDueEntry{
		{Bucket: 0}, {Bucket: 0, Member: member}, {Bucket: 20}, {Bucket: 20, Member: upper}, {Bucket: 20, Member: member, Valid: true, Key: key},
	}}
	w := New(index, parked, enqueue, Config{})
	report, err := w.Sweep(t.Context())
	if err != nil || report.Scanned != 5 || report.MalformedRemoved != 4 || report.Removed != 1 || !slices.Equal(index.removed, []store.TurnKey{key}) ||
		!slices.Equal(index.malformed, []string{"0:", "0:" + member, "20:", "20:" + upper}) || len(index.entries) != 0 {
		t.Fatalf("got %+v %v, removed %+v, malformed %+v", report, err, index.removed, index.malformed)
	}
}
