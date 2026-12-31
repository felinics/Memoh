package workspace

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/connectcommand"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

func TestWorkspacePrimaryAndEnvironmentAliasParity(t *testing.T) {
	t.Parallel()
	cmd := NewCommand(&runtime.Runtime{})
	if cmd.Name != "workspace" {
		t.Fatalf("primary command name = %q, want workspace", cmd.Name)
	}
	if !slices.Contains(cmd.Aliases, "environment") {
		t.Fatalf("missing backward-compatible environment alias: %v", cmd.Aliases)
	}
	rm := cmd.Find("remove")
	del := cmd.Find("delete")
	if rm == nil || del == nil || rm != del {
		t.Fatalf("expected remove/delete alias parity, got remove=%v delete=%v", rm, del)
	}
}

func TestPrintInteractiveConnectSeparatesCommandAndCode(t *testing.T) {
	t.Parallel()

	target := clientdist.InstallTarget{
		BaseURL:          "https://releases.example.test/cli",
		Version:          "2.3.4",
		POSIXScriptSHA:   strings.Repeat("a", 64),
		WindowsScriptSHA: strings.Repeat("b", 64),
	}
	cmd, err := connectcommand.FormatPOSIX(target, "https://example.com", "/work/repo", false)
	if err != nil {
		t.Fatal(err)
	}
	const code = "mc_enr_live_fake_code"
	const expires = "2026-12-30T10:15:00Z"

	var buf bytes.Buffer
	if err := printInteractiveConnect(&buf, cmd, code, expires); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	want := "Run this command on the target machine:\n\n" +
		cmd + "\n\n" +
		"When prompted, paste this one-time connection code:\n\n" +
		code + "\n\n" +
		"After registration, sign in on the target machine and approve native session binding to bring the workspace online.\n" +
		"Expires at: " + expires + "\n" +
		"Do not share the code or paste it into a command.\n"
	if out != want {
		t.Fatalf("interactive output = %q, want %q", out, want)
	}
	if strings.Contains(cmd, "npm") || strings.Contains(cmd, "@felinics/memoh") {
		t.Fatalf("command must not use npm: %q", cmd)
	}
	for line := range strings.Lines(out) {
		if strings.Contains(line, "install.sh") && strings.Contains(line, code) {
			t.Fatalf("command and code must never share a line: %q", line)
		}
	}
}
