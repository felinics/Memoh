package notifications

import (
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/app"
)

func TestInboxCleanupSpecDefaultsRunOnStartTrue(t *testing.T) {
	t.Parallel()

	mod := New(DefaultConfig(), Dependencies{})
	spec := mod.inboxCleanupSpec()
	if spec.ID != PeriodicInboxPurgeID {
		t.Fatalf("spec.ID = %q, want %q", spec.ID, PeriodicInboxPurgeID)
	}
	if spec.Queue != app.QueueMaintenance {
		t.Fatalf("spec.Queue = %q, want %q", spec.Queue, app.QueueMaintenance)
	}
	if spec.RunOnStart != nil {
		t.Fatalf("spec.RunOnStart = %v, want nil (defaults to true)", spec.RunOnStart)
	}
	if spec.Interval != defaultCleanupInterval || spec.Timeout != defaultCleanupTimeout {
		t.Fatalf("unexpected cleanup timing: interval=%v timeout=%v", spec.Interval, spec.Timeout)
	}
	if spec.BatchLimit != defaultCleanupBatchLimit || spec.MaxBatches != defaultCleanupMaxBatches {
		t.Fatalf("unexpected cleanup bounds: batchLimit=%d maxBatches=%d", spec.BatchLimit, spec.MaxBatches)
	}
	if spec.DeleteBatch == nil {
		t.Fatal("spec.DeleteBatch must be non-nil")
	}
}
