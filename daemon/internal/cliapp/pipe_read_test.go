package cliapp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/portalenrollment"
)

func portalEnrollmentToken(t *testing.T) string {
	t.Helper()
	raw, _, _, err := portalenrollment.GenerateToken(testPairEnv)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	return raw
}

func withShortPipeReadTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := tokenPipeReadTimeout
	tokenPipeReadTimeout = d
	t.Cleanup(func() { tokenPipeReadTimeout = prev })
}

// assertPipeClosed uses Read instead of Stat so closure checks are portable
// across POSIX and Windows (Go's File.Read returns os.ErrClosed before OS syscalls),
// wrapped in a bounded watchdog so a regression leaving the pipe open cannot hang.
func assertPipeClosed(t *testing.T, f *os.File) {
	t.Helper()
	errCh := make(chan error, 1)
	go func() {
		var one [1]byte
		_, err := f.Read(one[:])
		errCh <- err
	}()
	select {
	case err := <-errCh:
		if !errors.Is(err, os.ErrClosed) {
			t.Fatalf("expected pipe to be closed (os.ErrClosed), got err=%v", err)
		}
	case <-time.After(500 * time.Millisecond):
		_ = f.Close()
		select {
		case drainErr := <-errCh:
			t.Fatalf("expected pipe to be closed, but Read blocked (drain=%v)", drainErr)
		case <-time.After(500 * time.Millisecond):
			t.Fatal("expected pipe to be closed, but Read blocked (drain timed out)")
		}
	}
}

// runPipeReadWatchdog runs readTokenPipeContext under an independent watchdog so
// any regression to an unbounded blocking read fails promptly instead of hanging.
func runPipeReadWatchdog(ctx context.Context, t *testing.T, r, w *os.File) (string, error) {
	t.Helper()
	const maxWait = 2 * time.Second
	type res struct {
		got string
		err error
	}
	done := make(chan res, 1)
	go func() {
		g, e := readTokenPipeContext(ctx, r)
		done <- res{got: g, err: e}
	}()
	select {
	case out := <-done:
		return out.got, out.err
	case <-time.After(maxWait):
		if w != nil {
			_ = w.Close()
		}
		_ = r.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
		t.Fatalf("readTokenPipeContext hung past watchdog %v", maxWait)
		return "", nil
	}
}

func TestReadTokenPipeHeldWriterAndBoundedErrors(t *testing.T) {
	t.Run("returns immediately on LF even when write end stays open", func(t *testing.T) {
		for _, ending := range []string{"\n", "\r\n"} {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = w.Close(); _ = r.Close() })

			token := portalEnrollmentToken(t)
			if _, wErr := w.WriteString(token + ending); wErr != nil {
				t.Fatal(wErr)
			}
			got, err := runPipeReadWatchdog(t.Context(), t, r, w)
			if err != nil || got != token {
				t.Fatalf("readTokenPipeContext(%q) = (%q, %v), want (%q, nil)", ending, got, err, token)
			}
			assertPipeClosed(t, r)
		}
	})

	t.Run("times out boundedly when writer stays open without data or newline", func(t *testing.T) {
		withShortPipeReadTimeout(t, 150*time.Millisecond)
		token := portalEnrollmentToken(t)
		for name, payload := range map[string]string{
			"empty_held_writer":        "",
			"unterminated_held_writer": token,
		} {
			t.Run(name, func(t *testing.T) {
				r, w, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = w.Close(); _ = r.Close() }()
				if payload != "" {
					if _, wErr := w.WriteString(payload); wErr != nil {
						t.Fatal(wErr)
					}
				}
				got, err := runPipeReadWatchdog(t.Context(), t, r, w)
				if got != "" || clikit.ExitCode(err) != clikit.ExitConfig {
					t.Fatalf("%s = (%q, %v exit=%d), want ExitConfig", name, got, err, clikit.ExitCode(err))
				}
				msg := err.Error() + " " + hintOf(err)
				if !strings.Contains(msg, "timed out") || !strings.Contains(msg, "not used") || !strings.Contains(msg, setupHint) {
					t.Fatalf("%s diagnostic missing expected guidance: %q", name, msg)
				}
				if payload != "" && strings.Contains(msg, payload) {
					t.Fatalf("%s leaked token in diagnostic: %q", name, msg)
				}
				assertPipeClosed(t, r)
			})
		}
	})

	t.Run("stops promptly on context cancellation with held writer", func(t *testing.T) {
		withShortPipeReadTimeout(t, 5*time.Second)
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = w.Close(); _ = r.Close() }()
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(60 * time.Millisecond)
			cancel()
		}()
		got, err := runPipeReadWatchdog(ctx, t, r, w)
		if got != "" || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled pipe read = (%q, %v), want context.Canceled", got, err)
		}
		assertPipeClosed(t, r)
	})

	t.Run("rejects empty closed pipe and overflow with held writer without hanging", func(t *testing.T) {
		rEmpty, wEmpty, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_ = wEmpty.Close()
		defer func() { _ = rEmpty.Close() }()
		got, err := runPipeReadWatchdog(t.Context(), t, rEmpty, nil)
		if got != "" || clikit.ExitCode(err) != clikit.ExitConfig || !strings.Contains(err.Error(), "empty") || !strings.Contains(err.Error(), "not used") || hintOf(err) != setupHint {
			t.Fatalf("empty closed pipe = (%q, %v hint=%q), want ExitConfig empty+setupHint", got, err, hintOf(err))
		}
		assertPipeClosed(t, rEmpty)

		rOver, wOver, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = wOver.Close(); _ = rOver.Close() }()
		oversize := portalEnrollmentToken(t) + strings.Repeat("x", maxCredentialBytes+16)
		if _, wErr := wOver.WriteString(oversize); wErr != nil {
			t.Fatal(wErr)
		}
		got, err = runPipeReadWatchdog(t.Context(), t, rOver, wOver)
		if got != "" || clikit.ExitCode(err) != clikit.ExitConfig || !strings.Contains(err.Error(), "too long") || hintOf(err) != setupHint {
			t.Fatalf("oversize held pipe = (%q, %v hint=%q), want ExitConfig too long+setupHint", got, err, hintOf(err))
		}
		if strings.Contains(err.Error()+hintOf(err), "mc_penr_") {
			t.Fatal("oversize diagnostic disclosed token prefix")
		}
		assertPipeClosed(t, rOver)
	})
}

