package runner

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestHasPendingExecutionMatchesDynamicTerminalAwait(t *testing.T) {
	t.Parallel()
	ws := workspace.NewWorkspaceID().String()
	exec := workspace.NewExecutionID().String()
	other := workspace.NewExecutionID().String()
	deadline := time.Now().UTC().Add(time.Minute)
	meta, err := json.Marshal(domain.AwaitMeta{
		EventIDs: []string{"terminal:" + exec + ":exited"},
		Message:  "wait for exit",
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := []domain.PendingToolCall{
		{Kind: domain.PendingCallKindAwaitEvent, InstanceID: "i1", AwaitMeta: meta, TimeoutAt: &deadline},
	}
	if !hasPendingExecution(calls, ws, exec) {
		t.Fatal("expected dynamic await_event on terminal:<id>:exited to suppress duplicate owner notify")
	}
	if hasPendingExecution(calls, ws, other) {
		t.Fatal("unrelated execution must not be suppressed")
	}
}
