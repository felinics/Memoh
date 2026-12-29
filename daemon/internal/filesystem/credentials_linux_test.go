package filesystem

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestCredentialDirectoryCannotBeShared(t *testing.T) {
	home := t.TempDir()
	private := filepath.Join(home, ".agents")
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", private)
	state := t.TempDir()
	reject := func(root string) {
		t.Helper()
		if err := CheckCredentialBoundary(root); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("preflight accepted %s: %v", root, err)
		}
		f, err := Open(root, state, "", "")
		if f != nil {
			_ = f.Close()
		}
		if !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("shared %s: %v", root, err)
		}
	}
	reject(home) // No pairing yet.
	dir := filepath.Join(private, "memoh", "credentials")
	child := filepath.Join(dir, "child")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(home, "alias")
	if err := os.Symlink(private, alias); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{home, dir, child, alias} {
		reject(root)
	}
	project := t.TempDir()
	files, err := Open(project, state, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = files.Close() }()
	files.homeDir = func() (string, error) { return home, nil }
	if _, err = files.Do(t.Context(), Request{Action: Stat, Path: "~/.agents"}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("credential directory reachable via user context: %v", err)
	}
}
