package simulation

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

func TestSimulatedToolArguments(t *testing.T) {
	t.Parallel()
	session := public.NewSessionID()
	exit := "terminal:" + session.String() + `:a"b:exited`
	secondExit := "terminal:" + session.String() + ":second:exited"
	foreignExit := "terminal:" + public.NewSessionID().String() + ":second:exited"
	for _, tc := range []struct {
		name, args string
		wantErr    bool
	}{
		{toolSpawnTerminal, `{"cmd":"pwd"}`, false},
		{toolSpawnTerminal, `{}`, true},
		{toolSpawnTerminal, `{"cmd":""}`, true},
		{toolSpawnTerminal, `{"cmd":false}`, true},
		{toolSpawnTerminal, `{"cmd":"test","cwd":"."}`, true},
		{"apply_patch", `{"patch":"not a patch"}`, false},
		{"apply_patch", `{}`, true},
		{"apply_patch", `{"patch":null}`, true},
		{"apply_patch", `{"patch":"test","path":"a"}`, true},
		{toolAwaitEvent, `{"message":"wait","timeout":5}`, false},
		{toolAwaitEvent, `{"message":"wait","timeout":5,"event_ids":[]}`, false},
		{toolAwaitEvent, `{"message":"wait","timeout":5,"event_ids":null}`, true},
		{toolAwaitEvent, fmt.Sprintf(`{"message":"wait","timeout":5,"event_ids":[%q,%q]}`, exit, secondExit), false},
		{toolAwaitEvent, `{}`, true},
		{toolAwaitEvent, `{"event_ids":[]}`, true},
		{toolAwaitEvent, `{"message":"wait","timeout":0}`, true},
		{toolAwaitEvent, fmt.Sprintf(`{"message":"wait","timeout":5,"event_ids":[%q," "]}`, exit), true},
		{toolAwaitEvent, fmt.Sprintf(`{"message":"wait","timeout":5,"event_ids":[%q]}`, foreignExit), true},
		{toolAwaitEvent, `{"message":"wait","timeout":5,"event_ids":[],"extra":0}`, true},
	} {
		result := Execute(session, domain.PendingToolCall{Name: tc.name, Arguments: jsontext.Value(tc.args)})
		if err := result.Validate(); err != nil || result.IsError != tc.wantErr {
			t.Errorf("%s(%s): %+v, %v", tc.name, tc.args, result, err)
		}
	}
}
