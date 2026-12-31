//go:build linux || darwin

package cliapp

import (
	"bytes"
	"os"
	"path/filepath"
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
	diagPath := filepath.Join(t.TempDir(), "tty-stderr.log")
	diagFile, err := os.OpenFile(diagPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("open private stderr file: %v", err)
	}
	if chmodErr := diagFile.Chmod(0o600); chmodErr != nil {
		_ = diagFile.Close()
		t.Fatalf("chmod private stderr file: %v", chmodErr)
	}
	code := Run(args, &out, diagFile, opts...)
	_ = diagFile.Close()
	if raw, readErr := os.ReadFile(diagPath); readErr == nil {
		diag.Write(raw)
	}
	return code, out.String(), diag.String()
}
