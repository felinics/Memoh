package jobs

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type fakeSweeper struct {
	enabled bool
	buckets int
	mu      sync.Mutex
	seen    []int
	onSweep func(int)
	lost    map[int][]process.TerminalNotification
	pending map[int][]process.TerminalNotification
	errAt   map[int]error
}

type fakePublisher struct {
	mu      sync.Mutex
	events  []process.TerminalNotification
	failIDs map[uuid.UUID]bool
	onCall  func(context.Context, process.TerminalNotification)
}

func (f *fakeSweeper) Enabled() bool    { return f.enabled }
func (f *fakeSweeper) BucketCount() int { return f.buckets }
func (f *fakeSweeper) Sweep(_ context.Context, bucket, _ int) ([]process.TerminalNotification, []process.TerminalNotification, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, bucket)
	if f.onSweep != nil {
		f.onSweep(bucket)
	}
	if err := f.errAt[bucket]; err != nil {
		return nil, nil, err
	}
	return f.lost[bucket], f.pending[bucket], nil
}

func (p *fakePublisher) PublishAndAck(ctx context.Context, notif process.TerminalNotification) error {
	if p.onCall != nil {
		p.onCall(ctx, notif)
	}
	p.mu.Lock()
	p.events = append(p.events, notif)
	fail := p.failIDs[notif.EventID]
	p.mu.Unlock()
	if fail {
		return errors.New("pg unavailable")
	}
	return nil
}

func makeTestNotif() process.TerminalNotification {
	return process.TerminalNotification{
		TenantID:    uuid.NewV7(),
		WorkspaceID: public.NewWorkspaceID(),
		ExecutionID: domain.NewExecutionID(),
		EventID:     uuid.NewV7(),
		RecordedAt:  time.Unix(100, 0).UTC(),
	}
}

func TestRunWatchdogSweepsAllBucketsBeforePublishing(t *testing.T) {
	t.Parallel()
	lostNotif := makeTestNotif()
	pendingNotif := makeTestNotif()
	var orderMu sync.Mutex
	var order []string
	record := func(step string) {
		orderMu.Lock()
		order = append(order, step)
		orderMu.Unlock()
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sweeper := &fakeSweeper{
		enabled: true,
		buckets: 3,
		onSweep: func(int) { record("sweep") },
		lost:    map[int][]process.TerminalNotification{0: {lostNotif}},
		pending: map[int][]process.TerminalNotification{0: {lostNotif}, 2: {pendingNotif}},
		errAt:   map[int]error{1: errors.New("redis timeout")},
	}
	var remaining atomic.Int32
	remaining.Store(2)
	pub := &fakePublisher{
		failIDs: map[uuid.UUID]bool{lostNotif.EventID: true},
		onCall: func(pubCtx context.Context, _ process.TerminalNotification) {
			if _, hasDeadline := pubCtx.Deadline(); !hasDeadline {
				t.Error("publish call missing bounded time budget")
			}
			record("publish")
			if remaining.Add(-1) == 0 {
				cancel()
			}
		},
	}
	if err := RunWatchdog(ctx, sweeper, pub, nil, time.Hour); err != nil {
		t.Fatalf("RunWatchdog: %v", err)
	}
	if !slices.Equal(sweeper.seen, []int{0, 1, 2}) {
		t.Fatalf("buckets swept = %v, want [0 1 2]", sweeper.seen)
	}
	wantOrder := []string{"sweep", "sweep", "sweep", "publish", "publish"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("execution order = %v, want %v", order, wantOrder)
	}
	if len(pub.events) != 2 {
		t.Fatalf("published %d events, want 2 deduplicated events", len(pub.events))
	}
	seenIDs := map[uuid.UUID]bool{pub.events[0].EventID: true, pub.events[1].EventID: true}
	if !seenIDs[lostNotif.EventID] || !seenIDs[pendingNotif.EventID] {
		t.Fatalf("published events = %+v, want stable lost and pending event IDs", pub.events)
	}
}

func TestRunWatchdogBoundsPublishConcurrency(t *testing.T) {
	t.Parallel()
	batch := make([]process.TerminalNotification, 0, defaultPublishConcurrency+4)
	for range defaultPublishConcurrency + 4 {
		batch = append(batch, makeTestNotif())
	}
	var inFlight, maxInFlight atomic.Int32
	pub := &fakePublisher{
		onCall: func(context.Context, process.TerminalNotification) {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
		},
	}
	publishNotifications(t.Context(), pub, batch)
	if len(pub.events) != len(batch) {
		t.Fatalf("published %d events, want %d", len(pub.events), len(batch))
	}
	if got := maxInFlight.Load(); got > defaultPublishConcurrency {
		t.Fatalf("max concurrent publishes = %d, want <= %d", got, defaultPublishConcurrency)
	}
}

func TestRunWatchdogNoopWhenDisabledOrMissingCollaborators(t *testing.T) {
	t.Parallel()
	if err := RunWatchdog(t.Context(), nil, &fakePublisher{}, nil, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	sweeper := &fakeSweeper{enabled: false, buckets: 4}
	if err := RunWatchdog(t.Context(), sweeper, &fakePublisher{}, nil, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if len(sweeper.seen) != 0 {
		t.Fatal("disabled sweeper must not sweep any bucket")
	}
}
