package proc

import (
	"runtime"
	"slices"
	"testing"
)

func TestDiscoverAndResolveInterpreters(t *testing.T) {
	t.Parallel()
	names := DiscoverInterpreterNames()
	if len(names) == 0 {
		t.Fatal("expected at least one auto-detected interpreter on host")
	}
	if runtime.GOOS != "windows" && !slices.Contains(names, "sh") {
		t.Fatalf("expected sh in POSIX interpreters, got %v", names)
	}
	if _, err := ResolveInterpreter("nonexistent-shell-xyz"); err == nil {
		t.Fatal("expected error for unknown interpreter")
	}
	// Verify default shell selection prefers $SHELL when detected.
	found := discoverInterpretersFor("linux", func(k string) string {
		if k == "SHELL" {
			return "/usr/bin/zsh"
		}
		return ""
	}, func(bin string) (string, error) {
		switch bin {
		case "bash":
			return "/bin/bash", nil
		case "zsh":
			return "/usr/bin/zsh", nil
		case "python3":
			return "/usr/bin/python3", nil
		case "node":
			return "/usr/bin/node", nil
		default:
			return "", errEmptyCommand
		}
	})
	if len(found) < 4 || found[0].Name != "zsh" {
		t.Fatalf("expected zsh first from $SHELL, got %+v", found)
	}
	spec, err := resolveInterpreterWith("python3", "linux", found)
	if err != nil || spec.Name != "python" || !slices.Equal(spec.Args, []string{"-c"}) {
		t.Fatalf("python3 alias resolution failed: %+v, %v", spec, err)
	}
	nodeSpec, err := resolveInterpreterWith("node", "linux", found)
	if err != nil || nodeSpec.Name != "node" || !slices.Equal(nodeSpec.Args, []string{"-e"}) {
		t.Fatalf("node resolution failed: %+v, %v", nodeSpec, err)
	}
}
