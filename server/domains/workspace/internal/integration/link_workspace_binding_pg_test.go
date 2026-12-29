package integration_test

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
)

func TestFinalEventForAnotherWorkspaceIsNotRecorded(t *testing.T) {
	for _, state := range []string{"running", "finished"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			srv := newLinkServer(t)
			source, other := srv.NewWorkspace(t), srv.NewWorkspace(t)
			sourcePeer := connectLinkDaemon(t, srv, source)
			attacker := connectLinkDaemon(t, srv, other)
			execution := linkLaunchExecution(t, srv, source.WorkspaceID)
			if state == "finished" {
				sourcePeer.finishAndWait(t, srv, source.WorkspaceID, exitReport(execution.ID.String(), 0, 0))
			}

			attacker.sendExit(t, execution.ID)
			attacker.barrier(t)
			got := linkGetExecutionRecord(t, srv, source.WorkspaceID, execution.ID)
			if state == "running" {
				if got.Result != nil {
					t.Fatalf("another workspace wrote the execution result: %+v", got.Result)
				}
			} else if !domain.StoresEvent(got, exitReport(execution.ID.String(), 0, 0).GetEvent().GetEventId(), domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32), StdoutOffset: new(int64)}) {
				t.Fatalf("lost the original workspace's exit: %+v", got.Result)
			}
			if _, found, err := srv.Terminals.Get(t.Context(), srv.TenantID, other.WorkspaceID, execution.ID); err != nil || found {
				t.Fatalf("foreign event created a record in attacker workspace: found=%t err=%v", found, err)
			}
		})
	}
}
