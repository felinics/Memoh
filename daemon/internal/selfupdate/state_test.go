package selfupdate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStateRejectedVersionJSONCompatibility(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	serviceDir := filepath.Join(base, "service")
	if err = os.MkdirAll(serviceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serviceRoot.Close() })

	// Existing update-state.json without rejected_version must decode cleanly.
	legacy := `{"schema":1,"state":"backoff","current_version":"2.0.0","target_version":"2.0.1","failure_count":2,"error_code":"restart_failed"}`
	statePath := filepath.Join(serviceDir, StateFile)
	if err = os.WriteFile(statePath, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadState(serviceRoot)
	if err != nil {
		t.Fatalf("LoadState legacy file failed: %v", err)
	}
	if got.State != StateBackoff || got.RejectedVersion != "" || got.FailureCount != 2 {
		t.Fatalf("unexpected legacy state decode: %+v", got)
	}

	// Saving without RejectedVersion omits rejected_version.
	if err = SaveState(serviceRoot, got); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "rejected_version") {
		t.Fatalf("empty RejectedVersion was not omitted from JSON: %s", raw)
	}

	// Saving with RejectedVersion round-trips cleanly.
	got.RejectedVersion = "2.0.1"
	if err = SaveState(serviceRoot, got); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadState(serviceRoot)
	if err != nil || reloaded.RejectedVersion != "2.0.1" {
		t.Fatalf("reloaded state = %+v (%v), want RejectedVersion=2.0.1", reloaded, err)
	}

	// Unknown JSON member remains strictly rejected.
	if err = os.WriteFile(statePath, []byte(`{"schema":1,"state":"idle","extra":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadState(serviceRoot); err == nil {
		t.Fatal("LoadState accepted unknown JSON field")
	}
}
