package domain_test

import (
	"encoding/json/jsontext"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
)

func TestEventWaitKeyAndNormalizers(t *testing.T) {
	t.Parallel()

	tid := uuid.NewV7()
	sid := public.NewSessionID()

	wk, err := (domain.EventWaitKey{
		TenantID:   tid,
		SessionID:  sid,
		InstanceID: "  wait-inst-1  ",
	}).Normalized()
	if err != nil {
		t.Fatalf("Normalized: %v", err)
	}
	if wk.InstanceID != "wait-inst-1" {
		t.Fatalf("InstanceID = %q, want wait-inst-1", wk.InstanceID)
	}

	if valErr := (domain.EventWaitKey{SessionID: sid, InstanceID: "x"}).Validate(); valErr == nil {
		t.Fatal("expected nil tenant_id to fail validation")
	}
	if valErr := (domain.EventWaitKey{TenantID: tid, InstanceID: "x"}).Validate(); valErr == nil {
		t.Fatal("expected zero session_id to fail validation")
	}
	if valErr := (domain.EventWaitKey{TenantID: tid, SessionID: sid, InstanceID: "bad\x00id"}).Validate(); !errors.Is(valErr, domain.ErrInvalidWaitInstanceID) {
		t.Fatalf("control char instance_id err = %v, want ErrInvalidWaitInstanceID", valErr)
	}

	ids, err := domain.NormalizeEventIDs([]string{" b ", "a", "a", "Z", "b"})
	if err != nil {
		t.Fatalf("NormalizeEventIDs: %v", err)
	}
	if !slices.Equal(ids, []string{"b", "a", "Z"}) {
		t.Fatalf("NormalizeEventIDs = %v, want first occurrences [b a Z]", ids)
	}
	if _, normErr := domain.NormalizeEventID(strings.Repeat("x", domain.MaxEventIDLength+1)); !errors.Is(normErr, domain.ErrInvalidEventID) {
		t.Fatalf("oversized event_id err = %v, want ErrInvalidEventID", normErr)
	}

	// Completion detection delegates to public/eventbus.ParseDynamicEventID.
	compID, err := eventbuspub.SessionCompleted(sid)
	if err != nil {
		t.Fatalf("SessionCompleted: %v", err)
	}
	if !domain.IsCompletionEventID(compID.String()) {
		t.Fatalf("IsCompletionEventID(%q) = false, want true", compID.String())
	}
	if domain.IsCompletionEventID("session:" + sid.String() + ":stopped") {
		t.Fatal("IsCompletionEventID must reject non-complete actions")
	}
	if domain.IsCompletionEventID("terminal:term-1:exited") {
		t.Fatal("IsCompletionEventID must return false for terminal events")
	}

	// Payload normalization rejects JSON null and trailing garbage, defaults empty to {}.
	emptyPayload, err := domain.NormalizeEventPayload(nil)
	if err != nil || string(emptyPayload) != "{}" {
		t.Fatalf("NormalizeEventPayload(nil) = (%q, %v), want ({}, nil)", string(emptyPayload), err)
	}
	for _, bad := range []string{"null", " null ", `{"a":1}{"b":2}`, "{invalid"} {
		if _, err := domain.NormalizeEventPayload(jsontext.Value(bad)); !errors.Is(err, domain.ErrInvalidEventPayload) {
			t.Fatalf("NormalizeEventPayload(%q) err = %v, want ErrInvalidEventPayload", bad, err)
		}
	}

	// A delivery candidate carries only the source of a bound result.
	now := time.Now().UTC()
	l := domain.EventListener{
		TenantID:           tid,
		EventID:            compID.String(),
		ListenerSessionID:  sid,
		InstanceID:         wk.InstanceID,
		OccurredAt:         &now,
		CompletionSourceID: "src-1",
	}
	if !l.Occurred() || l.WaitKey() != wk || !l.OccurredAt.Equal(now) || l.CompletionSourceID != "src-1" {
		t.Fatalf("incorrect completion listener: %+v", l)
	}
	l.OccurredAt = nil
	if l.Occurred() {
		t.Fatal("listener without occurrence time reported a hit")
	}
}
