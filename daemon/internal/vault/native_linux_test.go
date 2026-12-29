package vault

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

// Use a private temporary tree and synthetic tokens, never the user's state.
func linuxState(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("XDG_STATE_HOME", root)
	return root
}

func pairingToken(t *testing.T) string {
	t.Helper()
	token, _, _, err := crypto.GenerateStructuredToken("mc_wk_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestLinuxPersistentPairing(t *testing.T) {
	home := linuxState(t)
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("DISPLAY", ":1")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := t.Context()
	const workspace = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	target, err := NewTarget("https://connector.example", workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err = CheckAvailable(ctx); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".local", "state", "memoh", "credentials")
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
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(data, []byte(token)) {
		t.Fatal("expected a permission-protected token file")
	}
	t.Setenv("DISPLAY", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	other, err := NewTarget("https://other.example", workspace)
	if err != nil {
		t.Fatal(err)
	}
	if _, e := other.Load(ctx); !errors.Is(e, ErrNotFound) {
		t.Fatal("paired with another connector")
	}
	moved := filepath.Join(dir, other.key)
	if err = os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	assertRejectedSlot(t, other.key, moved, ErrInvalid)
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
}

func TestLinuxExclusivePairing(t *testing.T) {
	state := linuxState(t)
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
	got, err := target.Load(ctx)
	if err != nil || winner == "" || got != winner {
		t.Fatalf("published record is incomplete or replaced: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err = target.Remove(canceled); !errors.Is(err, ErrUnavailable) {
		t.Fatal("canceled unpair", err)
	}
	dir, err := openVault(ctx, target.key, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(dir) }()
	if err = publish(canceled, dir, strings.Repeat("b", keySize), []byte(winner)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("canceled publication: %v", err)
	}
	names, err := os.ReadDir(filepath.Join(state, "memoh", "credentials"))
	if err != nil || len(names) != 1 || names[0].Name() != target.key {
		t.Fatalf("unexpected residual entries: %v", err)
	}
}

func TestLinuxRejectsInvalidRecords(t *testing.T) {
	key := strings.Repeat("a", keySize)
	token := pairingToken(t)
	for name, data := range map[string][]byte{
		"unbound":       []byte(token),
		"wrong target":  []byte(strings.Repeat("b", keySize) + "\n" + token),
		"invalid token": []byte(key + "\nmc_wk_invalid"),
		"extra record":  []byte(key + "\n" + token + "\n" + token),
		"empty":         nil,
		"oversize":      make([]byte, maxRecord+1),
	} {
		t.Run(name, func(t *testing.T) {
			path := testSlot(t, key)
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			assertRejectedSlot(t, key, path, ErrInvalid)
		})
	}
}

func TestLinuxRejectsUnsafeStorage(t *testing.T) {
	key := strings.Repeat("a", keySize)
	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{
		{"file-mode", 0o640},
		{"directory-mode", 0o755},
		{"writable-parent", 0o770},
		{"symlink-parent", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := testSlot(t, key)
			if err := os.WriteFile(path, []byte("other"), 0o600); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Dir(path)
			var err error
			switch tc.name {
			case "file-mode":
				err = os.Chmod(path, tc.mode)
			case "directory-mode":
				err = os.Chmod(dir, tc.mode)
			case "writable-parent":
				err = os.Chmod(filepath.Dir(dir), tc.mode)
			case "symlink-parent":
				alias := filepath.Join(t.TempDir(), "link")
				err = os.Symlink(filepath.Dir(filepath.Dir(dir)), alias)
				t.Setenv("XDG_STATE_HOME", alias)
			}
			if err != nil {
				t.Fatal(err)
			}
			assertRejectedSlot(t, key, path, ErrUnavailable)
			if tc.name != "file-mode" && !errors.Is(CheckAvailable(t.Context()), ErrUnavailable) {
				t.Fatal("unsafe directory passed the preflight")
			}
		})
	}
}

func TestLinuxRejectsLinksAndPipes(t *testing.T) {
	key := strings.Repeat("a", keySize)
	for _, kind := range []string{"symlink", "hardlink", "fifo"} {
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
	dir := filepath.Join(linuxState(t), "memoh", "credentials")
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
