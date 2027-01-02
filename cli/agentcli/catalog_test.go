package agentcli

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
)

func TestLauncherRootsMatchManagedCatalog(t *testing.T) {
	t.Parallel()
	access := Access{Session: true, ProvidersRead: true, ProvidersWrite: true}
	want := append([]string{"tool", "ask"}, Domains(access)...)
	if got := toolipc.ManagedRoots(); !slices.Equal(got, want) {
		t.Fatalf("launcher roots %v, managed CLI roots %v", got, want)
	}
}

func TestDiscoveryAndPermissionsMatchCommandPaths(t *testing.T) {
	t.Parallel()
	app := parser(func(context.Context, *clikit.Invocation) error { return nil })
	if err := clikit.Validate(app); err != nil {
		t.Fatal(err)
	}
	sessions := []string{
		"session status", "session history", "session usage", "session config get", "session config set",
		"session sql",
		"session delegate", "session send", "session resume", "session compact",
		"session list", "session spawn", "session submit", "session commit", "session rename", "session archive", "session unarchive",
		"agent list", "agent spawn", "agent read", "agent status", "agent index", "agent usage", "agent sql",
		"agent config get", "agent config set", "agent submit", "agent commit", "agent resume", "agent stop", "agent throw", "agent compact", "agent revert",
		"session new", "session note", "session fail", "session stop",
		"event await", "schedule create", "schedule list", "schedule update", "schedule delete",
		"mcp list", "mcp status", "mcp add", "mcp remove", "mcp enable", "mcp disable", "mcp reconnect", "mcp transfer-scope",
	}
	read := []string{"provider list", "provider get", "provider models list", "acp envs", "acp client list", "acp client usage"}
	write := []string{
		"provider test",
		"acp client add", "acp client probe", "acp client delete", "acp client transfer-scope",
	}
	all := slices.Concat(sessions, read, write)
	for _, tc := range []struct {
		access  Access
		domains []string
		paths   []string
	}{
		{Access{}, nil, nil},
		{Access{ProvidersRead: true}, []string{"provider", "acp"}, read},
		{Access{ProvidersWrite: true}, []string{"provider", "acp"}, write},
		{Access{Session: true}, []string{"session", "agent", "event", "schedule", "mcp"}, sessions},
		{Access{Session: true, ProvidersRead: true}, []string{"session", "agent", "provider", "acp", "event", "schedule", "mcp"}, slices.Concat(sessions, read)},
		{Access{Session: true, ProvidersRead: true, ProvidersWrite: true}, []string{"session", "agent", "provider", "acp", "event", "schedule", "mcp"}, all},
	} {
		if got := Domains(tc.access); !slices.Equal(got, tc.domains) {
			t.Fatalf("access %+v: domains %q, want %q", tc.access, got, tc.domains)
		}
		usage := Usage(tc.access)
		if strings.Count(usage, "\n") != len(tc.paths) {
			t.Fatalf("unexpected usage: %q", usage)
		}
		if tc.access.Session && !strings.Contains(usage, "--file PATH") {
			t.Fatalf("expected --file PATH in session usage: %q", usage)
		}
		if tc.access.Session && (!strings.Contains(usage, "memoh session submit") || !strings.Contains(usage, "--media PATH")) {
			t.Fatalf("expected session submit --media PATH in session usage: %q", usage)
		}
		if tc.access.Session && !strings.Contains(usage, "[--message-id UUID]") {
			t.Fatalf("expected optional [--message-id UUID] in session usage: %q", usage)
		}
		for _, path := range all {
			parts := strings.Fields(path)
			visible := slices.Contains(tc.paths, path)
			line := Help(parts, tc.access)
			if Allowed(path, tc.access) != visible || (line != "") != visible || strings.Contains(usage, "memoh "+path) != visible {
				t.Fatalf("inconsistent discovery for %q with %+v", path, tc.access)
			}
			if visible && (!strings.HasPrefix(line, "memoh "+path) || strings.Count(line, "\n") != 1 ||
				!strings.Contains(usage, line) || !strings.Contains(Help(parts[:1], tc.access), line)) {
				t.Fatalf("inconsistent command usage: %q", line)
			}
		}
	}
}

