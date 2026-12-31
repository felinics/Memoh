package store_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
)

func TestOpenBindAndReloadIdentity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, err := store.Open(dir, "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if id, bound := st.Identity(); bound || id != (store.Identity{}) {
		t.Fatalf("fresh store bound: %+v %t", id, bound)
	}
	want := store.Identity{InstallationID: "inst_1", TenantID: "tnt_1", WorkspaceID: "wrk_1"}
	if bindErr := st.Bind(want); bindErr != nil {
		t.Fatalf("Bind: %v", bindErr)
	}
	if bindErr := st.Bind(want); bindErr != nil {
		t.Fatalf("repeat identical Bind: %v", bindErr)
	}
	for _, other := range []store.Identity{
		{InstallationID: "inst_2", TenantID: "tnt_1", WorkspaceID: "wrk_1"},
		{InstallationID: "inst_1", TenantID: "tnt_2", WorkspaceID: "wrk_1"},
		{InstallationID: "inst_1", TenantID: "tnt_1", WorkspaceID: "wrk_2"},
	} {
		if bindErr := st.Bind(other); !errors.Is(bindErr, store.ErrIdentityMismatch) {
			t.Fatalf("Bind(%+v) = %v, want ErrIdentityMismatch", other, bindErr)
		}
	}
	if closeErr := st.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}

	info, err := os.Lstat(filepath.Join(dir, store.IdentityFile))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("identity file perm = %v, want 0600", info.Mode().Perm())
	}

	reopened, err := store.Open(dir, "")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	got, bound := reopened.Identity()
	if !bound || got != want {
		t.Fatalf("reloaded identity = (%+v, %t), want (%+v, true)", got, bound, want)
	}
	if err := reopened.Bind(store.Identity{InstallationID: "inst_1", TenantID: "tnt_1", WorkspaceID: "wrk_other"}); !errors.Is(err, store.ErrIdentityMismatch) {
		t.Fatalf("reopened mismatch Bind = %v", err)
	}
}

func TestFirstBindingRequiresAFreshDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lock, err := statelock.Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Release() }()
	profile := filepath.Join(dir, "config.json")
	if err = os.WriteFile(profile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A similarly named file in a different config directory grants no exception.
	if st, openErr := store.Open(dir, filepath.Join(t.TempDir(), "config.json")); !errors.Is(openErr, store.ErrNotEmpty) || st != nil {
		t.Fatalf("unrelated profile accepted: %v", openErr)
	}
	st, err := store.Open(dir, profile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	id := store.Identity{InstallationID: "i", TenantID: "t", WorkspaceID: "w"}
	extra := filepath.Join(dir, "notes")
	if err = os.WriteFile(extra, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = st.Bind(id); !errors.Is(err, store.ErrNotEmpty) {
		t.Fatalf("directory changed during enrollment: %v", err)
	}
	if _, statErr := os.Lstat(filepath.Join(dir, store.IdentityFile)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unexpected identity after refusal: %v", statErr)
	}
	if data, readErr := os.ReadFile(extra); readErr != nil || string(data) != "keep" {
		t.Fatalf("existing data changed: %v", readErr)
	}
	if err = os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	if err = st.Bind(id); err != nil {
		t.Fatal(err)
	}
	if data, readErr := os.ReadFile(profile); readErr != nil || string(data) != "{}" {
		t.Fatalf("profile changed: %v", readErr)
	}
}

func TestOpenRejectsCorruptOrUnsafeIdentityFile(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`{}`,
		`{"version":2,"installation_id":"i","tenant_id":"t","workspace_id":"w"}`,
		`{"version":1,"installation_id":"i","tenant_id":"t","workspace_id":"w","extra":true}`,
		`{"version":1,"installation_id":"","tenant_id":"t","workspace_id":"w"}`,
		`{"version":1,"installation_id":"i","tenant_id":"t","workspace_id":"w"} `,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, store.IdentityFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if st, err := store.Open(dir, ""); err == nil || st != nil {
			t.Fatalf("accepted corrupt identity %q", body)
		}
	}
	if runtime.GOOS != "windows" {
		dir := t.TempDir()
		idPath := filepath.Join(dir, store.IdentityFile)
		if err := os.WriteFile(idPath, []byte(`{"version":1,"installation_id":"i","tenant_id":"t","workspace_id":"w"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		// Widen mode deliberately to verify Open refuses a world-readable binding file.
		if err := os.Chmod(idPath, 0o644); err != nil { //nolint:gosec // G302: test creates an insecure file to verify rejection.
			t.Fatal(err)
		}
		if st, err := store.Open(dir, ""); err == nil || st != nil {
			t.Fatal("accepted world-readable identity file")
		}
	}
}

func TestConcurrentBindRaceSafe(t *testing.T) {
	t.Parallel()
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	id := store.Identity{InstallationID: "inst_1", TenantID: "tnt_1", WorkspaceID: "wrk_1"}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			if bindErr := st.Bind(id); bindErr != nil {
				errs <- bindErr
			}
		})
	}
	wg.Wait()
	close(errs)
	for bindErr := range errs {
		t.Fatal(bindErr)
	}
}

func TestWriteAtomicPrivateDurable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	const name = "record.json"
	first := []byte(`{"version":1,"state":"first"}`)
	if err = store.WriteAtomicPrivateDurable(root, name, first); err != nil {
		t.Fatalf("WriteAtomicPrivateDurable(first): %v", err)
	}
	got, err := root.ReadFile(name)
	if err != nil || string(got) != string(first) {
		t.Fatalf("ReadFile(first) = (%q, %v); want %q", got, err, first)
	}
	info, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("file perm = %v; want 0600", info.Mode().Perm())
	}

	// Overwrite atomically and verify no temp files remain.
	second := []byte(`{"version":1,"state":"second"}`)
	if err = store.WriteAtomicPrivateDurable(root, name, second); err != nil {
		t.Fatalf("WriteAtomicPrivateDurable(second): %v", err)
	}
	got, err = root.ReadFile(name)
	if err != nil || string(got) != string(second) {
		t.Fatalf("ReadFile(second) = (%q, %v); want %q", got, err, second)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != name {
		t.Fatalf("unexpected directory entries after durable write: %v (%v)", entries, err)
	}

	// Writing to an invalid nested target fails and leaves no temporary file behind.
	if err = store.WriteAtomicPrivateDurable(root, filepath.Join("missing", name), second); err == nil {
		t.Fatal("WriteAtomicPrivateDurable accepted missing subdirectory")
	}
	entries, err = os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != name {
		t.Fatalf("failed durable write left residual entries: %v (%v)", entries, err)
	}

	// Closed root fails closed.
	if err = root.Close(); err != nil {
		t.Fatal(err)
	}
	if err = store.WriteAtomicPrivateDurable(root, name, first); err == nil {
		t.Fatal("WriteAtomicPrivateDurable succeeded on closed root")
	}
}
