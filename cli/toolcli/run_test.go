package toolcli_test

import (
	"context"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/cli/toolcli"
)

func testCaller(origin, agentSessionID string) toolcli.Caller {
	return toolcli.Caller{
		TenantID: uuid.NewV7(), WorkspaceID: uuid.NewV7(), ExecutionID: uuid.NewV7(),
		PrincipalID: uuid.NewV7(), MemberID: uuid.NewV7(),
		Origin: origin, AgentSessionID: agentSessionID,
	}
}

func TestToolListAndHelp(t *testing.T) {
	t.Parallel()
	callers := []toolcli.Caller{
		testCaller("session", ""),
		testCaller("pat", ""),
		testCaller("tenant_api_key", ""),
		testCaller("agent", "asess_01jqq5keq0f00b72qj1z9ar44e"),
	}
	run := func(input string, args ...string) string {
		t.Helper()
		var output string
		for i, caller := range callers {
			got := toolcli.Run(t.Context(), caller, args, []byte(input))
			if got.ExitCode != 0 || len(got.Stderr) != 0 || !strings.HasSuffix(string(got.Stdout), "\n") {
				t.Fatalf("%s %v: expected a successful newline-terminated response, got %+v", caller.Origin, args, got)
			}
			if i > 0 && string(got.Stdout) != output {
				t.Fatalf("%v: shared output changed with the caller", args)
			}
			output = string(got.Stdout)
		}
		return output
	}
	if got := run("", "list"); got != "help\nlist\n" {
		t.Fatalf("plain list: %q", got)
	}
	if got := run("", "list", "--json"); got != "[\"help\",\"list\"]\n" {
		t.Fatalf("JSON list: %q", got)
	}
	overview := run("", "--help")
	if overview != run("", "help") || !strings.Contains(overview, "memoh tool list") || !strings.Contains(overview, "memoh tool help") {
		t.Fatalf("incomplete help: %q", overview)
	}
	for _, name := range []string{"list", "help"} {
		want := run("", "help", name)
		if !strings.Contains(want, "memoh tool "+name) {
			t.Fatalf("missing usage for %s", name)
		}
		for _, ending := range []string{"", "\n", "\r\n"} {
			if got := run(name+ending, "help", "--stdin"); got != want {
				t.Fatalf("stdin changed help for %s", name)
			}
		}
	}
}

func TestToolRequiresVerifiedCaller(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*toolcli.Caller){
		"no caller":      func(c *toolcli.Caller) { *c = toolcli.Caller{} },
		"no tenant":      func(c *toolcli.Caller) { c.TenantID = uuid.Nil() },
		"no workspace":   func(c *toolcli.Caller) { c.WorkspaceID = uuid.Nil() },
		"no execution":   func(c *toolcli.Caller) { c.ExecutionID = uuid.Nil() },
		"no principal":   func(c *toolcli.Caller) { c.PrincipalID = uuid.Nil() },
		"no member":      func(c *toolcli.Caller) { c.MemberID = uuid.Nil() },
		"no origin":      func(c *toolcli.Caller) { c.Origin = "" },
		"unknown origin": func(c *toolcli.Caller) { c.Origin = "private-input" },
		"no session":     func(c *toolcli.Caller) { c.Origin = "agent" },
		"blank session":  func(c *toolcli.Caller) { c.Origin, c.AgentSessionID = "agent", " \t" },
		"mixed origins":  func(c *toolcli.Caller) { c.AgentSessionID = "private-input" },
	} {
		caller := testCaller("session", "")
		change(&caller)
		for _, args := range [][]string{{"list"}, {"--help"}, {"list", "--principal=private-input"}} {
			got := toolcli.Run(t.Context(), caller, args, nil)
			if got.ExitCode != 77 || len(got.Stdout) != 0 || string(got.Stderr) != "Tool access denied.\n" {
				t.Errorf("%s: expected only the access denial for %v, got status %d", name, args, got.ExitCode)
			}
		}
	}
}

func TestToolDiagnostics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		result toolcli.Result
		code   int
		stderr string
	}{
		{toolcli.UsageError(), 64, "Usage: memoh tool --help\n"},
		{toolcli.InputTooLarge(), 65, "Input too large.\n"},
		{toolcli.Unavailable(), 69, "Tool unavailable.\n"},
		{toolcli.Denied(), 77, "Tool access denied.\n"},
	} {
		if got := tc.result; got.ExitCode != tc.code || len(got.Stdout) != 0 || string(got.Stderr) != tc.stderr {
			t.Errorf("want exit %d and only stderr %q, got %+v", tc.code, tc.stderr, got)
		}
	}
}

func TestToolRejectsUntrustedInputWithoutEcho(t *testing.T) {
	t.Parallel()
	caller := testCaller("session", "")
	const marker = "private-input"
	check := func(got toolcli.Result, code int) string {
		t.Helper()
		if got.ExitCode != code || len(got.Stdout) != 0 || len(got.Stderr) == 0 || len(got.Stderr) > 256 || strings.Contains(string(got.Stderr), marker) {
			t.Fatalf("expected only a redacted diagnostic and status %d, got status %d, stdout=%d stderr=%d", code, got.ExitCode, len(got.Stdout), len(got.Stderr))
		}
		return string(got.Stderr)
	}
	usage := check(toolcli.Run(t.Context(), caller, nil, nil), 64)
	if usage != string(toolcli.Run(t.Context(), caller, []string{"--help"}, nil).Stdout) {
		t.Fatal("invalid commands must show the full usage")
	}
	for _, args := range [][]string{
		{marker},
		{"whoami"},
		{"help", "credentials"},
		{"list", "--principal=" + marker},
		{"--tenant", marker, "list"},
		{"help", "--origin=agent"},
		{"help", marker},
		{"list", "--json", marker},
		{"--help", marker},
		{"help", "--stdin", marker},
		{"--token", marker, "list"},
		{"list", "--url=" + marker},
		{"list", "--stdin"},
		{"list\x00"},
		{"list\xff"},
		{strings.Repeat(marker, 2048)},
		make([]string, 65),
	} {
		if got := check(toolcli.Run(t.Context(), caller, args, nil), 64); got != usage {
			t.Fatal("invalid arguments did not produce the same usage")
		}
	}
	for _, input := range []string{
		"", marker, "whoami", "--principal=" + marker, "list\nhelp\n", "list\n\n",
		"list\x00", "list\xff", "list; " + marker, "list --json", strings.Repeat(marker, 8192),
	} {
		check(toolcli.Run(t.Context(), caller, []string{"help", "--stdin"}, []byte(input)), 65)
	}
	check(toolcli.Run(t.Context(), caller, []string{"list"}, []byte(marker)), 65)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	check(toolcli.Run(ctx, caller, []string{"list"}, nil), 69)
	if got := toolcli.Run(t.Context(), caller, []string{"list"}, nil); got.ExitCode != 0 || len(got.Stderr) != 0 || string(got.Stdout) != "help\nlist\n" {
		t.Fatal("a rejected request affected the next command")
	}
}
