package memohcli_test

import (
	"testing"

	"github.com/felinics/memoh/v2/cli/memohcli"
)

func TestScriptCommandRegistersCustomScriptSubcommands(t *testing.T) {
	t.Parallel()
	app := memohcli.NewApp()
	scriptCmd := app.Root.Find("script")
	if scriptCmd == nil {
		t.Fatal("missing script command")
	}
	for _, sub := range []string{"spawn", "list", "add", "update", "remove", "refresh", "runs", "details", "read", "write", "kill"} {
		if scriptCmd.Find(sub) == nil {
			t.Errorf("script command missing subcommand %q", sub)
		}
	}
}