func TestReplacementSetupPipeReadInvariants(t *testing.T) {
	setupBound := func(t *testing.T) (*replaceFixture, *fakePairingServer, registration, pairing) {
		t.Helper()
		f := newReplaceFixture(t)
		svc, srv := newSequencedPairingServer(t, replaceNewWS)
		oldReg := registration{
			Server:    srv.URL,
			Connector: "https://connector.example",
			Workspace: replaceOldWS,
			Workdir:   f.project,
		}
		f.seedBoundRegistration(oldReg, false)
		p := pairing{
			scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
			server:    srv.URL,
			connector: oldReg.Connector,
			name:      "box-replace",
			workdir:   f.otherProj,
		}
		return f, svc, oldReg, p
	}

	t.Run("accepts replacement immediately with held pipe write end", func(t *testing.T) {
		f, svc, _, p := setupBound(t)
		f.confirmErr = nil
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = w.Close(); _ = r.Close() }()
		token := enrollmentToken(t)
		if _, wErr := w.WriteString(token + "\n"); wErr != nil {
			t.Fatal(wErr)
		}
		done := make(chan error, 1)
		go func() {
			done <- f.runSetup(t.Context(), p, r, io.Discard, io.Discard)
		}()
		select {
		case runErr := <-done:
			if runErr != nil {
				t.Fatalf("replacement setup with held pipe writer failed: %v", runErr)
			}
		case <-time.After(8 * time.Second):
			_ = w.Close()
			_ = r.Close()
			select {
			case drainErr := <-done:
				t.Fatalf("replacement setup with held writer hung past watchdog (drain=%v)", drainErr)
			case <-time.After(time.Second):
				t.Fatal("replacement setup with held writer hung past watchdog (drain timed out)")
			}
		}
		if svc.calls.Load() != 1 {
			t.Fatalf("redeem calls = %d, want 1", svc.calls.Load())
		}
		if got, ok, rErr := f.readReg(); rErr != nil || !ok || got.Workspace != replaceNewWS {
			t.Fatalf("new registration not published: (%+v, %t, %v)", got, ok, rErr)
		}
		if _, exists, rErr := f.readStaged(); rErr != nil || exists {
			t.Fatalf("staged replacement remained: exists=%t err=%v", exists, rErr)
		}
	})

	t.Run("negative pipe inputs exit boundedly without redeeming or leaving staged state", func(t *testing.T) {
		withShortPipeReadTimeout(t, 150*time.Millisecond)
		for _, tc := range []struct {
			name        string
			makeStdin   func(t *testing.T) (*os.File, func())
			wantErrSub  string
			wantExit    int
			confirmErr  error
			checkUnread string
		}{
			{
				name: "decline_n_leaves_stdin_unread",
				makeStdin: func(t *testing.T) (*os.File, func()) {
					t.Helper()
					return credentialPipe(t, "mc_enr_unused\n"), func() {}
				},
				confirmErr:  ErrReplacementDeclined,
				wantExit:    clikit.ExitFailure,
				checkUnread: "mc_enr_unused\n",
			},
			{
				name: "cancel_ctrl_c_leaves_stdin_unread",
				makeStdin: func(t *testing.T) (*os.File, func()) {
					t.Helper()
					return credentialPipe(t, "mc_enr_unused\n"), func() {}
				},
				confirmErr:  &clikit.ExitError{Code: exitCodeInterrupted, Err: context.Canceled},
				wantExit:    exitCodeInterrupted,
				checkUnread: "mc_enr_unused\n",
			},
			{
				name: "early_eof_empty_pipe",
				makeStdin: func(t *testing.T) (*os.File, func()) {
					t.Helper()
					r, w, err := os.Pipe()
					if err != nil {
						t.Fatal(err)
					}
					_ = w.Close()
					return r, func() { _ = r.Close() }
				},
				wantErrSub: "empty",
				wantExit:   clikit.ExitConfig,
			},
			{
				name: "held_writer_no_data_timeout",
				makeStdin: func(t *testing.T) (*os.File, func()) {
					t.Helper()
					r, w, err := os.Pipe()
					if err != nil {
						t.Fatal(err)
					}
					return r, func() { _ = w.Close(); _ = r.Close() }
				},
				wantErrSub: "timed out",
				wantExit:   clikit.ExitConfig,
			},
			{
				name: "oversize_token_pipe",
				makeStdin: func(t *testing.T) (*os.File, func()) {
					t.Helper()
					return credentialPipe(t, portalEnrollmentToken(t)+strings.Repeat("a", maxCredentialBytes+16)+"\n"), func() {}
				},
				wantErrSub: "too long",
				wantExit:   clikit.ExitConfig,
			},
			{
				name: "non_pipe_regular_file",
				makeStdin: func(t *testing.T) (*os.File, func()) {
					t.Helper()
					file, err := os.CreateTemp(t.TempDir(), "not-a-pipe")
					if err != nil {
						t.Fatal(err)
					}
					return file, func() { _ = file.Close() }
				},
				wantErrSub: "pipe",
				wantExit:   clikit.ExitConfig,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f, svc, oldReg, p := setupBound(t)
				f.confirmErr = tc.confirmErr
				stdin, cleanup := tc.makeStdin(t)
				defer cleanup()
				var out, diag bytes.Buffer
				done := make(chan error, 1)
				go func() {
					done <- f.runSetup(t.Context(), p, stdin, &out, &diag)
				}()
				var err error
				select {
				case err = <-done:
				case <-time.After(4 * time.Second):
					cleanup()
					select {
					case drainErr := <-done:
						t.Fatalf("%s hung past watchdog (drain=%v)", tc.name, drainErr)
					case <-time.After(time.Second):
						t.Fatalf("%s hung past watchdog (drain timed out)", tc.name)
					}
				}
				if err == nil {
					t.Fatalf("%s unexpectedly succeeded", tc.name)
				}
				if gotExit := clikit.ExitCode(err); gotExit != tc.wantExit {
					t.Fatalf("%s exit=%d (err=%v), want %d", tc.name, gotExit, err, tc.wantExit)
				}
				if tc.wantErrSub != "" {
					if !strings.Contains(err.Error(), tc.wantErrSub) || hintOf(err) != setupHint {
						t.Fatalf("%s err=%q hint=%q, want substr %q and setupHint", tc.name, err.Error(), hintOf(err), tc.wantErrSub)
					}
				}
				if tc.checkUnread != "" {
					unread, rErr := io.ReadAll(stdin)
					if rErr != nil || string(unread) != tc.checkUnread {
						t.Fatalf("%s unread=%q err=%v, want %q", tc.name, string(unread), rErr, tc.checkUnread)
					}
				}
				if svc.calls.Load() != 0 {
					t.Fatalf("%s redeemed %d times, want 0", tc.name, svc.calls.Load())
				}
				if got, ok, rErr := f.readReg(); rErr != nil || !ok || got != oldReg {
					t.Fatalf("%s mutated old registration: (%+v, %t, %v)", tc.name, got, ok, rErr)
				}
				if _, exists, rErr := f.readStaged(); rErr != nil || exists {
					t.Fatalf("%s left staged replacement: exists=%t err=%v", tc.name, exists, rErr)
				}
			})
		}
	})
}
