package daemon

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

func TestProcessEnvStripsDaemonConfigAndStateXDGVars(t *testing.T) {
	root := t.TempDir()
	xdgCfg := filepath.Join(root, "xdg-config")
	profilePath := filepath.Join(xdgCfg, "memoh", "config.json")
	stateDir := filepath.Join(root, "daemon-state")

	t.Setenv("XDG_CONFIG_HOME", xdgCfg)
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("UNRELATED_VAR", "keep-me")

	env, _, _, err := processEnv(upstream.SpawnSpec{TTY: true, Script: "env"}, root, profilePath, stateDir)
	if err != nil {
		t.Fatalf("processEnv: %v", err)
	}
	for _, entry := range env {
		if strings.HasPrefix(entry, "XDG_CONFIG_HOME=") {
			t.Fatalf("daemon XDG_CONFIG_HOME leaked into PTY env: %s", entry)
		}
		if strings.HasPrefix(entry, "XDG_STATE_HOME=") {
			t.Fatalf("daemon XDG_STATE_HOME leaked into PTY env: %s", entry)
		}
	}
	if !slices.Contains(env, "UNRELATED_VAR=keep-me") {
		t.Fatalf("expected unrelated env var preserved, got %v", env)
	}
	// Explicit script override of XDG_CONFIG_HOME is still allowed in overrides.
	_, overrides, _, err := processEnv(upstream.SpawnSpec{
		Script: "env",
		Env:    []string{"XDG_CONFIG_HOME=/custom/user"},
	}, root, profilePath, stateDir)
	if err != nil || !slices.Contains(overrides, "XDG_CONFIG_HOME=/custom/user") {
		t.Fatalf("explicit XDG_CONFIG_HOME override failed: %v, %v", overrides, err)
	}
}
