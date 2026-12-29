package domain_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
)

func TestAwaitCanonicalTargets(t *testing.T) {
	t.Parallel()
	sid := public.NewSessionID()
	a, _ := eventbuspub.AskAnswered(sid, 1)
	b, _ := eventbuspub.AskAnswered(sid, 2)
	c, _ := eventbuspub.TerminalExited("t")
	for _, tc := range []struct {
		field string
		raw   int
		want  []string
	}{
		{"", 0, nil},
		{`"events":[],`, 0, nil},
		{fmt.Sprintf(`"events":[%q,%q,%q,%q],`, c.String(), b.String(), a.String(), b.String()), 4, []string{c.String(), b.String(), a.String()}},
		{`"events":[` + strings.Repeat(`"terminal:t:exited",`, 63) + `"terminal:t:exited"],`, 64, []string{c.String()}},
	} {
		raw := jsontext.Value(`{` + tc.field + `"message":"  wait  ","timeout":1}`)
		args, err := domain.ParseAwaitEventArgs(raw)
		if err != nil || args.Message != "wait" || args.Timeout != 1 || len(args.RawEvents) != tc.raw || !slices.Equal(args.EventIDs(), tc.want) {
			t.Fatalf("args(%s) = %+v, %v", raw, args, err)
		}
		encoded, err := domain.EncodeAwaitMeta(domain.AwaitMeta{EventIDs: args.EventIDs(), Message: args.Message})
		if err != nil {
			t.Fatal(err)
		}
		for _, meta := range []jsontext.Value{nil, encoded} {
			got, err := domain.ExtractAwaitMeta(domain.PendingToolCall{Arguments: raw, AwaitMeta: meta})
			if err != nil || got.Message != "wait" || !slices.Equal(got.EventIDs, tc.want) {
				t.Fatalf("metadata(%s) = %+v, %v", meta, got, err)
			}
			var out map[string]jsontext.Value
			result := domain.AwaitTimedOutResult(got, time.Unix(0, 0))
			want, _ := json.Marshal(tc.want)
			if err := json.Unmarshal(result.Output, &out); err != nil || result.IsError || string(out["status"]) != `"timed_out"` ||
				string(out["events"]) != string(want) || out["event_ids"] != nil {
				t.Fatalf("timeout: %s, %v", result.Output, err)
			}
		}
	}
}

func TestAwaitArgumentBoundaries(t *testing.T) {
	t.Parallel()
	const maxSeconds = 9223372036 // Largest integral seconds representable by time.Duration.
	if got, err := domain.ParseAwaitEventArgs([]byte(`{"message":"wait","timeout":9223372036}`)); err != nil || got.Timeout != maxSeconds {
		t.Fatalf("upper bound: %+v, %v", got, err)
	}
	for _, tc := range []struct{ raw, code, field string }{
		{`[]`, "invalid_arguments", ""},
		{`{"event_ids":[]}`, "unknown_field", "event_ids"},
		{`{"events":null}`, "invalid_events", "events"},
		{`{"events":[` + strings.Repeat(`"terminal:t:exited",`, 64) + `"terminal:t:exited"]}`, "too_many_events", "events"},
		{`{"events":["terminal:t:exited","bad"]}`, "invalid_event_id", "events[1]"},
		{`{"message":"  ","timeout":1}`, "invalid_message", "message"},
		{`{"message":"wait","timeout":0}`, "invalid_timeout", "timeout"},
		{`{"message":"wait","timeout":9223372037}`, "invalid_timeout", "timeout"},
		{`{"message":"wait","timeout":5.5}`, "invalid_timeout", "timeout"},
		{`{"message":"wait","timeout":"5"}`, "invalid_timeout", "timeout"},
	} {
		_, err := domain.ParseAwaitEventArgs([]byte(tc.raw))
		if e, ok := errors.AsType[*domain.AwaitValidationError](err); !ok || !errors.Is(err, domain.ErrInvalidAwaitArgs) || e.Code != tc.code || e.Field != tc.field {
			t.Errorf("%s: %v, want %s(%s)", tc.raw, err, tc.code, tc.field)
		}
	}
}

func TestAwaitAuthorizationUsesOriginalPositions(t *testing.T) {
	t.Parallel()
	self, other := public.NewSessionID(), public.NewSessionID()
	own, _ := eventbuspub.AskAnswered(self, 7)
	foreign, _ := eventbuspub.AskAnswered(other, 7)
	terminal, _ := eventbuspub.TerminalExited("term-1")
	completion, _ := eventbuspub.SessionCompleted(other)
	if err := domain.DefaultAuthorizeAwaitEvents(self, []eventbuspub.DynamicEventID{own}); err != nil {
		t.Fatal(err)
	}
	for _, denied := range []eventbuspub.DynamicEventID{foreign, terminal, completion} {
		err := domain.DefaultAuthorizeAwaitEvents(self, []eventbuspub.DynamicEventID{own, denied, own})
		if e, ok := errors.AsType[*domain.AwaitValidationError](err); !ok || !errors.Is(err, domain.ErrUnauthorizedAwaitEvent) || e.Code != "event_not_authorized" || e.Field != "events[1]" {
			t.Errorf("authorization for %s: %v", denied, err)
		}
	}
}

func TestAwaitDeadlineMinimum(t *testing.T) {
	t.Parallel()
	at := time.Unix(5, 0).In(time.FixedZone("east", 3600))
	calls := []domain.PendingToolCall{
		{Kind: domain.PendingCallKindTool, TimeoutAt: new(at.Add(-time.Second))},
		{Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: new(time.Time)},
		{Kind: domain.PendingCallKindAwaitEvent},
	}
	if got := domain.EarliestAwaitTimeout(calls); got != nil {
		t.Fatalf("no timed waits: %v", got)
	}
	calls = append(calls, domain.PendingToolCall{Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: new(at.Add(time.Second))},
		domain.PendingToolCall{Kind: domain.PendingCallKindAwaitEvent, TimeoutAt: &at})
	for range calls {
		if got := domain.EarliestAwaitTimeout(calls); got == nil || *got != at.UTC() {
			t.Fatalf("minimum of %+v: %v, want %v", calls, got, at.UTC())
		}
		calls = append(calls[1:], calls[0])
	}
}
