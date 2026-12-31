package toolcli_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/cli/agentcli"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/cli/toolcli"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func testCaller(origin, agentSessionID string) toolcli.Caller {
	return toolcli.Caller{
		TenantID: uuid.NewV7(), WorkspaceID: uuid.NewV7(), ExecutionID: uuid.NewV7(),
		PrincipalID: uuid.NewV7(), MemberID: uuid.NewV7(),
		Origin: origin, AgentSessionID: agentSessionID,
	}
}

func TestManagedSQLFileAndDiagnostic(t *testing.T) {
	t.Parallel()
	caller := agentCaller()
	invoke := func(_ context.Context, req op.ManagedRequest) ([]byte, error) {
		if req.Path != agentcli.SessionSQL || req.Query != "DELETE FROM sessions" || req.Schema {
			t.Fatal("invalid file forwarding")
		}
		return []byte(`{"error":{"code":"DENIED"}}`), nil
	}
	args := []string{"session", "sql", "--file", "-"}
	stdin := []byte("DELETE FROM sessions")
	if r := toolcli.RunManaged(t.Context(), caller, args, stdin, nil, agentcli.Access{}, invoke); r.ExitCode != 77 {
		t.Fatal("session permission required")
	}
	r := toolcli.RunManaged(t.Context(), caller, args, stdin, nil, agentcli.Access{Session: true}, invoke)
	if r.ExitCode != 1 || !strings.Contains(string(r.Stdout), "DENIED") {
		t.Fatalf("lost SQL diagnostic: %+v", r)
	}

	agentArgs := []string{"agent", "sql", "--file", "-"}
	if denied := toolcli.RunManaged(t.Context(), caller, agentArgs, stdin, nil, agentcli.Access{}, invoke); denied.ExitCode != 77 {
		t.Fatalf("agent sql must enforce session permission: %+v", denied)
	}
	agentRes := toolcli.RunManaged(t.Context(), caller, agentArgs, stdin, nil, agentcli.Access{Session: true}, invoke)
	if agentRes.ExitCode != 1 || !strings.Contains(string(agentRes.Stdout), "DENIED") {
		t.Fatalf("agent sql did not share session sql execution path: %+v", agentRes)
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

func TestManagedDiscoveryMatchesInvocationCapabilities(t *testing.T) {
	t.Parallel()
	caller := agentCaller()
	ask := func(context.Context, op.ManagedAskRequest) (op.ManagedAskResult, error) {
		t.Fatal("discovery dispatched a question")
		return op.ManagedAskResult{}, nil
	}
	invoke := func(context.Context, op.ManagedRequest) ([]byte, error) {
		t.Fatal("discovery or a denied command reached the operator")
		return nil, nil
	}
	all := agentcli.Access{Session: true, ProvidersRead: true, ProvidersWrite: true}
	for _, tc := range []struct {
		caller toolcli.Caller
		access agentcli.Access
		want   string
	}{
		{caller, all, `["acp","agent","ask","event","help","list","mcp","provider","schedule","session"]`},
		{caller, agentcli.Access{ProvidersRead: true}, `["acp","ask","help","list","provider"]`},
		{caller, agentcli.Access{}, `["ask","help","list"]`},
		{testCaller("pat", ""), all, `["help","list"]`},
		{testCaller("agent", caller.AgentSessionID), all, `["help","list"]`},
	} {
		run := func(args ...string) toolcli.Result {
			return toolcli.RunManaged(t.Context(), tc.caller, args, nil, ask, tc.access, invoke)
		}
		if got := run("list", "--json"); got.ExitCode != 0 || string(got.Stdout) != tc.want+"\n" {
			t.Fatal("directory did not match the current agent capabilities")
		}
		usage := string(run("--help").Stdout)
		if tc.caller == caller && usage != toolcli.ManagedUsage(true, tc.access) {
			t.Fatal("model projection and runtime help differ")
		}
		if tc.caller != caller && usage != toolcli.ManagedUsage(false) {
			t.Fatal("unbound caller received managed help")
		}
		if !strings.Contains(tc.want, `"agent"`) && run("agent", "status").ExitCode != 77 {
			t.Fatal("a hidden command was not denied")
		}
		if !strings.Contains(usage, "memoh provider test") && len(run("help", "provider", "test").Stdout) != 0 {
			t.Fatal("help exposed an unavailable command")
		}
	}
	if got := toolcli.RunManaged(t.Context(), caller, []string{"help"}, nil, ask, all, nil); string(got.Stdout) != toolcli.ManagedUsage(true) {
		t.Fatal("missing command port changed the legacy ask surface")
	}
}

func TestManagedDispatchRequiresOneCompleteReceipt(t *testing.T) {
	t.Parallel()
	caller := agentCaller()
	access := agentcli.Access{Session: true}
	id := uuid.NewV7().String()
	args := []string{"agent", "submit", "--message-id", id, "--message", "private-input"}
	unknown := apperr.New(apperr.KindDependency, op.CodeManagedAskOutcomeUnknown, "private-input")
	denied := apperr.New(apperr.KindPermissionDenied, "forbidden", "private-input")
	for _, tc := range []struct {
		data string
		err  error
		code int
	}{
		{`{"accepted":true}`, nil, 0},
		{`{"body":"private-input"}`, unknown, 69},
		{`{"body":"private-input"}`, denied, 77},
		{"", nil, 69},
		{"{}\n{}", nil, 69},
		{`{"data":"` + strings.Repeat("x", toolipc.MaxStream) + `"}`, nil, 69},
	} {
		calls := 0
		got := toolcli.RunManaged(t.Context(), caller, args, nil, nil, access, func(_ context.Context, r op.ManagedRequest) ([]byte, error) {
			calls++
			if r.Path != "agent submit" || r.Target != "" || r.MessageID != id || r.Message != "private-input" || r.Clock != nil {
				t.Fatal("wire arguments changed during parsing")
			}
			return []byte(tc.data), tc.err
		})
		if calls != 1 || got.ExitCode != tc.code || strings.Contains(string(got.Stderr), "private-input") {
			t.Fatal("command was replayed or the failure was not sanitized")
		}
		if tc.code == 69 && string(got.Stderr) != "Command outcome unknown.\n" {
			t.Fatal("an unconfirmed write was classified as unavailable")
		}
		if tc.code == 0 && string(got.Stdout) != tc.data+"\n" || tc.code != 0 && len(got.Stdout) != 0 {
			t.Fatal("invalid command receipt")
		}
	}
}

func TestProbeReceiptDistinguishesNegativeFromUnknown(t *testing.T) {
	t.Parallel()
	const id = "llmp_01jqq5keq0f00b72qj1z9ar44e"
	args := []string{"provider", "test", "--provider", id}
	for _, tc := range []struct {
		write bool
		body  string
		code  int
	}{
		{false, "", 77},
		{true, `{"provider_id":"` + id + `","ok":true}`, 0},
		{true, `{"provider_id":"` + id + `","ok":false}`, 1},
		{true, `{"provider_id":"` + id + `"}`, 69},
		{true, `{"provider_id":"` + id + `","ok":false,"detail":"private-input"}`, 69},
	} {
		calls := 0
		access := agentcli.Access{ProvidersRead: true, ProvidersWrite: tc.write}
		got := toolcli.RunManaged(t.Context(), agentCaller(), args, nil, nil, access, func(context.Context, op.ManagedRequest) ([]byte, error) {
			calls++
			return []byte(tc.body), nil
		})
		if got.ExitCode != tc.code || tc.write && calls != 1 || !tc.write && calls != 0 {
			t.Fatal("provider probe was unauthorized, repeated or misclassified")
		}
		if tc.code == 69 && string(got.Stderr) != "Command outcome unknown.\n" {
			t.Fatal("a missing probe receipt must not imply a negative probe")
		}
		if tc.code <= 1 && string(got.Stdout) != tc.body+"\n" || tc.code > 1 && len(got.Stdout) != 0 {
			t.Fatal("probe output was not an exact verified receipt")
		}
	}
	missingModel := toolcli.RunManaged(t.Context(), agentCaller(), args, nil, nil, agentcli.Access{ProvidersRead: true, ProvidersWrite: true},
		func(context.Context, op.ManagedRequest) ([]byte, error) {
			return nil, apperr.New(apperr.KindInvalidInput, "llmrequests.invalid_input", "model is required")
		})
	if missingModel.ExitCode != 65 || len(missingModel.Stdout) != 0 || string(missingModel.Stderr) != toolipc.ProviderModelRequired {
		t.Fatalf("provider test missing model diagnostic mismatch: %+v", missingModel)
	}
}

func TestManagedTimeoutRequiresAnEffectForUnknownOutcome(t *testing.T) {
	t.Parallel()
	id := uuid.NewV7().String()
	access := agentcli.Access{Session: true, ProvidersRead: true, ProvidersWrite: true}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"agent", "status", "--check-message-id", id}, "Tool unavailable.\n"},
		{[]string{"schedule", "list"}, "Tool unavailable.\n"},
		{[]string{"provider", "list"}, "Tool unavailable.\n"},
		{[]string{"agent", "stop", "--message-id", id}, "Command outcome unknown.\n"},
		{[]string{"schedule", "delete", id, "--message-id", id}, "Command outcome unknown.\n"},
		{[]string{"provider", "test", "--provider", "llmp_01jqq5keq0f00b72qj1z9ar44e"}, "Command outcome unknown.\n"},
	} {
		got := toolcli.RunManaged(t.Context(), agentCaller(), tc.args, nil, nil, access, func(context.Context, op.ManagedRequest) ([]byte, error) {
			return nil, context.DeadlineExceeded
		})
		if got.ExitCode != 69 || len(got.Stdout) != 0 || string(got.Stderr) != tc.want {
			t.Fatal("timeout did not preserve the command's effect classification")
		}
	}
}

