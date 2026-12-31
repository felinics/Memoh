//go:build linux || darwin

package vault

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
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

func pairingToken(t *testing.T) string {
	t.Helper()
	token, _, _, err := crypto.GenerateStructuredToken("mc_wk_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestPersistentPairing(t *testing.T) {
	dir := fileState(t)
	ctx := t.Context()
	const (
		origin    = "https://connector.example"
		workspace = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	)
	target, err := NewTarget(origin, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err = CheckAvailable(ctx); err != nil {
		t.Fatal(err)
	}
	names, err := os.ReadDir(dir)
	if err != nil || len(names) != 0 {
		t.Fatal("preflight left a record", err)
	}
	token := pairingToken(t)
	if err = target.Store(ctx, token); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, target.key)
	for name, want := range map[string]os.FileMode{dir: os.ModeDir | 0o700, path: 0o600} {
		st, e := os.Lstat(name)
		if e != nil || st.Mode() != want {
			t.Fatal("unexpected credential permissions", e)
		}
		var ust unix.Stat_t
		if e = unix.Lstat(name, &ust); e != nil || int(ust.Uid) != os.Geteuid() {
			t.Fatal("unexpected credential owner", e)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	wantContent := append([]byte(target.key+"\n"), []byte(token)...)
	if !bytes.Equal(data, wantContent) {
		t.Fatal("credential file must contain only target digest, newline, and token")
	}
	if bytes.Contains(data, []byte("mc_enr_")) || bytes.Contains(data, []byte(origin)) {
		t.Fatal("credential file leaked enrollment prefix or connector origin")
	}
	otherConnector, err := NewTarget("https://other.example", workspace)
	if err != nil {
		t.Fatal(err)
	}
	if _, e := otherConnector.Load(ctx); !errors.Is(e, ErrNotFound) {
		t.Fatal("paired with another connector")
	}
	otherWorkspace, err := NewTarget(origin, "wks_01j9bjq7rkf0tbgt3a5c7w2nce")
	if err != nil {
		t.Fatal(err)
	}
	if _, e := otherWorkspace.Load(ctx); !errors.Is(e, ErrNotFound) {
		t.Fatal("paired with another workspace")
	}
	otherToken := pairingToken(t)
	if err = otherWorkspace.Store(ctx, otherToken); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(dir, otherConnector.key)
	if err = os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	assertRejectedSlot(t, otherConnector.key, moved, ErrInvalid)
	if err = os.Rename(moved, path); err != nil {
		t.Fatal(err)
	}
	if got, e := target.Load(ctx); e != nil || got != token {
		t.Fatal("failed to reopen pairing", e)
	}
	if err = target.Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if _, e := target.Load(ctx); !errors.Is(e, ErrNotFound) {
		t.Fatal("pairing remained after removal")
	}
	if got, e := otherWorkspace.Load(ctx); e != nil || got != otherToken {
		t.Fatal("unpairing removed another target", e)
	}
}

func TestExclusivePairing(t *testing.T) {
	dir := fileState(t)
	ctx := t.Context()
	target := Target{key: strings.Repeat("a", keySize)}
	if _, err := target.Load(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty vault: %v", err)
	}
	type result struct {
		token string
		err   error
	}
	results := make(chan result, 8)
	for range cap(results) {
		token := pairingToken(t)
		go func() { results <- result{token, target.Store(ctx, token)} }()
	}
	var winner string
	for range cap(results) {
		r := <-results
		switch {
		case r.err == nil && winner == "":
			winner = r.token
		case !errors.Is(r.err, ErrExists):
			t.Fatalf("expected a single winner: %v", r.err)
		}
	}
	if err := target.Store(ctx, pairingToken(t)); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate store overwrote existing pairing: %v", err)
	}
	got, err := target.Load(ctx)
	if err != nil || winner == "" || got != winner {
		t.Fatalf("published record is incomplete or replaced: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err = target.Store(canceled, pairingToken(t)); !errors.Is(err, ErrUnavailable) {
		t.Fatal("canceled store", err)
	}
	if err = target.Remove(canceled); !errors.Is(err, ErrUnavailable) {
		t.Fatal("canceled unpair", err)
	}
	fd, err := openVault(ctx, target.key, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	if err = publish(canceled, fd, strings.Repeat("b", keySize), []byte(winner)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("canceled publication: %v", err)
	}
	names, err := os.ReadDir(dir)
	if err != nil || len(names) != 1 || names[0].Name() != target.key {
		t.Fatalf("unexpected residual entries: %v", err)
	}
}

func TestRejectsInvalidRecords(t *testing.T) {
	key := strings.Repeat("a", keySize)
	token := pairingToken(t)
	enrollment, _, _, err := crypto.GenerateStructuredToken("mc_enr_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"empty":            nil,
		"truncated":        []byte(key + "\n" + token[:len(token)-4]),
		"oversize":         make([]byte, maxRecord+1),
		"unbound":          []byte(token),
		"wrong target":     []byte(strings.Repeat("b", keySize) + "\n" + token),
		"invalid token":    []byte(key + "\nmc_wk_invalid"),
		"enrollment token": []byte(key + "\n" + enrollment),
		"extra record":     []byte(key + "\n" + token + "\n" + token),
	} {
		t.Run(name, func(t *testing.T) {
			path := testSlot(t, key)
			if e := os.WriteFile(path, data, 0o600); e != nil {
				t.Fatal(e)
			}
			assertRejectedSlot(t, key, path, ErrInvalid)
		})
	}
}

func TestRejectsUnsafeStorage(t *testing.T) {
	key := strings.Repeat("a", keySize)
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := testSlot(t, key)
			if err := os.WriteFile(path, []byte("other"), 0o600); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Dir(path)
			parent := filepath.Dir(dir)
			var (
				err     error
				checked string
			)
			switch tc.name {
			case "file-mode-0640", "file-mode-0644":
				checked = path
				err = os.Chmod(path, tc.mode)
			case "directory-mode-0755", "directory-mode-0770":
				checked = dir
				err = os.Chmod(dir, tc.mode)
			case "writable-parent":
				checked = parent
				err = os.Chmod(parent, tc.mode)
			case "symlink-parent":
				realParent := parent + "-real"
				err = os.Rename(parent, realParent)
				if err == nil {
					err = os.Symlink(realParent, parent)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			assertRejectedSlot(t, key, path, ErrUnavailable)
			if checked != "" {
				st, statErr := os.Lstat(checked)
				if statErr != nil {
					t.Fatalf("stat %s: %v", checked, statErr)
				}
				if st.Mode().Perm() != tc.mode {
					t.Fatalf("storage permissions were mutated: mode=%v want=%v", st.Mode().Perm(), tc.mode)
				}
			}
			if tc.mode != 0o640 && tc.mode != 0o644 && !errors.Is(CheckAvailable(t.Context()), ErrUnavailable) {
				t.Fatal("unsafe directory passed the preflight")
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
	key := strings.Repeat("a", keySize)
	for _, kind := range []string{"symlink", "hardlink", "fifo", "directory"} {
		t.Run(kind, func(t *testing.T) {
			path := testSlot(t, key)
			other := filepath.Join(t.TempDir(), "other")
			if err := os.WriteFile(other, []byte("other"), 0o600); err != nil {
				t.Fatal(err)
			}
			var err error
			switch kind {
			case "symlink":
				err = os.Symlink(other, path)
			case "hardlink":
				err = os.Link(other, path)
			case "fifo":
				err = unix.Mkfifo(path, 0o600)
			case "directory":
				err = os.Mkdir(path, 0o700)
			}
			if err != nil {
				t.Fatal(err)
			}
			assertRejectedSlot(t, key, path, ErrUnavailable)
		})
	}
}

func testSlot(t *testing.T, key string) string {
	t.Helper()
	dir := fileState(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, key)
}

func assertRejectedSlot(t *testing.T, key, path string, want error) {
	t.Helper()
	if got, err := get(t.Context(), key); got != nil || !errors.Is(err, want) {
		t.Fatalf("unsafe read: %v", err)
	}
	if err := remove(t.Context(), key); !errors.Is(err, want) {
		t.Fatalf("unsafe removal: %v", err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatal("existing entry was removed")
	}
}

func TestInspectInventoryAndNonSecretMetadata(t *testing.T) {
	dir := fileState(t)
	ctx := t.Context()

	// Missing vault directory returns empty inventory and does not create directories.
	inv, err := Inspect(ctx)
	if err != nil || inv.Count() != 0 {
		t.Fatalf("Inspect(missing dir) = (%d, %v); want (0, nil)", inv.Count(), err)
	}
	if _, statErr := os.Lstat(dir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Inspect created vault directory: %v", statErr)
	}

	if err = os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	inv, err = Inspect(ctx)
	if err != nil || inv.Count() != 0 {
		t.Fatalf("Inspect(empty dir) = (%d, %v); want (0, nil)", inv.Count(), err)
	}

	first, err := NewTarget("https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd")
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewTarget("https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2nce")
	if err != nil {
		t.Fatal(err)
	}
	firstToken := pairingToken(t)
	secondToken := pairingToken(t)
	if err = first.Store(ctx, firstToken); err != nil {
		t.Fatal(err)
	}

	// Temporary, probe, and non-64-hex files are ignored by Inspect.
	for _, ignored := range []string{
		".probe-" + first.key,
		".tmp-12345",
		"not-a-hex-key",
		strings.ToUpper(first.key),
	} {
		if err = os.WriteFile(filepath.Join(dir, ignored), []byte("ignored"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	inv, err = Inspect(ctx)
	if err != nil || inv.Count() != 1 {
		t.Fatalf("Inspect(single entry) = (%d, %v); want (1, nil)", inv.Count(), err)
	}
	v1, ok := inv.Lookup(first)
	if !ok || v1 == (Version{}) {
		t.Fatalf("Lookup(first) = (%+v, %t); want non-empty, true", v1, ok)
	}
	if strings.Contains(v1.fingerprint, firstToken) {
		t.Fatal("Version fingerprint leaked secret token")
	}
	if _, ok = inv.Lookup(second); ok {
		t.Fatal("Lookup(second) unexpectedly succeeded before Store")
	}

	if err = second.Store(ctx, secondToken); err != nil {
		t.Fatal(err)
	}
	inv, err = Inspect(ctx)
	if err != nil || inv.Count() != 2 {
		t.Fatalf("Inspect(two entries) = (%d, %v); want (2, nil)", inv.Count(), err)
	}
	v1Again, ok1 := inv.Lookup(first)
	v2, ok2 := inv.Lookup(second)
	if !ok1 || !ok2 || v1Again != v1 || v2 == v1 || v2 == (Version{}) {
		t.Fatalf("unexpected inventory versions: v1=%+v v1Again=%+v v2=%+v", v1, v1Again, v2)
	}
}

func TestInspectFailsClosedOnUnsafeEntriesAndVault(t *testing.T) {
	key := strings.Repeat("a", keySize)
	for _, tc := range []struct {
		kind string
		mode os.FileMode
	}{
		{"symlink", 0},
		{"dangling-symlink", 0},
		{"hardlink", 0},
		{"fifo", 0},
		{"directory", 0},
		{"mode-0640", 0o640},
		{"mode-0644", 0o644},
		{"dir-0755", 0o755},
		{"symlink-parent", 0},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			path := testSlot(t, key)
			other := filepath.Join(t.TempDir(), "other")
			if err := os.WriteFile(other, []byte("other"), 0o600); err != nil {
				t.Fatal(err)
			}
			var err error
			switch tc.kind {
			case "symlink":
				err = os.Symlink(other, path)
			case "dangling-symlink":
				err = os.Symlink(filepath.Join(t.TempDir(), "missing"), path)
			case "hardlink":
				err = os.Link(other, path)
			case "fifo":
				err = unix.Mkfifo(path, 0o600)
			case "directory":
				err = os.Mkdir(path, 0o700)
			case "mode-0640", "mode-0644":
				err = os.WriteFile(path, []byte("x"), 0o600)
				if err == nil {
					err = os.Chmod(path, tc.mode)
				}
			case "dir-0755":
				err = os.Chmod(filepath.Dir(path), tc.mode)
			case "symlink-parent":
				parent := filepath.Dir(filepath.Dir(path))
				realParent := parent + "-real"
				err = os.Rename(parent, realParent)
				if err == nil {
					err = os.Symlink(realParent, parent)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if inv, inspectErr := Inspect(t.Context()); !errors.Is(inspectErr, ErrUnavailable) || inv.Count() != 0 {
				t.Fatalf("Inspect(%s) = (%d, %v); want (0, ErrUnavailable)", tc.kind, inv.Count(), inspectErr)
			}
		})
	}

	t.Run("canceled-context", func(t *testing.T) {
		_ = fileState(t)
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := Inspect(canceled); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("Inspect(canceled) = %v; want ErrUnavailable", err)
		}
	})
}

func TestRemoveIfUnchanged(t *testing.T) {
	dir := fileState(t)
	ctx := t.Context()

	first, err := NewTarget("https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2ncd")
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewTarget("https://connector.example", "wks_01j9bjq7rkf0tbgt3a5c7w2nce")
	if err != nil {
		t.Fatal(err)
	}

	// Missing vault dir is idempotent when given a non-empty Version.
	if err = first.RemoveIfUnchanged(ctx, Version{fingerprint: "posix:v1:0:0:0:0:0"}); err != nil {
		t.Fatalf("RemoveIfUnchanged(missing vault dir) = %v; want nil", err)
	}

	token1 := pairingToken(t)
	token2 := pairingToken(t)
	if err = first.Store(ctx, token1); err != nil {
		t.Fatal(err)
	}
	if err = second.Store(ctx, token2); err != nil {
		t.Fatal(err)
	}

	inv, err := Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ver1, ok := inv.Lookup(first)
	if !ok {
		t.Fatal("missing first entry in inventory")
	}
	ver2, ok := inv.Lookup(second)
	if !ok {
		t.Fatal("missing second entry in inventory")
	}

	// Canceled context fails closed without deleting.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err = first.RemoveIfUnchanged(canceled, ver1); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("RemoveIfUnchanged(canceled) = %v; want ErrUnavailable", err)
	}
	if got, loadErr := first.Load(ctx); loadErr != nil || got != token1 {
		t.Fatalf("canceled RemoveIfUnchanged altered entry: %v", loadErr)
	}

	// Unchanged entry is removed cleanly without affecting sibling entries.
	if err = first.RemoveIfUnchanged(ctx, ver1); err != nil {
		t.Fatalf("RemoveIfUnchanged(unchanged) = %v; want nil", err)
	}
	if _, loadErr := first.Load(ctx); !errors.Is(loadErr, ErrNotFound) {
		t.Fatalf("removed entry still present: %v", loadErr)
	}
	if got, loadErr := second.Load(ctx); loadErr != nil || got != token2 {
		t.Fatalf("sibling entry changed: %v", loadErr)
	}

	// Repeat RemoveIfUnchanged on now-absent entry is idempotent.
	if err = first.RemoveIfUnchanged(ctx, ver1); err != nil {
		t.Fatalf("RemoveIfUnchanged(absent) = %v; want nil", err)
	}

	// Re-storing at first creates a new revision; old ver1 must return ErrChanged and preserve new token.
	replacementToken := pairingToken(t)
	if err = first.Store(ctx, replacementToken); err != nil {
		t.Fatal(err)
	}
	if err = first.RemoveIfUnchanged(ctx, ver1); !errors.Is(err, ErrChanged) {
		t.Fatalf("RemoveIfUnchanged(replaced) = %v; want ErrChanged", err)
	}
	if got, loadErr := first.Load(ctx); loadErr != nil || got != replacementToken {
		t.Fatalf("ErrChanged deleted or altered replacement credential: %v", loadErr)
	}

	// In-place mtime drift on second must also return ErrChanged and preserve second.
	secondPath := filepath.Join(dir, second.key)
	future := time.Now().Add(2 * time.Second)
	if err = os.Chtimes(secondPath, future, future); err != nil {
		t.Fatal(err)
	}
	if err = second.RemoveIfUnchanged(ctx, ver2); !errors.Is(err, ErrChanged) {
		t.Fatalf("RemoveIfUnchanged(mtime changed) = %v; want ErrChanged", err)
	}
	if got, loadErr := second.Load(ctx); loadErr != nil || got != token2 {
		t.Fatalf("mtime drift deleted credential: %v", loadErr)
	}

	// Unsafe mode replacement fails closed without deleting.
	unsafeMode := os.FileMode(0o644)
	if err = os.Chmod(secondPath, unsafeMode); err != nil {
		t.Fatal(err)
	}
	if err = second.RemoveIfUnchanged(ctx, ver2); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("RemoveIfUnchanged(unsafe mode) = %v; want ErrUnavailable", err)
	}
	if _, statErr := os.Lstat(secondPath); statErr != nil {
		t.Fatalf("unsafe entry was deleted: %v", statErr)
	}
}
