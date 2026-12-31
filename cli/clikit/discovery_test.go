package clikit_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
)

type testTreeSnapshot struct {
	name      string
	localOnly bool
	hidden    bool
	flagCount int
	children  []testTreeSnapshot
}

func snapshotCommandTree(cmd *clikit.Command) testTreeSnapshot {
	snap := testTreeSnapshot{
		name:      cmd.Name,
		localOnly: cmd.LocalOnly,
		hidden:    cmd.Hidden,
		flagCount: len(cmd.Flags),
		children:  make([]testTreeSnapshot, 0, len(cmd.Subcommands)),
	}
	for _, sub := range cmd.Subcommands {
		snap.children = append(snap.children, snapshotCommandTree(sub))
	}
	return snap
}

func equalTreeSnapshot(a, b testTreeSnapshot) bool {
	if a.name != b.name || a.localOnly != b.localOnly || a.hidden != b.hidden || a.flagCount != b.flagCount || len(a.children) != len(b.children) {
		return false
	}
	for i := range a.children {
		if !equalTreeSnapshot(a.children[i], b.children[i]) {
			return false
		}
	}
	return true
}

func newDiscoverableTestApp(
	discover clikit.CatalogDiscoverer,
	beforeCounter, runCounter *atomic.Int32,
	lastArgs *[]string,
	lastMessage *string,
) (*clikit.App, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	app := clikit.NewApp("memoh", "Unified Memoh CLI")
	app.Version = "2.0.0-test"
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.GlobalFlags = []clikit.FlagSpec{
		{Name: "profile", Short: "p", Description: "Configuration profile"},
		{Name: "server", Description: "Server origin"},
	}
	app.Discover = discover

	incBefore := func(context.Context, *clikit.Invocation) error {
		if beforeCounter != nil {
			beforeCounter.Add(1)
		}
		return nil
	}
	app.Before = incBefore
	app.Root.Before = incBefore

	versionCmd := &clikit.Command{
		Name:      "version",
		Short:     "Print CLI version",
		LocalOnly: true,
		Before:    incBefore,
		Run: func(_ context.Context, inv *clikit.Invocation) error {
			if runCounter != nil {
				runCounter.Add(1)
			}
			_, err := fmt.Fprintln(inv.Stdout, "2.0.0-test")
			return err
		},
	}
	setupCmd := &clikit.Command{
		Name:      "setup",
		Short:     "Register this machine locally",
		LocalOnly: true,
		Args:      []clikit.ArgSpec{{Name: "target", Description: "Optional workspace target"}},
		Flags: []clikit.FlagSpec{
			{Name: "endpoint", Required: true, ValueName: "URL", Description: "API endpoint"},
			{Name: "name", ValueName: "NAME", Description: "Workspace name"},
		},
		Before: incBefore,
		Run: func(_ context.Context, _ *clikit.Invocation) error {
			if runCounter != nil {
				runCounter.Add(1)
			}
			return nil
		},
	}
	profileGrp := &clikit.Command{
		Name:      "profile",
		Short:     "Manage local profiles",
		LocalOnly: true,
		Before:    incBefore,
	}
	profileGrp.Add(
		&clikit.Command{
			Name:   "list",
			Short:  "List saved profiles",
			Before: incBefore,
			Run: func(_ context.Context, _ *clikit.Invocation) error {
				if runCounter != nil {
					runCounter.Add(1)
				}
				return nil
			},
		},
		&clikit.Command{
			Name:  "delete",
			Short: "Delete a saved profile",
			Args:  []clikit.ArgSpec{{Name: "name", Required: true, Description: "Profile name"}},
			Flags: []clikit.FlagSpec{{Name: "force", Type: clikit.FlagBool, Description: "Skip confirmation"}},
			Run: func(_ context.Context, _ *clikit.Invocation) error {
				if runCounter != nil {
					runCounter.Add(1)
				}
				return nil
			},
		},
	)

	agentGrp := &clikit.Command{
		Name:   "agent",
		Short:  "Manage remote agents",
		Before: incBefore,
	}
	agentGrp.Add(
		&clikit.Command{
			Name:  "list",
			Short: "List agents",
			Run: func(_ context.Context, _ *clikit.Invocation) error {
				if runCounter != nil {
					runCounter.Add(1)
				}
				return nil
			},
		},
		&clikit.Command{
			Name:  "read",
			Short: "Read agent history",
			Args:  []clikit.ArgSpec{{Name: "extra", Variadic: true}},
			Flags: []clikit.FlagSpec{
				{Name: "agent", Required: false, ValueName: "UUID", Description: "Agent identifier"},
				{Name: "message", ValueName: "TEXT", Description: "Filter message"},
			},
			Before: incBefore,
			Run: func(_ context.Context, inv *clikit.Invocation) error {
				if runCounter != nil {
					runCounter.Add(1)
				}
				if lastArgs != nil {
					*lastArgs = slices.Clone(inv.Args)
				}
				if lastMessage != nil {
					*lastMessage = inv.String("message")
				}
				return nil
			},
		},
		// Third locally registered leaf that MUST stay hidden when backend omits it.
		&clikit.Command{
			Name:    "secret",
			Aliases: []string{"sec"},
			Short:   "Restricted administrative agent command",
			Long:    "TOP_SECRET_LOCAL_DETAIL",
			Flags:   []clikit.FlagSpec{{Name: "secret-flag", Required: true, Description: "Secret option"}},
			Before:  incBefore,
			Run: func(_ context.Context, _ *clikit.Invocation) error {
				if runCounter != nil {
					runCounter.Add(1)
				}
				return nil
			},
		},
	)

	billingGrp := &clikit.Command{
		Name:  "billing",
		Short: "Billing management",
	}
	billingGrp.Add(&clikit.Command{
		Name:  "status",
		Short: "Show billing status",
		Run: func(_ context.Context, _ *clikit.Invocation) error {
			if runCounter != nil {
				runCounter.Add(1)
			}
			return nil
		},
	})

	app.Root.Add(versionCmd, setupCmd, profileGrp, agentGrp, billingGrp)
	return app, &stdout, &stderr
}

