package domain_test

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

func TestDynamicEventRelayRequestValidate(t *testing.T) {
	t.Parallel()
	tenant := uuid.NewV7()
	sid := public.NewSessionID()
	askID, err := eventbuspub.AskAnswered(sid, 1)
	if err != nil {
		t.Fatal(err)
	}
	termID, err := eventbuspub.TerminalExited("exec_123")
	if err != nil {
		t.Fatal(err)
	}
	compID, err := eventbuspub.SessionCompleted(sid)
	if err != nil {
		t.Fatal(err)
	}
	if err := (domain.DynamicEventRelayRequest{TenantID: tenant, EventID: askID.String()}).Validate(); err != nil {
		t.Fatalf("ask_answered should validate: %v", err)
	}
	if err := (domain.DynamicEventRelayRequest{TenantID: tenant, EventID: termID.String()}).Validate(); err != nil {
		t.Fatalf("terminal_exited should validate: %v", err)
	}
	if err := (domain.DynamicEventRelayRequest{TenantID: tenant, EventID: compID.String()}).Validate(); err == nil {
		t.Fatal("session_completed must be rejected by dynamic relay request")
	}
	if err := (domain.DynamicEventRelayRequest{TenantID: uuid.Nil(), EventID: termID.String()}).Validate(); err == nil {
		t.Fatal("nil tenant_id must be rejected")
	}
}

func TestBuildAskAnsweredEventPayloadRedactsSecrets(t *testing.T) {
	t.Parallel()
	sid := public.NewSessionID()
	form := op.AskForm{
		Questions: []op.AskQuestion{
			{ID: "env", Header: "Environment", Question: "Which environment?"},
			{ID: "token", Header: "API Token", Question: "Enter token", IsSecret: true},
		},
	}
	rawQ, err := json.Marshal(form)
	if err != nil {
		t.Fatal(err)
	}
	rawA, err := json.Marshal(op.AskResponse{
		Answers: map[string]op.QuestionAnswer{
			"env":   {UserNote: new("staging")},
			"token": {UserNote: new("super-secret-value-123")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := domain.BuildAskAnsweredEventPayload(sid, 3, time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC), domain.AskUserAnsweredPayload{
		AskID:     7,
		Questions: rawQ,
		Answer:    rawA,
	})
	if err != nil {
		t.Fatalf("BuildAskAnsweredEventPayload: %v", err)
	}
	if strings.Contains(string(payload), "super-secret-value-123") {
		t.Fatalf("secret answer leaked into dynamic event payload: %s", payload)
	}
	if !strings.Contains(string(payload), "staging") {
		t.Fatalf("non-secret answer missing from dynamic event payload: %s", payload)
	}
}
