//go:build linux || darwin

package cliapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/felinics/memoh/v2/cli/clikit"
)

const (
	confirmHelperEnv       = "MEMOH_CONFIRM_HELPER"
	confirmHelperModeEnv   = "MEMOH_CONFIRM_HELPER_MODE"
	confirmSyntheticSecret = "mc_enr_synthetic_sentinel_token"
)

type ptyHelperSpec struct {
	mode        string
	stdinData   string
	withCTTY    bool
	stdinIsTTY  bool
	ptyWrite    []byte
	closeMaster bool
}

type ptyHelperResult struct {
	exitCode    int
	stdout      string
	stderr      string
	ptyOut      string
	unreadStdin string
}

func TestConfirmationHelperProcess(t *testing.T) {
	if os.Getenv(confirmHelperEnv) != "1" {
		return
	}
	mode := os.Getenv(confirmHelperModeEnv)
	summary := replacementSummary{
		Kind:             existingKindRegistered,
		CurrentWorkspace: "ws_existing_01",
		CurrentServer:    "https://old.example.com",
		CurrentConnector: "https://old.example.com",
		CurrentWorkdir:   "/tmp/old-project",
		CurrentHosting:   "systemd (running)",
		NewScope:         "personal",
		NewServer:        "https://new.example.com",
		NewConnector:     "https://new.example.com",
		NewWorkdir:       "/tmp/new-project",
		NewHosting:       "systemd",
	}

	switch mode {
	case "confirm_only", "confirm_ignore_sighup":
		if mode == "confirm_ignore_sighup" {
			signal.Ignore(syscall.SIGHUP)
		}
		err := confirmReplacement(t.Context(), summary)
		emitHelperResult(err, "")
	case "confirm_then_read_pipe":
		err := confirmReplacement(t.Context(), summary)
		if err != nil {
			emitHelperResult(err, "")
		}
		token, readErr := readEnrollmentInput(os.Stdin, io.Discard)
		if readErr != nil {
			_, _ = fmt.Fprintf(os.Stdout, "RESULT=PIPE_READ_ERR:%v\n", readErr)
			os.Exit(12)
		}
		if token != confirmSyntheticSecret {
			_, _ = fmt.Fprintf(os.Stdout, "RESULT=PIPE_MISMATCH\n")
			os.Exit(13)
		}
		emitHelperResult(nil, "PIPE_MATCHED")
	case "confirm_then_read_same_tty":
		err := confirmReplacement(t.Context(), summary)
		if err != nil {
			emitHelperResult(err, "")
		}
		followup, readErr := readSingleLineFD(int(os.Stdin.Fd()))
		if readErr != nil {
			_, _ = fmt.Fprintf(os.Stdout, "RESULT=TTY_READ_ERR:%v\n", readErr)
			os.Exit(14)
		}
		if followup != "followup_line_intact" {
			_, _ = fmt.Fprintf(os.Stdout, "RESULT=TTY_MISMATCH:%q\n", followup)
			os.Exit(15)
		}
		emitHelperResult(nil, "TTY_FOLLOWUP_MATCHED")
	case "spawn_background_child":
		exe, err := os.Executable()
		if err != nil {
			os.Exit(16)
		}
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestConfirmationHelperProcess$") //nolint:gosec // G204: re-executes current test binary in background pgrp.
		cmd.Env = append(os.Environ(), confirmHelperEnv+"=1", confirmHelperModeEnv+"=confirm_only")
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if runErr := cmd.Run(); runErr != nil {
			if exitErr, ok := errors.AsType[*exec.ExitError](runErr); ok {
				os.Exit(exitErr.ExitCode())
			}
			os.Exit(17)
		}
		os.Exit(0)
	case "cancel_short_ctx":
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		err := confirmReplacement(ctx, summary)
		cancel()
		emitHelperResult(err, "")
	default:
		os.Exit(19)
	}
}

func emitHelperResult(err error, detail string) {
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(os.Stdout, "RESULT=ACCEPTED:%s\n", detail)
		os.Exit(0)
	case errors.Is(err, ErrReplacementDeclined):
		_, _ = fmt.Fprintf(os.Stdout, "RESULT=DECLINED:%s\n", err.Error())
		os.Exit(21)
	case clikit.ExitCode(err) == clikit.ExitConfig:
		_, _ = fmt.Fprintf(os.Stdout, "RESULT=NON_INTERACTIVE:%s\n", err.Error())
		os.Exit(22)
	default:
		_, _ = fmt.Fprintf(os.Stdout, "RESULT=OTHER:%v\n", err)
		os.Exit(23)
	}
}

