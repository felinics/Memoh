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
	req, err = Parse(t.Context(), []string{"acp", "client", "add", "--name", "Claude ACP", "--env", wsID, "--command", "claude", "--probe", "--cwd", "subdir"})
	if err != nil || !req.Probe || req.Cwd != "subdir" {
		t.Fatalf("acp client add --probe --cwd = (%+v, %v)", req, err)
	}
	if _, badCwdErr := Parse(t.Context(), []string{"acp", "client", "add", "--name", "Claude ACP", "--env", wsID, "--command", "claude", "--cwd", "subdir"}); badCwdErr == nil {
		t.Fatal("expected --cwd without --probe on acp client add to be rejected")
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
	req, err = Parse(t.Context(), []string{"acp", "envs"})
	if err != nil || req.Path != "acp envs" || req.HasSideEffects() {
		t.Fatalf("acp envs = (%+v, %v)", req, err)
	}
	req, err = Parse(t.Context(), []string{"acp", "client", "list", "--scope", "user"})
	if err != nil || req.Scope != "user" {
		t.Fatalf("acp client list --scope = (%+v, %v)", req, err)
	}
	req, err = Parse(t.Context(), []string{"acp", "client", "usage", "--provider", provID, "--cached"})
	if err != nil || req.Path != "acp client usage" || !req.Cached || req.HasSideEffects() {
		t.Fatalf("acp client usage --cached = (%+v, %v)", req, err)
	}
	req, err = Parse(t.Context(), []string{"acp", "client", "usage", "--provider", provID, "--max-age", "60"})
	if err != nil || req.MaxAgeSeconds == nil || *req.MaxAgeSeconds != 60 {
		t.Fatalf("acp client usage --max-age = (%+v, %v)", req, err)
	}
	if _, conflictErr := Parse(t.Context(), []string{"acp", "client", "usage", "--provider", provID, "--cached", "--max-age", "10"}); conflictErr == nil {
		t.Fatal("expected --cached and --max-age conflict to be rejected")
	}
	req, err = Parse(t.Context(), []string{"acp", "client", "transfer-scope", "--provider", provID, "--target-scope", "tenant"})
	if err != nil || req.Path != "acp client transfer-scope" || req.TargetScope != "tenant" || !req.HasSideEffects() {
		t.Fatalf("acp client transfer-scope = (%+v, %v)", req, err)
	}
	req, err = Parse(t.Context(), []string{"agent", "config", "set", "--resume=true", "--acp-client", provID, "--acp-config", "thought_level=high", "--replace-acp-config"})
	if err != nil || req.Provider != provID || req.ACPConfigOverrides["thought_level"] != "high" || !req.ReplaceACPConfigOverrides {
		t.Fatalf("agent config set --acp-client = (%+v, %v)", req, err)
	}
	if _, mixErr := Parse(t.Context(), []string{"agent", "config", "set", "--resume=false", "--provider", provID, "--acp-client", provID}); mixErr == nil {
		t.Fatal("expected mixing --provider and --acp-client to be rejected")
	}
}

func TestParseEventAwaitCommands(t *testing.T) {
	t.Parallel()
	sessID := "asess_01h455vb4pex5vsknk084sn02s"
	evTerm := "terminal:exec_123:exited"
	evAsk := "ask:" + sessID + ":1:answered"
	evDone := "session:" + sessID + ":complete"
	stop := "session:" + sessID + ":turn:123:0:5:stopped"
	unbounded, err := Parse(t.Context(), []string{"event", "await", "--event", stop})
	if err != nil || unbounded.Timeout != nil || !slices.Equal(unbounded.Events, []string{stop}) {
		t.Fatalf("unbounded turn wait = (%+v, %v)", unbounded, err)
	}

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
		{"event", "await", "--timeout", "0", "--event", stop},
		{"event", "await", "--event", "session:" + sessID + ":turn:123:0:05:stopped"},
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
