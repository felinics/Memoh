package agentcli

import (
	"slices"
	"testing"
)

func TestParseACPCommands(t *testing.T) {
	t.Parallel()
	provID := "llmp_01h455vb4pex5vsknk084sn02s"
	wsID := "wks_01h455vb4pex5vsknk084sn02s"

	req, err := Parse(t.Context(), []string{"acp", "client", "list", "--enabled=true", "--limit", "10"})
	if err != nil || req.Path != "acp client list" || req.Enabled == nil || !*req.Enabled || req.Limit != 10 {
		t.Fatalf("acp client list = (%+v, %v)", req, err)
	}
	req, err = Parse(t.Context(), []string{"acp", "client", "add", "--name", "Claude ACP", "--env", wsID, "--command", "claude", "--arg", "--acp", "--arg", "--stdio", "--model", "claude-sonnet-4-5", "--probe"})
	if err != nil || req.Path != "acp client add" || req.Label != "Claude ACP" || req.Env != wsID || req.Command != "claude" || !slices.Equal(req.Args, []string{"--acp", "--stdio"}) || req.Model != "claude-sonnet-4-5" || !req.Probe || !req.HasSideEffects() {
		t.Fatalf("acp client add = (%+v, %v)", req, err)
	}
	if _, badErr := Parse(t.Context(), []string{"acp", "client", "add", "--name", "Bad", "--env", "not-a-workspace", "--command", "claude"}); badErr == nil {
		t.Fatal("expected invalid --env workspace ID to be rejected")
	}
	req, err = Parse(t.Context(), []string{"acp", "client", "probe", "--provider", provID, "--cwd", "subdir"})
	if err != nil || req.Path != "acp client probe" || req.Provider != provID || req.Cwd != "subdir" || !req.HasSideEffects() {
		t.Fatalf("acp client probe = (%+v, %v)", req, err)
	}
	req, err = Parse(t.Context(), []string{"acp", "client", "delete", "--provider", provID})
	if err != nil || req.Path != "acp client delete" || req.Provider != provID || !req.HasSideEffects() {
		t.Fatalf("acp client delete = (%+v, %v)", req, err)
	}
}

func TestParseEventAwaitCommands(t *testing.T) {
	t.Parallel()
	sessID := "asess_01h455vb4pex5vsknk084sn02s"
	evTerm := "terminal:exec_123:exited"
	evAsk := "ask:" + sessID + ":1:answered"
	evDone := "session:" + sessID + ":complete"

	req, err := Parse(t.Context(), []string{
		"event", "await",
		"--timeout", "30",
		"--event", evTerm,
		"--event", evAsk,
		"--event", evDone,
		"--message", "Waiting for background work",
	})
	if err != nil || req.Path != EventAwait || req.Timeout == nil || *req.Timeout != 30 ||
		!slices.Equal(req.Events, []string{evTerm, evAsk, evDone}) || req.Message != "Waiting for background work" {
		t.Fatalf("event await = (%+v, %v)", req, err)
	}

	timerOnly, err := Parse(t.Context(), []string{"event", "await", "--timeout", "5"})
	if err != nil || timerOnly.Path != EventAwait || timerOnly.Timeout == nil || *timerOnly.Timeout != 5 || len(timerOnly.Events) != 0 {
		t.Fatalf("timer-only event await = (%+v, %v)", timerOnly, err)
	}

	for _, bad := range [][]string{
		{"event", "await"},
		{"event", "await", "--timeout", "0"},
		{"event", "await", "--timeout", "-1"},
		{"event", "await", "--timeout", "10", "--event", "not:valid"},
		{"event", "await", "--timeout", "10", "--event", "ask:" + sessID + ":0:answered"},
		{"event", "await", "--timeout", "10", "--message", "line1\nline2"},
	} {
		if _, badErr := Parse(t.Context(), bad); badErr == nil {
			t.Errorf("expected invalid event await args %q to be rejected", bad)
		}
	}
}