func readSingleLineFD(fd int) (string, error) {
	var buf []byte
	var one [1]byte
	for {
		n, err := syscall.Read(fd, one[:])
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return "", err
		}
		if n == 0 {
			return string(buf), nil
		}
		if one[0] == '\n' {
			return strings.TrimSuffix(string(buf), "\r"), nil
		}
		buf = append(buf, one[0])
	}
}

func TestConfirmationPOSIXRealPTYAndSeparateStdinPipe(t *testing.T) {
	t.Run("declines leave separate stdin pipe unconsumed and leak zero secrets", func(t *testing.T) {
		cases := []struct {
			name        string
			mode        string
			ptyWrite    []byte
			closeMaster bool
		}{
			{
				name:     "decline_enter",
				mode:     "confirm_only",
				ptyWrite: []byte("\r"),
			},
			{
				name:     "decline_no",
				mode:     "confirm_only",
				ptyWrite: []byte("n\n"),
			},
			{
				name:     "decline_eof_partial_yes",
				mode:     "confirm_only",
				ptyWrite: []byte("yes\x04"),
			},
			{
				name:        "decline_hangup_partial_yes",
				mode:        "confirm_ignore_sighup",
				ptyWrite:    []byte("yes"),
				closeMaster: true,
			},
			{
				name:     "decline_ctrl_c",
				mode:     "confirm_only",
				ptyWrite: []byte{0x03},
			},
			{
				name:     "decline_overflow",
				mode:     "confirm_only",
				ptyWrite: []byte(strings.Repeat("y", 80) + "\n"),
			},
			{
				name:     "decline_overflow_cannot_backspace",
				mode:     "confirm_only",
				ptyWrite: []byte(strings.Repeat("a", maxConfirmationLineBytes+1) + "\x7f\x7fy\n"),
			},
			{
				name:     "decline_pasted_secret_no_echo",
				mode:     "confirm_only",
				ptyWrite: []byte(confirmSyntheticSecret + "\n"),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pipeContent := confirmSyntheticSecret + "\n"
				res := runPTYConfirmationHelper(t, ptyHelperSpec{
					mode:        tc.mode,
					stdinData:   pipeContent,
					withCTTY:    true,
					ptyWrite:    tc.ptyWrite,
					closeMaster: tc.closeMaster,
				})
				if res.exitCode != 21 || !strings.Contains(res.stdout, "RESULT=DECLINED:") {
					t.Fatalf("expected declined exit 21, got exit=%d stdout=%q stderr=%q pty=%q",
						res.exitCode, res.stdout, res.stderr, res.ptyOut)
				}
				if res.unreadStdin != pipeContent {
					t.Fatalf("stdin pipe was consumed or altered: got %q, want %q", res.unreadStdin, pipeContent)
				}
				assertNoSecretLeak(t, res.ptyOut, res.stdout, res.stderr)
			})
		}
	})

	t.Run("pipe_injected_yes_cannot_consent", func(t *testing.T) {
		res := runPTYConfirmationHelper(t, ptyHelperSpec{
			mode:      "confirm_only",
			stdinData: "yes\n",
			withCTTY:  true,
			ptyWrite:  []byte("n\n"),
		})
		if res.exitCode != 21 || !strings.Contains(res.stdout, "RESULT=DECLINED:") {
			t.Fatalf("pipe-injected yes must not approve confirmation: exit=%d stdout=%q stderr=%q",
				res.exitCode, res.stdout, res.stderr)
		}
		if res.unreadStdin != "yes\n" {
			t.Fatalf("expected stdin pipe untouched, got %q", res.unreadStdin)
		}
	})

	t.Run("accept_yes_then_read_pipe_token", func(t *testing.T) {
		res := runPTYConfirmationHelper(t, ptyHelperSpec{
			mode:      "confirm_then_read_pipe",
			stdinData: confirmSyntheticSecret + "\n",
			withCTTY:  true,
			ptyWrite:  []byte("yes\n"),
		})
		if res.exitCode != 0 || !strings.Contains(res.stdout, "RESULT=ACCEPTED:PIPE_MATCHED") {
			t.Fatalf("expected acceptance with intact pipe token: exit=%d stdout=%q stderr=%q pty=%q",
				res.exitCode, res.stdout, res.stderr, res.ptyOut)
		}
		if res.unreadStdin != "" {
			t.Fatalf("expected helper to consume pipe after acceptance, remaining=%q", res.unreadStdin)
		}
		afterPrompt := afterPromptText(t, res.ptyOut)
		if strings.Contains(strings.ToLower(afterPrompt), "yes") {
			t.Fatalf("confirmation input echoed back to PTY: %q", afterPrompt)
		}
		assertNoSecretLeak(t, res.ptyOut, res.stdout, res.stderr)
	})

	t.Run("accept_same_tty_preserves_subsequent_input", func(t *testing.T) {
		res := runPTYConfirmationHelper(t, ptyHelperSpec{
			mode:       "confirm_then_read_same_tty",
			withCTTY:   true,
			stdinIsTTY: true,
			ptyWrite:   []byte("y\nfollowup_line_intact\n"),
		})
		if res.exitCode != 0 || !strings.Contains(res.stdout, "RESULT=ACCEPTED:TTY_FOLLOWUP_MATCHED") {
			t.Fatalf("expected intact follow-up line on shared TTY: exit=%d stdout=%q stderr=%q pty=%q",
				res.exitCode, res.stdout, res.stderr, res.ptyOut)
		}
	})

	t.Run("accept_backspace_fixes_typo", func(t *testing.T) {
		res := runPTYConfirmationHelper(t, ptyHelperSpec{
			mode:      "confirm_only",
			stdinData: confirmSyntheticSecret + "\n",
			withCTTY:  true,
			ptyWrite:  []byte("n\x7fy\r"),
		})
		if res.exitCode != 0 || !strings.Contains(res.stdout, "RESULT=ACCEPTED:") {
			t.Fatalf("expected acceptance after backspace correction: exit=%d stdout=%q stderr=%q",
				res.exitCode, res.stdout, res.stderr)
		}
		if res.unreadStdin != confirmSyntheticSecret+"\n" {
			t.Fatalf("stdin pipe touched during confirmation: got %q", res.unreadStdin)
		}
	})

	t.Run("non_tty_path_rejected_directly", func(t *testing.T) {
		err := confirmOnTTYFile(t.Context(), "/dev/null", replacementSummary{
			Kind:       existingKindRegistered,
			NewScope:   "personal",
			NewServer:  "https://new.example.com",
			NewWorkdir: "/tmp/project",
			NewHosting: "systemd",
		})
		if err == nil || clikit.ExitCode(err) != clikit.ExitConfig {
			t.Fatalf("expected non-interactive config error for /dev/null, got %v", err)
		}
	})

	t.Run("no_controlling_tty", func(t *testing.T) {
		pipeContent := confirmSyntheticSecret + "\n"
		res := runPTYConfirmationHelper(t, ptyHelperSpec{
			mode:      "confirm_only",
			stdinData: pipeContent,
			withCTTY:  false,
		})
		if res.exitCode != 22 || !strings.Contains(res.stdout, "RESULT=NON_INTERACTIVE:") {
			t.Fatalf("expected non-interactive exit 22 without controlling TTY: exit=%d stdout=%q stderr=%q",
				res.exitCode, res.stdout, res.stderr)
		}
		if res.unreadStdin != pipeContent {
			t.Fatalf("stdin pipe touched without controlling TTY: got %q, want %q", res.unreadStdin, pipeContent)
		}
		assertNoSecretLeak(t, res.ptyOut, res.stdout, res.stderr)
	})

	t.Run("background_process_group_rejected", func(t *testing.T) {
		pipeContent := confirmSyntheticSecret + "\n"
		res := runPTYConfirmationHelper(t, ptyHelperSpec{
			mode:      "spawn_background_child",
			stdinData: pipeContent,
			withCTTY:  true,
		})
		if res.exitCode != 22 || !strings.Contains(res.stdout, "RESULT=NON_INTERACTIVE:") {
			t.Fatalf("expected non-interactive exit 22 for background process group: exit=%d stdout=%q stderr=%q pty=%q",
				res.exitCode, res.stdout, res.stderr, res.ptyOut)
		}
		if res.unreadStdin != pipeContent {
			t.Fatalf("stdin pipe touched by background process group: got %q, want %q", res.unreadStdin, pipeContent)
		}
		assertNoSecretLeak(t, res.ptyOut, res.stdout, res.stderr)
	})

	t.Run("context_cancellation_unblocks_waiting_tty", func(t *testing.T) {
		pipeContent := confirmSyntheticSecret + "\n"
		start := time.Now()
		res := runPTYConfirmationHelper(t, ptyHelperSpec{
			mode:      "cancel_short_ctx",
			stdinData: pipeContent,
			withCTTY:  true,
		})
		if res.exitCode != 21 || !strings.Contains(res.stdout, "RESULT=DECLINED:") {
			t.Fatalf("expected declined exit 21 on context cancellation: exit=%d stdout=%q stderr=%q",
				res.exitCode, res.stdout, res.stderr)
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("context cancellation took too long: %v", time.Since(start))
		}
		if res.unreadStdin != pipeContent {
			t.Fatalf("stdin pipe touched during cancellation: got %q, want %q", res.unreadStdin, pipeContent)
		}
		assertNoSecretLeak(t, res.ptyOut, res.stdout, res.stderr)
	})
}