func standardAuthorizedEntries() []clikit.DiscoveredEntry {
	return []clikit.DiscoveredEntry{
		{
			Path:    []string{"agent", "list"},
			Group:   "agent",
			Kind:    "leaf",
			Summary: "List authorized agents",
			Forms:   []string{"memoh agent list [--parent ID] [--limit N]"},
			Detail:  "Lists agents visible to the active member.",
		},
		{
			Path:    []string{"agent", "read"},
			Group:   "agent",
			Kind:    "leaf",
			Summary: "Read agent conversation history",
			Forms:   []string{"memoh agent read [--agent UUID] [--from N] [--to N]"},
			Detail:  "Reads persisted agent events without executing any local hooks.",
		},
		{
			Path:    []string{"github"},
			Group:   "mcp",
			Kind:    "mcp_server",
			Summary: "GitHub MCP server",
			Forms:   []string{"memoh github <tool> [--args JSON | --file PATH]"},
			Detail:  "Dynamic MCP server mounted for this tenant.",
		},
		{
			Path:    []string{"github", "list_issues"},
			Group:   "mcp",
			Kind:    "mcp_tool",
			Summary: "List GitHub repository issues",
			Forms:   []string{"memoh github list_issues [--args JSON | --file PATH]"},
			Detail:  "Schema: {\"repo\":\"owner/name\"}",
		},
	}
}

