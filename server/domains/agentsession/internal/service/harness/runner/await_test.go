package runner

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

func TestAwaitPrimaryClockBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		end := start.Add(5 * time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- waitForPrimaryClock(ctx, time.Second, end) }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || time.Since(start) != 0 {
			t.Fatalf("cancellation took %v: %v", time.Since(start), err)
		}
		for _, remaining := range []time.Duration{0, 6 * time.Second} {
			if err := waitForPrimaryClock(t.Context(), remaining, end); !kerneljobs.IsSnooze(err) || time.Since(start) != 0 {
				t.Fatalf("unexpected wait for %v: %v", remaining, err)
			}
		}
		for _, remaining := range []time.Duration{5*time.Second - time.Millisecond, time.Microsecond} {
			if err := waitForPrimaryClock(t.Context(), remaining, end); err != nil {
				t.Fatal(err)
			}
		}
		if err := waitForPrimaryClock(t.Context(), time.Millisecond, end); !kerneljobs.IsSnooze(err) || !time.Now().Equal(end) {
			t.Fatalf("rechecks exceeded the shared budget: elapsed=%v err=%v", time.Since(start), err)
		}
	})
}

func TestAwaitRecheckErrorClasses(t *testing.T) {
	ctx := t.Context()
	expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	canceled, stop := context.WithCancel(ctx)
	stop()
	readErr := errors.New("primary read failed")
	for _, tc := range []struct {
		parent, read context.Context
		err          error
	}{
		{ctx, expired, readErr},
		{ctx, ctx, context.DeadlineExceeded},
		{canceled, expired, nil},
		{canceled, canceled, context.Canceled},
		{expired, expired, kerneljobs.Cancel(readErr)},
		{expired, expired, kerneljobs.Snooze(time.Second)},
	} {
		if got := awaitRecheckError(tc.parent, tc.read, tc.err); !errors.Is(got, tc.err) ||
			kerneljobs.IsSnooze(got) != kerneljobs.IsSnooze(tc.err) || kerneljobs.IsCancel(got) != kerneljobs.IsCancel(tc.err) ||
			(got != nil && got.Error() != tc.err.Error()) {
			t.Errorf("recheck changed %v into %v", tc.err, got)
		}
	}
	if got := awaitRecheckError(ctx, expired, context.DeadlineExceeded); !kerneljobs.IsSnooze(got) {
		t.Fatalf("local budget exhaustion: %v", got)
	}
}

func TestAwaitRetryDeadline(t *testing.T) {
	t.Parallel()
	now := time.Unix(0, 0).UTC()
	for remaining, want := range map[time.Duration]time.Duration{
		-time.Second: 5 * time.Second, 0: 5 * time.Second, time.Second: time.Second, time.Hour: 5 * time.Second,
	} {
		if got := awaitRetryDelay(now, now.Add(remaining)); got != want {
			t.Fatalf("remaining %v: got %v, want %v", remaining, got, want)
		}
	}
	target := now.Add(7 * time.Second)
	for _, offset := range []time.Duration{-2 * time.Second, 2 * time.Second, 8 * time.Second} {
		worker := now.Add(offset)
		if delay := awaitSnoozeDelay(target, func() time.Time { return worker }); !worker.Add(delay).Equal(target) {
			t.Fatalf("worker %v plus delay %v missed target %v", worker, delay, target)
		}
	}
}

func TestRejectedAwaitListenerOwnership(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args, meta []byte
		code       string
		cleanup    bool
	}{
		{[]byte(`{"events":["invalid"],"message":"wait","timeout":1}`), nil, domain.AwaitErrCodeInvalidEventID, false},
		{nil, []byte(`{"event_ids":["terminal:job:exited"]}`), domain.AwaitErrCodeEventNotAuthorized, true},
	} {
		tr := turn{session: domain.Session{ID: public.NewSessionID()}}
		call := domain.PendingToolCall{
			Kind: domain.PendingCallKindAwaitEvent, InstanceID: "wait", TimeoutAt: new(time.Now()),
			Arguments: tc.args, AwaitMeta: tc.meta,
		}
		got, err := tr.resolveAwaits(t.Context(), []domain.PendingToolCall{call}, nil, -1)
		if err != nil || len(got) != 1 || !got[0].call.Equal(call) || got[0].skipListenerCleanup == tc.cleanup {
			t.Fatalf("%s: wrong cleanup set: %+v, %v", tc.code, got, err)
		}
		result := got[0].resultAt(*call.TimeoutAt)
		var out map[string]string
		if err := json.Unmarshal(result.Output, &out); err != nil || !result.IsError || out["code"] != tc.code || out["field"] != "events[0]" {
			t.Fatalf("%s: %s, %v", tc.code, result.Output, err)
		}
		tr.finishAwaits(t.Context(), got)
	}
}

