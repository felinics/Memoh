//go:build linux

package service

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLinuxProbeAndCheckOwnedActiveExportedAPI(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfgHome := filepath.Join(base, "config")
	binDir := filepath.Join(base, "bin")
	project := filepath.Join(base, "project")
	for _, d := range []string{cfgHome, binDir, project} {
		if err = os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	launcher := filepath.Join(binDir, "memoh")
	writeFixture(t, launcher, "#!/bin/sh\nexit 1\n")

	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")

	const workspaceID = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	stateDir, err := CanonicalStateDir(workspaceID)
	if err != nil {
		t.Fatalf("CanonicalStateDir failed: %v", err)
	}
	wantStateDir := filepath.Join(cfgHome, "memohd", "service", workspaceID)
	if stateDir != wantStateDir {
		t.Fatalf("CanonicalStateDir = %q, want %q", stateDir, wantStateDir)
	}

	ctx := t.Context()
	if res := ProbeUserManager(ctx, filepath.Join(binDir, "not-memoh")); res.Status != UserManagerError || res.UnitOwnership != UnitUnknown {
		t.Fatalf("invalid launcher ProbeUserManager = %+v, want error/unknown", res)
	}
	if err = CheckOwnedActive(ctx, filepath.Join(binDir, "not-memoh"), 0); !errors.Is(err, errInvalid) {
		t.Fatalf("invalid launcher CheckOwnedActive = %v, want errInvalid", err)
	}

	// Absent unit: probe must remain strictly read-only and CheckOwnedActive must reject.
	_ = ProbeUserManager(ctx, launcher)
	unitDir := filepath.Join(cfgHome, "systemd", "user")
	if _, statErr := os.Lstat(unitDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("ProbeUserManager created systemd unit directory: %v", statErr)
	}
	if err = CheckOwnedActive(ctx, launcher, 0); !errors.Is(err, errUnit) {
		t.Fatalf("absent unit CheckOwnedActive = %v, want errUnit", err)
	}

	// Foreign unit on disk must always report UserManagerError + UnitForeign.
	unitPath := filepath.Join(unitDir, unitName)
	if err = os.MkdirAll(unitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(unitPath, []byte("[Service]\nExecStart=/bin/true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := ProbeUserManager(ctx, launcher); res.Status != UserManagerError || res.UnitOwnership != UnitForeign {
		t.Fatalf("foreign unit ProbeUserManager = %+v, want error/foreign", res)
	}
	if err = CheckOwnedActive(ctx, launcher, 0); !errors.Is(err, errUnit) {
		t.Fatalf("foreign unit CheckOwnedActive = %v, want errUnit", err)
	}

	// Legacy unit without file-root must report UserManagerError + UnitForeign.
	legacy := registration{server: "https://example.invalid", workspace: workspaceID, workdir: project}
	if err = os.WriteFile(unitPath, []byte(legacy.text(launcher)), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := ProbeUserManager(ctx, launcher); res.Status != UserManagerError || res.UnitOwnership != UnitForeign {
		t.Fatalf("legacy unit ProbeUserManager = %+v, want error/foreign", res)
	}
	if err = CheckOwnedActive(ctx, launcher, 0); !errors.Is(err, errUnit) {
		t.Fatalf("legacy unit CheckOwnedActive = %v, want errUnit", err)
	}
}