func TestDiscoveryFiveStatesRootAndRemoteHelp(t *testing.T) {
	t.Parallel()

	nonOKCases := []struct {
		name       string
		state      clikit.DiscoveryState
		message    string
		wantBanner string
		wantExit   int
		wantCode   string
	}{
		{
			name:       "unauthenticated",
			state:      clikit.DiscoveryStateUnauthenticated,
			message:    "run memoh auth login",
			wantBanner: "Remote Commands (unauthenticated):",
			wantExit:   clikit.ExitNoPerm,
			wantCode:   "unauthenticated",
		},
		{
			name:       "offline",
			state:      clikit.DiscoveryStateOffline,
			message:    "dial tcp refused",
			wantBanner: "Remote Commands (offline):",
			wantExit:   clikit.ExitUnavailable,
			wantCode:   "unavailable",
		},
		{
			name:       "backend_error",
			state:      clikit.DiscoveryStateBackendError,
			message:    "catalog service returned 500",
			wantBanner: "Remote Commands (backend error):",
			wantExit:   clikit.ExitUnavailable,
			wantCode:   "internal",
		},
		{
			name:       "permission_denied",
			state:      clikit.DiscoveryStatePermissionDenied,
			message:    "tenant read permission required",
			wantBanner: "Remote Commands (permission denied):",
			wantExit:   clikit.ExitNoPerm,
			wantCode:   "permission_denied",
		},
	}

	for _, tc := range nonOKCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			discover := func(_ context.Context, _ *clikit.Invocation, _ []string) (clikit.DiscoveryResult, error) {
				return clikit.DiscoveryResult{State: tc.state, Message: tc.message}, nil
			}
			app, stdout, stderr := newDiscoverableTestApp(discover, nil, nil, nil, nil)

			// Root help (no args, --help, -h, help) shows ONLY local commands + clear state banner, NEVER static remote commands.
			for _, rootArgs := range [][]string{nil, {"--help"}, {"-h"}, {"help"}} {
				stdout.Reset()
				stderr.Reset()
				if code := app.Run(t.Context(), rootArgs); code != clikit.ExitOK {
					t.Fatalf("root %v exit=%d stderr=%s", rootArgs, code, stderr.String())
				}
				out := stdout.String()
				for _, mustHave := range []string{
					tc.wantBanner,
					tc.message,
					"Local Commands:",
					"memoh version",
					"memoh profile delete <name> [--force]",
					"memoh setup [target] --endpoint URL [--name NAME]",
				} {
					if !strings.Contains(out, mustHave) {
						t.Errorf("root %v missing %q:\n%s", rootArgs, mustHave, out)
					}
				}
				for _, mustNotLeak := range []string{"memoh agent", "memoh billing", "secret", "TOP_SECRET_LOCAL_DETAIL"} {
					if strings.Contains(out, mustNotLeak) {
						t.Errorf("root %v leaked remote command %q:\n%s", rootArgs, mustNotLeak, out)
					}
				}
			}

			// Explicit remote group, leaf, and bare remote group return non-zero exit + distinct error code, never falling back.
			for _, remoteArgs := range [][]string{
				{"agent", "--help", "--json"},
				{"help", "agent", "--json"},
				{"agent", "--json"},
				{"agent", "read", "--help", "--json"},
				{"help", "agent", "read", "--json"},
				{"github", "--help", "--json"},
			} {
				stdout.Reset()
				stderr.Reset()
				code := app.Run(t.Context(), remoteArgs)
				if code != tc.wantExit {
					t.Fatalf("%v exit=%d, want %d; stdout=%q stderr=%q", remoteArgs, code, tc.wantExit, stdout.String(), stderr.String())
				}
				if stdout.Len() != 0 {
					t.Fatalf("%v wrote unexpected stdout: %q", remoteArgs, stdout.String())
				}
				var env map[string]clikit.ErrorReport
				if err := json.Unmarshal(stderr.Bytes(), &env); err != nil {
					t.Fatalf("%v stderr not JSON: %v\n%s", remoteArgs, err, stderr.String())
				}
				if env["error"].Code != tc.wantCode {
					t.Fatalf("%v error code=%q, want %q (%+v)", remoteArgs, env["error"].Code, tc.wantCode, env["error"])
				}
				if strings.Contains(stderr.String(), "secret") || strings.Contains(stderr.String(), "billing") {
					t.Fatalf("%v leaked static commands in stderr:\n%s", remoteArgs, stderr.String())
				}
			}
		})
	}

	t.Run("ok_empty_remote_catalog", func(t *testing.T) {
		t.Parallel()

		discover := func(_ context.Context, _ *clikit.Invocation, _ []string) (clikit.DiscoveryResult, error) {
			return clikit.DiscoveryResult{State: clikit.DiscoveryStateOK, Entries: nil}, nil
		}
		app, stdout, stderr := newDiscoverableTestApp(discover, nil, nil, nil, nil)

		if code := app.Run(t.Context(), []string{"--help"}); code != clikit.ExitOK {
			t.Fatalf("--help exit=%d stderr=%s", code, stderr.String())
		}
		out := stdout.String()
		if !strings.Contains(out, "Remote Commands:\n  (none authorized)") || !strings.Contains(out, "Local Commands:") || !strings.Contains(out, "memoh version") {
			t.Fatalf("unexpected empty remote catalog root help:\n%s", out)
		}
		if strings.Contains(out, "memoh agent") || strings.Contains(out, "memoh billing") || strings.Contains(out, "secret") {
			t.Fatalf("empty remote catalog leaked static remote commands:\n%s", out)
		}
	})
}

