//go:build linux || darwin

package vault

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

// Use a private temporary tree and synthetic tokens, never the user's state.
func fileState(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	if runtime.GOOS == "linux" {
		t.Setenv("XDG_STATE_HOME", root)
	}
	dir, err := FileDirectory()
	if err != nil || dir == "" {
		t.Fatalf("FileDirectory() = %q, %v", dir, err)
	}
	return dir
}

func TestPurgeLegacyTargetRemovesOnlyExactEntryWithoutReading(t *testing.T) {
	dir := fileState(t)
	ctx := t.Context()
	const (
		origin         = "https://connector.example"
		otherOrigin    = "https://other.example"
		workspace      = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
		otherWorkspace = "wks_01j9bjq7rkf0tbgt3a5c7w2nce"
	)

	// Missing vault directory returns Removed=false, nil and never creates directories.
	res, err := PurgeLegacyTarget(ctx, origin, workspace)
	if err != nil || res.Removed {
		t.Fatalf("PurgeLegacyTarget(missing dir) = (%+v, %v); want (false, nil)", res, err)
	}
	if _, statErr := os.Lstat(dir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("PurgeLegacyTarget created missing directory: %v", statErr)
	}

	if err = os.MkdirAll(dir, PrivateDirMode); err != nil {
		t.Fatal(err)
	}

	// Empty vault directory returns Removed=false, nil.
	res, err = PurgeLegacyTarget(ctx, origin, workspace)
	if err != nil || res.Removed {
		t.Fatalf("PurgeLegacyTarget(missing file) = (%+v, %v); want (false, nil)", res, err)
	}

	key, err := legacyTargetKey(origin, workspace)
	if err != nil {
		t.Fatal(err)
	}
	otherWSKey, err := legacyTargetKey(origin, otherWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	otherOriginKey, err := legacyTargetKey(otherOrigin, workspace)
	if err != nil {
		t.Fatal(err)
	}

	// Legacy payload may be arbitrary bytes (including non-UTF8 or oversized data)
	// because PurgeLegacyTarget must unlink without ever opening or reading contents.
	targetPath := filepath.Join(dir, key)
	otherWSPath := filepath.Join(dir, otherWSKey)
	otherOriginPath := filepath.Join(dir, otherOriginKey)
	unrelatedPath := filepath.Join(dir, "unrelated-note.txt")

	for path, content := range map[string][]byte{
		targetPath:      []byte("opaque-legacy-payload-never-read"),
		otherWSPath:     []byte("sibling-workspace-keep"),
		otherOriginPath: []byte("sibling-origin-keep"),
		unrelatedPath:   []byte("unrelated-keep"),
	} {
		if writeErr := os.WriteFile(path, content, PrivateFileMode); writeErr != nil {
			t.Fatal(writeErr)
		}
	}

	// Canceled context fails closed without deleting anything.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if res, err = PurgeLegacyTarget(canceled, origin, workspace); res.Removed || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("PurgeLegacyTarget(canceled) = (%+v, %v); want (false, ErrUnavailable)", res, err)
	}
	if _, statErr := os.Lstat(targetPath); statErr != nil {
		t.Fatalf("canceled purge modified target: %v", statErr)
	}

	// Purge removes only the exact target file.
	res, err = PurgeLegacyTarget(ctx, origin, workspace)
	if err != nil || !res.Removed {
		t.Fatalf("PurgeLegacyTarget(present) = (%+v, %v); want (true, nil)", res, err)
	}
	if _, statErr := os.Lstat(targetPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("target file remained after purge: %v", statErr)
	}

	// Second purge on the same target is idempotent.
	res, err = PurgeLegacyTarget(ctx, origin, workspace)
	if err != nil || res.Removed {
		t.Fatalf("PurgeLegacyTarget(repeat) = (%+v, %v); want (false, nil)", res, err)
	}

	// Sibling targets and unrelated files remain completely untouched.
	for path, want := range map[string]string{
		otherWSPath:     "sibling-workspace-keep",
		otherOriginPath: "sibling-origin-keep",
		unrelatedPath:   "unrelated-keep",
	} {
		got, readErr := os.ReadFile(path)
		if readErr != nil || string(got) != want {
			t.Fatalf("sibling file %s changed: (%q, %v)", path, got, readErr)
		}
	}
}

func TestPurgeLegacyTargetRejectsUnsafeStorage(t *testing.T) {
	const (
		origin    = "https://connector.example"
		workspace = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	)
	key, err := legacyTargetKey(origin, workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{
		{"file-mode-0640", 0o640},
		{"file-mode-0644", 0o644},
		{"directory-mode-0755", 0o755},
		{"directory-mode-0770", 0o770},
		{"writable-parent", 0o770},
		{"symlink-parent", 0},
		{"symlink-dir", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := testSlot(t, key)
			if writeErr := os.WriteFile(path, []byte("other"), PrivateFileMode); writeErr != nil {
				t.Fatal(writeErr)
			}
			dir := filepath.Dir(path)
			parent := filepath.Dir(dir)
			var (
				prepErr error
				checked string
			)
			switch tc.name {
			case "file-mode-0640", "file-mode-0644":
				checked = path
				prepErr = os.Chmod(path, tc.mode)
			case "directory-mode-0755", "directory-mode-0770":
				checked = dir
				prepErr = os.Chmod(dir, tc.mode)
			case "writable-parent":
				checked = parent
				prepErr = os.Chmod(parent, tc.mode)
			case "symlink-parent":
				realParent := parent + "-real"
				prepErr = os.Rename(parent, realParent)
				if prepErr == nil {
					prepErr = os.Symlink(realParent, parent)
				}
			case "symlink-dir":
				realDir := dir + "-real"
				prepErr = os.Rename(dir, realDir)
				if prepErr == nil {
					prepErr = os.Symlink(realDir, dir)
				}
			}
			if prepErr != nil {
				t.Fatal(prepErr)
			}
			assertRejectedPurge(t, origin, workspace, path, ErrUnavailable)
			if checked != "" {
				st, statErr := os.Lstat(checked)
				if statErr != nil {
					t.Fatalf("stat %s: %v", checked, statErr)
				}
				if st.Mode().Perm() != tc.mode {
					t.Fatalf("storage permissions were mutated: mode=%v want=%v", st.Mode().Perm(), tc.mode)
				}
			}
		})
	}
}

