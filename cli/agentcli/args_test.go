package agentcli

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
)

const (
	target   = "018f8d35-2e33-72ce-a8e9-1a1a8f217046"
	message  = "018f8d35-2e33-72ce-a8e9-1a1a8f217047"
	provider = "llmp_01hys78dvhf5psaks3r40sk6hh"
	schedule = "018f8d35-2e33-72ce-a8e9-1a1a8f217048"
)

func TestManagedRequest(t *testing.T) {
	t.Parallel()
	id := []string{"--message-id", message}
	clock := []string{"--expected-turn-clock=7"}
	first := []string{"--agent", target, "--provider", provider, "--message", "  first\nturn  "}
	for _, tc := range []struct {
		flags []string
		want  Request
	}{
		{[]string{"--page-token=cursor", "--limit=8"}, Request{Path: "session list", PageToken: "cursor", Limit: 8}},
		{[]string{"--schema"}, Request{Path: SessionSQL, Schema: true}},
		{[]string{"--query", "SELECT 1"}, Request{Path: SessionSQL, Query: "SELECT 1"}},
		{[]string{"--file", "q.sql"}, Request{Path: SessionSQL, File: "q.sql"}},
		{slices.Concat(id, first), Request{Path: "session spawn", MessageID: message, Target: target, Provider: provider, Message: "  first\nturn  "}},
		{
			slices.Concat(id, first, []string{"--expected-turn-clock=0", "--model=m", "--reasoning-effort=low", "--service-tier=priority"}),
			Request{Path: "session spawn", MessageID: message, Target: target, Provider: provider, Message: "  first\nturn  ", Clock: new(int64(0)), Model: "m", ReasoningEffort: new("low"), ServiceTier: new("priority")},
		},
		{
			[]string{"-a", target, "--from=5", "--to=15", "--revert-clock=0", "--types=A,B", "--types", "C", "--last=3"},
			Request{Path: "agent read", Target: target, From: new(int64(5)), To: new(int64(15)), RevertClock: new(int64(0)), Types: []string{"A", "B", "C"}, Last: 3},
		},
		{
			[]string{"--from=5", "--from-part=0", "--to=15", "--to-part=3", "--revert-clock=2"},
			Request{Path: "agent read", From: new(int64(5)), FromPart: new(int32(0)), To: new(int64(15)), ToPart: new(int32(3)), RevertClock: new(int64(2))},
		},
		{[]string{"--first=10"}, Request{Path: "agent read", First: 10}},
		{[]string{"--body=12"}, Request{Path: "agent read", Body: "12"}},
		{[]string{"--body=" + target + ":0:5:1:8192:true"}, Request{Path: "agent read", Body: target + ":0:5:1:8192:true"}},
		{[]string{"--count"}, Request{Path: "agent read", Count: true}},
		{[]string{"--check-message-id", strings.ToUpper(message)}, Request{Path: "agent status", CheckMessageID: message, CheckMessageIDs: []string{message}}},
		{[]string{"--check-message-id", message, "--check-message-id", target}, Request{Path: "agent status", CheckMessageIDs: []string{message, target}}},
		{[]string{"--before=5:2", "--revert-clock=1", "--limit=5"}, Request{Path: "agent index", Before: "5:2", RevertClock: new(int64(1)), Limit: 5}},
		{[]string{"--from=1", "--to=1"}, Request{Path: "agent usage", From: new(int64(1)), To: new(int64(1))}},
		{nil, Request{Path: "agent config get"}},
		{
			append(id, "--resume", "true", "--provider", provider, "--model=m", "--thinking-budget-tokens=0", "--reasoning-effort=high", "--service-tier="),
			Request{Path: "agent config set", MessageID: message, Resume: new(true), Provider: provider, Model: "m", ThinkingBudget: new(int32(0)), ReasoningEffort: new("high"), ServiceTier: new("")},
		},
		{append(id, "--message", "--version"), Request{Path: "agent submit", MessageID: message, Message: "--version"}},
		{slices.Concat(id, clock, []string{"--message", "--help"}), Request{Path: "agent submit", MessageID: message, Clock: new(int64(7)), Message: "--help"}},
		{append(id, "-m", "short submit"), Request{Path: "agent submit", MessageID: message, Message: "short submit"}},
		{append(id, "-m", "short session submit"), Request{Path: "session submit", MessageID: message, Message: "short session submit"}},
		{append(id, "--message", "  note\n"), Request{Path: "agent commit", MessageID: message, Message: "  note\n"}},
		{append(id, "-m", "short note"), Request{Path: "agent commit", MessageID: message, Message: "short note"}},
		{append(id, "-s", target, "-m", "session note"), Request{Path: "session commit", Target: target, MessageID: message, Message: "session note"}},
		{slices.Concat(id, clock), Request{Path: "agent resume", MessageID: message, Clock: new(int64(7))}},
		{id, Request{Path: "agent stop", MessageID: message}},
		{append(id, "--resume=false"), Request{Path: "agent compact", MessageID: message, Resume: new(false)}},
		{[]string{"--command-id", message, "--revert-clock", "0"}, Request{Path: "agent config get", CommandID: message, RevertClock: new(int64(0))}},
		{[]string{"--compact-command", message}, Request{Path: "agent status", CompactCommand: message}},
		{[]string{"--revert-command", message}, Request{Path: "agent status", RevertCommand: message}},
		{[]string{"--message-id", message, "--until-exclusive", "3", "--resume=true"}, Request{Path: "agent revert", MessageID: message, UntilExclusive: 3, Resume: new(true)}},
		{
			[]string{"--protocol=responses", "--enabled=false", "--limit=5", "--page-token", "next"},
			Request{Path: "provider list", Protocol: "responses", Enabled: new(false), Limit: 5, PageToken: "next"},
		},
		{[]string{"--provider", provider}, Request{Path: "provider get", Provider: provider}},
		{[]string{"--provider", provider}, Request{Path: "provider models list", Provider: provider}},
		{[]string{"--provider", provider}, Request{Path: "provider test", Provider: provider}},
		{[]string{"--provider", provider, "--model", " override "}, Request{Path: "provider test", Provider: provider, Model: "override"}},
		{
			append(id, "--description=task", "--message=run", "--delay-seconds=90"),
			Request{Path: "schedule create", MessageID: message, Description: "task", Message: "run", DelaySeconds: new(int64(90))},
		},
		{
			append(id, "--description=task", "--message=run", "--at=2035-01-02T12:00:00+08:00"),
			Request{Path: "schedule create", MessageID: message, Description: "task", Message: "run", At: "2035-01-02T12:00:00+08:00"},
		},
		{[]string{"--after=opaque=token"}, Request{Path: "schedule list", PageToken: "opaque=token"}},
		{
			[]string{schedule, "--message-id", message, "--enabled=false"},
			Request{Path: "schedule update", ScheduleID: schedule, MessageID: message, Enabled: new(false)},
		},
		{
			[]string{schedule, "--message-id", message, "--cron", "CRON_TZ=UTC 0 12 * * *"},
			Request{Path: "schedule update", ScheduleID: schedule, MessageID: message, Cron: "CRON_TZ=UTC 0 12 * * *"},
		},
		{[]string{schedule, "--message-id", message, "-a", target, "--expected-turn-clock=7"}, Request{Path: "schedule delete", ScheduleID: schedule, MessageID: message, Target: target, Clock: new(int64(7))}},
		{[]string{"--agent", target, "--provider", provider, "--message-id", message, "--file", "prompt.txt"}, Request{Path: "session spawn", Target: target, Provider: provider, MessageID: message, File: "prompt.txt"}},
		{[]string{"--session", target, "--message-id", message, "--file", "shots/ui.png", "--detail", "original"}, Request{Path: "session submit", Target: target, MessageID: message, File: "shots/ui.png", Detail: "original"}},
		{[]string{"--message-id", message, "--message", "check this", "--media", "shots/ui.png"}, Request{Path: "session submit", MessageID: message, Message: "check this", File: "shots/ui.png"}},
		{[]string{"--message-id", message, "--file", "msg.txt"}, Request{Path: "agent submit", MessageID: message, File: "msg.txt"}},
		{[]string{"--message-id", message, "--file", "note.txt"}, Request{Path: "agent commit", MessageID: message, File: "note.txt"}},
		{[]string{"--message-id", message, "--description=task", "--file", "run.txt", "--delay-seconds=90"}, Request{Path: "schedule create", MessageID: message, Description: "task", File: "run.txt", DelaySeconds: new(int64(90))}},
		{[]string{schedule, "--message-id", message, "--file", "updated.txt"}, Request{Path: "schedule update", ScheduleID: schedule, MessageID: message, File: "updated.txt"}},
	} {
		t.Run(tc.want.Path, func(t *testing.T) {
			t.Parallel()
			got, err := Parse(t.Context(), slices.Concat(strings.Fields(tc.want.Path), tc.flags))
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestOptionalMessageIDGeneratesUUIDv7(t *testing.T) {
	t.Parallel()
	for _, line := range []string{
		"session spawn --agent " + target + " --provider " + provider + " --message hi",
		"agent submit --message hi",
		"session submit -m hi",
		"agent commit --message note",
		"session commit -m note",
		"agent resume",
		"agent compact",
		"agent config set --model=m",
		"schedule create --description=task --message=run --delay-seconds=60",
		"schedule update " + schedule + " --enabled=false",
		"schedule delete " + schedule,
	} {
		got, err := Parse(t.Context(), strings.Fields(line))
		if err != nil || !validUUID(got.MessageID) || !got.HasSideEffects() {
			t.Fatalf("optional --message-id failed for %q: got=%+v err=%v", line, got, err)
		}
	}
	stopReq, err := Parse(t.Context(), []string{"agent", "stop"})
	if err != nil || stopReq.MessageID != "" || !stopReq.HasSideEffects() {
		t.Fatalf("agent stop without --message-id: got=%+v err=%v", stopReq, err)
	}
}

func TestRejectInvalidOrPrivateInput(t *testing.T) {
	t.Parallel()
	create := "schedule create --message-id " + message + " --description=private --message=private"
	start := "session spawn --message-id " + message + " --agent " + target + " --provider " + provider
	send := "agent submit --message-id " + message
	for _, line := range []string{
		"", "--", "--help", "help agent", "ask create", "tool list", strings.Repeat("agent ", 2) + "read", "session submit", "agent session list",
		"--token=private agent read", "--server=private session list", "--profile=private provider list", "agent read --session " + target,
		"provider probe", "provider models --provider " + provider, "provider list --protocol=private", "provider list --enabled=1",
		"provider list --enabled", "provider get --provider=llmp_private", "provider test --provider " + provider + " --model=",
		"session list --limit=-1", "session list --limit=2147483648", "session list --limit=1 --limit=2", "agent read --json",
		"agent read --first=1 --last=1", "agent read --first=0", "agent read --last=-1", "agent read --count --last=1",
		"agent read --body=0", "agent read --body=3:1", "agent read --body=1 --count",
		"agent read --body=1 --types=A", "agent read --body=1 --last=1", "agent read --body=1 --from=1",
		"agent read --body=" + target + ":0:5:1:8192:true --revert-clock=1",
		"agent read --from=5 --to=4", "agent usage --from=0", "agent usage --types=A", "agent read --types=A,",
		"agent read --from-part=0 --revert-clock=0", "agent read --to-part=0 --revert-clock=0",
		"agent read --from=5 --from-part=-1 --revert-clock=0", "agent read --to=5 --to-part=-1 --revert-clock=0",
		"agent read --from=5 --from-part=0", "agent read --from=5 --from-part=0 --revert-clock=0 --count",
		"agent read --from=5 --from-part=4 --to=5 --to-part=3 --revert-clock=0",
		"agent usage --from=5 --from-part=0 --revert-clock=0",
		"agent index --before=4:2", "agent index --before=4:-1 --revert-clock=0", "agent index --revert-clock=-1",
		"agent status --check-message-id=" + message + ",", "agent status --check-message-id=00000000-0000-0000-0000-000000000000",
		"agent status --compact-command " + message + " --revert-command " + message,
		"agent config get --command-id invalid", "agent revert --until-exclusive 1 --resume=false",
		"agent status -a " + target + " --agent " + target, "agent status --agent=asess_private", "agent status --agent=",
		"agent resume --message-id=private", "agent stop --message-id=private", "agent commit --message-id " + message,
		"agent config set --message-id " + message + " --resume=false --thinking-budget-tokens=2147483648",
		"agent compact --resume --message-id " + message, "agent config set --resume=1 --model=m", send, send + " --message=",
		send + " --message=private --stdin", send + " --message=private --wait", send + " --file=a --media=b",
		send + " --message=private --detail=high", send + " --file=a.png --detail=low",
		"session submit --message-id " + message + " --agent " + target + " --session " + target + " --file=a.png",
		send + " --expected-turn-clock=0 --message=private", send + " --message=private --model=m", send + " --file=",
		start + " --expected-turn-clock=1 --message=private", start + " --message=private --workspace-id=private",
		"session spawn --agent " + target + " --message-id " + message + " --message=private",
		"session spawn --provider " + provider + " --message-id " + message + " --message=private",
		create, create + " --delay-seconds=0", create + " --at=tomorrow", create + " --cron=private",
		create + " --at=2035-01-02T12:00:00Z --delay-seconds=60", "schedule list --all", "schedule list --after=",
		"schedule update " + schedule + " --message-id " + message, "schedule delete --message-id " + message,
		"schedule delete private --message-id " + message, "schedule delete " + schedule + " private --message-id " + message,
		"schedule delete 00000000-0000-0000-0000-000000000000 --message-id " + message,
		"agent read --types=private\x00", "session list --page-token=\xff",
	} {
		got, err := Parse(t.Context(), strings.Fields(line))
		if !errors.Is(err, errInvalid) || strings.Contains(err.Error(), "private") || !reflect.DeepEqual(got, Request{}) {
			t.Fatalf("invalid command %q: %+v, %v", line, got, err)
		}
	}
	prefix := append(strings.Fields(send), "--message")
	for _, text := range []string{" \t\n", strings.Repeat("x", toolipc.MaxArgBytes)} {
		if _, err := Parse(t.Context(), append(prefix, text)); !errors.Is(err, errInvalid) {
			t.Fatalf("accepted invalid message of length %d", len(text))
		}
	}
}

func TestParsePreservesIntent(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"agent config set --model=m", "agent compact"} {
		for flag, want := range map[string]*bool{"": nil, " --resume=true": new(true), " --resume=false": new(false)} {
			got, err := Parse(t.Context(), strings.Fields(path+flag))
			if err != nil || !reflect.DeepEqual(got.Resume, want) {
				t.Errorf("%s%s: %+v, %v", path, flag, got, err)
			}
		}
	}
}

func TestAgentSQLSynonymNormalizesToSessionSQL(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		flags []string
		want  Request
	}{
		{[]string{"--schema"}, Request{Path: SessionSQL, Schema: true}},
		{[]string{"--query", "SELECT 1"}, Request{Path: SessionSQL, Query: "SELECT 1"}},
		{[]string{"--file", "q.sql"}, Request{Path: SessionSQL, File: "q.sql"}},
	} {
		input := slices.Concat([]string{"agent", "sql"}, tc.flags)
		before := slices.Clone(input)
		got, err := Parse(t.Context(), input)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("Parse(%v) = (%+v, %v), want %+v", input, got, err, tc.want)
		}
		if got.HasSideEffects() {
			t.Fatalf("agent sql must remain read-only: %+v", got)
		}
		if !slices.Equal(input, before) {
			t.Fatalf("Parse mutated caller slice: got %v want %v", input, before)
		}
	}
	for _, bad := range [][]string{
		{"agent", "sql"},
		{"agent", "sql", "--schema", "--query", "SELECT 1"},
		{"agent", "sql", "--schema", "--file", "q.sql"},
		{"agent", "sql", "--query", "SELECT 1", "--file", "q.sql"},
		{"agent", "sql", "--schema=false"},
		{"agent", "sql", "--query", "  "},
		{"agent", "sql", "--unknown"},
		{"session", "sql"},
		{"session", "sql", "--schema", "--query", "SELECT 1"},
	} {
		if got, err := Parse(t.Context(), bad); !errors.Is(err, errInvalid) || !reflect.DeepEqual(got, Request{}) {
			t.Fatalf("expected invalid SQL args %v to fail, got (%+v, %v)", bad, got, err)
		}
	}
}

func TestManagedSessionAndScheduleCompatibility(t *testing.T) {
	t.Parallel()
	const (
		sid = "asess_01jqq5keq0f00b72qj1z9ar44e"
		acp = "llmp_01h455vb4pex5vsknk084sn02q"
	)
	for _, tc := range []struct {
		name string
		args []string
		want Request
	}{
		{
			name: "session delegate child",
			args: []string{"session", "delegate", "--name", "worker", "--message", "audit", "--message-id", message, "--acp-client", acp},
			want: Request{Path: "agent spawn", Name: "worker", Label: "worker", Message: "audit", MessageID: message, ACPClient: acp},
		},
		{
			name: "session send self",
			args: []string{"session", "send", "self", "--message", "hello", "--message-id", message},
			want: Request{Path: SessionSubmit, Message: "hello", MessageID: message},
		},
		{
			name: "session send target",
			args: []string{"session", "send", sid, "--message", "hello", "--message-id", message},
			want: Request{Path: SessionSubmit, Target: sid, Message: "hello", MessageID: message},
		},
		{
			name: "session resume target",
			args: []string{"session", "resume", target, "--message-id", message},
			want: Request{Path: "agent resume", Target: target, MessageID: message},
		},
		{
			name: "session compact nil resume",
			args: []string{"session", "compact", "self", "--message-id", message},
			want: Request{Path: "agent compact", MessageID: message},
		},
		{
			name: "session compact explicit resume",
			args: []string{"session", "compact", target, "--resume=false", "--message-id", message},
			want: Request{Path: "agent compact", Target: target, Resume: new(false), MessageID: message},
		},
		{
			name: "session config set acp-client nil resume",
			args: []string{"session", "config", "set", target, "--acp-client", acp, "--model", "m1", "--message-id", message},
			want: Request{Path: "agent config set", Target: target, Provider: acp, Model: "m1", MessageID: message},
		},
		{
			name: "session usage target",
			args: []string{"session", "usage", sid, "--from", "1", "--to", "5"},
			want: Request{Path: "agent usage", Target: sid, From: new(int64(1)), To: new(int64(5))},
		},
		{
			name: "schedule create 5-field UTC cron and --session",
			args: []string{"schedule", "create", "--session", target, "--description", "daily", "--message", "run", "--cron", "0 9 * * 1-5", "--message-id", message},
			want: Request{Path: "schedule create", Target: target, Description: "daily", Message: "run", Cron: "CRON_TZ=UTC 0 9 * * 1-5", MessageID: message},
		},
		{
			name: "schedule update 5-field UTC cron and --session",
			args: []string{"schedule", "update", schedule, "--session", target, "--cron", "*/15 * * * *", "--message-id", message},
			want: Request{Path: "schedule update", ScheduleID: schedule, Target: target, Cron: "CRON_TZ=UTC */15 * * * *", MessageID: message},
		},
		{
			name: "schedule delete --session",
			args: []string{"schedule", "delete", schedule, "--session", target, "--message-id", message},
			want: Request{Path: "schedule delete", ScheduleID: schedule, Target: target, MessageID: message},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(t.Context(), tc.args)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Parse(%v) = (%+v, %v), want %+v", tc.args, got, err, tc.want)
			}
		})
	}

	for _, bad := range [][]string{
		{"session", "delegate", "--message", "missing name"},
		{"session", "delegate", "--root", "--name", "w", "--message", "hi"},
		{"session", "send", "--message", "missing target"},
		{"session", "send", "self", "--file", "a.png"},
		{"session", "send", "self", "--media", "a.png"},
		{"session", "send", "self", "--message", "hi", "--expected-turn-clock", "0"},
		{"session", "resume"},
		{"session", "compact"},
		{"session", "config", "set", "--model", "m"},
		{"schedule", "create", "--agent", target, "--session", target, "--description", "d", "--message", "m", "--delay-seconds", "60"},
		{"schedule", "create", "--description", "d", "--message", "m", "--cron", "CRON_TZ=UTC 0 9 * *"},
		{"schedule", "create", "--description", "d", "--message", "m", "--cron", "0 9 * *"},
	} {
		if got, err := Parse(t.Context(), bad); !errors.Is(err, errInvalid) || !reflect.DeepEqual(got, Request{}) {
			t.Fatalf("expected invalid %v to fail, got (%+v, %v)", bad, got, err)
		}
	}
}
