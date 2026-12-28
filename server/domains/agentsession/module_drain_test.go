package agentsession

import (
	"context"
	"testing"
)

func TestModuleCloseDrainsObserversAfterTurnTimeout(t *testing.T) {
	t.Parallel()
	observer, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := &Module{drainObservers: cancel}
	m.drainTimedOut.Store(true)
	if err := m.Close(); err != nil || observer.Err() == nil {
		t.Fatalf("Close returned %v, observer error = %v; expected canceled observer", err, observer.Err())
	}
}
