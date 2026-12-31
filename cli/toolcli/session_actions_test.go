package toolcli_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/agentcli"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/cli/toolcli"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func TestSessionActions(t *testing.T) {
	t.Parallel()
	const (
		id  = "018f8d35-2e33-72ce-a8e9-1a1a8f217046"
		sid = "asess_01jqq5keq0f00b72qj1z9ar44e"
		acp = "llmp_01h455vb4pex5vsknk084sn02q"
	)
	for _, tc := range []struct {
		args  string
		input string
		want  op.ManagedRequest
	}{
		{"new --message task --message-id " + id, "", op.ManagedRequest{Path: "agent spawn", Root: true, Message: "task", MessageID: id}},
		{"new --message task --acp-client " + acp + " --message-id " + id, "", op.ManagedRequest{Path: "agent spawn", Root: true, Message: "task", MessageID: id, ACPClient: acp}},
		{"spawn --agent " + id + " --message task --acp-client " + acp + " --message-id " + id, "", op.ManagedRequest{Path: "session spawn", Target: id, Message: "task", MessageID: id, ACPClient: acp}},
		{"note --message update --message-id " + id, "", op.ManagedRequest{Path: "session commit", Message: "update", MessageID: id}},
		{"fail --file -", "blocked", op.ManagedRequest{Path: "agent throw", File: "-", Message: "blocked"}},
		{"stop self", "", op.ManagedRequest{Path: "agent stop"}},
		{"stop " + id, "", op.ManagedRequest{Path: "agent stop", Target: id}},
		{"stop " + sid, "", op.ManagedRequest{Path: "agent stop", Target: sid}},
		{"delegate --name worker --message task --message-id " + id, "", op.ManagedRequest{Path: "agent spawn", Name: "worker", Label: "worker", Message: "task", MessageID: id}},
		{"send self --message hi --message-id " + id, "", op.ManagedRequest{Path: "session submit", Message: "hi", MessageID: id}},
		{"send " + sid + " --message hi --message-id " + id, "", op.ManagedRequest{Path: "session submit", Target: sid, Message: "hi", MessageID: id}},
		{"resume " + id + " --message-id " + id, "", op.ManagedRequest{Path: "agent resume", Target: id, MessageID: id}},
		{"compact self --message-id " + id, "", op.ManagedRequest{Path: "agent compact", MessageID: id}},
		{"config set " + id + " --model m1 --message-id " + id, "", op.ManagedRequest{Path: "agent config set", Target: id, Model: "m1", MessageID: id}},
	} {
		args := strings.Fields("session " + tc.args)
		calls := 0
		var dispatchErr error
		invoke := func(_ context.Context, req op.ManagedRequest) ([]byte, error) {
			calls++
			if !reflect.DeepEqual(req, tc.want) {
				t.Fatalf("%v: got %+v, want %+v", args, req, tc.want)
			}
			if dispatchErr != nil {
				return nil, dispatchErr
			}
			return []byte(`{"accepted":true}`), nil
		}
		run := func(access bool) toolcli.Result {
			return toolcli.RunManaged(t.Context(), agentCaller(), args, []byte(tc.input), nil, agentcli.Access{Session: access}, invoke)
		}
		if result := run(false); result.ExitCode != 77 || calls != 0 {
			t.Fatalf("%v accepted without access: exit %d, calls %d", args, result.ExitCode, calls)
		}
		if result := run(true); result.ExitCode != 0 || calls != 1 || string(result.Stdout) != "{\"accepted\":true}\n" {
			t.Fatalf("%v: missing receipt: %+v / %d", args, result, calls)
		}
		dispatchErr = apperr.New(apperr.KindDependency, op.CodeManagedAskOutcomeUnknown, "private")
		if result := run(true); result.ExitCode != 69 || calls != 2 || len(result.Stdout) != 0 || string(result.Stderr) != toolipc.CommandOutcomeUnknown {
			t.Fatalf("%v: wrong outcome classification or dispatch count: %+v / %d", args, result, calls)
		}
	}
}

func TestSessionActionTargets(t *testing.T) {
	t.Parallel()
	const id = "018f8d35-2e33-72ce-a8e9-1a1a8f217046"
	for _, args := range [][]string{
		{"stop"},
		{"stop", ""},
		{"stop", " "},
		{"stop", "bad"},
		{"stop", "self", id},
		{"stop", "--agent", id},
		{"stop", id, "--failure-message", "why"},
		{"new"},
		{"new", "--root", "-m", "task"},
		{"new", "--agent", id, "-m", "task"},
		{"new", "--acp-client", id, "-m", "task"},
		{"spawn", "--agent", id, "--acp-client", id, "-m", "task"},
		{"spawn", "--agent", id, "-m", "task"},
		{"note", "--session", id, "-m", "update"},
		{"note", "self", "-m", "update"},
		{"note", "--message", " "},
		{"fail", "--agent", id, "-m", "why"},
		{"fail", id, "-m", "why"},
		{"fail", "--message", "why", "--file", "path"},
		{"fail"},
	} {
		if _, err := agentcli.Parse(t.Context(), append([]string{"session"}, args...)); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
	for _, action := range []string{"new", "note", "fail"} {
		req, err := agentcli.Parse(t.Context(), []string{"session", action, "--message", "message"})
		if err != nil || !req.HasSideEffects() || req.Target != "" || (req.MessageID == "") != (action == "fail") {
			t.Errorf("session %s: %+v, %v", action, req, err)
		}
	}
}

func TestSessionStopHelpNamesEveryTarget(t *testing.T) {
	t.Parallel()
	const want = "memoh session stop UUID|SESSION_ID|self\n"
	if got := agentcli.Help([]string{"session", "stop"}, agentcli.Access{Session: true}); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
