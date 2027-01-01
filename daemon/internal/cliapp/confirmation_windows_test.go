//go:build windows

package cliapp

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
)

type fakeConsoleStep struct {
	rec     consoleInputRecord
	pause   bool
	pollErr error
	readErr error
}

type fakeWindowsConsole struct {
	steps    []fakeConsoleStep
	idx      int
	out      strings.Builder
	writeErr error
}

func (f *fakeWindowsConsole) writeText(text string) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	f.out.WriteString(text)
	return nil
}

func (f *fakeWindowsConsole) pollReady(timeoutMS uint32) (bool, error) {
	if f.idx >= len(f.steps) {
		return false, nil
	}
	step := f.steps[f.idx]
	if step.pollErr != nil {
		return false, step.pollErr
	}
	if step.pause {
		if timeoutMS == 0 {
			f.steps[f.idx].pause = false
			return false, nil
		}
		f.idx++
		return f.pollReady(timeoutMS)
	}
	return true, nil
}

func (f *fakeWindowsConsole) readRecord(rec *consoleInputRecord) (uint32, error) {
	for f.idx < len(f.steps) && f.steps[f.idx].pause {
		f.idx++
	}
	if f.idx >= len(f.steps) {
		return 0, nil
	}
	step := f.steps[f.idx]
	f.idx++
	if step.readErr != nil {
		return 0, step.readErr
	}
	*rec = step.rec
	return 1, nil
}

func keyDownStep(ch rune) fakeConsoleStep {
	return fakeConsoleStep{
		rec: consoleInputRecord{
			eventType:   winConsoleKeyEvent,
			keyDown:     1,
			repeatCount: 1,
			unicodeChar: uint16(ch),
		},
	}
}

