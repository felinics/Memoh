package eventbus_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sweep"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type offlinePool struct {
	eventbus.EventsTransactor
	err error
}

func (p offlinePool) WithinTenantTx(context.Context, uuid.UUID, *db.TxOptions, func(context.Context, db.Tx) error) error {
	return p.err
}

func (p offlinePool) WithinSystemRead(context.Context, func(context.Context, db.GlobalReader) error) error {
	return p.err
}

func TestEventBusAvailability(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	wait := domain.EventWaitKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID(), InstanceID: "wait"}
	pool := offlinePool{err: errors.New("private database failure")}
	terminal, _ := eventbuspub.TerminalExited("job")
	completion, _ := eventbuspub.SessionCompleted(wait.SessionID)
	for _, mode := range []struct {
		pool    eventbus.EventsTransactor
		admit   *bool
		wantErr error
	}{
		{nil, nil, eventbus.ErrDynamicEventsDisabled},
		{pool, new(false), pool.err},
		{pool, nil, pool.err},
	} {
		bus := eventbus.New(mode.pool, nil, nil, eventbus.Config{AcceptNewDynamicWaits: mode.admit})
		pub := bus.Publisher()
		enabled := mode.pool != nil
		if bus.DynamicEnabled() != enabled || (pub != nil) != enabled || bus.AcceptsNewDynamicWaits() != (enabled && mode.admit == nil) {
			t.Fatalf("inconsistent availability: %+v", mode)
		}
		if res, err := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{Wait: wait}); err != nil || res.Occurred || res.Event != nil {
			t.Fatalf("timer registration: %+v, %v", res, err)
		}
		if res, err := bus.InspectForTimeout(ctx, eventbus.InspectForTimeoutRequest{Wait: wait}); err != nil || res.Occurred || res.Event != nil {
			t.Fatalf("timer inspection: %+v, %v", res, err)
		}
		if n, err := bus.DeleteWaitListeners(ctx, wait, nil); n != 0 || err != nil {
			t.Fatalf("timer listeners: %d, %v", n, err)
		}
		_, register := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{Wait: wait, EventIDs: []string{terminal.String()}})
		_, occur := bus.Occur(ctx, eventbus.OccurRequest{TenantID: wait.TenantID, EventID: terminal.String(), Payload: []byte(`{}`)})
		_, reset := bus.ResetCompletion(ctx, eventbus.ResetCompletionRequest{TenantID: wait.TenantID, SessionID: wait.SessionID, Seq: 1})
		for _, err := range []error{register, occur, reset} {
			if !errors.Is(err, mode.wantErr) {
				t.Errorf("internal error = %v, want %v", err, mode.wantErr)
			}
		}
		if pub != nil {
			for id, want := range map[eventbuspub.DynamicEventID]error{completion: eventbuspub.ErrUnsupportedEventKind, terminal: eventbuspub.ErrUnavailable} {
				_, err := pub.Occur(ctx, eventbuspub.OccurRequest{TenantID: wait.TenantID, EventID: id, Payload: []byte(`{}`)})
				if !errors.Is(err, want) || errors.Is(err, pool.err) || strings.Contains(err.Error(), pool.err.Error()) ||
					(id == terminal && err.Error() != want.Error()) {
					t.Errorf("public error for %s = %v, want only %v", id, err, want)
				}
			}
		}
	}
}

func TestOfflineSweepPreservesCursor(t *testing.T) {
	t.Parallel()
	pool := offlinePool{err: errors.New("offline")}
	w := eventbus.NewDeliveryWorker(pool, nil, turncontrol.NewSystemDeliverer(nil, nil), eventbus.NewPrimaryWaitChecker(pool, nil), eventbus.DeliveryWorkerConfig{})
	var listeners sweep.Cursor[store.EventListenerCursor]
	var expired sweep.Cursor[store.ExpiredEventCursor]
	if _, err := w.SweepListeners(t.Context(), &listeners); !errors.Is(err, pool.err) || listeners.After != nil || !listeners.Cutoff.IsZero() {
		t.Fatalf("delivery cursor: %+v, %v", listeners, err)
	}
	if _, err := w.RunGC(t.Context(), &expired); !errors.Is(err, pool.err) || expired.After != nil || !expired.Cutoff.IsZero() {
		t.Fatalf("GC cursor: %+v, %v", expired, err)
	}
	relay := eventbus.NewCompletionRelay(pool, nil, eventbus.New(pool, nil, nil, eventbus.Config{}), eventbus.RelayConfig{})
	if err := relay.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := relay.Stop(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	if err := relay.Start(t.Context()); err == nil {
		t.Error("two concurrent owners of the same relay")
	}
}
