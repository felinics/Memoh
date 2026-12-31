//go:build linux

package vault

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLinuxDirectoryResolution(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("DISPLAY", ":1")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	wantDefault := filepath.Join(home, ".local", "state", "memoh", "credentials")
	got, err := FileDirectory()
	if err != nil || got != wantDefault {
		t.Fatalf("default FileDirectory() = %q, %v; want %q", got, err, wantDefault)
	}

	const (
		origin    = "https://connector.example"
		workspace = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	)
	key, err := legacyTargetKey(origin, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(wantDefault, PrivateDirMode); err != nil {
		t.Fatal(err)
	}
	targetPath := filepath.Join(wantDefault, key)
	if err = os.WriteFile(targetPath, []byte("legacy-entry"), PrivateFileMode); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	t.Setenv("DISPLAY", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	res, err := PurgeLegacyTarget(ctx, origin, workspace)
	if err != nil || !res.Removed {
		t.Fatalf("PurgeLegacyTarget() after DISPLAY/XDG_CONFIG_HOME change = (%+v, %v)", res, err)
	}
	if _, statErr := os.Lstat(targetPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("target file remained after purge: %v", statErr)
	}

	custom := filepath.Join(home, "custom-state")
	t.Setenv("XDG_STATE_HOME", custom)
	wantCustom := filepath.Join(custom, "memoh", "credentials")
	got, err = FileDirectory()
	if err != nil || got != wantCustom {
		t.Fatalf("custom FileDirectory() = %q, %v; want %q", got, err, wantCustom)
	}
}

func TestLinuxRejectsInvalidXDGStateHome(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)

	for _, tc := range []struct {
		name  string
		value string
	}{
		{"relative", "relative/state"},
		{"root", "/"},
		{"trailing-slash", root + "/"},
		{"unclean", filepath.Join(root, "a", "..", "b") + "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", tc.value)
			dir, dirErr := FileDirectory()
			if dir != "" || !errors.Is(dirErr, ErrUnavailable) {
				t.Fatalf("FileDirectory() = %q, %v; want ErrUnavailable", dir, dirErr)
			}
			if res, purgeErr := PurgeLegacyTarget(t.Context(), "https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"); res.Removed || !errors.Is(purgeErr, ErrUnavailable) {
				t.Fatalf("PurgeLegacyTarget() = (%+v, %v); want (false, ErrUnavailable)", res, purgeErr)
			}
		})
	}

	t.Run("symlink", func(t *testing.T) {
		realDir := filepath.Join(root, "real")
		if subErr := os.Mkdir(realDir, 0o700); subErr != nil {
			t.Fatal(subErr)
		}
		alias := filepath.Join(root, "alias")
		if subErr := os.Symlink(realDir, alias); subErr != nil {
			t.Fatal(subErr)
		}
		t.Setenv("XDG_STATE_HOME", alias)
		if res, purgeErr := PurgeLegacyTarget(t.Context(), "https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"); res.Removed || !errors.Is(purgeErr, ErrUnavailable) {
			t.Fatalf("PurgeLegacyTarget() on symlink XDG_STATE_HOME = (%+v, %v); want (false, ErrUnavailable)", res, purgeErr)
		}
	})
}