func TestConfirmationWindowsConsoleAdapter(t *testing.T) {
	defaultYesPrompt := confirmationPrompt{
		Body:       "Context line\n",
		Question:   "Replace the local registration?",
		DefaultYes: true,
	}
	defaultNoPrompt := confirmationPrompt{
		Body:       "Context line\n",
		Question:   "Reuse this account and team?",
		DefaultYes: false,
	}

	t.Run("ignores_non_key_key_up_and_modifiers_and_echoes_controlled_option", func(t *testing.T) {
		cio := &fakeWindowsConsole{
			steps: []fakeConsoleStep{
				{pause: true}, // empty pre-prompt queue
				{rec: consoleInputRecord{eventType: 0x0002, keyDown: 1, unicodeChar: 'n'}},             // mouse event ignored
				{rec: consoleInputRecord{eventType: winConsoleKeyEvent, keyDown: 0, unicodeChar: 'n'}}, // key-up ignored
				{rec: consoleInputRecord{eventType: winConsoleKeyEvent, keyDown: 1, unicodeChar: 0}},   // pure Shift/Ctrl ignored
				keyDownStep('n'),
				{pause: true},
				keyDownStep('\b'),
				{pause: true},
				keyDownStep('y'),
				{pause: true},
				keyDownStep('\r'),
			},
		}
		needCRLF := false
		accepted, err := runWindowsConfirmationSession(t.Context(), cio, defaultYesPrompt, &needCRLF)
		if err != nil || !accepted || !needCRLF {
			t.Fatalf("got (%t, %v, crlf=%t), want (true, nil, true)", accepted, err, needCRLF)
		}
		out := cio.out.String()
		if !strings.Contains(out, "Replace the local registration? [Y/n]: n\b \by") {
			t.Fatalf("unexpected controlled echo output: %q", out)
		}
	})

	t.Run("default_yes_and_default_no_empty_enter", func(t *testing.T) {
		cioYes := &fakeWindowsConsole{steps: []fakeConsoleStep{{pause: true}, keyDownStep('\r')}}
		needCRLF := false
		accepted, err := runWindowsConfirmationSession(t.Context(), cioYes, defaultYesPrompt, &needCRLF)
		if err != nil || !accepted {
			t.Fatalf("default yes empty Enter = (%t, %v), want (true, nil)", accepted, err)
		}

		cioNo := &fakeWindowsConsole{steps: []fakeConsoleStep{{pause: true}, keyDownStep('\r')}}
		needCRLF = false
		accepted, err = runWindowsConfirmationSession(t.Context(), cioNo, defaultNoPrompt, &needCRLF)
		if err != nil || accepted {
			t.Fatalf("default no empty Enter = (%t, %v), want (false, nil)", accepted, err)
		}
		if !strings.Contains(cioNo.out.String(), "Reuse this account and team? [y/N]: ") {
			t.Fatalf("unexpected reuse prompt: %q", cioNo.out.String())
		}
	})

	t.Run("pre_prompt_drain_ignores_queued_newline_and_discards_half_line", func(t *testing.T) {
		cioLine := &fakeWindowsConsole{
			steps: []fakeConsoleStep{
				keyDownStep('\r'),
				keyDownStep('\n'),
				{pause: true},
				keyDownStep('n'),
				keyDownStep('\r'),
			},
		}
		needCRLF := false
		accepted, err := runWindowsConfirmationSession(t.Context(), cioLine, defaultYesPrompt, &needCRLF)
		if err != nil || accepted {
			t.Fatalf("pre-queued CRLF must not trigger default yes: (%t, %v)", accepted, err)
		}
		if !strings.Contains(cioLine.out.String(), confirmationPreInputLineMsg) {
			t.Fatalf("missing pre-prompt ignored message: %q", cioLine.out.String())
		}

		cioPart := &fakeWindowsConsole{
			steps: []fakeConsoleStep{
				keyDownStep('a'),
				keyDownStep('b'),
				{pause: true},
				keyDownStep('\r'),
				keyDownStep('\n'), // CRLF tail of discard must not auto-accept DefaultYes!
				keyDownStep('n'),
				keyDownStep('\r'),
			},
		}
		needCRLF = false
		accepted, err = runWindowsConfirmationSession(t.Context(), cioPart, defaultYesPrompt, &needCRLF)
		if err != nil || accepted {
			t.Fatalf("pre-queued partial line discard failed: (%t, %v)", accepted, err)
		}
		if !strings.Contains(cioPart.out.String(), confirmationPreInputPartMsg) {
			t.Fatalf("missing pre-prompt discard message: %q", cioPart.out.String())
		}
	})

	t.Run("repeated_yy_secret_paste_and_repeat_count_cap", func(t *testing.T) {
		secret := "mc_enr_win_secret_token"
		steps := make([]fakeConsoleStep, 0, 6+len(secret)+3)
		steps = append(steps, fakeConsoleStep{pause: true}, keyDownStep('y'), fakeConsoleStep{pause: true}, keyDownStep('y'), fakeConsoleStep{pause: true}, keyDownStep('\r'))
		for _, r := range secret {
			steps = append(steps, keyDownStep(r))
		}
		steps = append(steps, keyDownStep('\r'), keyDownStep('n'), keyDownStep('\r'))

		cio := &fakeWindowsConsole{steps: steps}
		needCRLF := false
		accepted, err := runWindowsConfirmationSession(t.Context(), cio, defaultYesPrompt, &needCRLF)
		if err != nil || accepted {
			t.Fatalf("yy + secret paste + n = (%t, %v), want (false, nil)", accepted, err)
		}
		out := cio.out.String()
		if strings.Contains(out, "mc_enr_") || strings.Contains(out, secret) {
			t.Fatalf("secret leaked in Windows console output: %q", out)
		}
		if strings.Count(out, "Please enter y or n and press Enter.") != 2 {
			t.Fatalf("expected 2 retry notices, got output: %q", out)
		}

		cioCap := &fakeWindowsConsole{
			steps: []fakeConsoleStep{
				{pause: true},
				{rec: consoleInputRecord{
					eventType:   winConsoleKeyEvent,
					keyDown:     1,
					repeatCount: uint16(maxConfirmationDrainBytes + 5),
					unicodeChar: 'y',
				}},
			},
		}
		needCRLF = false
		if _, capErr := runWindowsConfirmationSession(t.Context(), cioCap, defaultYesPrompt, &needCRLF); !errors.Is(capErr, memohcli.ErrConfirmationInvalidInput) {
			t.Fatalf("repeatCount overflow err = %v, want ErrConfirmationInvalidInput", capErr)
		}
	})

	t.Run("ctrl_c_ctrl_d_ctrl_z_and_console_io_error_classification", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			steps   []fakeConsoleStep
			wantErr error
			wantMap func(error) bool
		}{
			{
				name:    "ctrl_c",
				steps:   []fakeConsoleStep{{pause: true}, keyDownStep(0x03)},
				wantErr: context.Canceled,
				wantMap: func(err error) bool {
					return errors.Is(err, context.Canceled) && clikit.ExitCode(err) == exitCodeInterrupted && !errors.Is(err, ErrReplacementDeclined)
				},
			},
			{
				name:    "ctrl_d",
				steps:   []fakeConsoleStep{{pause: true}, keyDownStep(0x04)},
				wantErr: io.EOF,
				wantMap: func(err error) bool { return errors.Is(err, io.EOF) && !errors.Is(err, ErrReplacementDeclined) },
			},
			{
				name:    "ctrl_z",
				steps:   []fakeConsoleStep{{pause: true}, keyDownStep(0x1a)},
				wantErr: io.EOF,
				wantMap: func(err error) bool { return errors.Is(err, io.EOF) && !errors.Is(err, ErrReplacementDeclined) },
			},
			{
				name:    "poll_error_is_tty_io_not_eof",
				steps:   []fakeConsoleStep{{pause: true}, {pollErr: errTTYIO}},
				wantErr: errTTYIO,
				wantMap: func(err error) bool {
					return errors.Is(err, errTTYIO) && !errors.Is(err, io.EOF) && !errors.Is(err, ErrReplacementDeclined)
				},
			},
			{
				name:    "read_error_is_tty_io_not_eof",
				steps:   []fakeConsoleStep{{pause: true}, {readErr: errTTYIO}},
				wantErr: errTTYIO,
				wantMap: func(err error) bool {
					return errors.Is(err, errTTYIO) && !errors.Is(err, io.EOF) && !errors.Is(err, ErrReplacementDeclined)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cio := &fakeWindowsConsole{steps: tc.steps}
				needCRLF := false
				_, err := runWindowsConfirmationSession(t.Context(), cio, defaultYesPrompt, &needCRLF)
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("%s err = %v, want %v", tc.name, err, tc.wantErr)
				}
				mapped := mapReplacementPromptError(err)
				if !tc.wantMap(mapped) {
					t.Fatalf("%s mapped err = %v (exit=%d) failed classification", tc.name, mapped, clikit.ExitCode(mapped))
				}
			})
		}
	})
}
