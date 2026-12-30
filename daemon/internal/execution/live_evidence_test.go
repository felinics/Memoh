//go:build linux || darwin

package execution_test

import (
	"context"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/daemon/internal/execution"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
)

func TestLiveConfirmedRequiresReleasedProcessAndExcludesEnded(t *testing.T) {
	t.Parallel()
	var m *execution.Manager
	dir := t.TempDir()
	m, events := newTestManager(t, func(ctx context.Context, spec proc.Spec) (execution.Process, error) {
		p, err := execution.StartProcess(ctx, spec)
		if err != nil {
			return nil, err
		}
		return &observedProcess{Process: p, beforeRelease: func() {
			if live := m.LiveConfirmed(); len(live) != 0 {
				t.Errorf("held process reported live: %v", live)
			}
		}}, nil
	})
	const id = "exec_held"
	res, err := m.Spawn(t.Context(), execution.Request{
		ExecutionID: id,
		StartSeq:    1,
		Dir:         dir,
		Env:         proc.Environment(dir),
		TTY:         true,
		Script:      "exec sleep 60",
	})
	if err != nil || res.Status != execution.SpawnStarted {
		t.Fatalf("Spawn = (%+v, %v)", res, err)
	}
	if live := m.LiveConfirmed(); !slices.Equal(live, []string{id}) {
		t.Fatalf("LiveConfirmed = %v, want [%s]", live, id)
	}
	if err := m.Kill(t.Context(), id, true); err != nil {
		t.Fatal(err)
	}
	events.waitFor(t, id)
	if live := m.LiveConfirmed(); len(live) != 0 {
		t.Fatalf("ended process remained live: %v", live)
	}
}
