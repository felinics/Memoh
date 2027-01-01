package cliapp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
)

func TestFormatReplacementPrompt(t *testing.T) {
	t.Run("pending registration distinguishes unknown outcome and prior attempt", func(t *testing.T) {
		summary := replacementSummary{
			Kind:                existingKindPending,
			CurrentServer:       "https://old.example.com",
			CurrentConnector:    "https://old-conn.example.com",
			CurrentWorkdir:      "/home/alice/old-project",
			PriorPendingAttempt: "previous attempt interrupted before receipt",
			NewScope:            "personal",
			NewServer:           "https://new.example.com",
			NewConnector:        "https://new-conn.example.com",
			NewWorkdir:          "/home/alice/new-project",
			NewHosting:          "systemd",
		}
		cp := buildReplacementPrompt(summary)
		if !cp.DefaultYes || cp.questionLine() != "Replace the local registration? [Y/n]: " {
			t.Fatalf("unexpected replacement confirmationPrompt: %+v", cp)
		}
		prompt := formatReplacementPrompt(summary)
		if prompt != cp.fullText() {
			t.Fatalf("formatReplacementPrompt diverged from confirmationPrompt.fullText()")
		}
		for _, want := range []string{
			"previous redemption outcome unknown (pending)",
			"https://old.example.com",
			"https://old-conn.example.com",
			"/home/alice/old-project",
			"previous attempt interrupted before receipt",
			"personal",
			"https://new.example.com",
			"https://new-conn.example.com",
			"/home/alice/new-project",
			"systemd",
			"A new workspace will be created. File access will be enabled.",
			"The previous workspace record is not deleted from the server.",
			"Commands are not sandboxed",
			"Replace the local registration? [Y/n]: ",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("pending prompt missing %q:\n%s", want, prompt)
			}
		}
	})

	t.Run("registered workspace never guesses owner scope and warns running work", func(t *testing.T) {
		prompt := formatReplacementPrompt(replacementSummary{
			Kind:             existingKindRegistered,
			CurrentWorkspace: "ws_01j9bjq7rkf0tbgt3a5c7w2ncd",
			CurrentServer:    "https://old.example.com",
			CurrentConnector: "https://old.example.com",
			CurrentWorkdir:   "/home/alice/proj",
			CurrentHosting:   "systemd (running)",
			NewScope:         "team",
			NewServer:        "https://new.example.com",
			NewConnector:     "https://new.example.com",
			NewWorkdir:       "/home/alice/new-proj",
			NewHosting:       "detached",
		})
		for _, want := range []string{
			"registered ws_01j9bjq7rkf0tbgt3a5c7w2ncd",
			"Scope:         unknown",
			"systemd (running)",
			"Scope:         team",
			"A new workspace will be created. File access will be enabled.",
			"Running work may be interrupted when the old service stops.",
			"Portal setup waits for your approval before stopping the old service and disconnecting this device from the previous workspace.",
			"the server atomically revokes its matching active binding and creates the new binding when the claim commits.",
			"A new session does not revoke another session's binding.",
			"The previous workspace record is not deleted from the server.",
			"Active team members can run commands",
			"Replace the local registration? [Y/n]: ",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("registered prompt missing %q:\n%s", want, prompt)
			}
		}
		if strings.Contains(prompt, "previous registration disabled file access") {
			t.Fatalf("unexpected legacy no-files warning:\n%s", prompt)
		}
	})

	t.Run("registered legacy no-files workspace states file access will be enabled", func(t *testing.T) {
		prompt := formatReplacementPrompt(replacementSummary{
			Kind:                 existingKindRegistered,
			CurrentWorkspace:     "ws_legacy_01",
			CurrentServer:        "https://old.example.com",
			CurrentConnector:     "https://old.example.com",
			CurrentWorkdir:       "/home/alice/legacy",
			CurrentHosting:       "launchd (stopped)",
			CurrentLegacyNoFiles: true,
			NewScope:             "personal",
			NewServer:            "https://new.example.com",
			NewConnector:         "https://new.example.com",
			NewWorkdir:           "/home/alice/legacy",
			NewHosting:           "LaunchAgent",
		})
		want := "previous registration disabled file access; the new registration will enable file access"
		if !strings.Contains(prompt, want) {
			t.Fatalf("legacy prompt missing %q:\n%s", want, prompt)
		}
	})

	t.Run("orphan credentials report count, store, and retention", func(t *testing.T) {
		prompt := formatReplacementPrompt(replacementSummary{
			Kind:               existingKindOrphan,
			CurrentOrphanCount: 3,
			CurrentVaultStore:  "local private file store",
			NewScope:           "personal",
			NewServer:          "https://new.example.com",
			NewConnector:       "https://new.example.com",
			NewWorkdir:         "/home/alice/proj",
			NewHosting:         "foreground",
		})
		for _, want := range []string{
			"3 saved credentials in local private file store",
			"original targets unknown; unmatched credentials will be retained",
			"A new workspace will be created. File access will be enabled.",
			"The previous workspace record is not deleted from the server.",
			"Replace the local registration? [Y/n]: ",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("orphan prompt missing %q:\n%s", want, prompt)
			}
		}
	})

	t.Run("sanitizes secrets, control chars, and ANSI escapes across all fields", func(t *testing.T) {
		sentinels := []string{
			"mc_enr_synthetic_enroll_secret_001",
			"mc_wk_synthetic_machine_secret_002",
			"mc_pat_synthetic_personal_secret_003",
			"mc_tk_synthetic_token_secret_004",
			"\x1b[31mFAKE_PROMPT\x1b[0m",
			"line1\nfake-line",
		}
		prompt := formatReplacementPrompt(replacementSummary{
			Kind:                existingKindRegistered,
			CurrentWorkspace:    sentinels[0],
			CurrentServer:       sentinels[1],
			CurrentConnector:    sentinels[2],
			CurrentWorkdir:      sentinels[3],
			CurrentHosting:      sentinels[4],
			PriorPendingAttempt: sentinels[5],
			NewScope:            "personal",
			NewServer:           "https://safe.example.com",
			NewConnector:        "https://safe.example.com",
			NewWorkdir:          "prefix_" + sentinels[0],
			NewHosting:          "\x1b]0;title\x07systemd",
		})
		for _, forbidden := range []string{
			"mc_enr_", "mc_wk_", "mc_pat_", "mc_tk_",
			"synthetic_", "FAKE_PROMPT", "fake-line", "\x1b", "\x07",
		} {
			if strings.Contains(prompt, forbidden) {
				t.Fatalf("sanitized prompt leaked %q:\n%s", forbidden, prompt)
			}
		}
		if !strings.Contains(prompt, "[hidden]") {
			t.Fatalf("expected [hidden] placeholder in sanitized prompt:\n%s", prompt)
		}
	})
}

