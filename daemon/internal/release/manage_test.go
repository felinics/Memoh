package release

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestCleanHonorsDaemonLeaseAndFloor(t *testing.T) {
	root := installPath(t)
	key := signingKey(t)
	publish(t, key, 8, "running")
	old, err := Update(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.OpenRoot(filepath.Dir(old.Path))
	if err != nil {
		t.Fatal(err)
	}
	held, err := tryLock(dir, true)
	_ = dir.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	requests := publish(t, key, 9, "next")
	next, err := Update(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	if got, cleanErr := Clean(t.Context(), root); cleanErr != nil || !slices.Equal(got.SkippedInUse, []uint64{8}) {
		t.Fatalf("clean during drain: %+v, %v", got, cleanErr)
	}
	if data, readErr := os.ReadFile(old.Path); readErr != nil || string(data) != "running" {
		t.Fatal("live PTY lost its target")
	}
	_ = held.Close()
	orphan := filepath.Join(root, versions, retiredPrefix+"7")
	if err = os.Mkdir(orphan, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(orphan, manifestFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, cleanErr := Clean(t.Context(), root); cleanErr != nil || !slices.Equal(got.RemovedReleases, []uint64{8}) {
		t.Fatalf("clean after drain: %+v, %v", got, cleanErr)
	}
	if _, err = os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("interrupted cleanup not recovered: %v", err)
	}
	st, err := Status(t.Context(), root)
	if err != nil || st.Active != next || st.Floor != 9 || !slices.Equal(st.CachedReleases, []uint64{9}) || requests.Load() != 2 {
		t.Fatalf("offline status: %+v, %v", st, err)
	}
}