func TestManagedReadForwardsPartBounds(t *testing.T) {
	t.Parallel()
	var seen op.ManagedRequest
	got := toolcli.RunManaged(
		t.Context(),
		agentCaller(),
		[]string{"agent", "read", "--from=5", "--from-part=2", "--to=8", "--to-part=4", "--revert-clock=1"},
		nil,
		nil,
		agentcli.Access{Session: true},
		func(_ context.Context, req op.ManagedRequest) ([]byte, error) {
			seen = req
			return []byte(`{"revert_clock":1,"head_commit_index":8,"items":[]}`), nil
		},
	)
	if got.ExitCode != 0 {
		t.Fatalf("expected exit 0, got %+v", got)
	}
	if seen.From == nil || *seen.From != 5 || seen.FromPart == nil || *seen.FromPart != 2 ||
		seen.To == nil || *seen.To != 8 || seen.ToPart == nil || *seen.ToPart != 4 ||
		seen.RevertClock == nil || *seen.RevertClock != 1 {
		t.Fatalf("part bounds not forwarded verbatim: %+v", seen)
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

func TestManagedHintsDoNotRestrictRegularShellCommands(t *testing.T) {
	t.Parallel()
	for _, canAsk := range []bool{false, true} {
		hint := toolcli.ManagedHint(canAsk)
		if !strings.Contains(hint, "memoh tool list") || !strings.Contains(hint, "memoh tool help") || !strings.Contains(hint, "also available") {
			t.Fatalf("ManagedHint(%t) missing managed CLI framing: %q", canAsk, hint)
		}
		if strings.Contains(hint, "memoh ask create") != canAsk {
			t.Fatalf("ManagedHint(%t) ask guidance mismatch: %q", canAsk, hint)
		}
		for _, forbidden := range []string{"Use only listed commands", "discover supported commands", "Only if ask is listed"} {
			if strings.Contains(hint, forbidden) {
				t.Fatalf("ManagedHint(%t) must not contain misleading phrase %q: %q", canAsk, forbidden, hint)
			}
		}
	}
	if !strings.Contains(toolcli.AskHint, "memoh ask create") || !strings.Contains(toolcli.AskHint, "memoh ask --help") || !strings.Contains(toolcli.AskHint, "memoh tool help ask") {
		t.Fatalf("AskHint missing expected ask guidance: %q", toolcli.AskHint)
	}
	if strings.Contains(toolcli.AskHint, "Only if memoh tool list") {
		t.Fatalf("AskHint must not include redundant conditional gating: %q", toolcli.AskHint)
	}
}

func TestManagedCommandPreservesIntent(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"agent config set --model=m", "agent compact"} {
		for flag, want := range map[string]*bool{"": nil, " --resume=true": new(true), " --resume=false": new(false)} {
			calls := 0
			invoke := func(_ context.Context, req op.ManagedRequest) ([]byte, error) {
				calls++
				if !reflect.DeepEqual(req.Resume, want) {
					t.Errorf("%s%s forwarded %v", command, flag, req.Resume)
				}
				return []byte(`{"status":"admitted"}`), nil
			}
			r := toolcli.RunManaged(t.Context(), agentCaller(), strings.Fields(command+flag), nil, nil, agentcli.Access{Session: true}, invoke)
			if r.ExitCode != 0 || calls != 1 {
				t.Errorf("%s%s: calls=%d, %+v", command, flag, calls, r)
			}
		}
	}
}

func TestManagedHelpUnifiedProjectionWithDynamicMCPAndAskLeaves(t *testing.T) {
	t.Parallel()
	caller := agentCaller()
	ask := func(context.Context, op.ManagedAskRequest) (op.ManagedAskResult, error) {
		t.Fatal("help discovery dispatched an ask call")
		return op.ManagedAskResult{}, nil
	}
	invoke := func(context.Context, op.ManagedRequest) ([]byte, error) {
		t.Fatal("help discovery dispatched a managed command")
		return nil, nil
	}
	access := agentcli.Access{Session: true, ProvidersRead: true}
	mcpServers := []string{"linear", "github", "script", "auth", "../bad", "github"}
	run := func(c toolcli.Caller, acc agentcli.Access, canAsk bool, args ...string) toolcli.Result {
		var askFn toolcli.AskFunc
		if canAsk {
			askFn = ask
		}
		return toolcli.RunManagedWithMCP(t.Context(), c, args, nil, askFn, acc, mcpServers, invoke)
	}

	listPlain := run(caller, access, true, "list")
	if listPlain.ExitCode != 0 || string(listPlain.Stdout) != "acp\nagent\nask\nevent\ngithub\nhelp\nlinear\nlist\nmcp\nprovider\nschedule\nsession\n" {
		t.Fatalf("plain list mismatch: %+v", listPlain)
	}
	listJSON := run(caller, access, true, "list", "--json")
	if listJSON.ExitCode != 0 || string(listJSON.Stdout) != `["acp","agent","ask","event","github","help","linear","list","mcp","provider","schedule","session"]`+"\n" {
		t.Fatalf("JSON list mismatch: %+v", listJSON)
	}

	rootHelp := run(caller, access, true, "--help")
	helpCmd := run(caller, access, true, "help")
	if rootHelp.ExitCode != 0 || string(rootHelp.Stdout) != string(helpCmd.Stdout) {
		t.Fatalf("root help mismatch: --help=%+v help=%+v", rootHelp, helpCmd)
	}
	text := string(rootHelp.Stdout)
	for _, want := range []string{
		"memoh tool list [--json]",
		"memoh ask create",
		"memoh session sql (--query SQL | --file PATH | --schema)",
		"memoh agent sql (--query SQL | --file PATH | --schema)",
		"memoh provider list",
		"Dynamic MCP servers: github, linear",
		"memoh tool github (--help | <tool>",
		"memoh tool linear (--help | <tool>",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("root help missing %q:\n%s", want, text)
		}
	}
	for _, forbidden := range []string{"memoh provider test", "memoh script", "memoh auth", "memoh daemon", "memoh environment", "../bad"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("root help must not include %q:\n%s", forbidden, text)
		}
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"help", "ask", "create"}, "Usage: memoh ask create "},
		{[]string{"help", "ask", "wait"}, "Usage: memoh ask wait <id>"},
		{[]string{"help", "ask", "get"}, "Usage: memoh ask get (<id> | <child>:<id>)"},
		{[]string{"help", "ask", "list"}, "Usage: memoh ask list [--agent <child>] [--after <id>]"},
		{[]string{"help", "ask", "answer"}, "Usage: memoh ask answer <child>:<id>"},
		{[]string{"help", "agent", "sql"}, "memoh agent sql (--query SQL | --file PATH | --schema)\n"},
		{[]string{"help", "session", "sql"}, "memoh session sql (--query SQL | --file PATH | --schema)\n"},
		{[]string{"help", "github"}, "Usage: memoh tool github --help [--scope user|tenant]"},
	} {
		got := run(caller, access, true, tc.args...)
		if got.ExitCode != 0 || !strings.Contains(string(got.Stdout), tc.want) {
			t.Fatalf("%v: got %+v, want %q", tc.args, got, tc.want)
		}
	}
	stdinMCP := toolcli.RunManagedWithMCP(t.Context(), caller, []string{"help", "--stdin"}, []byte("github\n"), ask, access, mcpServers, invoke)
	if stdinMCP.ExitCode != 0 || !strings.Contains(string(stdinMCP.Stdout), "Usage: memoh tool github --help") {
		t.Fatalf("help --stdin github failed: %+v", stdinMCP)
	}

	// Ask leaf help must be hidden without ask capability.
	if got := run(caller, access, false, "help", "ask", "create"); got.ExitCode != 64 || len(got.Stdout) != 0 {
		t.Fatalf("ask leaf help exposed without ask capability: %+v", got)
	}
	if got := run(caller, access, true, "help", "ask", "unknown"); got.ExitCode != 64 || len(got.Stdout) != 0 {
		t.Fatalf("unknown ask leaf accepted: %+v", got)
	}
	if got := run(caller, access, true, "help", "script"); got.ExitCode != 64 || len(got.Stdout) != 0 {
		t.Fatalf("reserved script name exposed in help: %+v", got)
	}

	// Non-agent origins and mismatched principals must strip business ports and MCP servers.
	for _, isolated := range []toolcli.Caller{
		testCaller("session", ""),
		testCaller("pat", ""),
		testCaller("tenant_api_key", ""),
		testCaller("agent", caller.AgentSessionID),
	} {
		if got := run(isolated, access, true, "list", "--json"); got.ExitCode != 0 || string(got.Stdout) != "[\"help\",\"list\"]\n" {
			t.Fatalf("non-agent or mismatched caller saw managed list: %+v", got)
		}
		if got := run(isolated, access, true, "--help"); got.ExitCode != 0 || string(got.Stdout) != toolcli.ManagedUsage(false) {
			t.Fatalf("non-agent or mismatched caller saw managed help: %+v", got)
		}
		if got := run(isolated, access, true, "help", "github"); got.ExitCode != 64 || len(got.Stdout) != 0 {
			t.Fatalf("non-agent or mismatched caller saw dynamic MCP help: %+v", got)
		}
		if got := run(isolated, access, true, "help", "ask", "create"); got.ExitCode != 64 || len(got.Stdout) != 0 {
			t.Fatalf("non-agent or mismatched caller saw ask leaf help: %+v", got)
		}
	}
}
