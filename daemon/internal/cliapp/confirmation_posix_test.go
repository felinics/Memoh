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
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
)

const (
	confirmHelperEnv        = "MEMOH_CONFIRM_HELPER"
	confirmHelperModeEnv    = "MEMOH_CONFIRM_HELPER_MODE"
	confirmHelperReadyFDEnv = "MEMOH_CONFIRM_HELPER_READY_FD"
	confirmSyntheticSecret  = "mc_enr_synthetic_sentinel_token"
)

type ptyScriptStep struct {
	waitFor     string
	send        []byte
	closeMaster bool
}

type ptyHelperSpec struct {
	mode        string
	stdinData   string
	withCTTY    bool
	stdinIsTTY  bool
	preQueue    []byte
	ptyWrite    []byte
	closeMaster bool
	steps       []ptyScriptStep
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
	waitForHelperGate()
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
	case "confirm_check_termios":
		before, bErr := readControllingTermios()
		if bErr != nil {
			_, _ = fmt.Fprintf(os.Stdout, "RESULT=TERMIOS_BEFORE_ERR:%v\n", bErr)
			os.Exit(18)
		}
		err := confirmReplacement(t.Context(), summary)
		after, aErr := readControllingTermios()
		if aErr != nil {
			_, _ = fmt.Fprintf(os.Stdout, "RESULT=TERMIOS_AFTER_ERR:%v\n", aErr)
			os.Exit(18)
		}
		if !termiosRestored(before, after) {
			_, _ = fmt.Fprintf(os.Stdout, "RESULT=TERMIOS_MISMATCH:before=%+v after=%+v\n", before, after)
			os.Exit(18)
		}
		emitHelperResult(err, "TERMIOS_RESTORED")
	case "confirm_default_no":
		cp, buildErr := buildSetupOwnerPrompt(memohcli.SetupOwnerPrompt{
			Kind:          memohcli.PromptBindExisting,
			Server:        "https://new.example.com",
			WorkspaceID:   "wks_test_01",
			TenantID:      "tnt_test_01",
			CurrentUserID: "usr_test_01",
			CurrentTeamID: "tnt_test_01",
		})
		if buildErr != nil {
			emitHelperResult(buildErr, "")
		}
		accepted, err := promptControllingTerminalYesNo(t.Context(), cp)
		if err != nil {
			emitHelperResult(mapReplacementPromptError(err), "")
		}
		if !accepted {
			emitHelperResult(ErrReplacementDeclined, "")
		}
		emitHelperResult(nil, "BIND_EXISTING_ACCEPTED")
	case "confirm_login_default_yes":
		cp, buildErr := buildSetupOwnerPrompt(memohcli.SetupOwnerPrompt{
			Kind:        memohcli.PromptLoginAndBind,
			Server:      "https://new.example.com",
			WorkspaceID: "wks_test_01",
			TenantID:    "tnt_test_01",
		})
		if buildErr != nil {
			emitHelperResult(buildErr, "")
		}
		accepted, err := promptControllingTerminalYesNo(t.Context(), cp)
		if err != nil {
			emitHelperResult(mapReplacementPromptError(err), "")
		}
		if !accepted {
			emitHelperResult(ErrReplacementDeclined, "")
		}
		emitHelperResult(nil, "LOGIN_ACCEPTED")
	case "confirm_two_prompts_replace_then_login":
		if err := confirmReplacement(t.Context(), summary); err != nil {
			emitHelperResult(err, "PROMPT1")
		}
		cp, buildErr := buildSetupOwnerPrompt(memohcli.SetupOwnerPrompt{
			Kind:        memohcli.PromptLoginAndBind,
			Server:      "https://new.example.com",
			WorkspaceID: "wks_test_01",
			TenantID:    "tnt_test_01",
		})
		if buildErr != nil {
			emitHelperResult(buildErr, "PROMPT2_BUILD")
		}
		accepted, err := promptControllingTerminalYesNo(t.Context(), cp)
		if err != nil {
			emitHelperResult(mapReplacementPromptError(err), "PROMPT2")
		}
		if !accepted {
			emitHelperResult(ErrReplacementDeclined, "PROMPT2_DECLINED")
		}
		emitHelperResult(nil, "BOTH_ACCEPTED")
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
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(150*time.Millisecond, cancel)
		err := confirmReplacement(ctx, summary)
		cancel()
		emitHelperResult(err, "")
	case "timeout_short_ctx":
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		err := confirmReplacement(ctx, summary)
		cancel()
		emitHelperResult(err, "")
	default:
		os.Exit(19)
	}
}

