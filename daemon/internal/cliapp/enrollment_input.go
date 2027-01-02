package cliapp

import (
	"context"
	"fmt"
	"io"
	"os"

	"golang.org/x/term"

	"github.com/felinics/memoh/v2/cli/clikit"
)

const enrollmentPrompt = "Paste your one-time connection code (input hidden): "

var (
	isTerminalFunc   = term.IsTerminal
	readPasswordFunc = term.ReadPassword
)

// readEnrollmentInput reads a one-time enrollment code without echo from a real
// terminal, or from a single-shot pipe. Regular files, /dev/null, and other
// stdin types are rejected without prompting or visible fallback.
func readEnrollmentInput(stdin *os.File, stderr io.Writer) (string, error) {
	return readEnrollmentInputContext(context.Background(), stdin, stderr)
}

func readEnrollmentInputContext(ctx context.Context, stdin *os.File, stderr io.Writer) (string, error) {
	if stdin == nil {
		return "", clikit.ConfigWithHint("standard input is unavailable; the code was not used", setupHint)
	}
	fd := int(stdin.Fd())
	if isTerminalFunc(fd) {
		return readHiddenEnrollment(fd, stderr)
	}
	return readTokenPipeContext(ctx, stdin)
}

func readHiddenEnrollment(fd int, stderr io.Writer) (string, error) {
	if stderr != nil {
		_, _ = fmt.Fprint(stderr, enrollmentPrompt)
	}
	raw, err := readPasswordFunc(fd)
	if stderr != nil {
		_, _ = fmt.Fprintln(stderr)
	}
	defer clear(raw)
	if err != nil {
		return "", clikit.ConfigWithHint("cannot read connection code without echo", setupHint)
	}
	if len(raw) == 0 {
		return "", clikit.ConfigWithHint("connection code is empty", setupHint)
	}
	if len(raw) > maxCredentialBytes {
		return "", clikit.ConfigWithHint("connection code is too long", setupHint)
	}
	// Do not trim whitespace before structured token validation.
	return string(raw), nil
}
