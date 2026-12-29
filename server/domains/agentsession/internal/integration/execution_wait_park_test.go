package integration_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func ackOpeningControl(ctx context.Context, t *testing.T, turns *store.TurnStore, lease store.TurnLease, messageID string) {
	t.Helper()
	view, err := turns.Inspect(ctx, lease.TurnKey)
	if err != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != messageID {
		t.Fatalf("inspect opening control %q: %+v, %v", messageID, view, err)
	}
	if _, err = turns.AckAndInspect(ctx, lease, view.Pending[0], -1); err != nil {
		t.Fatalf("ack opening control %q: %v", messageID, err)
	}
}

func TestExecutionWaitParkPreservesControlAndLeaseFences(t *testing.T) {
	ctx := t.Context()
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: "owner", Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if !ok || err != nil {
		t.Fatalf("first lease: %t, %v", ok, err)
	}
	ackOpeningControl(ctx, t, turns, lease, "owner")
	deadline := time.Now().UTC().Add(4 * time.Hour)
	calls := []domain.PendingToolCall{{
		Kind: domain.PendingCallKindAwaitEvent, InstanceID: domain.NewToolInstanceID(), DispatchID: uuid.NewV7().String(),
		WorkspaceID: workspace.NewWorkspaceID().String(), ExecutionID: "exec_01jzj5f4esed2rrhxjb06pnpfm", TimeoutAt: &deadline,
	}}
	failed := errors.New("timer insert failed")
	turns.SetWaitScheduler(func(context.Context, store.TurnKey, []domain.PendingToolCall) error { return failed })
	if parked, parkErr := turns.Park(ctx, lease, calls); parked || !errors.Is(parkErr, domain.ErrExecutionWaitTooLong) {
		t.Fatalf("accepted excessive wait: %t, %v", parked, parkErr)
	}
	deadline = time.Now().UTC().Add(domain.MaxExecutionWait)
	if parked, parkErr := turns.Park(ctx, lease, calls); parked || !errors.Is(parkErr, failed) {
		t.Fatalf("park without a durable deadline: %t, %v", parked, parkErr)
	}
	if err = turns.Verify(ctx, lease); err != nil {
		t.Fatalf("timer failure lost owner: %v", err)
	}
	// Admit the control between scheduling and the final lease check.
	turns.SetWaitScheduler(func(ctx context.Context, got store.TurnKey, _ []domain.PendingToolCall) error {
		_, admitErr := turns.AdmitControl(ctx, got, "owner", store.TurnControl{MessageID: "steer", Payload: `{}`, ExpectedTurnClock: 1})
		return admitErr
	})
	if parked, parkErr := turns.Park(ctx, lease, calls); parkErr != nil || parked {
		t.Fatalf("park with queued input: %t, %v", parked, parkErr)
	}
	if released, releaseErr := turns.ReleaseStaleWake(ctx, lease, true); releaseErr != nil || released {
		t.Fatalf("released with queued input: %t, %v", released, releaseErr)
	}
	if !isInRecoveryIndex(ctx, t, client, turns, key) {
		t.Fatal("queued input left recovery index after rejected park")
	}
	steerView, err := turns.Inspect(ctx, key)
	if err != nil || len(steerView.Pending) != 1 || steerView.Pending[0].MessageID != "steer" {
		t.Fatalf("inspect steer: %+v, %v", steerView, err)
	}
	if err = turns.Join(ctx, lease, steerView.Pending[0]); err != nil {
		t.Fatal(err)
	}
	turns.SetWaitScheduler(func(context.Context, store.TurnKey, []domain.PendingToolCall) error { return nil })
	if parked, parkErr := turns.Park(ctx, lease, calls); parkErr != nil || !parked {
		t.Fatalf("park: %t, %v", parked, parkErr)
	}
	if isInRecoveryIndex(ctx, t, client, turns, key) {
		t.Fatal("park did not atomically remove session from recovery index")
	}
	restarted := store.NewTurnStore(client)
	view, err := restarted.Inspect(ctx, key)
	if err != nil || view.Running || view.MessageID != "owner" || len(view.Pending) != 0 {
		t.Fatalf("lost parked turn: %+v, %v", view, err)
	}
	wd := watchdog.New(restarted, func(context.Context, store.RecoveryClaim) (watchdog.RecoverySnapshot, error) {
		t.Fatal("watchdog inspected a legally parked wait")
		return watchdog.RecoverySnapshot{}, nil
	}, func(context.Context, domain.WakeupRequest) error {
		t.Fatal("watchdog woke a legally parked wait")
		return nil
	}, watchdog.Config{})
	if rep, sweepErr := wd.Sweep(ctx); sweepErr != nil || rep.Scanned != 0 || rep.Woken != 0 || rep.Removed != 0 {
		t.Fatalf("watchdog touched parked wait: %+v, %v", rep, sweepErr)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base, err := restarted.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{base, base + ":receipt:owner"} {
		ttl, ttlErr := raw.Do(ctx, raw.B().Ttl().Key(k).Build()).AsInt64()
		if ttlErr != nil || ttl < int64(time.Until(deadline).Seconds()) {
			t.Fatalf("expiry precedes the deadline: %d, %v", ttl, ttlErr)
		}
		expires, expiryErr := raw.Do(ctx, raw.B().Expiretime().Key(k).Build()).AsInt64()
		if expiryErr != nil || expires != deadline.Add(2*time.Hour).Unix() {
			t.Fatalf("unexpected expiry after the maximum wait: %d, %v", expires, expiryErr)
		}
	}
	makeRecoveryEntryDueNow(ctx, t, client, restarted, key, time.Now().Add(-time.Minute))
	next, ok, err := restarted.Acquire(ctx, key)
	if err != nil || !ok || next.Token == lease.Token {
		t.Fatalf("reacquire: %t, %v", ok, err)
	}
	if parked, parkErr := turns.Park(ctx, lease, calls); !errors.Is(parkErr, store.ErrTurnLeaseLost) || parked {
		t.Fatalf("stale owner parked successor: %t, %v", parked, parkErr)
	}
	if released, releaseErr := turns.ReleaseStaleWake(ctx, lease, true); !errors.Is(releaseErr, store.ErrTurnLeaseLost) || released {
		t.Fatalf("stale owner released successor: %t, %v", released, releaseErr)
	}
	restarted.SetWaitScheduler(func(ctx context.Context, got store.TurnKey, _ []domain.PendingToolCall) error {
		return restarted.Cancel(ctx, got, "owner", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled})
	})
	if parked, parkErr := restarted.Park(ctx, next, calls); parkErr != nil || parked {
		t.Fatalf("park after stop: %t, %v", parked, parkErr)
	}
	if released, releaseErr := restarted.ReleaseStaleWake(ctx, next, true); releaseErr != nil || released {
		t.Fatalf("released after stop: %t, %v", released, releaseErr)
	}
	if !isInRecoveryIndex(ctx, t, client, restarted, key) {
		t.Fatal("cancelled session left recovery index")
	}
	view, err = restarted.Inspect(ctx, key)
	if err != nil || !view.Running || view.Cancel == nil || view.Cancel.Reason.Kind != domain.FailureKindCancelled {
		t.Fatalf("stop was lost: %+v, %v", view, err)
	}
	// Verify ReleaseStaleWake respects removeRecovery=false vs true without controls/cancel.
	unparkKey := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	if _, err = restarted.AdmitControl(ctx, unparkKey, "", store.TurnControl{MessageID: "u", Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	uLease, ok, err := restarted.Acquire(ctx, unparkKey)
	if err != nil || !ok {
		t.Fatalf("acquire unparkKey: %t, %v", ok, err)
	}
	ackOpeningControl(ctx, t, restarted, uLease, "u")
	if released, releaseErr := restarted.ReleaseStaleWake(ctx, uLease, false); releaseErr != nil || !released {
		t.Fatalf("ReleaseStaleWake(false): %t, %v", released, releaseErr)
	}
	if !isInRecoveryIndex(ctx, t, client, restarted, unparkKey) {
		t.Fatal("ReleaseStaleWake(false) dropped session from recovery index")
	}
	uLease2, ok, err := restarted.Acquire(ctx, unparkKey)
	if err != nil || !ok {
		t.Fatalf("reacquire unparkKey: %t, %v", ok, err)
	}
	if released, releaseErr := restarted.ReleaseStaleWake(ctx, uLease2, true); releaseErr != nil || !released {
		t.Fatalf("ReleaseStaleWake(true): %t, %v", released, releaseErr)
	}
	if isInRecoveryIndex(ctx, t, client, restarted, unparkKey) {
		t.Fatal("ReleaseStaleWake(true) left parked session in recovery index")
	}
}
