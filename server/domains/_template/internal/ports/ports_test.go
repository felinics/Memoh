package ports_test

import (
	"encoding/json/v2"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/_template/internal/ports"
)

func TestSyncItemJobArgsContract(t *testing.T) {
	t.Parallel()

	in := ports.SyncItemJobArgs{
		TeamID: uuid.NewV7(),
		ItemID: uuid.NewV7(),
	}
	if in.Kind() != ports.SyncItemJobKind {
		t.Fatalf("Kind() = %q, want %q", in.Kind(), ports.SyncItemJobKind)
	}
	policy := in.InsertPolicy()
	if policy.Queue != ports.QueueName || policy.MaxAttempts != ports.SyncItemMaxAttempts {
		t.Fatalf("InsertPolicy() = %+v, want queue=%q maxAttempts=%d", policy, ports.QueueName, ports.SyncItemMaxAttempts)
	}

	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal SyncItemJobArgs: %v", err)
	}
	var decoded ports.SyncItemJobArgs
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal SyncItemJobArgs: %v", err)
	}
	if decoded != in {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", decoded, in)
	}
}