func runPTYConfirmationHelper(t *testing.T, spec ptyHelperSpec) ptyHelperResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestConfirmationHelperProcess$") //nolint:gosec // G204: re-executes the current Go test binary.
	cmd.Env = append(os.Environ(),
		confirmHelperEnv+"=1",
		confirmHelperModeEnv+"="+spec.mode,
	)

	var pipeR *os.File
	if !spec.stdinIsTTY {
		var pipeW *os.File
		pipeR, pipeW, err = os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pipeR.Close() }()
		if spec.stdinData != "" {
			if _, writeErr := pipeW.WriteString(spec.stdinData); writeErr != nil {
				_ = pipeW.Close()
				t.Fatal(writeErr)
			}
		}
		if closeErr := pipeW.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		cmd.Stdin = pipeR
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	var ptmx, tty *os.File
	var closePTMXOnce sync.Once
	closePTMX := func() {
		closePTMXOnce.Do(func() {
			if ptmx != nil {
				_ = ptmx.Close()
			}
		})
	}
	if spec.withCTTY {
		ptmx, tty, err = pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer closePTMX()
		if spec.stdinIsTTY {
			cmd.Stdin = tty
			cmd.SysProcAttr = &syscall.SysProcAttr{
				Setsid:  true,
				Setctty: true,
				Ctty:    0,
			}
		} else {
			cmd.ExtraFiles = []*os.File{tty}
			cmd.SysProcAttr = &syscall.SysProcAttr{
				Setsid:  true,
				Setctty: true,
				Ctty:    3,
			}
		}
	} else {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}

	if err := cmd.Start(); err != nil {
		if tty != nil {
			_ = tty.Close()
		}
		t.Fatalf("start helper: %v", err)
	}
	if tty != nil {
		_ = tty.Close()
	}

	ptyOutCh := make(chan string, 1)
	writeDone := make(chan struct{})
	if ptmx != nil {
		promptFound := make(chan struct{})
		go func() {
			var buf bytes.Buffer
			var chunk [256]byte
			signaled := false
			for {
				n, readErr := ptmx.Read(chunk[:])
				if n > 0 {
					buf.Write(chunk[:n])
					if !signaled && strings.Contains(buf.String(), confirmationPromptLine) {
						signaled = true
						close(promptFound)
						if spec.closeMaster {
							ptyOutCh <- buf.String()
							return
						}
					}
				}
				if readErr != nil {
					if !signaled {
						close(promptFound)
					}
					ptyOutCh <- buf.String()
					return
				}
			}
		}()
		go func() {
			defer close(writeDone)
			if len(spec.ptyWrite) == 0 && !spec.closeMaster {
				return
			}
			select {
			case <-promptFound:
			case <-ctx.Done():
				return
			}
			if len(spec.ptyWrite) > 0 {
				_, _ = ptmx.Write(spec.ptyWrite)
			}
			if spec.closeMaster {
				time.Sleep(50 * time.Millisecond)
				closePTMX()
			}
		}()
	} else {
		ptyOutCh <- ""
		close(writeDone)
	}

	waitErr := cmd.Wait()
	<-writeDone
	closePTMX()
	ptyOut := <-ptyOutCh

	exitCode := 0
	if waitErr != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](waitErr); ok {
			exitCode = exitErr.ExitCode()
		} else {
			t.Fatalf("helper failed unexpectedly: %v (stdout=%q stderr=%q)", waitErr, stdoutBuf.String(), stderrBuf.String())
		}
	}

	unread := ""
	if pipeR != nil {
		raw, readErr := io.ReadAll(pipeR)
		if readErr != nil {
			t.Fatalf("read remaining stdin pipe: %v", readErr)
		}
		unread = string(raw)
	}

	return ptyHelperResult{
		exitCode:    exitCode,
		stdout:      stdoutBuf.String(),
		stderr:      stderrBuf.String(),
		ptyOut:      ptyOut,
		unreadStdin: unread,
	}
}

func afterPromptText(t *testing.T, ptyOut string) string {
	t.Helper()
	_, after, ok := strings.Cut(ptyOut, confirmationPromptLine)
	if !ok {
		t.Fatalf("confirmation prompt missing from PTY output:\n%q", ptyOut)
	}
	return after
}

func assertNoSecretLeak(t *testing.T, streams ...string) {
	t.Helper()
	for _, s := range streams {
		for _, forbidden := range []string{confirmSyntheticSecret, "mc_enr_", "mc_wk_", "mc_pat_", "mc_tk_"} {
			if strings.Contains(s, forbidden) {
				t.Fatalf("secret material %q leaked into output: %q", forbidden, s)
			}
		}
	}
}
