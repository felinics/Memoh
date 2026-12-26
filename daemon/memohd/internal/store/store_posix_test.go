//go:build !windows

package store_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
)

func TestOnlyTheOwnerCanAccessTheStore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "memohd.db")
	// A store of an earlier version was created with wider permissions.
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil { //nolint:gosec // G302: the test needs the wider permissions.
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err = st.Insert(t.Context(), "trm_a", 1); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) < 2 {
		t.Fatalf("store files = (%v, %v), want the database and its log", files, err)
	}
	for _, file := range files {
		info, err := file.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v, want 0600", file.Name(), info.Mode().Perm())
		}
	}
}
