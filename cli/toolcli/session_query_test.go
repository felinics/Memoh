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
		{"list --parent self --limit 5 --page-token next", op.ManagedRequest{Path: "session list", Parent: "self", Limit: 5, PageToken: "next"}},
		{"list --parent " + sid, op.ManagedRequest{Path: "session list", Parent: sid}},
		{"list --parent " + id, op.ManagedRequest{Path: "session list", Parent: id}},
		{"status", op.ManagedRequest{Path: "session status"}},
		{"status self", op.ManagedRequest{Path: "session status"}},
		{"status " + id, op.ManagedRequest{Path: "session status", Target: id}},
		{
			"history " + sid + " --first 2 --from 3 --to 8 --revert-clock 0 --types IndexEvent.Steer,Work.Event",
			op.ManagedRequest{Path: "session history", Target: sid, First: 2, From: new(int64(3)), To: new(int64(8)), RevertClock: new(int64(0)), Types: []string{"IndexEvent.Steer", "Work.Event"}},
		},
		{
			"history self --from 1 --from-part 2 --to 3 --to-part 0 --revert-clock 4",
			op.ManagedRequest{Path: "session history", From: new(int64(1)), FromPart: new(int32(2)), To: new(int64(3)), ToPart: new(int32(0)), RevertClock: new(int64(4))},
		},
		{"history --body 12", op.ManagedRequest{Path: "session history", Body: "12"}},
		{"status self --compact-command " + id + " --revert-clock 2", op.ManagedRequest{Path: "session status", CompactCommand: id, RevertClock: new(int64(2))}},
		{"config get " + sid + " --command-id " + id, op.ManagedRequest{Path: "session config get", Target: sid, CommandID: id}},
		{"history --last 1", op.ManagedRequest{Path: "session history", Last: 1}},
		{"config get self", op.ManagedRequest{Path: "session config get"}},
		{"config get " + sid, op.ManagedRequest{Path: "session config get", Target: sid}},
	} {
		args := strings.Fields("session " + tc.args)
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
		{"status", ""},
		{"status", "self", "self"},
		{"config", "get", "other"},
		{"history", "--agent", "self"},
		{"history", "--from", "5", "--from-part", "0"},
		{"history", "--body", "12", "--to", "9"},
		{"status", "--compact-command", "invalid"},
		{"history", "self", "--last", "1", "--first", "2"},
		{"list", "--parent", ""},
		{"list", "--parent", "other"},
		{"list", "self"},
	} {
		if _, err := agentcli.Parse(t.Context(), append([]string{"session"}, args...)); err == nil {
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