func TestParseConfirmationAnswer(t *testing.T) {
	emptyInputs := []string{"", "\n", "\r", "\r\n"}
	for _, in := range emptyInputs {
		if got := parseConfirmationAnswer(in, true); got != answerYes {
			t.Errorf("parseConfirmationAnswer(%q, true) = %v, want answerYes", in, got)
		}
		if got := parseConfirmationAnswer(in, false); got != answerNo {
			t.Errorf("parseConfirmationAnswer(%q, false) = %v, want answerNo", in, got)
		}
	}

	yesInputs := []string{
		"y",
		"Y",
		"yes",
		"YES",
		"Yes",
		"yEs",
		"y\n",
		"yes\r\n",
	}
	for _, in := range yesInputs {
		for _, def := range []bool{false, true} {
			if got := parseConfirmationAnswer(in, def); got != answerYes {
				t.Errorf("parseConfirmationAnswer(%q, %t) = %v, want answerYes", in, def, got)
			}
		}
	}

	noInputs := []string{"n", "N", "no", "NO", "No", "n\n", "no\r\n"}
	for _, in := range noInputs {
		for _, def := range []bool{false, true} {
			if got := parseConfirmationAnswer(in, def); got != answerNo {
				t.Errorf("parseConfirmationAnswer(%q, %t) = %v, want answerNo", in, def, got)
			}
		}
	}

	invalidInputs := []string{
		" ",
		"   ",
		"\t",
		" y ",
		"  YES  \r\n",
		"\ty\t",
		"yy",
		"yyy",
		"nn",
		"ye",
		"yess",
		"yes!",
		"y\x00",
		"yes\x00",
		"y\n\n",
		"y\r\r",
		"y\r\r\n",
		"ye\u017f",
		"true",
		"1",
		"mc_enr_synthetic",
	}
	for _, in := range invalidInputs {
		for _, def := range []bool{false, true} {
			if got := parseConfirmationAnswer(in, def); got != answerInvalid {
				t.Errorf("parseConfirmationAnswer(%q, %t) = %v, want answerInvalid", in, def, got)
			}
		}
	}
}

func TestConfirmationCanceledContextReturnsInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := confirmReplacement(ctx, replacementSummary{
		Kind:       existingKindRegistered,
		NewScope:   "personal",
		NewServer:  "https://new.example.com",
		NewWorkdir: "/tmp/project",
		NewHosting: "systemd",
	})
	if !errors.Is(err, context.Canceled) || clikit.ExitCode(err) != exitCodeInterrupted {
		t.Fatalf("expected ExitError(130, context.Canceled) on canceled context, got err=%v code=%d", err, clikit.ExitCode(err))
	}
	if errors.Is(err, ErrReplacementDeclined) {
		t.Fatalf("canceled context must not be misclassified as ErrReplacementDeclined: %v", err)
	}
	dlCtx, dlCancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer dlCancel()
	dlErr := confirmReplacement(dlCtx, replacementSummary{
		Kind:       existingKindRegistered,
		NewScope:   "personal",
		NewServer:  "https://new.example.com",
		NewWorkdir: "/tmp/project",
		NewHosting: "systemd",
	})
	if !errors.Is(dlErr, context.DeadlineExceeded) || errors.Is(dlErr, ErrReplacementDeclined) {
		t.Fatalf("deadline exceeded err = %v, want context.DeadlineExceeded (not ErrReplacementDeclined)", dlErr)
	}
}