func TestRejectsWrongOwnerMetadata(t *testing.T) {
	selfUID := uint32(os.Geteuid())
	otherUID := selfUID + 1
	if safeDirectory(unix.Stat_t{Uid: otherUID, Mode: 0o700}, true) {
		t.Fatal("accepted private directory owned by another user")
	}
	if safeDirectory(unix.Stat_t{Uid: otherUID, Mode: 0o755}, false) {
		t.Fatal("accepted ancestor directory owned by another user")
	}
	if selfUID != 0 && safeDirectory(unix.Stat_t{Uid: 0, Mode: 0o700}, true) {
		t.Fatal("accepted root-owned private directory for non-root user")
	}
	if !safeDirectory(unix.Stat_t{Uid: 0, Mode: 0o755}, false) {
		t.Fatal("rejected root-owned read-only ancestor directory")
	}
	if safeDirectory(unix.Stat_t{Uid: 0, Mode: 0o777}, false) {
		t.Fatal("accepted non-sticky world-writable root ancestor directory")
	}
	if !safeDirectory(unix.Stat_t{Uid: 0, Mode: 0o777 | unix.S_ISVTX}, false) {
		t.Fatal("rejected sticky root ancestor directory")
	}
	if !safeDirectory(unix.Stat_t{Uid: selfUID, Mode: 0o700}, true) {
		t.Fatal("rejected private directory owned by current user")
	}
	if privateFile(unix.Stat_t{Uid: otherUID, Mode: unix.S_IFREG | 0o600, Nlink: 1}) {
		t.Fatal("accepted credential file owned by another user")
	}
	if privateFile(unix.Stat_t{Uid: selfUID, Mode: unix.S_IFREG | 0o600, Nlink: 2}) {
		t.Fatal("accepted hard-linked credential file")
	}
	if privateFile(unix.Stat_t{Uid: selfUID, Mode: unix.S_IFREG | 0o640, Nlink: 1}) {
		t.Fatal("accepted group-readable credential file")
	}
	if privateFile(unix.Stat_t{Uid: selfUID, Mode: unix.S_IFDIR | 0o600, Nlink: 1}) {
		t.Fatal("accepted directory as credential file")
	}
	if !privateFile(unix.Stat_t{Uid: selfUID, Mode: unix.S_IFREG | 0o600, Nlink: 1}) {
		t.Fatal("rejected valid private regular file")
	}
}

func TestRejectsLinksPipesAndDirectories(t *testing.T) {
	const (
		origin    = "https://connector.example"
		workspace = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	)
	key, err := legacyTargetKey(origin, workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"symlink", "dangling-symlink", "hardlink", "fifo", "directory"} {
		t.Run(kind, func(t *testing.T) {
			path := testSlot(t, key)
			other := filepath.Join(t.TempDir(), "other")
			if writeErr := os.WriteFile(other, []byte("other"), PrivateFileMode); writeErr != nil {
				t.Fatal(writeErr)
			}
			var prepErr error
			switch kind {
			case "symlink":
				prepErr = os.Symlink(other, path)
			case "dangling-symlink":
				prepErr = os.Symlink(filepath.Join(t.TempDir(), "missing"), path)
			case "hardlink":
				prepErr = os.Link(other, path)
			case "fifo":
				prepErr = unix.Mkfifo(path, 0o600)
			case "directory":
				prepErr = os.Mkdir(path, PrivateDirMode)
				if prepErr == nil {
					prepErr = os.WriteFile(filepath.Join(path, "keep"), []byte("keep"), PrivateFileMode)
				}
			}
			if prepErr != nil {
				t.Fatal(prepErr)
			}
			assertRejectedPurge(t, origin, workspace, path, ErrUnavailable)
			if kind == "directory" {
				if _, statErr := os.Lstat(filepath.Join(path, "keep")); statErr != nil {
					t.Fatalf("directory child was deleted: %v", statErr)
				}
			}
		})
	}
}

func testSlot(t *testing.T, key string) string {
	t.Helper()
	dir := fileState(t)
	if err := os.MkdirAll(dir, PrivateDirMode); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, key)
}

func assertRejectedPurge(t *testing.T, origin, workspace, path string, want error) {
	t.Helper()
	if res, err := PurgeLegacyTarget(t.Context(), origin, workspace); res.Removed || !errors.Is(err, want) {
		t.Fatalf("PurgeLegacyTarget() = (%+v, %v); want (false, %v)", res, err, want)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatal("existing entry was removed")
	}
}
