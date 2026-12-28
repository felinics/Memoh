package release

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestInstalledFloorSurvivesHiddenReleases(t *testing.T) {
	previous := Build
	t.Cleanup(func() { Build = previous })
	Build = "9"
	key := signingKey(t)
	for _, target := range []string{"hidden", "moved", "tree", "damaged", "missing"} {
		t.Run(target, func(t *testing.T) {
			root := installPath(t)
			publish(t, key, 9, "previous")
			if _, err := Update(t.Context(), root); err != nil {
				t.Fatal(err)
			}
			requests := publish(t, key, 10, "active")
			active, err := Update(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			versionsDir := filepath.Join(root, versions)
			switch target {
			case "hidden":
				err = os.Rename(filepath.Dir(active.Path), filepath.Join(versionsDir, ".10"))
			case "moved":
				err = os.Rename(filepath.Dir(active.Path), filepath.Join(root, "saved"))
			case "tree":
				err = os.Rename(versionsDir, filepath.Join(root, "original"))
			case "damaged":
				err = os.WriteFile(active.Path, []byte("broken"), 0o600)
			case "missing":
				err = os.Remove(active.Path)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = Ensure(t.Context(), root, 0); err == nil || errors.Is(err, os.ErrNotExist) || requests.Load() != 2 {
				t.Fatalf("damaged installation treated as absent or usable: %v, requests %d", err, requests.Load())
			}
			for _, n := range []uint64{9, 10} {
				calls := publish(t, key, n, "replacement")
				if _, err = Update(t.Context(), root); err == nil || calls.Load() != 1 {
					t.Fatalf("allowed repair with release %d: %v, requests %d", n, err, calls.Load())
				}
			}
			calls := publish(t, key, 11, "repaired")
			got, err := Update(t.Context(), root)
			if err != nil || got.Number != 11 {
				t.Fatalf("repair with newer release: %+v, %v", got, err)
			}
			if local, err := Local(t.Context(), root); err != nil || local != got || calls.Load() != 2 {
				t.Fatalf("offline selection after repair: %+v, %v", local, err)
			}
			if target == "tree" {
				versionsDir = filepath.Join(root, "original")
			}
			if data, err := os.ReadFile(filepath.Join(versionsDir, "9", binaryName())); err != nil || string(data) != "previous" {
				t.Fatal("repair changed existing data")
			}
		})
	}
}

func TestInvalidFloorStopsSelectionAndInstallation(t *testing.T) {
	root := installPath(t)
	key := signingKey(t)
	publish(t, key, 7, "original")
	if _, err := Update(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	requests := publish(t, key, 8, "next")
	for _, invalid := range []string{"", "0", "07", "7\n", "18446744073709551616"} {
		if err := os.WriteFile(filepath.Join(root, floorFile), []byte(invalid), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Local(t.Context(), root); !errors.Is(err, errUnsafe) {
			t.Fatalf("ignored malformed floor %q: %v", invalid, err)
		}
		if _, err := Update(t.Context(), root); !errors.Is(err, errUnsafe) || requests.Load() != 0 {
			t.Fatalf("updated over an unknown floor: %v", err)
		}
	}
}

func TestSameReleaseUpdateRecordsVerifiedFloor(t *testing.T) {
	key := signingKey(t)
	for _, initial := range []string{"missing", "stale"} {
		t.Run(initial, func(t *testing.T) {
			root := installPath(t)
			publish(t, key, 9, "previous")
			previous, err := Update(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			publish(t, key, 10, "current")
			active, err := Update(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			floor := filepath.Join(root, floorFile)
			if initial == "missing" {
				err = os.Remove(floor)
			} else {
				err = os.WriteFile(floor, []byte("9"), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			publish(t, key, 10, "different")
			if _, err = Update(t.Context(), root); err == nil {
				t.Fatal("accepted a reissued release")
			}
			data, readErr := os.ReadFile(floor)
			if initial == "missing" && !errors.Is(readErr, os.ErrNotExist) || initial == "stale" && (readErr != nil || string(data) != "9") {
				t.Fatalf("failed update changed the floor: %q, %v", data, readErr)
			}
			requests := publish(t, key, 10, "current")
			if got, updateErr := Update(t.Context(), root); updateErr != nil || got != active || requests.Load() != 1 {
				t.Fatalf("same release: %+v, %v, requests %d", got, updateErr, requests.Load())
			}
			if err = os.Rename(filepath.Dir(active.Path), filepath.Join(root, "saved")); err != nil {
				t.Fatal(err)
			}
			if _, err = Ensure(t.Context(), root, 0); !errors.Is(err, errUnsafe) || requests.Load() != 1 {
				t.Fatalf("lost the confirmed release floor: %v, requests %d", err, requests.Load())
			}
			if data, readErr = os.ReadFile(previous.Path); readErr != nil || string(data) != "previous" {
				t.Fatal("confirmation changed the previous release")
			}
		})
	}
}

func TestHiddenMetadataDoesNotMaskReleaseNumbers(t *testing.T) {
	key := signingKey(t)
	root := installPath(t)
	publish(t, key, 9, "original")
	active, err := Update(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, versions)
	if err = os.WriteFile(filepath.Join(dir, ".DS_Store"), []byte("metadata"), 0o600); err != nil {
		t.Fatal(err)
	}
	requests := publish(t, key, 10, "next")
	if got, localErr := Ensure(t.Context(), root, 0); localErr != nil || got != active || requests.Load() != 0 {
		t.Fatalf("offline launch with metadata: %+v, %v", got, localErr)
	}
	if got, updateErr := Update(t.Context(), root); updateErr != nil || got.Number != 10 || requests.Load() != 2 {
		t.Fatalf("update with metadata: %+v, %v", got, updateErr)
	}
	if err = os.WriteFile(filepath.Join(dir, ".11"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = Local(t.Context(), root); !errors.Is(err, errUnsafe) {
		t.Fatalf("ignored hidden release evidence: %v", err)
	}
	if _, err = Update(t.Context(), root); err == nil || requests.Load() != 3 {
		t.Fatalf("accepted a downgrade: %v, requests %d", err, requests.Load())
	}
}
