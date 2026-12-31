//go:build darwin

package vault

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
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
			if checkErr := CheckAvailable(t.Context()); !errors.Is(checkErr, ErrUnavailable) {
				t.Fatalf("CheckAvailable() = %v; want ErrUnavailable", checkErr)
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
		if checkErr := CheckAvailable(t.Context()); !errors.Is(checkErr, ErrUnavailable) {
			t.Fatalf("CheckAvailable() on symlink HOME = %v; want ErrUnavailable", checkErr)
		}
		target, targetErr := NewTarget("https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd")
		if targetErr != nil {
			t.Fatal(targetErr)
		}
		if storeErr := target.Store(t.Context(), pairingToken(t)); !errors.Is(storeErr, ErrUnavailable) {
			t.Fatalf("Store() on symlink HOME = %v; want ErrUnavailable", storeErr)
		}
	})
}

func TestDarwinExclusivePublishAndTargetReopen(t *testing.T) {
	dir := fileState(t)
	ctx := t.Context()
	first, err := NewTarget("https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd")
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewTarget("https://other.example", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd")
	if err != nil {
		t.Fatal(err)
	}
	firstToken := pairingToken(t)
	secondToken := pairingToken(t)
	if err = first.Store(ctx, firstToken); err != nil {
		t.Fatal(err)
	}
	if err = first.Store(ctx, secondToken); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate Store() = %v; want ErrExists", err)
	}
	if _, err = second.Load(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unpaired target Load() = %v; want ErrNotFound", err)
	}
	if err = second.Store(ctx, secondToken); err != nil {
		t.Fatal(err)
	}
	gotFirst, err := first.Load(ctx)
	if err != nil || gotFirst != firstToken {
		t.Fatalf("first Load() = %v", err)
	}
	gotSecond, err := second.Load(ctx)
	if err != nil || gotSecond != secondToken {
		t.Fatalf("second Load() = %v", err)
	}
	names, err := os.ReadDir(dir)
	if err != nil || len(names) != 2 {
		t.Fatalf("unexpected entries in %s: %v", dir, err)
	}
}

func TestDarwinACLEnforcement(t *testing.T) {
	token, _, _, err := crypto.GenerateStructuredToken("mc_wk_test", 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("deny-only-ancestor-allowed", func(t *testing.T) {
		dir := fileState(t)
		parent := filepath.Dir(dir)
		if e := os.MkdirAll(parent, 0o700); e != nil {
			t.Fatal(e)
		}
		setVaultTestACL(t, parent, "group:everyone deny delete")
		ctx := t.Context()
		if e := CheckAvailable(ctx); e != nil {
			t.Fatalf("CheckAvailable() rejected deny-only ancestor ACL: %v", e)
		}
		target, e := NewTarget("https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd")
		if e != nil {
			t.Fatal(e)
		}
		if e = target.Store(ctx, token); e != nil {
			t.Fatalf("Store() rejected deny-only ancestor ACL: %v", e)
		}
		got, e := target.Load(ctx)
		if e != nil || got != token {
			t.Fatalf("Load() rejected deny-only ancestor ACL: %v", e)
		}
		if e = target.Remove(ctx); e != nil {
			t.Fatalf("Remove() rejected deny-only ancestor ACL: %v", e)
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
			ctx := t.Context()
			target, e := NewTarget("https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd")
			if e != nil {
				t.Fatal(e)
			}
			if e = target.Store(ctx, token); e != nil {
				t.Fatal(e)
			}
			path := filepath.Join(dir, target.key)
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
			assertRejectedSlot(t, target.key, path, ErrUnavailable)
			if tc.target != "file" {
				if checkErr := CheckAvailable(ctx); !errors.Is(checkErr, ErrUnavailable) {
					t.Fatalf("CheckAvailable() = %v; want ErrUnavailable", checkErr)
				}
				if storeErr := target.Store(ctx, token); !errors.Is(storeErr, ErrUnavailable) {
					t.Fatalf("Store() = %v; want ErrUnavailable", storeErr)
				}
			}
			if inv, inspectErr := Inspect(ctx); !errors.Is(inspectErr, ErrUnavailable) || inv.Count() != 0 {
				t.Fatalf("Inspect() with ACL = (%d, %v); want (0, ErrUnavailable)", inv.Count(), inspectErr)
			}
			if removeErr := target.RemoveIfUnchanged(ctx, Version{fingerprint: "posix:v1:0:0:0:0:0"}); !errors.Is(removeErr, ErrUnavailable) {
				t.Fatalf("RemoveIfUnchanged() with ACL = %v; want ErrUnavailable", removeErr)
			}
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
