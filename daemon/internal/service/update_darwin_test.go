//go:build darwin

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/clientdist"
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

func fixtureUpdateDriver(a launchAgent, root string) *darwinUpdateDriver {
	return &darwinUpdateDriver{
		home: root, domain: a.domain, launchctl: a.launchctl, plist: a.plist,
		controlTimeout: a.controlTimeout, bootoutTimeout: a.bootoutTimeout, startTimeout: a.startTimeout,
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

func TestDarwinUpdateWaitForRunningAndRollbackGuard(t *testing.T) {
	t.Run("ActivateService waits through delayed start using independent startTimeout", func(t *testing.T) {
		a, root := loadedAgent(t)
		if err := os.Remove(filepath.Join(root, "loaded")); err != nil {
			t.Fatal(err)
		}
		a.bootoutTimeout = 10 * time.Millisecond
		a.startTimeout = 2 * time.Second
		driver := fixtureUpdateDriver(a, root)

		writeAgentFile(t, filepath.Join(root, "bootstrap_delay"), "")
		writeAgentFile(t, filepath.Join(root, "calls"), "")

		if err := driver.ActivateService(t.Context(), selfupdate.Installation{}, a.launcher, a.launcher); err != nil {
			t.Fatalf("ActivateService delayed bootstrap failed: %v", err)
		}
		calls := readAgentFile(t, filepath.Join(root, "calls"))
		if got := strings.Count(calls, "bootstrap\n"); got != 1 {
			t.Fatalf("bootstrap count = %d; want 1 (%q)", got, calls)
		}
		if got := strings.Count(calls, "print\n"); got < 4 {
			t.Fatalf("expected bounded print polling through delayed bootstrap, got %q", calls)
		}
	})

	t.Run("ActivateService times out when service stays non-running", func(t *testing.T) {
		a, root := loadedAgent(t)
		a.startTimeout = 120 * time.Millisecond
		driver := fixtureUpdateDriver(a, root)
		loaded := strings.Replace(readAgentFile(t, filepath.Join(root, "running")), "state = running", "state = not running", 1)
		writeAgentFile(t, filepath.Join(root, "loaded"), loaded)
		writeAgentFile(t, filepath.Join(root, "calls"), "")
		writeAgentFile(t, filepath.Join(root, "kickstart_never"), "")

		err := driver.ActivateService(t.Context(), selfupdate.Installation{}, a.launcher, a.launcher)
		if !errors.Is(err, errNotRunning) {
			t.Fatalf("ActivateService timeout err = %v; want errNotRunning", err)
		}
		calls := readAgentFile(t, filepath.Join(root, "calls"))
		if got := strings.Count(calls, "print\n"); got < 3 {
			t.Fatalf("expected bounded polling before timeout, got %q", calls)
		}
	})

	t.Run("RunUpdaterTransaction preserves concurrently replaced plist via BeforeRollback", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			makeReplaced func(t *testing.T, a launchAgent, root, original string) string
		}{
			{
				name: "foreign plist",
				makeReplaced: func(_ *testing.T, _ launchAgent, _, _ string) string {
					return "<plist version=\"1.0\"><dict><key>Label</key><string>other</string></dict></plist>\n"
				},
			},
			{
				name: "other workspace owned plist",
				makeReplaced: func(t *testing.T, a launchAgent, root, _ string) string {
					t.Helper()
					otherDir := filepath.Join(root, "other-project")
					if err := os.MkdirAll(otherDir, 0o700); err != nil {
						t.Fatal(err)
					}
					otherReg := registration{
						server:    "https://other.invalid",
						workspace: "wks_01j9bjq7rkf0tbgt3a5c7w2nce",
						workdir:   otherDir,
						fileRoot:  otherDir,
						stateDir:  filepath.Join(root, "state-other"),
					}
					raw, err := encodePlist(a.command(otherReg))
					if err != nil {
						t.Fatal(err)
					}
					return raw
				},
			},
			{
				name: "same-bytes plist with new inode",
				makeReplaced: func(_ *testing.T, _ launchAgent, _, original string) string {
					return original
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, root := loadedAgent(t)
				a.startTimeout = 2 * time.Second
				driver := fixtureUpdateDriver(a, root)

				// Service is currently loaded but not running so ActivateService runs kickstart + waitForRunning.
				loaded := strings.Replace(readAgentFile(t, filepath.Join(root, "running")), "state = running", "state = not running", 1)
				writeAgentFile(t, filepath.Join(root, "loaded"), loaded)

				serviceDir := filepath.Join(root, "service-state")
				if err := os.MkdirAll(serviceDir, 0o700); err != nil {
					t.Fatal(err)
				}
				oldBin := []byte("#!/bin/sh\necho old\n")
				newBin := []byte("#!/bin/sh\necho new\n")
				if err := os.WriteFile(a.launcher, oldBin, 0o700); err != nil { //nolint:gosec // G306: private test executable.
					t.Fatal(err)
				}
				origPlist := readAgentFile(t, a.plist)
				origInfo, err := os.Lstat(a.plist)
				if err != nil {
					t.Fatal(err)
				}

				txDir, tx := prepareDarwinHandingOffTx(t, serviceDir, a.launcher, a.plist, newBin)
				replacedContent := tc.makeReplaced(t, a, root, origPlist)
				writeAgentFile(t, filepath.Join(root, "calls"), "")
				writeAgentFile(t, filepath.Join(root, "kickstart_drift"), "")
				writeAgentFile(t, filepath.Join(root, "start_drift_payload"), replacedContent)

				verifyOK := func(context.Context, string, string, uint64) error { return nil }
				err = selfupdate.RunUpdaterTransaction(t.Context(), serviceDir, tx.ID, driver, verifyOK)
				if err == nil || !strings.Contains(err.Error(), selfupdate.ErrCodeRollbackRequired) || !errors.Is(err, errAgent) {
					t.Fatalf("RunUpdaterTransaction err = %v; want ErrCodeRollbackRequired wrapping errAgent", err)
				}
				// Binary must still be newBin: proves swap succeeded and BeforeRollback aborted BEFORE restoreBinaryAtomic.
				gotBin, readBinErr := os.ReadFile(a.launcher)
				if readBinErr != nil || !bytes.Equal(gotBin, newBin) {
					t.Fatalf("binary was reverted or missing despite BeforeRollback guard: %q (%v)", gotBin, readBinErr)
				}
				// Concurrently replaced plist must be preserved (both bytes and replaced inode).
				if gotPlist := readAgentFile(t, a.plist); gotPlist != replacedContent {
					t.Fatalf("rollback overwrote concurrently replaced plist:\ngot:  %q\nwant: %q", gotPlist, replacedContent)
				}
				afterInfo, statErr := os.Lstat(a.plist)
				if statErr != nil || os.SameFile(origInfo, afterInfo) {
					t.Fatalf("expected replaced plist inode to remain distinct from original (statErr=%v)", statErr)
				}
				// ActivateService must have run once (forward activation), never a second time for rollback.
				if calls := readAgentFile(t, filepath.Join(root, "calls")); strings.Count(calls, "kickstart\n") != 1 {
					t.Fatalf("expected exactly 1 forward kickstart call, got %q", calls)
				}
				finalTx, loadErr := selfupdate.LoadTransaction(txDir)
				if loadErr != nil || finalTx.Phase != selfupdate.PhaseRollbackRequired {
					t.Fatalf("finalTx = (%+v, %v); want PhaseRollbackRequired", finalTx, loadErr)
				}
			})
		}
	})

	t.Run("ConfirmActivation requires running owned service and BeforeRollback fails closed on print error", func(t *testing.T) {
		a, root := loadedAgent(t)
		driver := fixtureUpdateDriver(a, root)
		serviceDir := filepath.Join(root, "service-state")
		if err := os.MkdirAll(serviceDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(a.launcher, []byte("#!/bin/sh\necho old\n"), 0o700); err != nil { //nolint:gosec // G306: private test executable.
			t.Fatal(err)
		}
		_, tx := prepareDarwinHandingOffTx(t, serviceDir, a.launcher, a.plist, []byte("#!/bin/sh\necho new\n"))
		if err := driver.ActivateService(t.Context(), tx.Installation, a.launcher, a.launcher); err != nil {
			t.Fatalf("ActivateService = %v", err)
		}
		if err := driver.ConfirmActivation(t.Context(), tx); err != nil {
			t.Fatalf("ConfirmActivation(running) = %v; want nil", err)
		}

		// Crashed (not running) must NOT be confirmed healthy.
		loadedPath := filepath.Join(root, "loaded")
		origLoaded := readAgentFile(t, loadedPath)
		writeAgentFile(t, loadedPath, strings.Replace(origLoaded, "state = running", "state = not running", 1))
		if err := driver.ConfirmActivation(t.Context(), tx); !errors.Is(err, errNotRunning) {
			t.Fatalf("ConfirmActivation(not running) = %v; want errNotRunning", err)
		}

		// Unloaded must NOT be confirmed healthy.
		if err := os.Remove(loadedPath); err != nil {
			t.Fatal(err)
		}
		if err := driver.ConfirmActivation(t.Context(), tx); !errors.Is(err, errNotRunning) {
			t.Fatalf("ConfirmActivation(unloaded) = %v; want errNotRunning", err)
		}
		writeAgentFile(t, loadedPath, origLoaded)

		// launchctl print failure must fail closed in both ConfirmActivation and BeforeRollback.
		unavailPath := filepath.Join(root, "unavailable")
		writeAgentFile(t, unavailPath, "")
		if err := driver.ConfirmActivation(t.Context(), tx); !errors.Is(err, errLaunchctl) {
			t.Fatalf("ConfirmActivation(unavailable) = %v; want errLaunchctl", err)
		}
		if err := driver.BeforeRollback(t.Context(), tx); !errors.Is(err, errLaunchctl) {
			t.Fatalf("BeforeRollback(unavailable) = %v; want errLaunchctl", err)
		}
		if err := os.Remove(unavailPath); err != nil {
			t.Fatal(err)
		}

		// Same-bytes plist replacement (new inode) must be rejected by both ConfirmActivation and BeforeRollback.
		tmpPlist := a.plist + ".swap"
		writeAgentFile(t, tmpPlist, readAgentFile(t, a.plist))
		if err := os.Rename(tmpPlist, a.plist); err != nil {
			t.Fatal(err)
		}
		if err := driver.ConfirmActivation(t.Context(), tx); !errors.Is(err, errAgent) {
			t.Fatalf("ConfirmActivation(same-bytes new inode) = %v; want errAgent", err)
		}
		if err := driver.BeforeRollback(t.Context(), tx); !errors.Is(err, errAgent) {
			t.Fatalf("BeforeRollback(same-bytes new inode) = %v; want errAgent", err)
		}
		if err := driver.RestoreServiceDef(t.Context(), tx); !errors.Is(err, errAgent) {
			t.Fatalf("RestoreServiceDef(same-bytes new inode) = %v; want errAgent", err)
		}
	})

	t.Run("BeforeRollback stops running candidate via bootoutAndWait and RestoreServiceDef never overwrites drifted plist", func(t *testing.T) {
		a, root := loadedAgent(t)
		driver := fixtureUpdateDriver(a, root)
		serviceDir := filepath.Join(root, "service-state")
		if err := os.MkdirAll(serviceDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(a.launcher, []byte("#!/bin/sh\necho old\n"), 0o700); err != nil { //nolint:gosec // G306: private test executable.
			t.Fatal(err)
		}
		_, tx := prepareDarwinHandingOffTx(t, serviceDir, a.launcher, a.plist, []byte("#!/bin/sh\necho new\n"))
		if err := driver.ActivateService(t.Context(), tx.Installation, a.launcher, a.launcher); err != nil {
			t.Fatalf("ActivateService = %v", err)
		}

		// Running candidate fails to report healthy -> BeforeRollback must boot it out before restore.
		writeAgentFile(t, filepath.Join(root, "calls"), "")
		writeAgentFile(t, filepath.Join(root, "delay"), "")
		if err := driver.BeforeRollback(t.Context(), tx); err != nil {
			t.Fatalf("BeforeRollback(running candidate) = %v; want nil", err)
		}
		calls := readAgentFile(t, filepath.Join(root, "calls"))
		if strings.Count(calls, "bootout\n") != 1 {
			t.Fatalf("BeforeRollback must bootout running candidate once, got %q", calls)
		}
		if _, statErr := os.Stat(filepath.Join(root, "loaded")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("candidate must be unloaded after BeforeRollback, stat err = %v", statErr)
		}

		// Concurrent reload of the service between BeforeRollback and RestoreServiceDef must fail closed.
		writeAgentFile(t, filepath.Join(root, "loaded"), readAgentFile(t, filepath.Join(root, "running")))
		if err := driver.RestoreServiceDef(t.Context(), tx); !errors.Is(err, errAgent) {
			t.Fatalf("RestoreServiceDef(concurrently reloaded) = %v; want errAgent", err)
		}
		if err := os.Remove(filepath.Join(root, "loaded")); err != nil {
			t.Fatal(err)
		}
		if err := driver.RestoreServiceDef(t.Context(), tx); err != nil {
			t.Fatalf("RestoreServiceDef(unloaded and unchanged) = %v; want nil", err)
		}

		// Simulate concurrent plist replacement AFTER BeforeRollback (e.g. during restoreBinaryAtomic).
		foreignPlist := "<plist version=\"1.0\"><dict><key>Label</key><string>other</string></dict></plist>\n"
		tmpPlist := a.plist + ".concurrent"
		writeAgentFile(t, tmpPlist, foreignPlist)
		if err := os.Rename(tmpPlist, a.plist); err != nil {
			t.Fatal(err)
		}
		if err := driver.RestoreServiceDef(t.Context(), tx); !errors.Is(err, errAgent) {
			t.Fatalf("RestoreServiceDef(drifted after BeforeRollback) = %v; want errAgent", err)
		}
		// RestoreServiceDef must NEVER overwrite the concurrently replaced plist.
		if got := readAgentFile(t, a.plist); got != foreignPlist {
			t.Fatalf("RestoreServiceDef overwrote concurrently replaced plist: got %q, want %q", got, foreignPlist)
		}
	})

	t.Run("BeforeRollback fails closed when stopping running candidate fails", func(t *testing.T) {
		a, root := loadedAgent(t)
		a.bootoutTimeout = 100 * time.Millisecond
		driver := fixtureUpdateDriver(a, root)
		serviceDir := filepath.Join(root, "service-state")
		if err := os.MkdirAll(serviceDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(a.launcher, []byte("#!/bin/sh\necho old\n"), 0o700); err != nil { //nolint:gosec // G306: private test executable.
			t.Fatal(err)
		}
		_, tx := prepareDarwinHandingOffTx(t, serviceDir, a.launcher, a.plist, []byte("#!/bin/sh\necho new\n"))
		if err := driver.ActivateService(t.Context(), tx.Installation, a.launcher, a.launcher); err != nil {
			t.Fatalf("ActivateService = %v", err)
		}
		writeAgentFile(t, filepath.Join(root, "pending"), "")
		if err := driver.BeforeRollback(t.Context(), tx); !errors.Is(err, errLaunchctl) {
			t.Fatalf("BeforeRollback(bootout timeout) = %v; want errLaunchctl", err)
		}
	})

	t.Run("BeforeRollback refuses to stop running candidate when backup binary is missing", func(t *testing.T) {
		a, root := loadedAgent(t)
		driver := fixtureUpdateDriver(a, root)
		serviceDir := filepath.Join(root, "service-state")
		if err := os.MkdirAll(serviceDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(a.launcher, []byte("#!/bin/sh\necho old\n"), 0o700); err != nil { //nolint:gosec // G306: private test executable.
			t.Fatal(err)
		}
		_, tx := prepareDarwinHandingOffTx(t, serviceDir, a.launcher, a.plist, []byte("#!/bin/sh\necho new\n"))
		if err := driver.ActivateService(t.Context(), tx.Installation, a.launcher, a.launcher); err != nil {
			t.Fatalf("ActivateService = %v", err)
		}
		if err := os.Remove(tx.BackupPath); err != nil {
			t.Fatal(err)
		}
		writeAgentFile(t, filepath.Join(root, "calls"), "")
		if err := driver.BeforeRollback(t.Context(), tx); err == nil || !strings.Contains(err.Error(), selfupdate.ErrCodeRollbackRequired) {
			t.Fatalf("BeforeRollback(missing backup) = %v; want ErrCodeRollbackRequired", err)
		}
		if calls := readAgentFile(t, filepath.Join(root, "calls")); strings.Contains(calls, "bootout") {
			t.Fatalf("BeforeRollback must not bootout running candidate when backup is missing: %q", calls)
		}
		if _, statErr := os.Stat(filepath.Join(root, "loaded")); statErr != nil {
			t.Fatalf("running candidate must remain loaded when backup is missing: %v", statErr)
		}
	})
}

func prepareDarwinHandingOffTx(t *testing.T, serviceDir, native, plistPath string, newBytes []byte) (string, selfupdate.Transaction) {
	t.Helper()
	platform, binName, ok := selfupdate.PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Fatalf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	const targetVersion = "2.0.1"
	channel, relNum, err := clientdist.ValidateVersion(targetVersion)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(newBytes)
	digest := hex.EncodeToString(sum[:])
	emptyDigest := strings.Repeat("a", 64)
	platforms := []string{"darwin-amd64", "darwin-arm64", "linux-amd64", "linux-arm64", "windows-amd64", "windows-arm64"}
	artifacts := make(map[string]clientdist.Artifact, len(platforms))
	for _, plat := range platforms {
		localName, _ := clientdist.ExpectedBinaryName(plat)
		ext := strings.TrimPrefix(localName, clientdist.ProductName)
		artifacts[plat] = clientdist.Artifact{
			File:   clientdist.ProductName + "-" + targetVersion + "-" + plat + ext,
			Size:   10,
			SHA256: emptyDigest,
		}
	}
	artifacts[platform] = clientdist.Artifact{
		File:   clientdist.ProductName + "-" + targetVersion + "-" + platform + strings.TrimPrefix(binName, clientdist.ProductName),
		Size:   int64(len(newBytes)),
		SHA256: digest,
	}
	manifest := clientdist.Manifest{
		Schema:        clientdist.SchemaVersion,
		Product:       clientdist.ProductName,
		Channel:       channel,
		Version:       targetVersion,
		ClientRelease: strconv.FormatUint(relNum, 10),
		Commit:        strings.Repeat("b", 40),
		Artifacts:     artifacts,
		Installers: clientdist.Installers{
			POSIX:      clientdist.Artifact{File: "install-" + targetVersion + ".sh", Size: 10, SHA256: strings.Repeat("c", 64)},
			PowerShell: clientdist.Artifact{File: "install-" + targetVersion + ".ps1", Size: 10, SHA256: strings.Repeat("d", 64)},
		},
	}
	rawManifest, err := json.Marshal(manifest, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	parsedManifest, err := clientdist.ParseManifest(rawManifest)
	if err != nil {
		t.Fatal(err)
	}
	rel := clientdist.ResolvedRelease{
		BaseURL:  "https://cdn.example.com/cli",
		Manifest: parsedManifest,
	}
	inst := selfupdate.Installation{
		Schema:     1,
		Source:     selfupdate.SourceOSSHTTPS,
		BaseURL:    rel.BaseURL,
		Channel:    clientdist.ChannelStable,
		Platform:   platform,
		Native:     native,
		AutoUpdate: true,
	}
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serviceRoot.Close() })

	tx, txDir, err := selfupdate.CreateTransaction(
		serviceRoot,
		inst,
		"2.0.0",
		selfupdate.Plan{TargetVersion: targetVersion, TargetRelease: relNum, RequiredRelease: relNum, Mandatory: true, Release: rel},
		0,
		plistPath,
	)
	if err != nil {
		t.Fatal(err)
	}
	dl := func(_ context.Context, _ clientdist.ResolvedRelease, _, dstPath string) (int64, string, error) {
		if wErr := os.WriteFile(dstPath, newBytes, 0o700); wErr != nil { //nolint:gosec // G306: private test executable.
			return 0, "", wErr
		}
		return int64(len(newBytes)), digest, nil
	}
	verifyOK := func(context.Context, string, string, uint64) error { return nil }
	if _, err = selfupdate.Stage(t.Context(), txDir, &tx, rel, dl, verifyOK); err != nil {
		t.Fatal(err)
	}
	if err = selfupdate.Backup(txDir, &tx); err != nil {
		t.Fatal(err)
	}
	tx.Phase = selfupdate.PhaseHandingOff
	if err = selfupdate.SaveTransaction(txDir, tx); err != nil {
		t.Fatal(err)
	}
	return txDir, tx
}