func TestConfirmationEditorStateMachine(t *testing.T) {
	promptYes := confirmationPrompt{
		Body:       "Context\n",
		Question:   "Proceed?",
		DefaultYes: true,
	}
	promptNo := confirmationPrompt{
		Body:       "Context\n",
		Question:   "Bind existing?",
		DefaultYes: false,
	}

	runInteractive := func(prompt confirmationPrompt, chunks ...string) (confirmationDecision, string, int, error) {
		ed := newConfirmationEditor(prompt)
		defer ed.resetMemory()
		var echo bytes.Buffer
		retries := 0
		for _, chunk := range chunks {
			for i := range len(chunk) {
				step := ed.feed(chunk[i])
				if step.err != nil {
					return confirmPending, echo.String(), retries, step.err
				}
				if step.retry {
					retries++
					echo.WriteString(formatRetryOutput(prompt, step.eraseCount))
					continue
				}
				if step.decision != confirmPending {
					echo.Write(ed.syncEcho())
					return step.decision, echo.String(), retries, nil
				}
			}
			echo.Write(ed.syncEcho())
		}
		return confirmPending, echo.String(), retries, nil
	}

	t.Run("default_yes_and_default_no_empty_enter", func(t *testing.T) {
		dec, echo, retries, err := runInteractive(promptYes, "\r")
		if err != nil || dec != confirmAccepted || echo != "" || retries != 0 {
			t.Fatalf("defaultYes empty enter = (%v, %q, %d, %v)", dec, echo, retries, err)
		}
		dec, echo, retries, err = runInteractive(promptNo, "\r")
		if err != nil || dec != confirmDeclined || echo != "" || retries != 0 {
			t.Fatalf("defaultNo empty enter = (%v, %q, %d, %v)", dec, echo, retries, err)
		}
	})

	t.Run("interactive_echo_and_backspace_editing", func(t *testing.T) {
		dec, echo, retries, err := runInteractive(promptYes, "n", "\x7f", "y", "e", "s", "\r")
		if err != nil || dec != confirmAccepted || retries != 0 {
			t.Fatalf("interactive edit = (%v, %q, %d, %v)", dec, echo, retries, err)
		}
		if echo != "n\b \byes" {
			t.Fatalf("echo = %q, want %q", echo, "n\b \byes")
		}
	})

	t.Run("repeated_yy_yyy_nn_invalidate_erase_and_retry", func(t *testing.T) {
		dec, echo, retries, err := runInteractive(promptYes, "y", "y", "\r", "n", "\r")
		if err != nil || dec != confirmDeclined || retries != 1 {
			t.Fatalf("yy then n = (%v, %q, %d, %v)", dec, echo, retries, err)
		}
		if !strings.HasPrefix(echo, "y\b \b"+confirmationRetryNotice+"Proceed? [Y/n]: n") {
			t.Fatalf("unexpected yy echo sequence: %q", echo)
		}

		dec, echo, retries, err = runInteractive(promptYes, "n", "n", "\r", "y", "\r")
		if err != nil || dec != confirmAccepted || retries != 1 {
			t.Fatalf("nn then y = (%v, %q, %d, %v)", dec, echo, retries, err)
		}
		if !strings.HasPrefix(echo, "n\b \b"+confirmationRetryNotice+"Proceed? [Y/n]: y") {
			t.Fatalf("unexpected nn echo sequence: %q", echo)
		}
	})

	t.Run("spaces_tabs_and_incomplete_ye_never_default_yes_and_exhaust_at_three", func(t *testing.T) {
		dec, _, retries, err := runInteractive(promptYes, " \r", "\t\r", "ye\r")
		if !errors.Is(err, memohcli.ErrConfirmationInvalidInput) || dec != confirmPending || retries != 2 {
			t.Fatalf("3 invalid attempts = (%v, retries=%d, err=%v)", dec, retries, err)
		}
	})

	t.Run("crlf_does_not_trigger_next_attempt_default_yes", func(t *testing.T) {
		dec, _, retries, err := runInteractive(promptYes, "yy\r\n", "n\r")
		if err != nil || dec != confirmDeclined || retries != 1 {
			t.Fatalf("yy CRLF then n = (%v, retries=%d, err=%v)", dec, retries, err)
		}

		ed := newConfirmationEditor(promptYes)
		ed.setPendingCR()
		if step := ed.feed('\n'); step.decision != confirmPending || step.retry || step.err != nil {
			t.Fatalf("pendingCR must absorb leading LF, got %+v", step)
		}
		if step := ed.feed('n'); step.err != nil {
			t.Fatalf("unexpected error after pendingCR: %+v", step)
		}
		if step := ed.feed('\r'); step.decision != confirmDeclined {
			t.Fatalf("expected confirmDeclined after pendingCR + n + CR, got %+v", step)
		}
	})

	t.Run("invalid_line_cannot_be_resurrected_by_backspace", func(t *testing.T) {
		dec, echo, retries, err := runInteractive(promptYes, "a\x7fy\r", "n\r")
		if err != nil || dec != confirmDeclined || retries != 1 {
			t.Fatalf("a DEL y must stay invalid: (%v, %q, %d, %v)", dec, echo, retries, err)
		}
		beforeRetry, _, ok := strings.Cut(echo, confirmationRetryNotice)
		if !ok || beforeRetry != "" {
			t.Fatalf("invalid line leaked echo before retry notice: %q (full=%q)", beforeRetry, echo)
		}
	})

	t.Run("pasted_secret_burst_has_zero_flash_and_zero_secret_echo", func(t *testing.T) {
		secret := "mc_enr_synthetic_secret_paste"
		dec, echo, retries, err := runInteractive(promptYes, "y_"+secret+"\r", secret+"\r", "n\r")
		if err != nil || dec != confirmDeclined || retries != 2 {
			t.Fatalf("secret paste = (%v, retries=%d, err=%v)", dec, retries, err)
		}
		if strings.Contains(echo, "mc_enr_") || strings.Contains(echo, secret) || strings.HasPrefix(echo, "y") {
			t.Fatalf("pasted secret burst flashed or leaked into echo: %q", echo)
		}
	})

	t.Run("bracketed_paste_and_csi_escapes_never_submit_embedded_newlines", func(t *testing.T) {
		dec, echo, retries, err := runInteractive(
			promptYes,
			"\x1b[200~yes\r\nyes\n\x1b[201~\r",
			"\x1b[A\r",
			"n\r",
		)
		if err != nil || dec != confirmDeclined || retries != 2 {
			t.Fatalf("bracketed paste + CSI = (%v, retries=%d, err=%v)", dec, retries, err)
		}
		if strings.Contains(echo, "\x1b") || strings.Contains(echo, "yes") {
			t.Fatalf("escape or pasted payload leaked into echo: %q", echo)
		}
	})

	t.Run("ctrl_c_and_ctrl_d_interrupt_immediately_even_in_paste", func(t *testing.T) {
		_, _, _, err := runInteractive(promptYes, "\x1b[200~secret\x03")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Ctrl+C inside paste err = %v, want context.Canceled", err)
		}
		_, _, _, err = runInteractive(promptYes, "\x1b[200~secret\x04")
		if !errors.Is(err, io.EOF) {
			t.Fatalf("Ctrl+D inside paste err = %v, want io.EOF", err)
		}
	})

	t.Run("mapReplacementPromptError_preserves_distinct_categories", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			in       error
			wantCode int
			wantIs   error
		}{
			{"non_interactive", errNoControllingTerminal, clikit.ExitConfig, nil},
			{"canceled", context.Canceled, exitCodeInterrupted, context.Canceled},
			{"deadline", context.DeadlineExceeded, clikit.ExitTempFail, context.DeadlineExceeded},
			{"eof", io.EOF, clikit.ExitFailure, io.EOF},
			{"invalid_input", memohcli.ErrConfirmationInvalidInput, clikit.ExitDataErr, memohcli.ErrConfirmationInvalidInput},
			{"tty_io", errTTYIO, clikit.ExitFailure, errTTYIO},
			{"other_secret_sanitized", errors.New("mc_enr_raw_internal_error"), clikit.ExitFailure, errTTYIO},
		} {
			mapped := mapReplacementPromptError(tc.in)
			if errors.Is(mapped, ErrReplacementDeclined) {
				t.Fatalf("%s must never wrap ErrReplacementDeclined: %v", tc.name, mapped)
			}
			if clikit.ExitCode(mapped) != tc.wantCode {
				t.Fatalf("%s exit code = %d, want %d (err=%v)", tc.name, clikit.ExitCode(mapped), tc.wantCode, mapped)
			}
			if tc.wantIs != nil && !errors.Is(mapped, tc.wantIs) {
				t.Fatalf("%s mapped err %v does not match %v", tc.name, mapped, tc.wantIs)
			}
			if strings.Contains(mapped.Error(), "mc_enr_") {
				t.Fatalf("%s leaked raw secret error: %v", tc.name, mapped)
			}
		}
	})
}
