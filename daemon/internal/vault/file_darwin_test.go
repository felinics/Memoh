//go:build darwin

package vault

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestDarwinDirectoryResolutionAndIsolation(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("DISPLAY", ":0")
	t.Chdir(t.TempDir())

	want := filepath.Join(home, "Library", "Application Support", "memoh", "credentials")
	got, err := FileDirectory()
	if err != nil || got != want {
		t.Fatalf("FileDirectory() = %q, %v; want %q", got, err, want)
	}
	if _, statErr := os.Lstat(filepath.Join(home, "Library")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("FileDirectory() created directory: %v", statErr)
	}

	for _, tc := range []struct {
		name  string
		value string
	}{
		{"empty", ""},
		{"relative", "relative/home"},
		{"root", "/"},
		{"trailing-slash", home + "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", tc.value)
			dir, dirErr := FileDirectory()
			if dir != "" || !errors.Is(dirErr, ErrUnavailable) {
				t.Fatalf("FileDirectory() = %q, %v; want ErrUnavailable", dir, dirErr)
			}
			if _, purgeErr := PurgeLegacyTarget(t.Context(), "https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"); !errors.Is(purgeErr, ErrUnavailable) {
				t.Fatalf("PurgeLegacyTarget() = %v; want ErrUnavailable", purgeErr)
			}
		})
	}

	t.Run("symlink-home", func(t *testing.T) {
		aliasRoot, aliasErr := filepath.EvalSymlinks(t.TempDir())
		if aliasErr != nil {
			t.Fatal(aliasErr)
		}
		alias := filepath.Join(aliasRoot, "home-link")
		if linkErr := os.Symlink(home, alias); linkErr != nil {
			t.Fatal(linkErr)
		}
		t.Setenv("HOME", alias)
		if res, purgeErr := PurgeLegacyTarget(t.Context(), "https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"); res.Removed || !errors.Is(purgeErr, ErrUnavailable) {
			t.Fatalf("PurgeLegacyTarget() on symlink HOME = (%+v, %v); want (false, ErrUnavailable)", res, purgeErr)
		}
	})
}

func TestDarwinACLEnforcement(t *testing.T) {
	const (
		origin    = "https://connector.example"
		workspace = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	)
	key, err := legacyTargetKey(origin, workspace)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("deny-only-ancestor-allowed", func(t *testing.T) {
		dir := fileState(t)
		parent := filepath.Dir(dir)
		if e := os.MkdirAll(dir, PrivateDirMode); e != nil {
			t.Fatal(e)
		}
		targetPath := filepath.Join(dir, key)
		if e := os.WriteFile(targetPath, []byte("legacy-entry"), PrivateFileMode); e != nil {
			t.Fatal(e)
		}
		setVaultTestACL(t, parent, "group:everyone deny delete")
		ctx := t.Context()
		res, e := PurgeLegacyTarget(ctx, origin, workspace)
		if e != nil || !res.Removed {
			t.Fatalf("PurgeLegacyTarget() rejected deny-only ancestor ACL: (%+v, %v)", res, e)
		}
		if _, statErr := os.Lstat(targetPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("target remained after purge: %v", statErr)
		}
	})

	for _, tc := range []struct {
		name   string
		target string
		entry  string
		mode   os.FileMode
	}{
		{"allow-ancestor", "parent", "group:everyone allow readattr", os.ModeDir | 0o700},
		{"allow-private-dir", "dir", "group:everyone allow readattr", os.ModeDir | 0o700},
		{"deny-private-dir", "dir", "group:everyone deny delete", os.ModeDir | 0o700},
		{"allow-file", "file", "group:everyone allow readattr", 0o600},
		{"deny-file", "file", "group:everyone deny delete", 0o600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := fileState(t)
			if e := os.MkdirAll(dir, PrivateDirMode); e != nil {
				t.Fatal(e)
			}
			path := filepath.Join(dir, key)
			if e := os.WriteFile(path, []byte("legacy-entry"), PrivateFileMode); e != nil {
				t.Fatal(e)
			}
			aclPath := path
			switch tc.target {
			case "parent":
				aclPath = filepath.Dir(dir)
			case "dir":
				aclPath = dir
			}
			setVaultTestACL(t, aclPath, tc.entry)
			st, statErr := os.Lstat(aclPath)
			if statErr != nil {
				t.Fatalf("stat %s: %v", aclPath, statErr)
			}
			if st.Mode() != tc.mode {
				t.Fatalf("expected mode %v with ACL attached, got %v", tc.mode, st.Mode())
			}
			assertRejectedPurge(t, origin, workspace, path, ErrUnavailable)
		})
	}
}

func setVaultTestACL(t *testing.T, path, entry string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/bin/chmod", "+a", entry, path) //nolint:gosec // G204: fixed /bin/chmod binary with test-local ACL entry and temp path.
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("chmod +a %q %s: %v: %s", entry, path, err, out)
	}
	t.Cleanup(func() {
		clearCmd := exec.CommandContext(context.WithoutCancel(t.Context()), "/bin/chmod", "-N", path) //nolint:gosec // G204: fixed /bin/chmod binary clearing ACL on test temp path.
		_ = clearCmd.Run()
	})
}
