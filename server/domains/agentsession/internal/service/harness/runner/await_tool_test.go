package runner

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
)

func TestAwaitEventFallbackErrors(t *testing.T) {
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
		name      string
		args      string
		wantCode  string
		wantField string
	}{
		{name: domain.AwaitEventToolName, args: `{"message":"wait","timeout":5}`, wantCode: domain.AwaitErrCodeInvalidArguments},
		{name: domain.AwaitEventToolName, args: `{"message":"wait","timeout":5,"events":[]}`, wantCode: domain.AwaitErrCodeInvalidArguments},
		{name: domain.AwaitEventToolName, args: `{"message":"wait","timeout":5,"events":null}`, wantCode: domain.AwaitErrCodeInvalidEvents, wantField: "events"},
		{name: domain.AwaitEventToolName, args: fmt.Sprintf(`{"message":"wait","timeout":5,"events":[%q,%q]}`, askEv.String(), termEv.String()), wantCode: domain.AwaitErrCodeDynamicEventsDisabled, wantField: "events"},
		{name: domain.AwaitEventToolName, args: `{}`, wantCode: domain.AwaitErrCodeInvalidMessage, wantField: "message"},
		{name: domain.AwaitEventToolName, args: `{"events":[]}`, wantCode: domain.AwaitErrCodeInvalidMessage, wantField: "message"},
		{name: domain.AwaitEventToolName, args: `{"message":"wait","timeout":0}`, wantCode: domain.AwaitErrCodeInvalidTimeout, wantField: "timeout"},
		{name: domain.AwaitEventToolName, args: fmt.Sprintf(`{"message":"wait","timeout":5,"events":[%q," "]}`, askEv.String()), wantCode: domain.AwaitErrCodeInvalidEventID, wantField: "events[1]"},
		{name: domain.AwaitEventToolName, args: `{"message":"wait","timeout":5,"event_ids":[]}`, wantCode: domain.AwaitErrCodeUnknownField, wantField: "event_ids"},
		{name: domain.AwaitEventToolName, args: `{"message":"wait","timeout":5,"events":[],"extra":0}`, wantCode: domain.AwaitErrCodeUnknownField, wantField: "extra"},
	} {
		result := ordinaryToolResult(uuid.Nil(), domain.PendingToolCall{Name: tc.name, Arguments: jsontext.Value(tc.args)})
		if err := result.Validate(); err != nil || !result.IsError {
			t.Errorf("%s(%s): %+v, %v", tc.name, tc.args, result, err)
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
	tool := eventAwaitTool()
	if tool.Name != domain.AwaitEventToolName {
		t.Fatalf("tool name = %q, want %q", tool.Name, domain.AwaitEventToolName)
	}
	var schema map[string]any
	if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
		t.Fatalf("unmarshal await_event schema: %v", err)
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