func TestHelpOnlyUsesDeclaredTokens(t *testing.T) {
	t.Parallel()
	all := Access{Session: true, ProvidersRead: true, ProvidersWrite: true}
	for _, path := range []string{"agent", "agent config", "provider models", "provider probe", "agent read private", "session delete", "ask list", "tool list", "schedule", ""} {
		if Allowed(path, all) {
			t.Fatalf("allowed non-command %q", path)
		}
	}
	if Help([]string{"agent", "private"}, all) != "" || Help([]string{"agent read"}, all) != "" {
		t.Fatal("accepted an undeclared help topic")
	}
	if help := Help([]string{"agent", "config"}, all); strings.Count(help, "\n") != 2 || !strings.Contains(help, "[--resume true|false]") {
		t.Fatalf("config help: %q", help)
	}
	if help := Help([]string{"provider", "models", "list"}, all); help != "memoh provider models list --provider ID\n" {
		t.Fatalf("model selection guidance: %q", help)
	}
	if help := Help([]string{"schedule", "create"}, all); !strings.Contains(help, "--description TEXT (--message TEXT | --file PATH) (--delay-seconds SECONDS | --at INSTANT | --cron EXPR)") {
		t.Fatalf("schedule help: %q", help)
	}
	for _, tc := range []struct {
		topic []string
		want  string
	}{
		{
			[]string{"session", "sql"},
			"memoh session sql (--query SQL | --file PATH | --schema)\n",
		},
		{
			[]string{"agent", "sql"},
			"memoh agent sql (--query SQL | --file PATH | --schema)\n",
		},
		{
			[]string{"session", "spawn"},
			"memoh session spawn --agent UUID [--message-id UUID] (--provider ID | --acp-client ID) (--message TEXT | --file PATH) [--expected-turn-clock N] [--model MODEL] [--acp-config KEY=VALUE]... [--reasoning-effort LEVEL] [--service-tier TIER]\n",
		},
		{
			[]string{"session", "new"},
			"memoh session new (--message TEXT | --file PATH) [--message-id UUID] [--provider ID | --acp-client ID] [--model MODEL]\n",
		},
		{
			[]string{"session", "submit"},
			"memoh session submit [--session UUID] [--message-id UUID] [--expected-turn-clock N] (--message TEXT | [--message TEXT] (--file PATH | --media PATH) [--detail high|original])\n",
		},
		{
			[]string{"agent", "submit"},
			"memoh agent submit [--agent UUID] [--message-id UUID] [--expected-turn-clock N] (--message TEXT | [--message TEXT] (--file PATH | --media PATH) [--detail high|original])\n",
		},
		{
			[]string{"agent", "spawn"},
			"memoh agent spawn (--root [--name NAME] | --name NAME) [--role ROLE] (--message TEXT | --file PATH) [--agent UUID] [--message-id UUID] [--provider ID | --acp-client ID] [--model MODEL] [--acp-config KEY=VALUE]... [--reasoning-effort LEVEL] [--service-tier TIER] [--workspace WORKSPACE_ID] [--workdir DIR]\n",
		},
		{
			[]string{"session", "history"},
			"memoh session history [UUID|SESSION_ID|self] [--revert-clock N] [--body COMMIT|NEXT_BODY | [--from N [--from-part N]] [--to N [--to-part N]] [--types KIND,...]... [--first N | --last N | --count]]\n",
		},
		{
			[]string{"session", "status"},
			"memoh session status [UUID|SESSION_ID|self] [(--check-message-id UUID,...)... | --compact-command UUID | --revert-command UUID] [--revert-clock N]\n",
		},
		{
			[]string{"agent", "read"},
			"memoh agent read [--agent UUID] [--revert-clock N] [--body COMMIT|NEXT_BODY | [--from N [--from-part N]] [--to N [--to-part N]] [--types KIND,...]... [--first N | --last N | --count]]\n",
		},
		{
			[]string{"agent", "status"},
			"memoh agent status [--agent UUID] [(--check-message-id UUID,...)... | --compact-command UUID | --revert-command UUID] [--revert-clock N]\n",
		},
		{
			[]string{"agent", "index"},
			"memoh agent index [--agent UUID] [--revert-clock N [--before C:P]] [--limit N]\n",
		},
		{
			[]string{"agent", "config", "set"},
			"memoh agent config set [--agent UUID] [--message-id UUID] [--expected-turn-clock N] [--resume true|false] [--provider ID | --acp-client ID] [--model MODEL] [--acp-config KEY=VALUE]... [--replace-acp-config] [--reasoning-effort LEVEL] [--thinking-budget-tokens N] [--service-tier TIER]\n",
		},
		{
			[]string{"acp", "client", "add"},
			"memoh acp client add --name NAME --env WORKSPACE_ID --command CMD [--arg ARG]... [--model MODEL] [--probe] [--cwd DIR] [--scope user|tenant]\n",
		},
		{
			[]string{"acp", "client", "usage"},
			"memoh acp client usage --provider ID [--cached | --max-age SECONDS]\n",
		},
		{
			[]string{"event", "await"},
			"memoh event await ((--event EVENT_ID)... [--timeout SECONDS] | --timeout SECONDS) [--message TEXT]\n",
		},
		{
			[]string{"mcp", "add"},
			"memoh mcp add SERVER (--url URL [--bearer BEARER_TOKEN] [--header KEY=VALUE]... | --env WORKSPACE_ID --command CMD [--arg ARG]... [--cwd DIR] [--env-var KEY=VALUE]...) [--description TEXT] [--disabled] [--scope user|tenant]\n",
		},
	} {
		if got := Help(tc.topic, all); got != tc.want {
			t.Fatalf("Help(%v) =\n%q\nwant:\n%q", tc.topic, got, tc.want)
		}
	}
}
