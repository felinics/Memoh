package store

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
)

func TestExecutionWaitFitsTurnRetention(t *testing.T) {
	t.Parallel()
	safety, err := strconv.ParseInt(safetyTTLSeconds, 10, 64)
	if err != nil || domain.MaxExecutionWaitMS != min(safety, 24*60*60)*1000 {
		t.Fatalf("wait limit %d ms does not match turn safety TTL %s s: %v", domain.MaxExecutionWaitMS, safetyTTLSeconds, err)
	}
	now := time.Now().UTC()
	limit := now.Add(domain.MaxExecutionWait)
	call := domain.PendingToolCall{
		Kind: domain.PendingCallKindAwaitExecution, InstanceID: domain.NewToolInstanceID(),
		WorkspaceID: "workspace", ExecutionID: "execution", DispatchID: "dispatch", TimeoutAt: &limit,
	}
	if last, err := lastWaitDeadline([]domain.PendingToolCall{call}, now); err != nil || !last.Equal(limit) {
		t.Fatalf("maximum wait: %v, %v", last, err)
	}
	elapsed := call
	elapsed.InstanceID, elapsed.TimeoutAt = domain.NewToolInstanceID(), &now
	calls := []domain.PendingToolCall{elapsed, call}
	if last, err := lastWaitDeadline(calls, now); err != nil || !last.IsZero() {
		t.Fatalf("elapsed wait must keep the turn runnable: %v, %v", last, err)
	}
	calls[1].TimeoutAt = new(limit.Add(time.Nanosecond))
	if last, err := lastWaitDeadline(calls, now); !errors.Is(err, domain.ErrExecutionWaitTooLong) || !last.IsZero() {
		t.Fatalf("elapsed wait masked an excessive deadline: %v, %v", last, err)
	}
}
