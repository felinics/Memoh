package store_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
)

func TestOpenBindAndReloadIdentity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, err := store.Open(dir)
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

	reopened, err := store.Open(dir)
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

func TestOpenRefusesLegacyStateWithoutModifyingIt(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		store.LegacyDBFile,
		store.LegacyDBFile + "-wal",
		store.LegacyDBFile + "-shm",
		store.LegacyDBFile + "-journal",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			legacy := filepath.Join(dir, name)
			const sentinel = "legacy-bytes"
			if err := os.WriteFile(legacy, []byte(sentinel), 0o600); err != nil {
				t.Fatal(err)
			}
			if st, err := store.Open(dir); !errors.Is(err, store.ErrLegacyState) || st != nil {
				t.Fatalf("Open with %s = (%v, %v), want ErrLegacyState", name, st, err)
			}
			data, err := os.ReadFile(legacy)
			if err != nil || string(data) != sentinel {
				t.Fatalf("legacy file %s changed: %q %v", name, data, err)
			}
			if _, err := os.Lstat(filepath.Join(dir, store.IdentityFile)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("created identity file inside legacy directory: %v", err)
			}
		})
	}

	t.Run("non-empty output dir", func(t *testing.T) {
		dir := t.TempDir()
		outFile := filepath.Join(dir, store.LegacyOutputDir, "exec_old", "stdout")
		if err := os.MkdirAll(filepath.Dir(outFile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outFile, []byte("old-output"), 0o600); err != nil {
			t.Fatal(err)
		}
		if st, err := store.Open(dir); !errors.Is(err, store.ErrLegacyState) || st != nil {
			t.Fatalf("Open with legacy output = (%v, %v), want ErrLegacyState", st, err)
		}
		data, err := os.ReadFile(outFile)
		if err != nil || string(data) != "old-output" {
			t.Fatalf("legacy output modified: %q %v", data, err)
		}
	})

	t.Run("empty output dir allowed", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, store.LegacyOutputDir), 0o700); err != nil {
			t.Fatal(err)
		}
		st, err := store.Open(dir)
		if err != nil {
			t.Fatalf("Open with empty output dir: %v", err)
		}
		_ = st.Close()
	})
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
		if st, err := store.Open(dir); err == nil || st != nil {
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
		if st, err := store.Open(dir); err == nil || st != nil {
			t.Fatal("accepted world-readable identity file")
		}
	}
}

func TestConcurrentBindRaceSafe(t *testing.T) {
	t.Parallel()
	st, err := store.Open(t.TempDir())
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
