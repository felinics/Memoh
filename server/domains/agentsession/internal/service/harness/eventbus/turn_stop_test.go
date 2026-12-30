package eventbus

import (
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	pub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
)

func TestTurnStopFenceAndRetention(t *testing.T) {
	session := domain.Session{ID: public.SessionIDFromUUID(uuid.NewV7()), CreatedAt: time.UnixMicro(123), TurnClock: 5, TurnOpen: true, RevertClock: 2}
	for _, tc := range []struct {
		g, r, c int64
		want    string
	}{
		{123, 2, 4, "closed"},
		{123, 2, 5, "pending"},
		{123, 2, 6, "pending"},
		{123, 2, 7, "not_found"},
		{122, 2, 4, "expired"},
		{123, 1, 4, "expired"},
		{123, 3, 6, "expired"},
	} {
		target := pub.Turn{Generation: tc.g, RevertClock: tc.r, TurnClock: tc.c}
		if got := turnPosition(session, target); got != tc.want {
			t.Fatalf("%+v = %s", tc, got)
		}
		id, err := pub.TurnStopped(session.ID, target)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := pub.ParseDynamicEventID(id.String())
		if err != nil || parsed != id || parsed.IsCompletion() {
			t.Fatalf("%+v: %v", parsed, err)
		}
		req := pub.OccurRequest{TenantID: uuid.NewV7(), EventID: id, Payload: []byte(`{"status":"completed"}`)}
		if !errors.Is(req.Validate(), pub.ErrUnsupportedEventKind) {
			t.Fatal("external producer could forge a turn stop")
		}
	}
	now := time.Now().UTC()
	ev := domain.DynamicEvent{OccurredAt: &now, Deadline: new(now.Add(time.Hour)), Payload: []byte(`{"status":"parked","stopped_at":"2026-01-01T00:00:00Z"}`)}
	expired, err := retainedStop(ev, *ev.Deadline)
	if err != nil || expired.Status != "expired" || expired.Event.Occurred() {
		t.Fatalf("expiry: %+v %v", expired, err)
	}
}
