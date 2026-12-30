package workspace

import (
	"bytes"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/connectcommand"
)

func TestPrintInteractiveConnectSeparatesCommandAndCode(t *testing.T) {
	t.Parallel()

	cmd, err := connectcommand.FormatPOSIX("https://example.com", "/work/repo", false)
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
		"Expires at: " + expires + "\n" +
		"Do not share the code or paste it into a command.\n"
	if out != want {
		t.Fatalf("interactive output = %q, want %q", out, want)
	}
	for line := range strings.Lines(out) {
		if strings.Contains(line, "npm install") && strings.Contains(line, code) {
			t.Fatalf("command and code must never share a line: %q", line)
		}
	}
}
