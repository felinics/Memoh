package simulation

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
)

func TestSimulatedToolArguments(t *testing.T) {
	t.Parallel()
	session := public.NewSessionID()
	askEv, err := eventbuspub.AskAnswered(session, 1)
	if err != nil {
		t.Fatalf("AskAnswered: %v", err)
	}
	termEv, err := eventbuspub.TerminalExited("term-1")
	if err != nil {
		t.Fatalf("TerminalExited: %v", err)
	}

	for _, tc := range []struct {
		name, args string
		wantErr    bool
		wantCode   string
		wantField  string
	}{
		{name: toolSpawnTerminal, args: `{"cmd":"pwd"}`, wantErr: false},
		{name: toolSpawnTerminal, args: `{}`, wantErr: true},
		{name: toolSpawnTerminal, args: `{"cmd":""}`, wantErr: true},
		{name: toolSpawnTerminal, args: `{"cmd":false}`, wantErr: true},
		{name: toolSpawnTerminal, args: `{"cmd":"test","cwd":"."}`, wantErr: true},
		{name: "apply_patch", args: `{"patch":"not a patch"}`, wantErr: false},
		{name: "apply_patch", args: `{}`, wantErr: true},
		{name: "apply_patch", args: `{"patch":null}`, wantErr: true},
		{name: "apply_patch", args: `{"patch":"test","path":"a"}`, wantErr: true},
		// await_event never runs synchronously: invalid syntax reports exact field-level codes,
		// valid dynamic calls on the ordinary tool path report dynamic_events_disabled.
		{name: toolAwaitEvent, args: `{"message":"wait","timeout":5}`, wantErr: true, wantCode: domain.AwaitErrCodeInvalidArguments},
		{name: toolAwaitEvent, args: `{"message":"wait","timeout":5,"events":[]}`, wantErr: true, wantCode: domain.AwaitErrCodeInvalidArguments},
		{name: toolAwaitEvent, args: `{"message":"wait","timeout":5,"events":null}`, wantErr: true, wantCode: domain.AwaitErrCodeInvalidEvents, wantField: "events"},
		{name: toolAwaitEvent, args: fmt.Sprintf(`{"message":"wait","timeout":5,"events":[%q,%q]}`, askEv.String(), termEv.String()), wantErr: true, wantCode: domain.AwaitErrCodeDynamicEventsDisabled, wantField: "events"},
		{name: toolAwaitEvent, args: `{}`, wantErr: true, wantCode: domain.AwaitErrCodeInvalidMessage, wantField: "message"},
		{name: toolAwaitEvent, args: `{"events":[]}`, wantErr: true, wantCode: domain.AwaitErrCodeInvalidMessage, wantField: "message"},
		{name: toolAwaitEvent, args: `{"message":"wait","timeout":0}`, wantErr: true, wantCode: domain.AwaitErrCodeInvalidTimeout, wantField: "timeout"},
		{name: toolAwaitEvent, args: fmt.Sprintf(`{"message":"wait","timeout":5,"events":[%q," "]}`, askEv.String()), wantErr: true, wantCode: domain.AwaitErrCodeInvalidEventID, wantField: "events[1]"},
		{name: toolAwaitEvent, args: `{"message":"wait","timeout":5,"event_ids":[]}`, wantErr: true, wantCode: domain.AwaitErrCodeUnknownField, wantField: "event_ids"},
		{name: toolAwaitEvent, args: `{"message":"wait","timeout":5,"events":[],"extra":0}`, wantErr: true, wantCode: domain.AwaitErrCodeUnknownField, wantField: "extra"},
	} {
		result := Execute(session, domain.PendingToolCall{Name: tc.name, Arguments: jsontext.Value(tc.args)})
		if err := result.Validate(); err != nil || result.IsError != tc.wantErr {
			t.Errorf("%s(%s): %+v, %v", tc.name, tc.args, result, err)
			continue
		}
		if tc.wantCode == "" {
			continue
		}
		var out struct {
			Status string `json:"status"`
			Code   string `json:"code"`
			Field  string `json:"field"`
			Error  string `json:"error"`
		}
		if err := json.Unmarshal(result.Output, &out); err != nil {
			t.Errorf("%s(%s): decode structured error %s: %v", tc.name, tc.args, string(result.Output), err)
			continue
		}
		if out.Status != "error" || out.Code != tc.wantCode || out.Field != tc.wantField || strings.TrimSpace(out.Error) == "" {
			t.Errorf("%s(%s): got %+v, want status=error code=%q field=%q", tc.name, tc.args, out, tc.wantCode, tc.wantField)
		}
	}
}

func TestAwaitEventToolSchema(t *testing.T) {
	t.Parallel()
	var schema map[string]any
	for _, tool := range Tools() {
		if tool.Name == toolAwaitEvent {
			if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
				t.Fatalf("unmarshal await_event schema: %v", err)
			}
		}
	}
	if schema == nil {
		t.Fatal("await_event tool definition not found")
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("unexpected properties type: %T", schema["properties"])
	}
	if _, legacy := props["event_ids"]; legacy {
		t.Fatal("await_event schema must not expose legacy event_ids parameter")
	}
	evProp, ok := props["events"].(map[string]any)
	if !ok {
		t.Fatalf("await_event schema missing events property: %+v", props)
	}
	if evProp["maxItems"] != float64(domain.MaxAwaitEventIDs) {
		t.Fatalf("events.maxItems = %v, want %d", evProp["maxItems"], domain.MaxAwaitEventIDs)
	}
	items, ok := evProp["items"].(map[string]any)
	if !ok || items["minLength"] != float64(1) || items["maxLength"] != float64(domain.MaxEventIDLength) {
		t.Fatalf("unexpected events.items schema: %+v", evProp["items"])
	}
	if schema["additionalProperties"] != false {
		t.Fatalf("additionalProperties = %v, want false", schema["additionalProperties"])
	}
}
