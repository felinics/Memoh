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
	released := make(chan error, 1)
	go func() { released <- lock.Release() }()
	if err = lock.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	again, err := statelock.Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire after Release: %v", err)
	}
	if err = <-released; err != nil {
		t.Fatalf("concurrent Release: %v", err)
	}
	if err = lock.Release(); err != nil {
		t.Fatalf("repeat Release: %v", err)
	}
	if _, err = statelock.Acquire(dir); !errors.Is(err, statelock.ErrHeld) {
		t.Fatalf("Acquire after stale Release = %v, want ErrHeld", err)
	}
	if err = again.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
}
