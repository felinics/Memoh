//go:build linux

package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
)

func TestLinuxUpdateDriverRejectsLegacyUnitAndActivatesActiveUnit(t *testing.T) {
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
			m, args, root := fixture(t)
			subProject := filepath.Join(args[5], "sub")
			if err := os.Mkdir(subProject, 0o700); err != nil {
				t.Fatal(err)
			}
			newDir := filepath.Join(root, "bin-next")
			if err := os.Mkdir(newDir, 0o700); err != nil {
				t.Fatal(err)
			}
			newNative := filepath.Join(newDir, "memoh")
			writeFixture(t, newNative, "#!/bin/sh\nexit 1\n")

			legacyReg := registration{
				server:    args[1],
				workspace: args[3],
				workdir:   subProject,
				fileRoot:  tc.legacyRoot(subProject),
			}
			legacyText := legacyReg.text(m.launcher)
			if err := publishUnit(m.unit, legacyText); err != nil {
				t.Fatal(err)
			}

			driver := linuxUpdateDriver{systemctl: m.systemctl, unit: m.unit, env: m.env}
			if err := driver.ActivateService(t.Context(), selfupdate.Installation{}, m.launcher, m.launcher); !errors.Is(err, errUnit) {
				t.Fatalf("same-binary ActivateService accepted legacy unit: %v", err)
			}
			if err := driver.ActivateService(t.Context(), selfupdate.Installation{}, m.launcher, newNative); !errors.Is(err, errUnit) {
				t.Fatalf("new-binary ActivateService accepted legacy unit: %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, "calls")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("legacy unit activation invoked systemctl: %v", err)
			}
			got, err := os.ReadFile(m.unit)
			if err != nil || string(got) != legacyText {
				t.Fatalf("legacy unit modified by ActivateService: %q (%v)", got, err)
			}
		})
	}

	t.Run("active unit", func(t *testing.T) {
		m, args, root := fixture(t)
		newDir := filepath.Join(root, "bin-next")
		if err := os.Mkdir(newDir, 0o700); err != nil {
			t.Fatal(err)
		}
		newNative := filepath.Join(newDir, "memoh")
		writeFixture(t, newNative, "#!/bin/sh\nexit 1\n")

		activeReg := registration{
			server:    args[1],
			workspace: args[3],
			workdir:   args[5],
			fileRoot:  args[5],
		}
		if err := publishUnit(m.unit, activeReg.text(m.launcher)); err != nil {
			t.Fatal(err)
		}
		driver := linuxUpdateDriver{systemctl: m.systemctl, unit: m.unit, env: m.env}
		if err := driver.ActivateService(t.Context(), selfupdate.Installation{}, m.launcher, m.launcher); err != nil {
			t.Fatalf("same-binary ActivateService failed: %v", err)
		}
		if err := driver.ActivateService(t.Context(), selfupdate.Installation{}, m.launcher, newNative); err != nil {
			t.Fatalf("new-binary ActivateService failed: %v", err)
		}
		got, err := os.ReadFile(m.unit)
		want := "ExecStart=" + newNative + " daemon run " + strings.Join(activeReg.flags(), " ")
		if err != nil || !strings.Contains(string(got), want) {
			t.Fatalf("updated unit = %q, want %q (%v)", got, want, err)
		}
	})
}

func TestLinuxUpdateDriverStartUpdaterValidatesActiveUnit(t *testing.T) {
	m, args, root := fixture(t)
	runLog := filepath.Join(root, "systemd-run-calls")
	fakeRun := filepath.Join(root, "systemd-run")
	writeFixture(t, fakeRun, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \""+runLog+"\"\n")

	tx := selfupdate.Transaction{
		ID:           selfupdate.NewTransactionID(),
		Installation: selfupdate.Installation{Native: m.launcher},
	}
	driver := linuxUpdateDriver{systemctl: m.systemctl, systemdRun: fakeRun, unit: m.unit, env: m.env}

	// Missing unit must not invoke systemd-run.
	if err := driver.StartUpdater(t.Context(), tx, m.launcher); !errors.Is(err, errUnit) {
		t.Fatalf("missing unit StartUpdater = %v, want errUnit", err)
	}
	// Legacy unit without file root must not invoke systemd-run.
	legacy := registration{server: args[1], workspace: args[3], workdir: args[5]}
	if err := publishUnit(m.unit, legacy.text(m.launcher)); err != nil {
		t.Fatal(err)
	}
	if err := driver.StartUpdater(t.Context(), tx, m.launcher); !errors.Is(err, errUnit) {
		t.Fatalf("legacy unit StartUpdater = %v, want errUnit", err)
	}
	if _, err := os.Stat(runLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("StartUpdater invoked systemd-run for invalid unit: %v", err)
	}

	// Active owned unit allows StartUpdater.
	active := registration{server: args[1], workspace: args[3], workdir: args[5], fileRoot: args[5]}
	if err := os.WriteFile(m.unit, []byte(active.text(m.launcher)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := driver.StartUpdater(t.Context(), tx, m.launcher); err != nil {
		t.Fatalf("active unit StartUpdater failed: %v", err)
	}
	calls, err := os.ReadFile(runLog)
	if err != nil || !strings.Contains(string(calls), "--unit="+updateUnitPref+tx.ID) {
		t.Fatalf("unexpected systemd-run calls: %q (%v)", calls, err)
	}
}
