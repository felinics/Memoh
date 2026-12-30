package agent

import (
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

func TestRevertRejectsUntilExclusiveBelowTwoBeforeRPC(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"0", "1", "-1"} {
		app := clikit.NewApp("memoh", "")
		app.DisableDefaultGlobalFlags = true
		app.Root.Add(NewCommand(&runtime.Runtime{}))
		err := app.Execute(t.Context(), []string{
			"agent", "revert",
			"--agent", "018f8d35-2e33-72ce-a8e9-1a1a8f217046",
			"--until-exclusive", raw,
			"--resume", "false",
		})
		if err == nil {
			t.Fatalf("expected error for --until-exclusive=%s", raw)
		}
		if !strings.Contains(err.Error(), "--until-exclusive must be >= 2") {
			t.Fatalf("unexpected error for --until-exclusive=%s: %v", raw, err)
		}
	}
}
