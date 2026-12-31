//go:build darwin

package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

		driver := darwinUpdateDriver{home: root, domain: a.domain, launchctl: a.launchctl, plist: a.plist}
		if err = driver.ActivateService(t.Context(), selfupdate.Installation{}, a.launcher, a.launcher); err != nil {
			t.Fatalf("same-binary ActivateService failed: %v", err)
		}

		// Update the fake launchctl running template to expect the replacement binary after bootout+bootstrap.
		runningPath := filepath.Join(root, "running")
		writeAgentFile(t, runningPath, strings.ReplaceAll(readAgentFile(t, runningPath), a.launcher, newNative))
		if err = driver.ActivateService(t.Context(), selfupdate.Installation{}, a.launcher, newNative); err != nil {
			t.Fatalf("new-binary ActivateService failed: %v", err)
		}
		nextAgent := a
		nextAgent.launcher = newNative
		checkAgentPlist(t, nextAgent, args)
	})
}
