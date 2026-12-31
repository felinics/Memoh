//go:build linux || darwin

package cliapp

import (
	"bytes"
	"os"
	"testing"

	"github.com/creack/pty"

	"github.com/felinics/memoh/v2/cli/memohcli"
)

// runCLIWithInteractiveTTY attaches a real OS PTY slave to os.Stdin, feeds input
// via the master side, and invokes production cliapp.Run without --no-input=false.
func runCLIWithInteractiveTTY(t *testing.T, input string, args []string, opts ...memohcli.Option) (int, string, string) {
	t.Helper()
	// Clear CI/non-interactive environment variables so clikit evaluates the attached OS PTY.
	t.Setenv("CI", "")
	t.Setenv("MEMOH_NO_INPUT", "")
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open: %v", err)
	}
	origStdin := os.Stdin
	os.Stdin = tty
	defer func() {
		os.Stdin = origStdin
		_ = tty.Close()
		_ = ptmx.Close()
	}()
	if input != "" {
		if _, writeErr := ptmx.WriteString(input); writeErr != nil {
			t.Fatalf("write PTY input: %v", writeErr)
		}
	}
	var out, diag bytes.Buffer
	code := Run(args, &out, &diag, opts...)
	return code, out.String(), diag.String()
}