func waitForHelperGate() {
	raw := strings.TrimSpace(os.Getenv(confirmHelperReadyFDEnv))
	if raw == "" {
		return
	}
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 3 {
		os.Exit(18)
	}
	f := os.NewFile(uintptr(fd), "ready-gate")
	var one [1]byte
	_, _ = f.Read(one[:])
	_ = f.Close()
}

func readControllingTermios() (*term.State, error) {
	fd, err := unix.Open(ttyDevicePath, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(fd) }()
	return term.GetState(fd)
}

func termiosRestored(before, after *term.State) bool {
	if before == nil || after == nil {
		return false
	}
	bTerm := reflect.ValueOf(before).Elem().FieldByName("state").FieldByName("termios")
	aTerm := reflect.ValueOf(after).Elem().FieldByName("state").FieldByName("termios")
	if !bTerm.IsValid() || !aTerm.IsValid() {
		return false
	}
	bIflag := bTerm.FieldByName("Iflag").Uint()
	aIflag := aTerm.FieldByName("Iflag").Uint()
	bOflag := bTerm.FieldByName("Oflag").Uint()
	aOflag := aTerm.FieldByName("Oflag").Uint()
	bLflag := bTerm.FieldByName("Lflag").Uint()
	aLflag := aTerm.FieldByName("Lflag").Uint()
	// Mask to standard local mode flags touched by term.MakeRaw so kernel-internal
	// transient state bits (such as Darwin's PENDIN) do not cause false mismatches.
	rawLocalMask := uint64(unix.ECHO | unix.ICANON | unix.ISIG | unix.IEXTEN)
	return bIflag == aIflag &&
		bOflag == aOflag &&
		(bLflag&rawLocalMask) == (aLflag&rawLocalMask)
}

