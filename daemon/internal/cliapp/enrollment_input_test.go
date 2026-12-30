package cliapp

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
)

func TestReadEnrollmentInputTTYHiddenNoFallback(t *testing.T) {
	prevTerm, prevRead := isTerminalFunc, readPasswordFunc
	t.Cleanup(func() {
		isTerminalFunc = prevTerm
		readPasswordFunc = prevRead
	})
	isTerminalFunc = func(int) bool { return true }

	t.Run("reads hidden input without trimming", func(t *testing.T) {
		var stderr bytes.Buffer
		readPasswordFunc = func(int) ([]byte, error) { return []byte(" mc_enr_test_val"), nil }
		got, err := readEnrollmentInput(os.Stdin, &stderr)
		if err != nil || got != " mc_enr_test_val" {
			t.Fatalf("got (%q, %v), want exact untrimmed input", got, err)
		}
		if !strings.Contains(stderr.String(), "input hidden") {
			t.Fatalf("expected hidden-input prompt on stderr, got %q", stderr.String())
		}
	})

	t.Run("rejects failed echo suppression without visible fallback", func(t *testing.T) {
		var stderr bytes.Buffer
		readPasswordFunc = func(int) ([]byte, error) { return nil, errors.New("not a tty") }
		got, err := readEnrollmentInput(os.Stdin, &stderr)
		if err == nil || got != "" || clikit.ExitCode(err) != clikit.ExitConfig {
			t.Fatalf("expected config error without fallback, got (%q, %v)", got, err)
		}
	})

	t.Run("rejects empty and oversized hidden input without echoing value", func(t *testing.T) {
		for _, input := range [][]byte{{}, bytes.Repeat([]byte("a"), maxCredentialBytes+1)} {
			readPasswordFunc = func(int) ([]byte, error) { return append([]byte(nil), input...), nil }
			got, err := readEnrollmentInput(os.Stdin, &bytes.Buffer{})
			if err == nil || got != "" || strings.Contains(err.Error(), "aaa") {
				t.Fatalf("expected safe rejection for len=%d, got (%q, %v)", len(input), got, err)
			}
		}
	})
}

func TestReadEnrollmentInputRejectsRegularFileAndAllowsPipe(t *testing.T) {
	prevTerm := isTerminalFunc
	t.Cleanup(func() { isTerminalFunc = prevTerm })
	isTerminalFunc = func(int) bool { return false }

	file, err := os.CreateTemp(t.TempDir(), "code-file")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if _, readErr := readEnrollmentInput(file, &bytes.Buffer{}); readErr == nil || !strings.Contains(readErr.Error(), "pipe") {
		t.Fatalf("expected pipe error for regular file, got %v", readErr)
	}

	got, err := readEnrollmentInput(credentialPipe(t, "mc_enr_pipe_val\n"), &bytes.Buffer{})
	if err != nil || got != "mc_enr_pipe_val" {
		t.Fatalf("pipe input got (%q, %v), want mc_enr_pipe_val", got, err)
	}
}
