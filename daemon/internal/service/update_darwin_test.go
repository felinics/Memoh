//go:build darwin

package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
)

func TestEncodeOneShotPlistOmitsKeepAlive(t *testing.T) {
	text, err := encodeOneShotPlist("ai.memoh.client.update.0123456789abcdef", []string{"/tmp/upd/memoh", "__self-update", "--transaction", "0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "<key>RunAtLoad</key><true/>") {
		t.Fatalf("expected RunAtLoad=true in one-shot plist:\n%s", text)
	}
	if strings.Contains(text, "KeepAlive") {
		t.Fatalf("one-shot updater plist must not set KeepAlive:\n%s", text)
	}
}

func TestDarwinUpdateDriverRejectsLegacyPlistAndActivatesActivePlist(t *testing.T) {
	for _, tc := range []struct {
		name       string
		legacyRoot func(project string) string
	}{
		{
			name:       "missing file root",
			legacyRoot: func(string) string { return "" },
		},
		{
			name:       "mismatched file root",
			legacyRoot: filepath.Dir,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, args, root := agentFixture(t)
			subProject := filepath.Join(args[5], "sub")
			if err := os.Mkdir(subProject, 0o700); err != nil {
				t.Fatal(err)
			}
			newDir := filepath.Join(root, "Client Next", "bin")
			if err := os.MkdirAll(newDir, 0o700); err != nil {
				t.Fatal(err)
			}
			newNative := filepath.Join(newDir, "memoh")
			if err := os.WriteFile(newNative, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil { //nolint:gosec // G306: owner-only executable fixture in a private temporary directory.
				t.Fatal(err)
			}

			legacyReg := registration{
				server:    args[1],
				workspace: args[3],
				workdir:   subProject,
				fileRoot:  tc.legacyRoot(subProject),
				stateDir:  args[9],
			}
			if err := os.MkdirAll(filepath.Dir(a.plist), 0o700); err != nil {
				t.Fatal(err)
			}
			legacyText, err := encodePlist(a.command(legacyReg))
			if err != nil {
				t.Fatal(err)
			}
			writeAgentFile(t, a.plist, legacyText)

			driver := darwinUpdateDriver{home: root, domain: a.domain, launchctl: a.launchctl, plist: a.plist}
			if err = driver.ActivateService(t.Context(), selfupdate.Installation{}, a.launcher, a.launcher); !errors.Is(err, errAgent) {
				t.Fatalf("same-binary ActivateService accepted legacy plist: %v", err)
			}
			if err = driver.ActivateService(t.Context(), selfupdate.Installation{}, a.launcher, newNative); !errors.Is(err, errAgent) {
				t.Fatalf("new-binary ActivateService accepted legacy plist: %v", err)
			}
			if _, err = os.Stat(filepath.Join(root, "calls")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("legacy plist activation invoked launchctl: %v", err)
			}
			if readAgentFile(t, a.plist) != legacyText {
				t.Fatal("legacy plist modified by ActivateService")
			}
		})
	}

	t.Run("active plist", func(t *testing.T) {
		a, args, root := agentFixture(t)
		newDir := filepath.Join(root, "Client Next", "bin")
		if err := os.MkdirAll(newDir, 0o700); err != nil {
			t.Fatal(err)
		}
		newNative := filepath.Join(newDir, "memoh")
		if err := os.WriteFile(newNative, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil { //nolint:gosec // G306: owner-only executable fixture in a private temporary directory.
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(a.plist), 0o700); err != nil {
			t.Fatal(err)
		}
		activeReg := registration{
			server:    args[1],
			workspace: args[3],
			workdir:   args[5],
			fileRoot:  args[5],
			stateDir:  args[9],
		}
		activeText, err := encodePlist(a.command(activeReg))
		if err != nil {
			t.Fatal(err)
		}
		writeAgentFile(t, a.plist, activeText)

		driver := fixtureUpdateDriver(a, root)
		if err = driver.ActivateService(t.Context(), selfupdate.Installation{}, a.launcher, a.launcher); err != nil {
			t.Fatalf("same-binary ActivateService failed: %v", err)
		}

		// Update the fake launchctl running template to expect the replacement binary after bootout+bootstrap.
		runningPath := filepath.Join(root, "running")
		writeAgentFile(t, runningPath, strings.ReplaceAll(readAgentFile(t, runningPath), a.launcher, newNative))
		writeAgentFile(t, filepath.Join(root, "delay"), "")
		writeAgentFile(t, filepath.Join(root, "calls"), "")
		if err = driver.ActivateService(t.Context(), selfupdate.Installation{}, a.launcher, newNative); err != nil {
			t.Fatalf("new-binary ActivateService failed: %v", err)
		}
		checkDelayedReplacement(t, root)
		nextAgent := a
		nextAgent.launcher = newNative
		checkAgentPlist(t, nextAgent, args)
	})
}

func fixtureUpdateDriver(a launchAgent, root string) darwinUpdateDriver {
	return darwinUpdateDriver{
		home: root, domain: a.domain, launchctl: a.launchctl, plist: a.plist,
		controlTimeout: a.controlTimeout, bootoutTimeout: a.bootoutTimeout,
		bootoutPollInitial: a.bootoutPollInitial, bootoutPollMax: a.bootoutPollMax,
	}
}

func TestDarwinUpdateInterruptedBeforeRename(t *testing.T) {
	a, root := loadedAgent(t)
	if err := os.Remove(filepath.Join(root, "loaded")); err != nil {
		t.Fatal(err)
	}
	before := readAgentFile(t, a.plist)
	writeAgentFile(t, filepath.Join(root, "cancel_absent"), "")
	next := filepath.Join(root, "next", "memoh")
	if err := os.Mkdir(filepath.Dir(next), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, next, "#!/bin/sh\nexit 1\n")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Allow the command result, state result and pre-read check to pass.
	// Cancel at the recheck after the final plist read.
	checks := 0
	ctx = cancelOnFile{ctx, func() {
		checks++
		if checks == 4 {
			cancel()
		}
	}, filepath.Join(root, "cancel_now")}
	driver := fixtureUpdateDriver(a, root)
	err := driver.ActivateService(ctx, selfupdate.Installation{}, a.launcher, next)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted replacement returned %v", err)
	}
	if calls := readAgentFile(t, filepath.Join(root, "calls")); calls != "print\n" {
		t.Fatalf("unexpected launchctl sequence: %q", calls)
	}
	checkPriorAgentFiles(t, a, before)
}

func TestDarwinUpdateInterruptedRollback(t *testing.T) {
	for _, stage := range []string{"print", "bootstrap"} {
		for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
			t.Run(stage+"/"+want.Error(), func(t *testing.T) {
				a, root := loadedAgent(t)
				driver := fixtureUpdateDriver(a, root)
				next := filepath.Join(root, "next", "memoh")
				if err := os.Mkdir(filepath.Dir(next), 0o700); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, next, "#!/bin/sh\nexit 1\n")
				before := readAgentFile(t, a.plist)
				writeAgentFile(t, filepath.Join(root, "fail_rename"), "")
				writeAgentFile(t, filepath.Join(root, "interrupt_"+stage), "")
				marker := filepath.Join(root, "cancel_now")
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				if errors.Is(want, context.Canceled) {
					go func() {
						ticker := time.NewTicker(5 * time.Millisecond)
						defer ticker.Stop()
						for {
							select {
							case <-ctx.Done():
								return
							case <-ticker.C:
								if _, err := os.Stat(marker); err == nil {
									cancel()
									return
								}
							}
						}
					}()
				}
				err := driver.ActivateService(ctx, selfupdate.Installation{}, a.launcher, next)
				if !errors.Is(err, want) {
					t.Fatalf("interrupted rollback returned %v, want %v", err, want)
				}
				if _, statErr := os.Stat(marker); statErr != nil {
					t.Fatalf("rollback did not reach %s: %v", stage, statErr)
				}
				calls := "print\nbootout\n" + strings.Repeat("print\n", 2)
				if stage == "bootstrap" {
					calls += "bootstrap\n"
				}
				if got := readAgentFile(t, filepath.Join(root, "calls")); got != calls {
					t.Fatalf("unexpected rollback sequence: %q", got)
				}
				checkPriorAgentFiles(t, a, before)
			})
		}
	}
}