func emitHelperResult(err error, detail string) {
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(os.Stdout, "RESULT=ACCEPTED:%s\n", detail)
		os.Exit(0)
	case errors.Is(err, ErrReplacementDeclined):
		_, _ = fmt.Fprintf(os.Stdout, "RESULT=DECLINED:%s:%s\n", detail, err.Error())
		os.Exit(21)
	case errors.Is(err, context.Canceled) && clikit.ExitCode(err) == exitCodeInterrupted:
		_, _ = fmt.Fprintf(os.Stdout, "RESULT=INTERRUPTED:%s:%s\n", detail, err.Error())
		os.Exit(exitCodeInterrupted)
	case errors.Is(err, context.DeadlineExceeded):
		_, _ = fmt.Fprintf(os.Stdout, "RESULT=TIMEOUT:%s:%s\n", detail, err.Error())
		os.Exit(24)
	case errors.Is(err, io.EOF):
		_, _ = fmt.Fprintf(os.Stdout, "RESULT=EOF:%s:%s\n", detail, err.Error())
		os.Exit(25)
	case errors.Is(err, memohcli.ErrConfirmationInvalidInput):
		_, _ = fmt.Fprintf(os.Stdout, "RESULT=INVALID_INPUT:%s:%s\n", detail, err.Error())
		os.Exit(26)
	case errors.Is(err, errTTYIO):
		_, _ = fmt.Fprintf(os.Stdout, "RESULT=TTY_ERROR:%s:%s\n", detail, err.Error())
		os.Exit(27)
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
	t.Run("replace_default_yes_empty_enter_accepts_and_reads_pipe", func(t *testing.T) {
		res := runPTYConfirmationHelper(t, ptyHelperSpec{
			mode:      "confirm_then_read_pipe",
			stdinData: confirmSyntheticSecret + "\n",
			withCTTY:  true,
			ptyWrite:  []byte("\r"),
		})
		if res.exitCode != 0 || !strings.Contains(res.stdout, "RESULT=ACCEPTED:PIPE_MATCHED") {
			t.Fatalf("empty Enter on Replace [Y/n] should accept: exit=%d stdout=%q stderr=%q pty=%q",
				res.exitCode, res.stdout, res.stderr, res.ptyOut)
		}
		if res.unreadStdin != "" {
			t.Fatalf("expected pipe consumed after acceptance, remaining=%q", res.unreadStdin)
		}
		assertNoSecretLeak(t, res.ptyOut, res.stdout, res.stderr)
	})

	t.Run("explicit_decline_and_error_outcomes_leave_stdin_pipe_untouched", func(t *testing.T) {
		cases := []struct {
			name        string
			mode        string
			ptyWrite    []byte
			steps       []ptyScriptStep
			closeMaster bool
			wantExit    int
			wantResult  string
		}{
			{
				name:       "decline_n",
				mode:       "confirm_only",
				ptyWrite:   []byte("n\r"),
				wantExit:   21,
				wantResult: "RESULT=DECLINED:",
			},
			{
				name:       "decline_no",
				mode:       "confirm_only",
				ptyWrite:   []byte("no\n"),
				wantExit:   21,
				wantResult: "RESULT=DECLINED:",
			},
			{
				name:       "eof_ctrl_d_partial_yes_not_declined",
				mode:       "confirm_only",
				ptyWrite:   []byte("yes\x04"),
				wantExit:   25,
				wantResult: "RESULT=EOF:",
			},
			{
				name:        "hangup_partial_yes_not_declined",
				mode:        "confirm_ignore_sighup",
				ptyWrite:    []byte("yes"),
				closeMaster: true,
				wantExit:    25,
				wantResult:  "RESULT=EOF:",
			},
			{
				name:       "ctrl_c_exits_130_not_declined",
				mode:       "confirm_check_termios",
				ptyWrite:   []byte{0x03},
				wantExit:   exitCodeInterrupted,
				wantResult: "RESULT=INTERRUPTED:",
			},
			{
				name: "three_invalid_attempts_including_secret_and_overflow",
				mode: "confirm_check_termios",
				steps: []ptyScriptStep{
					{waitFor: confirmationPromptLine, send: []byte(confirmSyntheticSecret + "\r")},
					{waitFor: confirmationPromptLine, send: []byte(strings.Repeat("y", 80) + "\r")},
					{waitFor: confirmationPromptLine, send: []byte("a\x7fy\r")},
				},
				wantExit:   26,
				wantResult: "RESULT=INVALID_INPUT:",
			},
			{
				name: "bracketed_paste_secret_zero_echo_then_decline",
				mode: "confirm_only",
				steps: []ptyScriptStep{
					{waitFor: confirmationPromptLine, send: []byte("\x1b[200~yes\r\n" + confirmSyntheticSecret + "\x1b[201~\r")},
					{waitFor: "Please enter y or n and press Enter.", send: nil},
					{waitFor: confirmationPromptLine, send: []byte("n\r")},
				},
				wantExit:   21,
				wantResult: "RESULT=DECLINED:",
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
					steps:       tc.steps,
					closeMaster: tc.closeMaster,
				})
				if res.exitCode != tc.wantExit || !strings.Contains(res.stdout, tc.wantResult) {
					t.Fatalf("got exit=%d stdout=%q stderr=%q pty=%q; want exit=%d %q",
						res.exitCode, res.stdout, res.stderr, res.ptyOut, tc.wantExit, tc.wantResult)
				}
				if res.unreadStdin != pipeContent {
					t.Fatalf("stdin pipe was consumed or altered: got %q, want %q", res.unreadStdin, pipeContent)
				}
				assertNoSecretLeak(t, res.ptyOut, res.stdout, res.stderr)
			})
		}
	})

	t.Run("interactive_echo_backspace_and_yy_retry_correction", func(t *testing.T) {
		t.Run("n_del_y_visibly_echoes_and_erases", func(t *testing.T) {
			res := runPTYConfirmationHelper(t, ptyHelperSpec{
				mode:      "confirm_check_termios",
				stdinData: confirmSyntheticSecret + "\n",
				withCTTY:  true,
				steps: []ptyScriptStep{
					{waitFor: confirmationPromptLine, send: []byte("n")},
					{waitFor: "n", send: []byte{0x7f}},
					{waitFor: "\b \b", send: []byte("y")},
					{waitFor: "y", send: []byte("\r")},
				},
			})
			if res.exitCode != 0 || !strings.Contains(res.stdout, "RESULT=ACCEPTED:TERMIOS_RESTORED") {
				t.Fatalf("interactive n DEL y failed: exit=%d stdout=%q stderr=%q pty=%q",
					res.exitCode, res.stdout, res.stderr, res.ptyOut)
			}
			after := afterPromptText(t, res.ptyOut)
			if !strings.HasPrefix(after, "n\b \by") {
				t.Fatalf("unexpected interactive echo after prompt: %q", after)
			}
			assertNoSecretLeak(t, res.ptyOut, res.stdout, res.stderr)
		})

		t.Run("yy_invalidates_erases_and_corrects_to_n", func(t *testing.T) {
			res := runPTYConfirmationHelper(t, ptyHelperSpec{
				mode:      "confirm_check_termios",
				stdinData: confirmSyntheticSecret + "\n",
				withCTTY:  true,
				steps: []ptyScriptStep{
					{waitFor: confirmationPromptLine, send: []byte("y")},
					{waitFor: "y", send: []byte("y")},
					{waitFor: "\b \b", send: []byte("\r")},
					{waitFor: "Please enter y or n and press Enter.", send: nil},
					{waitFor: confirmationPromptLine, send: []byte("n\r")},
				},
			})
			if res.exitCode != 21 || !strings.Contains(res.stdout, "RESULT=DECLINED:TERMIOS_RESTORED") {
				t.Fatalf("yy then n failed: exit=%d stdout=%q stderr=%q pty=%q",
					res.exitCode, res.stdout, res.stderr, res.ptyOut)
			}
			if res.unreadStdin != confirmSyntheticSecret+"\n" {
				t.Fatalf("stdin pipe touched: %q", res.unreadStdin)
			}
		})

		t.Run("yy_burst_retries_and_corrects_to_y", func(t *testing.T) {
			res := runPTYConfirmationHelper(t, ptyHelperSpec{
				mode:     "confirm_only",
				withCTTY: true,
				steps: []ptyScriptStep{
					{waitFor: confirmationPromptLine, send: []byte("yy\r\n")},
					{waitFor: "Please enter y or n and press Enter.", send: nil},
					{waitFor: confirmationPromptLine, send: []byte("y\r")},
				},
			})
			if res.exitCode != 0 || !strings.Contains(res.stdout, "RESULT=ACCEPTED:") {
				t.Fatalf("yy CRLF then y failed: exit=%d stdout=%q stderr=%q pty=%q",
					res.exitCode, res.stdout, res.stderr, res.ptyOut)
			}
		})
	})

	t.Run("pre_prompt_queued_input_never_triggers_default_yes", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			preQueue []byte
		}{
			{"pre_queued_crlf", []byte("\r\n")},
			{"pre_queued_yes_cr", []byte("yes\r")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := runPTYConfirmationHelper(t, ptyHelperSpec{
					mode:      "confirm_only",
					stdinData: confirmSyntheticSecret + "\n",
					withCTTY:  true,
					preQueue:  tc.preQueue,
					steps: []ptyScriptStep{
						{waitFor: "Input received before the prompt was ignored. Please answer again.", send: nil},
						{waitFor: confirmationPromptLine, send: []byte("n\r")},
					},
				})
				if res.exitCode != 21 || !strings.Contains(res.stdout, "RESULT=DECLINED:") {
					t.Fatalf("%s unexpectedly accepted or failed: exit=%d stdout=%q stderr=%q pty=%q",
						tc.name, res.exitCode, res.stdout, res.stderr, res.ptyOut)
				}
				if res.unreadStdin != confirmSyntheticSecret+"\n" {
					t.Fatalf("stdin pipe touched: %q", res.unreadStdin)
				}
			})
		}

		t.Run("pre_queued_partial_line_requires_enter_discard_then_crlf_safe", func(t *testing.T) {
			res := runPTYConfirmationHelper(t, ptyHelperSpec{
				mode:     "confirm_only",
				withCTTY: true,
				preQueue: []byte("partial_prefix"),
				steps: []ptyScriptStep{
					{waitFor: "Input arrived before the prompt. Press Enter to discard it.", send: []byte("\r\n")},
					{waitFor: confirmationPromptLine, send: []byte("n\r")},
				},
			})
			if res.exitCode != 21 || !strings.Contains(res.stdout, "RESULT=DECLINED:") {
				t.Fatalf("pre-queued partial discard failed: exit=%d stdout=%q stderr=%q pty=%q",
					res.exitCode, res.stdout, res.stderr, res.ptyOut)
			}
		})
	})

	t.Run("two_consecutive_prompts_isolate_extra_newlines_and_honor_prompt_defaults", func(t *testing.T) {
		t.Run("replace_then_login_extra_newline_does_not_auto_accept_second_prompt", func(t *testing.T) {
			res := runPTYConfirmationHelper(t, ptyHelperSpec{
				mode:     "confirm_two_prompts_replace_then_login",
				withCTTY: true,
				steps: []ptyScriptStep{
					{waitFor: confirmationPromptLine, send: []byte("y\r\n\r\n")},
					{waitFor: "Input received before the prompt was ignored. Please answer again.", send: nil},
					{waitFor: "Sign in and bind this workspace now? [Y/n]: ", send: []byte("n\r")},
				},
			})
			if res.exitCode != 21 || !strings.Contains(res.stdout, "RESULT=DECLINED:PROMPT2_DECLINED:") {
				t.Fatalf("second prompt should have waited and declined: exit=%d stdout=%q stderr=%q pty=%q",
					res.exitCode, res.stdout, res.stderr, res.ptyOut)
			}
		})

		t.Run("login_prompt_empty_enter_accepts_and_yy_corrects_to_y", func(t *testing.T) {
			resEnter := runPTYConfirmationHelper(t, ptyHelperSpec{
				mode:     "confirm_login_default_yes",
				withCTTY: true,
				steps: []ptyScriptStep{
					{waitFor: "Sign in and bind this workspace now? [Y/n]: ", send: []byte("\r")},
				},
			})
			if resEnter.exitCode != 0 || !strings.Contains(resEnter.stdout, "RESULT=ACCEPTED:LOGIN_ACCEPTED") {
				t.Fatalf("login empty Enter failed: exit=%d stdout=%q pty=%q", resEnter.exitCode, resEnter.stdout, resEnter.ptyOut)
			}

			resRetry := runPTYConfirmationHelper(t, ptyHelperSpec{
				mode:     "confirm_login_default_yes",
				withCTTY: true,
				steps: []ptyScriptStep{
					{waitFor: "Sign in and bind this workspace now? [Y/n]: ", send: []byte("yy\r")},
					{waitFor: "Please enter y or n and press Enter.", send: nil},
					{waitFor: "Sign in and bind this workspace now? [Y/n]: ", send: []byte("y")},
					{waitFor: "y", send: []byte("\r")},
				},
			})
			if resRetry.exitCode != 0 || !strings.Contains(resRetry.stdout, "RESULT=ACCEPTED:LOGIN_ACCEPTED") {
				t.Fatalf("login yy retry failed: exit=%d stdout=%q pty=%q", resRetry.exitCode, resRetry.stdout, resRetry.ptyOut)
			}
		})

		t.Run("bind_existing_default_no_empty_enter_declines", func(t *testing.T) {
			res := runPTYConfirmationHelper(t, ptyHelperSpec{
				mode:     "confirm_default_no",
				withCTTY: true,
				steps: []ptyScriptStep{
					{waitFor: "Bind this workspace to the current personal session? [y/N]: ", send: []byte("\r")},
				},
			})
			if res.exitCode != 21 || !strings.Contains(res.stdout, "RESULT=DECLINED:") {
				t.Fatalf("bind_existing empty Enter must decline: exit=%d stdout=%q pty=%q", res.exitCode, res.stdout, res.ptyOut)
			}
		})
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
		if !strings.HasPrefix(afterPrompt, "yes\r\n") {
			t.Fatalf("expected controlled valid option echo 'yes\\r\\n' after prompt, got %q", afterPrompt)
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
		if res.exitCode != exitCodeInterrupted || !strings.Contains(res.stdout, "RESULT=INTERRUPTED:") {
			t.Fatalf("expected interrupted exit 130 on context cancellation: exit=%d stdout=%q stderr=%q",
				res.exitCode, res.stdout, res.stderr)
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("context cancellation took too long: %v", time.Since(start))
		}
		if res.unreadStdin != pipeContent {
			t.Fatalf("stdin pipe touched during cancellation: got %q, want %q", res.unreadStdin, pipeContent)
		}
		assertNoSecretLeak(t, res.ptyOut, res.stdout, res.stderr)

		resTimeout := runPTYConfirmationHelper(t, ptyHelperSpec{
			mode:      "timeout_short_ctx",
			stdinData: pipeContent,
			withCTTY:  true,
		})
		if resTimeout.exitCode != 24 || !strings.Contains(resTimeout.stdout, "RESULT=TIMEOUT:") {
			t.Fatalf("expected timeout exit 24 on context deadline: exit=%d stdout=%q stderr=%q",
				resTimeout.exitCode, resTimeout.stdout, resTimeout.stderr)
		}
	})

	t.Run("tty_io_and_fd_range_errors_never_masquerade_as_eof", func(t *testing.T) {
		if _, _, err := selectTTYOnce(unix.FD_SETSIZE, false, 10*time.Millisecond); !errors.Is(err, errTTYIO) || errors.Is(err, io.EOF) {
			t.Fatalf("selectTTYOnce(FD_SETSIZE) err = %v, want errTTYIO (not io.EOF)", err)
		}
		if _, _, err := pollTTYOnce(-1, false, 10*time.Millisecond); !errors.Is(err, errTTYIO) || errors.Is(err, io.EOF) {
			t.Fatalf("pollTTYOnce(-1) err = %v, want errTTYIO (not io.EOF)", err)
		}
		var one [1]byte
		if _, _, err := tryReadTTYByteNonBlocking(t.Context(), -1, nil, one[:]); !errors.Is(err, errTTYIO) || errors.Is(err, io.EOF) {
			t.Fatalf("tryReadTTYByteNonBlocking(-1) err = %v, want errTTYIO (not io.EOF)", err)
		}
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

	var gateR, gateW *os.File
	if len(spec.preQueue) > 0 {
		gateR, gateW, err = os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = gateR.Close()
			_ = gateW.Close()
		}()
		gateFD := 3 + len(cmd.ExtraFiles)
		cmd.ExtraFiles = append(cmd.ExtraFiles, gateR)
		cmd.Env = append(cmd.Env, confirmHelperReadyFDEnv+"="+strconv.Itoa(gateFD))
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
	if gateR != nil {
		_ = gateR.Close()
	}

	ptyOutCh := make(chan string, 1)
	writeDone := make(chan struct{})
	if ptmx != nil {
		var outMu sync.Mutex
		var outBuf bytes.Buffer
		outNotify := make(chan struct{}, 1)
		signalNotify := func() {
			select {
			case outNotify <- struct{}{}:
			default:
			}
		}
		readClosed := make(chan struct{})
		go func() {
			defer close(readClosed)
			var chunk [256]byte
			for {
				n, readErr := ptmx.Read(chunk[:])
				if n > 0 {
					outMu.Lock()
					outBuf.Write(chunk[:n])
					cur := outBuf.String()
					outMu.Unlock()
					signalNotify()
					// When the scenario closes the PTY master to test hangup, stop reading
					// once the prompt is visible so Go's os.File.Close actually closes the
					// underlying master FD instead of waiting on a blocked Read goroutine.
					if spec.closeMaster && strings.Contains(cur, confirmationPromptLine) {
						ptyOutCh <- cur
						return
					}
				}
				if readErr != nil {
					outMu.Lock()
					ptyOutCh <- outBuf.String()
					outMu.Unlock()
					return
				}
			}
		}()

		if len(spec.preQueue) > 0 {
			if _, wErr := ptmx.Write(spec.preQueue); wErr != nil {
				t.Fatalf("write preQueue to PTY: %v", wErr)
			}
			_ = gateW.Close()
		}

		steps := spec.steps
		if len(steps) == 0 && (len(spec.ptyWrite) > 0 || spec.closeMaster) {
			steps = []ptyScriptStep{{
				waitFor:     confirmationPromptLine,
				send:        spec.ptyWrite,
				closeMaster: spec.closeMaster,
			}}
		}

		go func() {
			defer close(writeDone)
			cursor := 0
			for _, step := range steps {
				if step.waitFor != "" {
					for {
						outMu.Lock()
						cur := outBuf.String()
						outMu.Unlock()
						if idx := strings.Index(cur[cursor:], step.waitFor); idx >= 0 {
							cursor += idx + len(step.waitFor)
							break
						}
						select {
						case <-outNotify:
						case <-readClosed:
							return
						case <-ctx.Done():
							return
						}
					}
				}
				if len(step.send) > 0 {
					_, _ = ptmx.Write(step.send)
				}
				if step.closeMaster {
					time.Sleep(50 * time.Millisecond)
					closePTMX()
				}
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
