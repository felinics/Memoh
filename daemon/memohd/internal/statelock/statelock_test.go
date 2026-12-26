package statelock_test

import (
	"errors"
	"testing"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/statelock"
)

func TestOnlyOneHolderPerDirectory(t *testing.T) {
	dir := t.TempDir()
	lock, err := statelock.Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if _, secondErr := statelock.Acquire(dir); !errors.Is(secondErr, statelock.ErrHeld) {
		t.Fatalf("second Acquire = %v, want ErrHeld", secondErr)
	}
	if err = lock.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	again, err := statelock.Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire after Release: %v", err)
	}
	if err = again.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
}