func checkPriorAgentFiles(t *testing.T, a launchAgent, before string) {
	t.Helper()
	if readAgentFile(t, a.plist) != before {
		t.Fatal("overwrote the original plist")
	}
	if entries, err := os.ReadDir(filepath.Dir(a.plist)); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected files after failed update: %v, %v", entries, err)
	}
}

func TestDarwinUpdatePreservesPriorAgent(t *testing.T) {
	rollbackCalls := "print\nbootout\n" + strings.Repeat("print\n", 2)
	for _, tc := range []struct {
		mode, calls string
		want        error
	}{
		{"unavailable", "print\n", errLaunchctl},
		{"foreign", "print\n", errAgent},
		{"swap_initial", "print\n", errAgent},
		{"swap_wait", "print\nbootout\nprint\n", errAgent},
		{"takeover", rollbackCalls, errAgent},
		{"rollback", rollbackCalls + "bootstrap\n", errAgent},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			a, root := loadedAgent(t)
			driver := fixtureUpdateDriver(a, root)
			next := filepath.Join(root, "next", "memoh")
			if err := os.Mkdir(filepath.Dir(next), 0o700); err != nil {
				t.Fatal(err)
			}
			writeFixture(t, next, "#!/bin/sh\nexit 1\n")
			before := readAgentFile(t, a.plist)
			loaded := filepath.Join(root, "loaded")
			switch tc.mode {
			case "foreign":
				writeAgentFile(t, loaded, strings.Replace(readAgentFile(t, loaded), a.launcher, "/other", 1))
			case "swap_initial", "swap_wait":
				if tc.mode == "swap_initial" {
					if err := os.Remove(loaded); err != nil {
						t.Fatal(err)
					}
				}
				writeAgentFile(t, filepath.Join(root, "swap_absent"), before)
			case "rollback", "takeover":
				writeAgentFile(t, filepath.Join(root, "fail_rename"), "")
				if tc.mode == "takeover" {
					writeAgentFile(t, filepath.Join(root, "takeover"), before)
				}
			default:
				writeAgentFile(t, filepath.Join(root, tc.mode), "")
			}
			err := driver.ActivateService(t.Context(), selfupdate.Installation{}, a.launcher, next)
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "private-value") {
				t.Fatalf("activation returned %v, want %v", err, tc.want)
			}
			if calls := readAgentFile(t, filepath.Join(root, "calls")); calls != tc.calls {
				t.Fatalf("unexpected manager calls: %q, want %q", calls, tc.calls)
			}
			checkPriorAgentFiles(t, a, before)
		})
	}
}
