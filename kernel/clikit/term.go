package clikit

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// IsTerminal reports whether v is an *os.File attached to a character device.
func IsTerminal(v any) bool {
	f, ok := v.(*os.File)
	if !ok || f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// ColorEnabled reports whether ANSI emphasis should be written to w: w must be a terminal,
// NO_COLOR must be unset, and TERM must not be "dumb".
func ColorEnabled(w io.Writer, getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	if getenv("NO_COLOR") != "" || getenv("TERM") == "dumb" {
		return false
	}
	return IsTerminal(w)
}

// Prompt writes label to w and reads one trimmed line from r.
func Prompt(r io.Reader, w io.Writer, label string) (string, error) {
	if _, err := fmt.Fprint(w, label); err != nil {
		return "", err
	}
	line, err := readLine(r)
	if err != nil && (!errors.Is(err, io.EOF) || line == "") {
		if errors.Is(err, io.EOF) {
			return "", Usagef("no input provided for %q", strings.TrimSpace(label))
		}
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// readLine reads up to and excluding a newline one byte at a time so that consecutive prompts
// sharing an unbuffered reader never lose input.
func readLine(r io.Reader) (string, error) {
	if br, ok := r.(*bufio.Reader); ok {
		return br.ReadString('\n')
	}
	var b strings.Builder
	buf := make([]byte, 1)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if buf[0] == '\n' {
				return b.String(), nil
			}
			b.WriteByte(buf[0])
		}
		if err != nil {
			return b.String(), err
		}
	}
}

// PromptSecret reads a line without terminal echo when r is a terminal (using stty), falling
// back to a visible prompt otherwise.
func PromptSecret(ctx context.Context, r io.Reader, w io.Writer, label string) (string, error) {
	f, isFile := r.(*os.File)
	if !isFile || !IsTerminal(f) {
		return Prompt(r, w, label)
	}
	if err := stty(ctx, f, "-echo"); err != nil {
		return Prompt(r, w, label)
	}
	defer func() {
		_ = stty(context.WithoutCancel(ctx), f, "echo")
		_, _ = fmt.Fprintln(w)
	}()
	return Prompt(r, w, label)
}

func stty(ctx context.Context, tty *os.File, mode string) error {
	cmd := exec.CommandContext(ctx, "stty", mode) //nolint:gosec // G204: fixed stty binary with a constant mode argument.
	cmd.Stdin = tty
	return cmd.Run()
}
