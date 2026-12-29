package script

import (
	"context"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

func TestScriptCommandHelpAndWorkspaceFlagAlias(t *testing.T) {
	t.Parallel()
	cmd := NewCommand(&runtime.Runtime{})
	for _, subName := range []string{"spawn", "read", "write"} {
		sub := cmd.Find(subName)
		if sub == nil {
			t.Fatalf("missing subcommand %q", subName)
		}
		var hasEnv, hasWorkspace bool
		for _, f := range sub.Flags {
			if strings.Contains(f.Description, "wrk_") {
				t.Fatalf("subcommand %q flag %q still documents legacy wrk_ prefix: %q", subName, f.Name, f.Description)
			}
			switch f.Name {
			case flagEnv:
				hasEnv = true
				if !strings.Contains(f.Description, "wks_") {
					t.Fatalf("subcommand %q --env description missing wks_ prefix: %q", subName, f.Description)
				}
			case flagWorkspace:
				hasWorkspace = true
			}
		}
		if !hasEnv || !hasWorkspace {
			t.Fatalf("subcommand %q missing env/workspace flags: hasEnv=%t hasWorkspace=%t", subName, hasEnv, hasWorkspace)
		}
	}

	runResolve := func(args ...string) (string, error) {
		var got string
		app := clikit.NewApp("memoh", "")
		app.DisableDefaultGlobalFlags = true
		app.Root.Add(&clikit.Command{
			Name: "check",
			Flags: []clikit.FlagSpec{
				{Name: flagEnv, Type: clikit.FlagString},
				{Name: flagWorkspace, Type: clikit.FlagString},
			},
			Run: func(_ context.Context, inv *clikit.Invocation) error {
				var err error
				got, err = resolveWorkspaceFlag(inv)
				return err
			},
		})
		err := app.Execute(t.Context(), append([]string{"check"}, args...))
		return got, err
	}

	if id, err := runResolve("--env", "wks_01abc"); err != nil || id != "wks_01abc" {
		t.Fatalf("--env failed: got=(%q, %v)", id, err)
	}
	if id, err := runResolve("--workspace", "wks_01xyz"); err != nil || id != "wks_01xyz" {
		t.Fatalf("--workspace alias failed: got=(%q, %v)", id, err)
	}
	if _, err := runResolve(); err == nil {
		t.Fatal("expected error when neither --env nor --workspace is provided")
	}
	if _, err := runResolve("--env", "wks_01a", "--workspace", "wks_01b"); err == nil {
		t.Fatal("expected error when both --env and --workspace are provided")
	}
}
