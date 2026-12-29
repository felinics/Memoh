package store_test

import (
	"encoding/json/jsontext"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func TestEventStoreOfflineValidationGuards(t *testing.T) {
	t.Parallel()

	es := store.NewEventStore()
	tid := uuid.NewV7()
	sid := public.NewSessionID()
	compID, _ := eventbuspub.SessionCompleted(sid)
	var zeroTx db.Tx

	// Ordinary Occur refuses completion addresses before touching the DB.
	_, err := es.Occur(t.Context(), zeroTx, store.OccurEventParams{
		TenantID: tid,
		EventID:  compID.String(),
		Payload:  jsontext.Value(`{"ok":true}`),
	})
	if !errors.Is(err, store.ErrCompletionProtocolViolation) {
		t.Fatalf("Occur(completion) err = %v, want ErrCompletionProtocolViolation", err)
	}

	// ResetCompletion rejects non-positive seq or zero ids.
	if _, resetErr := es.ResetCompletion(t.Context(), zeroTx, store.ResetCompletionParams{
		TenantID:  tid,
		SessionID: sid,
		Seq:       0,
	}); resetErr == nil {
		t.Fatal("expected ResetCompletion(seq=0) error")
	}

	// OccurCompletion rejects missing source_event_id or JSON null payload.
	if _, occErr := es.OccurCompletion(t.Context(), zeroTx, store.OccurCompletionParams{
		TenantID:      tid,
		SessionID:     sid,
		Seq:           1,
		SourceEventID: "",
		Payload:       jsontext.Value(`{"ok":true}`),
	}); occErr == nil {
		t.Fatal("expected OccurCompletion(empty source_event_id) error")
	}
	if _, occErr := es.OccurCompletion(t.Context(), zeroTx, store.OccurCompletionParams{
		TenantID:      tid,
		SessionID:     sid,
		Seq:           1,
		SourceEventID: "src-1",
		Payload:       jsontext.Value(`null`),
	}); !errors.Is(occErr, domain.ErrInvalidEventPayload) {
		t.Fatalf("OccurCompletion(null payload) err = %v, want ErrInvalidEventPayload", occErr)
	}

	// Both paths validate the entire batch before touching the database.
	now := time.Now().UTC()
	first := store.EventWaitParams{Wait: domain.EventWaitKey{TenantID: tid, SessionID: sid, InstanceID: "a"}, TimeoutAt: now.Add(time.Minute)}
	second := first
	second.Wait.InstanceID = "b"
	for _, register := range []bool{true, false} {
		res, err := es.ResolveWaitBatch(t.Context(), zeroTx, []store.EventWaitParams{first, second}, register, now)
		if err != nil || len(res) != 2 || res[0].Occurred || res[1].Occurred {
			t.Fatalf("timer-only batch (register=%t) = (%+v, %v), want two pending waits", register, res, err)
		}
		bad := second
		bad.EventIDs = []string{"terminal:t:exited"}
		bad.Wait.TenantID = uuid.NewV7()
		if _, err := es.ResolveWaitBatch(t.Context(), zeroTx, []store.EventWaitParams{first, bad}, register, now); err == nil {
			t.Fatal("mixed tenant batch accepted")
		}
		bad.Wait = first.Wait
		bad.Wait.InstanceID = " a "
		if _, err := es.ResolveWaitBatch(t.Context(), zeroTx, []store.EventWaitParams{first, bad}, register, now); err == nil {
			t.Fatal("duplicate wait key accepted")
		}
	}
}
