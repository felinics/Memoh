package sessionoperator

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

func TestManagedStatusTurnResult(t *testing.T) {
	t.Parallel()
	const upstream = "llmrequests.upstream_failed"
	id := uuid.NewV7().String()
	for _, tc := range []struct {
		name          string
		state         op.Observation
		outcome, code string
	}{
		{"parked", op.Observation{Phase: "parked"}, "", ""},
		{"queued over prior failure", op.Observation{TurnOpen: true, Outcome: op.OutcomeUpstreamFailed, ErrorCode: upstream}, "", ""},
		{"success", op.Observation{Outcome: op.OutcomeSuccess}, "success", ""},
		{"provider failure", op.Observation{Outcome: op.OutcomeUpstreamFailed, ErrorCode: upstream}, "upstream_failed", upstream},
		{"initialization", op.Observation{ErrorCode: "initialization_failed"}, "", "initialization_failed"},
		{"admission", op.Observation{ErrorCode: "operation_failed"}, "", "operation_failed"},
		{"diagnostic", op.Observation{Outcome: op.OutcomeFailed, ErrorCode: "private-provider-detail"}, "failed", ""},
		{"unknown", op.Observation{Outcome: 255, ErrorCode: "private-provider-detail"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state := tc.state
			state.FailureNotice = "private-notice"
			state.Pending = []op.UserMessage{{Text: "private-input"}}
			state.RevertClock = 3
			state.TurnEvents = op.TurnEvents{Last: "last-stop", Next: "next-stop"}
			raw, err := managedStatusJSON(public.NewSessionID(), state, []string{id}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]jsontext.Value
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			for key, want := range map[string]string{"outcome": tc.outcome, "error_code": tc.code} {
				value, present := got[key]
				if present != (want != "") || present && string(value) != `"`+want+`"` {
					t.Errorf("expected %s=%q, got %s", key, want, raw)
				}
			}
			if string(got["last_turn_stopped_event_id"]) != `"last-stop"` || string(got["next_turn_stopped_event_id"]) != `"next-stop"` {
				t.Errorf("missing turn stop addresses: %s", raw)
			}
			if strings.Contains(string(raw), "private-") || got["failure_notice"] != nil || string(got["revert_clock"]) != "3" ||
				string(got["recorded_message_ids"]) != `["`+id+`"]` || string(got["pending_count"]) != "1" {
				t.Errorf("unexpected status projection: %s", raw)
			}
		})
	}
}
