package toolcli_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/agentcli"
	"github.com/felinics/memoh/v2/cli/toolcli"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

func TestManagedSessionQueries(t *testing.T) {
	t.Parallel()
	const (
		id  = "018f8d35-2e33-72ce-a8e9-1a1a8f217046"
		sid = "asess_01jqq5keq0f00b72qj1z9ar44e"
	)
	caller := agentCaller()
	for _, tc := range []struct {
		args string
		want op.ManagedRequest
	}{
		{"session list --parent self --limit 5 --page-token next", op.ManagedRequest{Path: "session list", Parent: "self", Limit: 5, PageToken: "next"}},
		{"session list --parent " + sid, op.ManagedRequest{Path: "session list", Parent: sid}},
		{"session list --parent " + id, op.ManagedRequest{Path: "session list", Parent: id}},
		{"session status", op.ManagedRequest{Path: "session status"}},
		{"session status self", op.ManagedRequest{Path: "session status"}},
		{"session status " + id, op.ManagedRequest{Path: "session status", Target: id}},
		{
			"session history " + sid + " --first 2 --from 3 --to 8 --revert-clock 0 --types IndexEvent.Steer,Work.Event",
			op.ManagedRequest{Path: "session history", Target: sid, First: 2, From: new(int64(3)), To: new(int64(8)), RevertClock: new(int64(0)), Types: []string{"IndexEvent.Steer", "Work.Event"}},
		},
		{
			"session history self --from 1 --from-part 2 --to 3 --to-part 0 --revert-clock 4",
			op.ManagedRequest{Path: "session history", From: new(int64(1)), FromPart: new(int32(2)), To: new(int64(3)), ToPart: new(int32(0)), RevertClock: new(int64(4))},
		},
		{"session history --body 12", op.ManagedRequest{Path: "session history", Body: "12"}},
		{"session status self --compact-command " + id + " --revert-clock 2", op.ManagedRequest{Path: "session status", CompactCommand: id, RevertClock: new(int64(2))}},
		{"session config get " + sid + " --command-id " + id, op.ManagedRequest{Path: "session config get", Target: sid, CommandID: id}},
		{"session history --last 1", op.ManagedRequest{Path: "session history", Last: 1}},
		{"session config get self", op.ManagedRequest{Path: "session config get"}},
		{"session config get " + sid, op.ManagedRequest{Path: "session config get", Target: sid}},
		{"agent list --parent " + id + " --limit 5 --page-token next", op.ManagedRequest{Path: "agent list", Parent: id, Limit: 5, PageToken: "next"}},
		{"agent list --parent " + sid, op.ManagedRequest{Path: "agent list", Parent: sid}},
		{"agent status", op.ManagedRequest{Path: "agent status"}},
		{"agent status --agent " + id + " --compact-command " + id + " --revert-clock 2", op.ManagedRequest{Path: "agent status", Target: id, CompactCommand: id, RevertClock: new(int64(2))}},
		{
			"agent read --agent " + sid + " --from 1 --from-part 2 --to 3 --to-part 0 --revert-clock 4",
			op.ManagedRequest{Path: "agent read", Target: sid, From: new(int64(1)), FromPart: new(int32(2)), To: new(int64(3)), ToPart: new(int32(0)), RevertClock: new(int64(4))},
		},
		{"agent read --body 12", op.ManagedRequest{Path: "agent read", Body: "12"}},
		{"agent config get", op.ManagedRequest{Path: "agent config get"}},
		{"agent config get --agent " + sid + " --command-id " + id, op.ManagedRequest{Path: "agent config get", Target: sid, CommandID: id}},
	} {
		args := strings.Fields(tc.args)
		calls := 0
		run := func(granted bool) toolcli.Result {
			return toolcli.RunManaged(t.Context(), caller, args, nil, nil, agentcli.Access{Session: granted}, func(_ context.Context, req op.ManagedRequest) ([]byte, error) {
				calls++
				if !reflect.DeepEqual(req, tc.want) {
					t.Fatalf("%v: unexpected query %+v", args, req)
				}
				return []byte("{}"), nil
			})
		}
		if got := run(false); got.ExitCode != 77 || calls != 0 {
			t.Fatalf("%v: denied query %+v; calls=%d", args, got, calls)
		}
		if got := run(true); got.ExitCode != 0 || calls != 1 {
			t.Fatalf("%v: allowed query %+v; calls=%d", args, got, calls)
		}
	}
}