func TestDiscoveryThirdRegisteredLeafNeverLeaksAcrossAllSurfaces(t *testing.T) {
	t.Parallel()

	allEntries := standardAuthorizedEntries()
	discover := func(_ context.Context, _ *clikit.Invocation, path []string) (clikit.DiscoveryResult, error) {
		var matched []clikit.DiscoveredEntry
		for _, e := range allEntries {
			if len(e.Path) >= len(path) && slices.Equal(e.Path[:len(path)], path) {
				matched = append(matched, e)
			}
		}
		return clikit.DiscoveryResult{State: clikit.DiscoveryStateOK, Entries: matched}, nil
	}
	app, stdout, stderr := newDiscoverableTestApp(discover, nil, nil, nil, nil)

	// 1. Root help lists the 2 authorized agent leaves + dynamic MCP server + local commands, NEVER "secret" or "billing".
	for _, args := range [][]string{nil, {"--help"}, {"-h"}, {"help"}} {
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(t.Context(), args); code != clikit.ExitOK {
			t.Fatalf("root %v exit=%d stderr=%s", args, code, stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{
			"memoh agent list [--parent ID] [--limit N]",
			"memoh agent read [--agent UUID] [--from N] [--to N]",
			"memoh github <tool> [--args JSON | --file PATH]",
			"Local Commands:",
			"memoh version",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("root %v missing %q:\n%s", args, want, out)
			}
		}
		for _, forbidden := range []string{"secret", "TOP_SECRET_LOCAL_DETAIL", "billing"} {
			if strings.Contains(out, forbidden) {
				t.Errorf("root %v leaked %q:\n%s", args, forbidden, out)
			}
		}
	}

	// 2. Group help (agent --help, help agent, bare agent) lists ONLY the 2 authorized leaves, NEVER secret or github.
	for _, args := range [][]string{{"agent", "--help"}, {"help", "agent"}} {
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(t.Context(), args); code != clikit.ExitOK {
			t.Fatalf("group %v exit=%d stderr=%s", args, code, stderr.String())
		}
		out := stdout.String()
		if !strings.Contains(out, "memoh agent list") || !strings.Contains(out, "memoh agent read") {
			t.Fatalf("group %v missing authorized leaves:\n%s", args, out)
		}
		for _, forbidden := range []string{"secret", "github", "billing", "memoh version"} {
			if strings.Contains(out, forbidden) {
				t.Errorf("group %v leaked out-of-scope entry %q:\n%s", args, forbidden, out)
			}
		}
	}

	// Bare remote group missing subcommand prints ONLY authorized group entries to stderr and returns ExitUsage.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"agent"}); code != clikit.ExitUsage {
		t.Fatalf("bare agent exit=%d, want %d", code, clikit.ExitUsage)
	}
	if !strings.Contains(stderr.String(), "memoh agent list") || !strings.Contains(stderr.String(), "memoh agent read") {
		t.Fatalf("bare agent stderr missing authorized entries:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String(), "secret") || strings.Contains(stderr.String(), "billing") {
		t.Fatalf("bare agent stderr leaked unauthorized entries:\n%s", stderr.String())
	}

	// 3. Authorized leaf help preserves detailed documentation; dynamic MCP tool help works without local registration.
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{
			args: []string{"agent", "read", "--help"},
			want: []string{"Read agent conversation history", "memoh agent read [--agent UUID] [--from N] [--to N]", "Reads persisted agent events"},
		},
		{
			args: []string{"help", "agent", "read"},
			want: []string{"Read agent conversation history", "Reads persisted agent events"},
		},
		{
			args: []string{"github", "--help"},
			want: []string{"GitHub MCP server", "memoh github <tool>", "memoh github list_issues"},
		},
		{
			args: []string{"help", "github", "list_issues"},
			want: []string{"List GitHub repository issues", `Schema: {"repo":"owner/name"}`},
		},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(t.Context(), tc.args); code != clikit.ExitOK {
			t.Fatalf("%v exit=%d stderr=%s", tc.args, code, stderr.String())
		}
		for _, w := range tc.want {
			if !strings.Contains(stdout.String(), w) {
				t.Errorf("%v missing %q:\n%s", tc.args, w, stdout.String())
			}
		}
	}

	// 4. Third locally registered leaf (secret / alias sec) is completely invisible in help, schema, and --describe.
	for _, hiddenArgs := range [][]string{
		{"agent", "secret", "--help"},
		{"help", "agent", "secret"},
		{"agent", "sec", "--help"},
		{"help", "agent", "sec"},
		{"schema", "agent", "secret"},
		{"schema", "agent", "sec"},
		{"agent", "secret", "--describe"},
		{"agent", "sec", "--describe"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(t.Context(), hiddenArgs); code != clikit.ExitUsage {
			t.Fatalf("%v exit=%d, want %d; stdout=%q stderr=%q", hiddenArgs, code, clikit.ExitUsage, stdout.String(), stderr.String())
		}
		if stdout.Len() != 0 {
			t.Fatalf("%v leaked stdout: %q", hiddenArgs, stdout.String())
		}
		if strings.Contains(stderr.String(), "TOP_SECRET_LOCAL_DETAIL") || strings.Contains(stderr.String(), "secret-flag") {
			t.Fatalf("%v leaked hidden leaf details in stderr:\n%s", hiddenArgs, stderr.String())
		}
		// Even when queried by alias "sec", canonical name "secret" must not leak.
		if slices.Contains(hiddenArgs, "sec") && strings.Contains(stderr.String(), "secret") {
			t.Fatalf("%v leaked canonical name 'secret' for alias 'sec':\n%s", hiddenArgs, stderr.String())
		}
	}

	// 5. schema index, schema agent, --describe, and agent --describe NEVER contain secret or billing.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"schema"}); code != clikit.ExitOK {
		t.Fatalf("schema exit=%d stderr=%s", code, stderr.String())
	}
	var idx clikit.SchemaIndex
	if err := json.Unmarshal(stdout.Bytes(), &idx); err != nil {
		t.Fatalf("unmarshal schema index: %v\n%s", err, stdout.String())
	}
	paths := make([]string, 0, len(idx.Commands))
	for _, c := range idx.Commands {
		paths = append(paths, c.Path)
	}
	for _, want := range []string{"agent", "agent list", "agent read", "github", "github list_issues", "profile", "profile delete", "version"} {
		if !slices.Contains(paths, want) {
			t.Errorf("schema index missing %q in %v", want, paths)
		}
	}
	for _, forbidden := range []string{"agent secret", "billing", "billing status"} {
		if slices.Contains(paths, forbidden) {
			t.Errorf("schema index leaked %q in %v", forbidden, paths)
		}
	}

	for _, descArgs := range [][]string{{"schema", "agent"}, {"agent", "--describe"}} {
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(t.Context(), descArgs); code != clikit.ExitOK {
			t.Fatalf("%v exit=%d stderr=%s", descArgs, code, stderr.String())
		}
		var doc clikit.CommandSchema
		if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
			t.Fatalf("%v unmarshal CommandSchema: %v\n%s", descArgs, err, stdout.String())
		}
		subPaths := make([]string, 0, len(doc.Subcommands))
		for _, sub := range doc.Subcommands {
			subPaths = append(subPaths, sub.Path)
		}
		if !slices.Equal(subPaths, []string{"agent list", "agent read"}) {
			t.Fatalf("%v subcommands = %v, want [agent list agent read]", descArgs, subPaths)
		}
	}

	// 6. Unknown command suggestions NEVER suggest unauthorized leaf "secret" or hidden group "billing",
	//    while authorized "read" and local "version" ARE suggested.
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"agent", "secrt", "--json"}); code != clikit.ExitUsage {
		t.Fatalf("agent secrt exit=%d, want %d", code, clikit.ExitUsage)
	}
	if strings.Contains(stderr.String(), "secret") {
		t.Fatalf("unknown command suggestion leaked unauthorized leaf 'secret':\n%s", stderr.String())
	}

	stderr.Reset()
	if code := app.Run(t.Context(), []string{"agent", "rad", "--json"}); code != clikit.ExitUsage {
		t.Fatalf("agent rad exit=%d, want %d", code, clikit.ExitUsage)
	}
	if !strings.Contains(stderr.String(), `did you mean \"read\"?`) {
		t.Fatalf("expected authorized suggestion 'read', got:\n%s", stderr.String())
	}

	// 7. Non-local command with HelpArgs routes positional help arguments through Discover instead of local HelpArgs.
	var helpArgsCalled atomic.Int32
	toolCmd := &clikit.Command{
		Name:  "tool",
		Short: "Dynamic tools",
		Args: []clikit.ArgSpec{
			{Name: "server"},
			{Name: "tool"},
		},
		HelpArgs: func(context.Context, *clikit.Invocation) error {
			helpArgsCalled.Add(1)
			return nil
		},
		Run: func(context.Context, *clikit.Invocation) error { return nil },
	}
	var toolStdout, toolStderr bytes.Buffer
	toolApp := clikit.NewApp("memoh", "Test")
	toolApp.Stdout = &toolStdout
	toolApp.Stderr = &toolStderr
	toolApp.Root.Add(toolCmd)
	toolApp.Discover = func(_ context.Context, _ *clikit.Invocation, path []string) (clikit.DiscoveryResult, error) {
		if slices.Equal(path, []string{"tool", "github"}) {
			return clikit.DiscoveryResult{
				State: clikit.DiscoveryStateOK,
				Entries: []clikit.DiscoveredEntry{
					{Path: []string{"tool", "github"}, Group: "tool", Kind: "mcp_server", Summary: "GitHub MCP", Forms: []string{"memoh tool github <tool>"}},
					{Path: []string{"tool", "github", "list"}, Group: "tool", Kind: "mcp_tool", Summary: "List repos", Forms: []string{"memoh tool github list"}},
				},
			}, nil
		}
		return clikit.DiscoveryResult{State: clikit.DiscoveryStateOK}, nil
	}
	if code := toolApp.Run(t.Context(), []string{"tool", "github", "--help"}); code != clikit.ExitOK {
		t.Fatalf("tool github --help exit=%d stderr=%s", code, toolStderr.String())
	}
	if helpArgsCalled.Load() != 0 {
		t.Fatal("non-local HelpArgs must not run when Discover is enabled")
	}
	if !strings.Contains(toolStdout.String(), "memoh tool github list") {
		t.Fatalf("expected discovered MCP tool help, got:\n%s", toolStdout.String())
	}

	stderr.Reset()
	if code := app.Run(t.Context(), []string{"billng", "--json"}); code != clikit.ExitUsage {
		t.Fatalf("billng exit=%d, want %d", code, clikit.ExitUsage)
	}
	if strings.Contains(stderr.String(), "billing") {
		t.Fatalf("unknown root command leaked unauthorized group 'billing':\n%s", stderr.String())
	}

	// Unauthenticated root typo: never suggests remote "agent", still suggests LocalOnly "version".
	unauthApp, _, unauthStderr := newDiscoverableTestApp(
		func(context.Context, *clikit.Invocation, []string) (clikit.DiscoveryResult, error) {
			return clikit.DiscoveryResult{State: clikit.DiscoveryStateUnauthenticated}, nil
		},
		nil, nil, nil, nil,
	)
	if code := unauthApp.Run(t.Context(), []string{"agnt", "--json"}); code != clikit.ExitUsage {
		t.Fatalf("unauth agnt exit=%d", code)
	}
	if strings.Contains(unauthStderr.String(), "agent") {
		t.Fatalf("unauthenticated typo suggestion leaked remote group 'agent':\n%s", unauthStderr.String())
	}
	unauthStderr.Reset()
	if code := unauthApp.Run(t.Context(), []string{"versin", "--json"}); code != clikit.ExitUsage {
		t.Fatalf("unauth versin exit=%d", code)
	}
	if !strings.Contains(unauthStderr.String(), `did you mean \"version\"?`) {
		t.Fatalf("unauthenticated typo failed to suggest LocalOnly 'version':\n%s", unauthStderr.String())
	}
}