func TestAwaitAuthorizerInfraErrorPropagates(t *testing.T) {
	t.Parallel()
	call := domain.PendingToolCall{
		Kind:       domain.PendingCallKindAwaitEvent,
		InstanceID: "wait",
		TimeoutAt:  new(time.Now()),
		AwaitMeta:  []byte(`{"event_ids":["terminal:job:exited"]}`),
	}
	wantErr := errors.New("database unavailable")
	tr := turn{
		session: domain.Session{TenantID: uuid.NewV7(), ID: public.NewSessionID()},
		authorizeAwait: func(context.Context, uuid.UUID, public.SessionID, []eventbuspub.DynamicEventID) error {
			return wantErr
		},
	}
	got, err := tr.resolveAwaits(t.Context(), []domain.PendingToolCall{call}, nil, -1)
	if !errors.Is(err, wantErr) || len(got) != 0 {
		t.Fatalf("infrastructure error must propagate without settling tool call: decisions=%+v err=%v", got, err)
	}

	tr.authorizeAwait = func(context.Context, uuid.UUID, public.SessionID, []eventbuspub.DynamicEventID) error {
		return domain.ErrUnauthorizedAwaitEvent
	}
	got, err = tr.resolveAwaits(t.Context(), []domain.PendingToolCall{call}, nil, -1)
	if err != nil || len(got) != 1 {
		t.Fatalf("authorization refusal must settle as tool error: decisions=%+v err=%v", got, err)
	}
	var out map[string]string
	result := got[0].resultAt(*call.TimeoutAt)
	if err := json.Unmarshal(result.Output, &out); err != nil || !result.IsError || out["code"] != domain.AwaitErrCodeEventNotAuthorized {
		t.Fatalf("unexpected authorization refusal payload: %s, err=%v", result.Output, err)
	}
}