func TestManagedSessionQueryTargets(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"session", "status", ""},
		{"session", "status", "self", "self"},
		{"session", "config", "get", "other"},
		{"session", "history", "--agent", "self"},
		{"session", "history", "--from", "5", "--from-part", "0"},
		{"session", "history", "--body", "12", "--to", "9"},
		{"session", "status", "--compact-command", "invalid"},
		{"session", "history", "self", "--last", "1", "--first", "2"},
		{"session", "list", "--parent", ""},
		{"session", "list", "--parent", "other"},
		{"session", "list", "self"},
		{"agent", "list", "--parent", "self"},
		{"agent", "read", "--agent", "self"},
		{"agent", "status", "--agent", "self"},
		{"agent", "config", "get", "--agent", "self"},
	} {
		if _, err := agentcli.Parse(t.Context(), args); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
}

func TestManagedSessionHelpShowsOptionalSelectors(t *testing.T) {
	t.Parallel()
	usage := agentcli.Help([]string{"session"}, agentcli.Access{Session: true})
	for _, cmd := range []string{"status", "history", "config get"} {
		if !strings.Contains(usage, "memoh session "+cmd+" [UUID|SESSION_ID|self]") {
			t.Errorf("missing target for %s in %s", cmd, usage)
		}
	}
	if !strings.Contains(usage, "memoh session list [--parent UUID|SESSION_ID|self]") {
		t.Errorf("missing parent selector in %s", usage)
	}
}

func TestManagedSharedHelpProjection(t *testing.T) {
	t.Parallel()
	caller := agentCaller()
	access := agentcli.Access{Session: true}
	invoke := func(context.Context, op.ManagedRequest) ([]byte, error) {
		t.Fatal("help discovery dispatched a managed command")
		return nil, nil
	}
	run := func(stdin []byte, args ...string) toolcli.Result {
		return toolcli.RunManaged(t.Context(), caller, args, stdin, nil, access, invoke)
	}

	root := run(nil, "--help")
	if root.ExitCode != 0 || len(root.Stderr) != 0 {
		t.Fatalf("root help failed: %+v", root)
	}
	rootText := string(root.Stdout)
	if helpText := string(run(nil, "help").Stdout); helpText != rootText || rootText != toolcli.ManagedUsage(false, access) {
		t.Fatalf("managed help surfaces diverged:\nroot:\n%s\nhelp:\n%s\nusage:\n%s", rootText, helpText, toolcli.ManagedUsage(false, access))
	}
	for _, want := range []string{
		"memoh session list [--limit N] [--page-token TOKEN]\n",
		"memoh agent list [--parent ID] [--include-archived] [--limit N] [--page-token TOKEN]\n",
		"memoh agent status [--agent UUID]",
		"memoh agent read [--agent UUID]",
		"memoh agent config get [--agent UUID] [--command-id UUID] [--revert-clock N]\n",
	} {
		if !strings.Contains(rootText, want) {
			t.Errorf("managed root help missing %q:\n%s", want, rootText)
		}
	}

	sessionHelp := run(nil, "help", "session")
	stdinHelp := run([]byte("session\n"), "help", "--stdin")
	if sessionHelp.ExitCode != 0 || len(sessionHelp.Stderr) != 0 || stdinHelp.ExitCode != 0 || string(stdinHelp.Stdout) != string(sessionHelp.Stdout) {
		t.Fatalf("session topic/stdin help mismatch: topic=%+v stdin=%+v", sessionHelp, stdinHelp)
	}
	sessionText := string(sessionHelp.Stdout)
	if !strings.Contains(sessionText, "memoh session list [--limit N] [--page-token TOKEN]\n") || strings.Contains(sessionText, "--parent") {
		t.Errorf("session topic help leaked --parent or dropped pagination:\n%s", sessionText)
	}

	for name, text := range map[string]string{"root": rootText, "session": sessionText} {
		for _, forbidden := range []string{
			"memoh session status",
			"memoh session history",
			"memoh session config get",
			"memoh session config set",
			"memoh session usage",
			"memoh session delegate",
			"memoh session send",
			"memoh session resume",
			"memoh session compact",
			"memoh session list [--parent",
			"memoh session list --parent",
			"memoh schedule create [--agent UUID] [--session UUID]",
		} {
			if strings.Contains(text, forbidden) {
				t.Errorf("%s managed help must not advertise %q:\n%s", name, forbidden, text)
			}
		}
	}

	listHelp := run(nil, "help", "session", "list")
	const wantList = "memoh session list [--limit N] [--page-token TOKEN]\n"
	if listHelp.ExitCode != 0 || len(listHelp.Stderr) != 0 || string(listHelp.Stdout) != wantList {
		t.Fatalf("help session list = %+v, want %q", listHelp, wantList)
	}

	for _, topic := range [][]string{
		{"help", "session", "status"},
		{"help", "session", "history"},
		{"help", "session", "config", "get"},
	} {
		got := run(nil, topic...)
		if got.ExitCode != 64 || len(got.Stdout) != 0 || string(got.Stderr) != toolcli.ManagedUsage(false) {
			t.Fatalf("%v should fail as unknown topic without falling back to full catalog: %+v", topic, got)
		}
	}
}