func TestDiscoveryHelpFlagVsDataAndZeroBeforeRunSideEffects(t *testing.T) {
	t.Parallel()

	var beforeCalls, runCalls, discoverCalls atomic.Int32
	var lastProfile string
	var lastArgs []string
	var lastMsg string

	allEntries := standardAuthorizedEntries()
	discover := func(_ context.Context, inv *clikit.Invocation, path []string) (clikit.DiscoveryResult, error) {
		discoverCalls.Add(1)
		lastProfile = inv.String("profile")
		var matched []clikit.DiscoveredEntry
		for _, e := range allEntries {
			if len(e.Path) >= len(path) && slices.Equal(e.Path[:len(path)], path) {
				matched = append(matched, e)
			}
		}
		return clikit.DiscoveryResult{State: clikit.DiscoveryStateOK, Entries: matched}, nil
	}
	app, stdout, stderr := newDiscoverableTestApp(discover, &beforeCalls, &runCalls, &lastArgs, &lastMsg)

	// 1. LocalOnly commands print full local help offline without calling Discover, Before, or Run.
	for _, localArgs := range [][]string{
		{"version", "--help"},
		{"help", "version"},
		{"profile", "--help"},
		{"profile", "delete", "--help"},
		{"help", "profile", "delete"},
		{"setup", "--help"},
		{"--version"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(t.Context(), localArgs); code != clikit.ExitOK {
			t.Fatalf("local %v exit=%d stderr=%s", localArgs, code, stderr.String())
		}
	}
	if discoverCalls.Load() != 0 {
		t.Fatalf("local help/version unexpectedly called Discover %d time(s)", discoverCalls.Load())
	}
	if beforeCalls.Load() != 0 || runCalls.Load() != 0 {
		t.Fatalf("local help unexpectedly executed Before=%d Run=%d", beforeCalls.Load(), runCalls.Load())
	}

	// Verify local leaf help shows full invocation form with positional args and flags.
	stdout.Reset()
	if err := app.Execute(t.Context(), []string{"setup", "--help"}); err != nil {
		t.Fatalf("setup --help: %v", err)
	}
	if !strings.Contains(stdout.String(), "memoh setup [target] --endpoint URL [--name NAME]") {
		t.Fatalf("setup --help missing full usage form:\n%s", stdout.String())
	}

	// 2. Remote help, bare remote group, and --describe NEVER execute Before or Run, and forward global flags to Discover.
	for _, helpArgs := range [][]string{
		nil,
		{"--profile", "work", "--help"},
		{"-h"},
		{"help"},
		{"--profile", "work", "agent", "--help"},
		{"help", "--profile", "work", "agent", "read"},
		{"agent", "read", "--help"},
		{"github", "--help"},
		{"--describe"},
		{"agent", "--describe"},
		{"agent", "read", "--describe"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(t.Context(), helpArgs); code != clikit.ExitOK {
			t.Fatalf("help/describe %v exit=%d stderr=%s", helpArgs, code, stderr.String())
		}
	}
	// Bare remote group also executes zero Before/Run.
	_ = app.Run(t.Context(), []string{"agent"})
	if beforeCalls.Load() != 0 || runCalls.Load() != 0 {
		t.Fatalf("help/describe executed Before=%d Run=%d, want 0/0", beforeCalls.Load(), runCalls.Load())
	}
	stdout.Reset()
	if err := app.Execute(t.Context(), []string{"--profile", "prod-west", "agent", "read", "--help"}); err != nil {
		t.Fatalf("profiled remote help: %v", err)
	}
	if lastProfile != "prod-west" {
		t.Fatalf("Discover received profile=%q, want prod-west", lastProfile)
	}

	// 3. Distinguish real help flags from "--" data, flag values, and positional values.
	discoverBeforeData := discoverCalls.Load()
	if err := app.Execute(t.Context(), []string{"agent", "read", "--message", "--help"}); err != nil {
		t.Fatalf("agent read --message --help failed: %v", err)
	}
	if lastMsg != "--help" || runCalls.Load() != 1 {
		t.Fatalf("expected --help as --message value, got msg=%q runCalls=%d", lastMsg, runCalls.Load())
	}

	if err := app.Execute(t.Context(), []string{"agent", "read", "--", "--help", "-h"}); err != nil {
		t.Fatalf("agent read -- --help -h failed: %v", err)
	}
	if !slices.Equal(lastArgs, []string{"--help", "-h"}) || runCalls.Load() != 2 {
		t.Fatalf("expected --help/-h after -- as positional args, got args=%v runCalls=%d", lastArgs, runCalls.Load())
	}

	if err := app.Execute(t.Context(), []string{"agent", "read", "help"}); err != nil {
		t.Fatalf("agent read help failed: %v", err)
	}
	if !slices.Equal(lastArgs, []string{"help"}) || runCalls.Load() != 3 {
		t.Fatalf("expected 'help' as positional arg on leaf, got args=%v runCalls=%d", lastArgs, runCalls.Load())
	}
	if discoverCalls.Load() != discoverBeforeData {
		t.Fatalf("leaf execution with data '--help'/'help' must not call Discover (calls went %d -> %d)", discoverBeforeData, discoverCalls.Load())
	}

	// "-- --help" at root and "github -- --help" / "github --profile --help" are NOT help requests.
	for _, notHelp := range [][]string{
		{"--", "--help"},
		{"--", "-h"},
		{"github", "--", "--help"},
		{"github", "--profile", "--help"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(t.Context(), notHelp); code != clikit.ExitUsage {
			t.Fatalf("%v exit=%d, want ExitUsage; stdout=%q stderr=%q", notHelp, code, stdout.String(), stderr.String())
		}
		if stdout.Len() != 0 {
			t.Fatalf("%v unexpectedly printed help to stdout:\n%s", notHelp, stdout.String())
		}
	}
}

func TestDiscoveryConcurrentHelpZeroSharedTreeMutationRaceSafe(t *testing.T) {
	t.Parallel()

	var beforeCalls, runCalls atomic.Int32
	discover := func(_ context.Context, inv *clikit.Invocation, path []string) (clikit.DiscoveryResult, error) {
		switch inv.String("profile") {
		case "alpha":
			entries := []clikit.DiscoveredEntry{
				{Path: []string{"agent", "list"}, Group: "agent", Kind: "leaf", Summary: "Alpha list", Forms: []string{"memoh agent list"}},
			}
			return clikit.DiscoveryResult{State: clikit.DiscoveryStateOK, Entries: filterTestEntries(entries, path)}, nil
		case "beta":
			entries := []clikit.DiscoveredEntry{
				{Path: []string{"agent", "read"}, Group: "agent", Kind: "leaf", Summary: "Beta read", Forms: []string{"memoh agent read"}},
				{Path: []string{"github"}, Group: "mcp", Kind: "mcp_server", Summary: "Beta GitHub", Forms: []string{"memoh github <tool>"}},
			}
			return clikit.DiscoveryResult{State: clikit.DiscoveryStateOK, Entries: filterTestEntries(entries, path)}, nil
		case "unauth":
			return clikit.DiscoveryResult{State: clikit.DiscoveryStateUnauthenticated, Message: "sign in"}, nil
		default:
			return clikit.DiscoveryResult{State: clikit.DiscoveryStateOK}, nil
		}
	}

	app, _, _ := newDiscoverableTestApp(discover, &beforeCalls, &runCalls, nil, nil)
	app.Stdout = io.Discard
	app.Stderr = io.Discard
	beforeTree := snapshotCommandTree(app.Root)

	const workers = 32
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var args []string
			var wantErr bool
			switch idx % 6 {
			case 0:
				args = []string{"--profile", "alpha", "--help"}
			case 1:
				args = []string{"--profile", "beta", "agent", "--help"}
			case 2:
				args = []string{"--profile", "beta", "github", "--help"}
			case 3:
				args = []string{"--profile", "unauth", "help"}
			case 4:
				args = []string{"--profile", "unauth", "agent", "--help"}
				wantErr = true
			default:
				args = []string{"--profile", "alpha", "agent", "secret", "--describe"}
				wantErr = true
			}
			err := app.Execute(t.Context(), args)
			if wantErr && err == nil {
				errs <- fmt.Errorf("worker %d (%v): expected error, got nil", idx, args)
			} else if !wantErr && err != nil {
				errs <- fmt.Errorf("worker %d (%v): unexpected error: %w", idx, args, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatal(err)
	}
	if beforeCalls.Load() != 0 || runCalls.Load() != 0 {
		t.Fatalf("concurrent help executed Before=%d Run=%d", beforeCalls.Load(), runCalls.Load())
	}
	afterTree := snapshotCommandTree(app.Root)
	if !equalTreeSnapshot(beforeTree, afterTree) {
		t.Fatalf("shared Command tree was mutated:\nbefore=%+v\nafter=%+v", beforeTree, afterTree)
	}
}

func TestDiscoveryStructuredErrorPassthroughAndStrictBareGroup(t *testing.T) {
	t.Parallel()

	// Structured ConfigError returned by Discover preserves ExitConfig on explicit remote help.
	cfgErr := clikit.ConfigWithHint("no saved credentials", "run memoh auth login")
	appCfg, _, stderrCfg := newDiscoverableTestApp(
		func(context.Context, *clikit.Invocation, []string) (clikit.DiscoveryResult, error) {
			return clikit.DiscoveryResult{State: clikit.DiscoveryStateUnauthenticated}, cfgErr
		},
		nil, nil, nil, nil,
	)
	if code := appCfg.Run(t.Context(), []string{"agent", "--help", "--json"}); code != clikit.ExitConfig {
		t.Fatalf("structured ConfigError exit=%d, want %d; stderr=%s", code, clikit.ExitConfig, stderrCfg.String())
	}
	if !strings.Contains(stderrCfg.String(), "run memoh auth login") {
		t.Fatalf("expected ConfigError hint preserved in stderr:\n%s", stderrCfg.String())
	}

	// Plain non-structured error with DiscoveryStateOffline maps cleanly to ExitUnavailable.
	appOffline, _, _ := newDiscoverableTestApp(
		func(context.Context, *clikit.Invocation, []string) (clikit.DiscoveryResult, error) {
			return clikit.DiscoveryResult{State: clikit.DiscoveryStateOffline}, errors.New("connection refused")
		},
		nil, nil, nil, nil,
	)
	if code := appOffline.Run(t.Context(), []string{"agent", "--help"}); code != clikit.ExitUnavailable {
		t.Fatalf("plain offline error exit=%d, want %d", code, clikit.ExitUnavailable)
	}

	// Strict mode bare remote group writes discovered help to stdout and exits 0 without leaking secret.
	allEntries := standardAuthorizedEntries()
	appStrict, stdoutStrict, stderrStrict := newDiscoverableTestApp(
		func(_ context.Context, _ *clikit.Invocation, path []string) (clikit.DiscoveryResult, error) {
			return clikit.DiscoveryResult{State: clikit.DiscoveryStateOK, Entries: filterTestEntries(allEntries, path)}, nil
		},
		nil, nil, nil, nil,
	)
	appStrict.Strict = true
	if code := appStrict.Run(t.Context(), []string{"agent"}); code != clikit.ExitOK {
		t.Fatalf("strict bare agent exit=%d stderr=%s", code, stderrStrict.String())
	}
	if !strings.Contains(stdoutStrict.String(), "memoh agent read") || strings.Contains(stdoutStrict.String(), "secret") {
		t.Fatalf("unexpected strict bare agent stdout:\n%s", stdoutStrict.String())
	}
}

func TestInvocationGlobalFlagArgsAndExecuteHelpPreservesContext(t *testing.T) {
	t.Parallel()

	var seenServer, seenProfile, seenTeam, seenToken, seenOutput string
	var seenJSON, seenCompact, seenNoInput bool
	var seenPath []string

	app := clikit.NewApp("memoh", "Test CLI")
	app.GlobalFlags = []clikit.FlagSpec{
		{Name: "server", Type: clikit.FlagString},
		{Name: "profile", Type: clikit.FlagString},
		{Name: "team", Type: clikit.FlagString},
		{Name: "token", Type: clikit.FlagString},
	}
	app.Discover = func(_ context.Context, inv *clikit.Invocation, path []string) (clikit.DiscoveryResult, error) {
		seenServer = inv.String("server")
		seenProfile = inv.String("profile")
		seenTeam = inv.String("team")
		seenToken = inv.String("token")
		seenOutput = inv.String("output")
		seenJSON = inv.Bool("json")
		seenCompact = inv.Bool("compact")
		seenNoInput = inv.Bool("no-input")
		seenPath = slices.Clone(path)
		return clikit.DiscoveryResult{
			State: clikit.DiscoveryStateOK,
			Entries: []clikit.DiscoveredEntry{{
				Path:    []string{"agent", "read"},
				Group:   "agent",
				Kind:    "leaf",
				Summary: "Read agent history",
				Forms:   []string{"memoh agent read --agent ID"},
			}},
		}, nil
	}
	agentCmd := &clikit.Command{Name: "agent", Short: "Agent commands"}
	agentCmd.Add(&clikit.Command{Name: "read", Short: "Read", Run: func(context.Context, *clikit.Invocation) error { return nil }})
	toolCmd := &clikit.Command{Name: "tool", Short: "Tool commands"}
	toolCmd.Add(&clikit.Command{
		Name: "help",
		Args: []clikit.ArgSpec{{Name: "path", Variadic: true}},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return inv.ExecuteHelp(ctx, inv.Args)
		},
	})
	app.Root.Add(agentCmd, toolCmd)
	var stdout, stderr bytes.Buffer
	app.Stdout, app.Stderr = &stdout, &stderr
	app.Getenv = func(string) string { return "" }

	code := app.Run(t.Context(), []string{
		"--server", "https://api.example.test",
		"--profile", "admin",
		"--team", "tnt_123",
		"--token", "mc_pat_tok",
		"--output", "json",
		"--json",
		"--compact",
		"--no-input",
		"tool", "help", "agent", "read",
	})
	if code != clikit.ExitOK {
		t.Fatalf("ExecuteHelp exit=%d stderr=%s", code, stderr.String())
	}
	if seenServer != "https://api.example.test" || seenProfile != "admin" || seenTeam != "tnt_123" || seenToken != "mc_pat_tok" ||
		seenOutput != "json" || !seenJSON || !seenCompact || !seenNoInput || !slices.Equal(seenPath, []string{"agent", "read"}) {
		t.Fatalf("ExecuteHelp dropped context: server=%q profile=%q team=%q token=%q output=%q json=%t compact=%t noInput=%t path=%v",
			seenServer, seenProfile, seenTeam, seenToken, seenOutput, seenJSON, seenCompact, seenNoInput, seenPath)
	}
}

func filterTestEntries(entries []clikit.DiscoveredEntry, path []string) []clikit.DiscoveredEntry {
	var out []clikit.DiscoveredEntry
	for _, e := range entries {
		if len(e.Path) >= len(path) && slices.Equal(e.Path[:len(path)], path) {
			out = append(out, e)
		}
	}
	return out
}
