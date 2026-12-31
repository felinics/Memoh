package cliapp

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestFormatReplacementPrompt(t *testing.T) {
	t.Run("pending registration distinguishes unknown outcome and prior attempt", func(t *testing.T) {
		prompt := formatReplacementPrompt(replacementSummary{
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
		})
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
			"This does not revoke the old machine credential on the server.",
			"Commands are not sandboxed",
			"Replace the local registration? [y/N]: ",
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
			"This does not revoke the old machine credential on the server.",
			"Active team members can run commands",
			"Replace the local registration? [y/N]: ",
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
			"This does not revoke the old machine credential on the server.",
			"Replace the local registration? [y/N]: ",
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
	accepted := []string{
		"y",
		"Y",
		"yes",
		"YES",
		"Yes",
		"yEs",
		"y\n",
		"yes\r\n",
		" y ",
		"  YES  \r\n",
	}
	for _, in := range accepted {
		if !parseConfirmationAnswer(in) {
			t.Errorf("parseConfirmationAnswer(%q) = false, want true", in)
		}
	}

	rejected := []string{
		"",
		" ",
		"   ",
		"\t",
		"\ty\t",
		"n",
		"N",
		"no",
		"NO",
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
	for _, in := range rejected {
		if parseConfirmationAnswer(in) {
			t.Errorf("parseConfirmationAnswer(%q) = true, want false", in)
		}
	}
}

func TestConfirmationCanceledContextReturnsDeclined(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := confirmReplacement(ctx, replacementSummary{
		Kind:       existingKindRegistered,
		NewScope:   "personal",
		NewServer:  "https://new.example.com",
		NewWorkdir: "/tmp/project",
		NewHosting: "systemd",
	})
	if !errors.Is(err, ErrReplacementDeclined) {
		t.Fatalf("expected ErrReplacementDeclined on canceled context, got %v", err)
	}
}
