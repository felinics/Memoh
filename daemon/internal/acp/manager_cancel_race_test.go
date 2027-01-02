//go:build unix

package acp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func waitForChildPID(t *testing.T, pidFile string) int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			if trimmed := strings.TrimSpace(string(data)); trimmed != "" {
				pid, pErr := strconv.Atoi(trimmed)
				if pErr != nil || pid <= 0 {
					t.Fatalf("invalid child pid %q: %v", trimmed, pErr)
				}
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for child subprocess to write PID file %s", pidFile)
	return 0
}

func assertChildProcessDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if sigErr := syscall.Kill(pid, 0); errors.Is(sigErr, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("child subprocess pid %d survived canceled Open", pid)
}

// TestManagerCloseBeforeOpenRegistrationKillsSubprocess verifies P1-1:
//  1. Close(bridgeID) arriving before registerBridge aborts Open and kills the OS child.
//  2. CloseAll() arriving before registerBridge (including after a prior Close tombstone
//     was cleared) advances Manager.generation so the stale Open still aborts and kills the OS child.
//  3. Close(bridgeID) arriving before Open even starts prevents subprocess spawn.
func TestManagerCloseBeforeOpenRegistrationKillsSubprocess(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		action func(mgr *Manager, id string)
	}{
		{
			name: "concurrent_close_before_register",
			action: func(mgr *Manager, id string) {
				if closeErr := mgr.Close(id); closeErr != nil {
					t.Errorf("concurrent Close(%q): %v", id, closeErr)
				}
			},
		},
		{
			name: "close_then_closeall_disconnect_before_register",
			action: func(mgr *Manager, id string) {
				_ = mgr.Close(id)
				mgr.CloseAll()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			pidFile := filepath.Join(dir, "child.pid")
			script := filepath.Join(dir, "hold.sh")
			if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%d' \"$$\" > \""+pidFile+"\"\nexec sleep 30\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			mgr := NewManager(dir)
			bridgeID := "acp_race_" + tc.name
			var spawnedPID int
			mgr.beforeRegister = func(id string) {
				if id != bridgeID {
					return
				}
				spawnedPID = waitForChildPID(t, pidFile)
				tc.action(mgr, id)
			}
			err := mgr.Open(t.Context(), bridgeID, OpenSpec{
				Command: "/bin/sh",
				Args:    []string{script},
			}, Observer{})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Open(%s) = %v, want context.Canceled", tc.name, err)
			}
			if spawnedPID <= 0 {
				t.Fatal("beforeRegister did not observe valid child PID")
			}
			mgr.mu.Lock()
			_, stillRegistered := mgr.bridges[bridgeID]
			_, tombstoneLeft := mgr.canceled[bridgeID]
			mgr.mu.Unlock()
			if stillRegistered || tombstoneLeft {
				t.Fatalf("unexpected manager state: registered=%t tombstone=%t", stillRegistered, tombstoneLeft)
			}
			assertChildProcessDead(t, spawnedPID)
		})
	}

	t.Run("close_before_open_prevents_spawn", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		mgr := NewManager(dir)
		preClosedID := "acp_closed_before_open"
		if closeErr := mgr.Close(preClosedID); closeErr != nil {
			t.Fatalf("pre-Close: %v", closeErr)
		}
		marker := filepath.Join(dir, "must-not-run")
		preErr := mgr.Open(t.Context(), preClosedID, OpenSpec{
			Command: "/bin/sh",
			Args:    []string{"-c", "touch " + marker},
		}, Observer{})
		if !errors.Is(preErr, context.Canceled) {
			t.Fatalf("Open after pre-Close = %v, want context.Canceled", preErr)
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatal("Open spawned subprocess despite prior Close tombstone")
		}
	})
}
