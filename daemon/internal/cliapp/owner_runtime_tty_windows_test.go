//go:build windows

package cliapp

import (
	"bytes"
	"os"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/cli/memohcli"
)

func runCLIWithInteractiveTTY(t *testing.T, input string, args []string, opts ...memohcli.Option) (int, string, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	origStdin := os.Stdin
	os.Stdin = r
	defer func() {
		os.Stdin = origStdin
		_ = r.Close()
		_ = w.Close()
	}()
	if input != "" {
		if _, writeErr := w.WriteString(input); writeErr != nil {
			t.Fatalf("write pipe input: %v", writeErr)
		}
	}
	_ = w.Close()
	var out, diag bytes.Buffer
	fullArgs := slices.Concat([]string{"--no-input=false"}, args)
	code := Run(fullArgs, &out, &diag, opts...)
	return code, out.String(), diag.String()
}