func TestWaitBatchResolution(t *testing.T) {
	t.Parallel()
	now := time.Unix(100, 0).UTC()
	later := now.Add(time.Hour)
	event := &domain.DynamicEvent{EventID: "b", OccurredAt: new(now.Add(time.Minute)), Payload: []byte(`{"n":9007199254740993}`)}
	hit := domain.EventResolution{Occurred: true, Event: event}
	waits := []pendingWait{
		{call: domain.PendingToolCall{InstanceID: "timer", TimeoutAt: &now}},
		{call: domain.PendingToolCall{InstanceID: "first", TimeoutAt: &now}, meta: domain.AwaitMeta{EventIDs: []string{"b", "a"}}},
		{call: domain.PendingToolCall{InstanceID: "second", TimeoutAt: &later}, meta: domain.AwaitMeta{EventIDs: []string{"b"}}},
		{call: domain.PendingToolCall{InstanceID: "last", TimeoutAt: &later}, meta: domain.AwaitMeta{EventIDs: []string{"c"}}},
	}
	dynamic := []*pendingWait{&waits[1], &waits[2], &waits[3]}
	for _, invalid := range [][]domain.EventResolution{{hit}, {{Occurred: true}, {}, {}}, {{}, {}, hit}} {
		if err := bindWaitEvents(dynamic, invalid); err == nil {
			t.Fatalf("invalid inspection authorized settlement: %+v", invalid)
		}
	}
	const timeout, occurred, sibling = "timed_out", "event_occurred", "interrupted"
	// Columns are the original instances. An empty cell stays pending.
	for _, tc := range []struct {
		inspected time.Time
		target    int
		shared    bool
		want      [4]string
	}{
		{now.Add(-time.Nanosecond), 0, false, [4]string{}},
		{now, 1, false, [4]string{"", timeout}},
		{now, -1, false, [4]string{timeout, timeout}},
		{now, 1, true, [4]string{timeout, occurred, occurred, sibling}},
		{now, -1, true, [4]string{timeout, occurred, occurred, sibling}},
		{later, 2, true, [4]string{timeout, occurred, occurred, timeout}},
	} {
		batch := slices.Clone(waits)
		if tc.shared {
			if err := bindWaitEvents([]*pendingWait{&batch[1], &batch[2], &batch[3]}, []domain.EventResolution{hit, hit, {}}); err != nil {
				t.Fatal(err)
			}
		}
		var statuses [4]string
		previous := -1
		for _, decision := range resolveWaitResults(batch, tc.target, tc.inspected) {
			i := slices.IndexFunc(waits, func(w pendingWait) bool { return decision.call.Equal(w.call) })
			if i <= previous || decision.skipListenerCleanup {
				t.Fatalf("duplicate, reordered or foreign result: %+v", decision.call)
			}
			previous = i
			settled := later.Add(time.Hour)
			result := decision.resultAt(settled)
			var out struct {
				Status     string    `json:"status"`
				Reason     string    `json:"reason"`
				Timestamp  time.Time `json:"timestamp"`
				OccurredAt time.Time `json:"occurred_at"`
				Events     []string  `json:"events"`
				Payload    struct {
					N int64 `json:"n"`
				} `json:"payload"`
			}
			if err := json.Unmarshal(result.Output, &out); err != nil || result.IsError || out.Status == "" || !out.Timestamp.Equal(settled) ||
				out.Events == nil || !slices.Equal(out.Events, waits[i].meta.EventIDs) ||
				(out.Status == sibling && out.Reason != "sibling_event_triggered") ||
				(out.Status == occurred && (!out.OccurredAt.Equal(*event.OccurredAt) || out.Payload.N != 9007199254740993)) {
				t.Fatalf("result %d: %s, %v", i, result.Output, err)
			}
			statuses[i] = out.Status
		}
		if statuses != tc.want {
			t.Fatalf("%+v: got %v", tc, statuses)
		}
	}
}

func TestBlockedRegistrationKeepsReadyTargetsAndIndependentTimers(t *testing.T) {
	t.Parallel()
	now := time.Now()
	ids := []string{"blocked", "ready", "lagging"}
	waits := []pendingWait{
		{call: domain.PendingToolCall{InstanceID: "dynamic", TimeoutAt: &now}, meta: domain.AwaitMeta{EventIDs: ids}},
		{call: domain.PendingToolCall{InstanceID: "timer", TimeoutAt: &now}},
	}
	if err := bindWaitEvents([]*pendingWait{&waits[0]}, []domain.EventResolution{{Unconfirmed: true}}); err != nil {
		t.Fatal(err)
	}
	if !waits[0].deferred {
		t.Fatal("unconfirmed resolution did not mark wait as deferred")
	}
	if got := resolveWaitResults(waits, -1, now); len(got) != 1 || got[0].call.InstanceID != "timer" {
		t.Fatalf("only the independent timer can time out: %+v", got)
	}
	sibling := pendingWait{
		call:  domain.PendingToolCall{InstanceID: "sibling", TimeoutAt: &now},
		meta:  domain.AwaitMeta{EventIDs: []string{"ready"}},
		event: &domain.DynamicEvent{EventID: "ready", OccurredAt: &now, Payload: []byte(`{}`)},
	}
	withHit := []pendingWait{waits[0], sibling}
	got := resolveWaitResults(withHit, -1, now.Add(time.Minute))
	if len(got) != 2 {
		t.Fatalf("expected both waits settled when sibling hits: %+v", got)
	}
	var out struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(got[0].resultAt(now.Add(time.Minute)).Output, &out); err != nil {
		t.Fatal(err)
	}
	if out.Status != "interrupted" || out.Reason != "sibling_event_triggered" {
		t.Fatalf("deferred wait past deadline must be interrupted by sibling, got %+v", out)
	}
}
