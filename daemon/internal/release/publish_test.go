package release

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
)

func TestFailedPublicationKeepsOriginal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := installPath(t)
		key := signingKey(t)
		publish(t, key, 9, "original")
		old, err := Update(t.Context(), root)
		if err != nil {
			t.Fatal(err)
		}
		s, err := openStore(root, false)
		if err != nil {
			t.Fatal(err)
		}
		defer s.close()
		// A reader must not prevent downloading and verifying the next image.
		reader, err := acquire(t.Context(), s.root, true)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reader.Close() }()
		requests := publish(t, key, 10, "next")
		done := make(chan error, 1)
		go func() {
			_, updateErr := Update(t.Context(), root)
			done <- updateErr
		}()
		synctest.Wait()
		// Remove the prepared record so the second rename fails after the first.
		temps, err := filepath.Glob(filepath.Join(root, floorFile+"-*"))
		if err != nil || len(temps) != 1 || requests.Load() != 2 {
			t.Fatalf("expected a staged update: %v, %v, requests %d", temps, err, requests.Load())
		}
		if got, localErr := Local(t.Context(), root); localErr != nil || got != old {
			t.Fatalf("launch during update: %+v, %v", got, localErr)
		}
		if err = os.Remove(temps[0]); err != nil {
			t.Fatal(err)
		}
		if err = reader.Close(); err != nil {
			t.Fatal(err)
		}
		if err = <-done; !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected floor rename failure: %v", err)
		}
		if got, localErr := Local(t.Context(), root); localErr != nil || got != old {
			t.Fatalf("launch after failed publication: %+v, %v", got, localErr)
		}
		if entries, readErr := os.ReadDir(filepath.Join(root, versions)); readErr != nil || len(entries) != 1 {
			t.Fatalf("failed update left versions behind: %v, %v", entries, readErr)
		}
	})
}

func TestLocalNeverSelectsAReleaseBeingRolledBack(t *testing.T) {
	root := installPath(t)
	key := signingKey(t)
	publish(t, key, 9, "original")
	old, err := Update(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	publish(t, key, 10, "next")
	next, err := Update(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	s, err := openStore(root, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	synctest.Test(t, func(t *testing.T) {
		// Reproduce the interval between renaming the image and replacing the floor.
		writer, lockErr := acquire(t.Context(), s.root, false)
		if lockErr != nil {
			t.Fatal(lockErr)
		}
		defer func() { _ = writer.Close() }()
		if writeErr := os.WriteFile(filepath.Join(root, floorFile), []byte("9"), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := make(chan error, 1)
		go func() {
			_, openErr := Ensure(ctx, root, 0)
			canceled <- openErr
		}()
		selected := make(chan Installed, 1)
		go func() {
			got, localErr := Local(t.Context(), root)
			if localErr != nil {
				t.Error(localErr)
			}
			selected <- got
		}()
		synctest.Wait()
		cancel()
		if openErr := <-canceled; !errors.Is(openErr, context.Canceled) {
			t.Fatalf("canceled launch during publication: %v", openErr)
		}
		select {
		case got := <-selected:
			t.Fatalf("observed uncommitted selection: %+v", got)
		default:
		}
		if moveErr := os.Rename(filepath.Dir(next.Path), filepath.Join(root, versions, ".install-rollback")); moveErr != nil {
			t.Fatal(moveErr)
		}
		if closeErr := writer.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if got := <-selected; got != old {
			t.Fatalf("launch after rollback: %+v", got)
		}
	})
}
