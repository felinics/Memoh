package sessionoperator

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestParseManagedEventAwaitArgs(t *testing.T) {
	t.Parallel()
	child := public.NewSessionID()
	ev, err := eventbuspub.SessionCompleted(child)
	if err != nil {
		t.Fatal(err)
	}
	timeout := int64(30)
	gotTimeout, parsed, ids, err := parseManagedEventAwaitArgs(op.ManagedRequest{
		Timeout: &timeout,
		Message: "wait child",
		Events:  []string{ev.String(), ev.String()},
	})
	if err != nil || gotTimeout != 30 || len(parsed) != 1 || !slices.Equal(ids, []string{ev.String()}) {
		t.Fatalf("parseManagedEventAwaitArgs = (%d, %v, %v, %v)", gotTimeout, parsed, ids, err)
	}
	for _, tc := range []op.ManagedRequest{
		{Message: "missing timeout"},
		{Timeout: new(int64(0))},
		{Timeout: &timeout, Message: "line1\nline2"},
		{Timeout: &timeout, Events: []string{"not-canonical"}},
	} {
		if _, _, _, parseErr := parseManagedEventAwaitArgs(tc); parseErr == nil {
			t.Fatalf("expected parseManagedEventAwaitArgs(%+v) to fail", tc)
		}
	}
}

func TestManagedCompletionStoreAndProjectionBehindError(t *testing.T) {
	t.Parallel()
	base := store.New()
	comp := base.WithCompletionIntentsEnabled(true)
	svc := &Operator{store: base}
	if got := svc.managedCompletionStore(); got != nil {
		t.Fatalf("expected nil completion store when events bus is disabled, got %p", got)
	}
	svc.WithCompletionReadStore(comp)
	if got := svc.managedCompletionStore(); got != comp {
		t.Fatalf("expected injected completion store, got %p", got)
	}
	err := managedProjectionBehindError()
	if !errors.Is(err, store.ErrProjectionBehind) {
		t.Fatalf("expected ErrProjectionBehind wrap, got %v", err)
	}
	ae := apperrtest.RequireCode(t, err, public.CodeStoreFailed)
	if ae.Kind != apperr.KindDependency {
		t.Fatalf("expected KindDependency, got %v", ae.Kind)
	}
	child := public.NewSessionID()
	ev, evErr := eventbuspub.SessionCompleted(child)
	if evErr != nil {
		t.Fatal(evErr)
	}
	if authErr := svc.authorizeManagedEventAwait(t.Context(), uuid.NewV7(), public.NewSessionID(), []eventbuspub.DynamicEventID{ev}); authErr == nil {
		t.Fatal("expected disabled dynamic events wait to fail closed")
	}
	if _, loadErr := eventbus.LoadCompletionMinSeq(t.Context(), nil, svc.managedCompletionStore(), uuid.NewV7(), []string{ev.String()}); loadErr != nil {
		t.Fatalf("expected offline LoadCompletionMinSeq without pool to return empty map, got %v", loadErr)
	}
}

func TestManagedRetryBackoffBounds(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0).UTC()
	svc := &Operator{now: func() time.Time { return now }}
	if got := svc.managedRetryBackoff(now.Add(-time.Second)); got != 0 {
		t.Fatalf("past deadline backoff = %v, want 0", got)
	}
	if got := svc.managedRetryBackoff(now.Add(50 * time.Millisecond)); got != 50*time.Millisecond {
		t.Fatalf("short deadline backoff = %v, want 50ms", got)
	}
	if got := svc.managedRetryBackoff(now.Add(5 * time.Second)); got != managedEventRetryInterval {
		t.Fatalf("long deadline backoff = %v, want %v", got, managedEventRetryInterval)
	}
	if got := domain.MinAwaitTimeoutSeconds; got <= 0 {
		t.Fatalf("unexpected MinAwaitTimeoutSeconds: %d", got)
	}
}

func TestManagedEventAttemptReservesTimeForRemainingTargets(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), managedEventRetryInterval)
		defer cancel()
		first, stop := managedEventAttempt(ctx, 2)
		defer stop()
		<-first.Done()
		if ctx.Err() != nil || !errors.Is(managedEventReadError(first, first.Err()), store.ErrProjectionBehind) {
			t.Fatal("the locked first target must leave the next target time to resolve")
		}
		cancel()
		if !errors.Is(managedEventReadError(ctx, ctx.Err()), context.Canceled) {
			t.Fatal("a caller disconnect must cancel the command")
		}
	})
}

func TestManagedWaitKeepsCutoffsWhenQueuedInputIsWithdrawn(t *testing.T) {
	t.Parallel()
	wait := managedAwait{}
	first := eventbus.CompletionWatermarks{
		AfterSeq: map[string]int64{"withdrawn": 3, "advanced": 4},
		Blocked:  map[string]bool{"withdrawn": true},
	}
	wait.keepCutoffs(first)
	second := eventbus.CompletionWatermarks{AfterSeq: map[string]int64{"advanced": 7}}
	wait.keepCutoffs(second)
	if !second.Ready() || second.AfterSeq["withdrawn"] != 3 || second.AfterSeq["advanced"] != 7 {
		t.Fatalf("lost a cutoff or retained a stale block: %+v", second)
	}
	third := eventbus.CompletionWatermarks{AfterSeq: make(map[string]int64)}
	wait.keepCutoffs(third)
	if third.AfterSeq["withdrawn"] != 3 || third.AfterSeq["advanced"] != 7 {
		t.Fatalf("a later poll can revive a previous answer: %+v", third)
	}
}
