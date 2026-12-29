package integration_test

import (
	"testing"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestLateResultOnlyTheOriginalRunCanConfirmLoss(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reconnect bool
		exitCode  int32
		stdout    *int64
	}{
		{name: "original connection with offset", exitCode: 17, stdout: new(int64(12))},
		{name: "new connection on original boot", reconnect: true, exitCode: 23},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newLinkServer(t)
			original := connectLinkDaemon(t, srv, srv.linkWorkspace)
			execution := linkLaunchExecution(t, srv, srv.WorkspaceID)
			event := linkExitEvent(execution.ID)
			event.ExitCode, event.StdoutOffset = new(tc.exitCode), tc.stdout
			if tc.reconnect {
				first := original
				original = connectLinkDaemon(t, srv, srv.linkWorkspace)
				first.requireClosedAs(t, linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED)
			}

			srv.StartAnotherHolder(t)
			replacement, boot := linkNewRun(t, srv, "replacement")
			if boot <= execution.BootSequence {
				t.Fatalf("replacement boot = %d, want later than %d", boot, execution.BootSequence)
			}
			replacement.sendHello(t, &linkv1.Hello{StartSequence: boot})
			forceTerminalDue(t, srv.Redis, srv.TenantID, srv.WorkspaceID, execution.ID)
			res, err := srv.Terminals.Sweep(t.Context(), terminals.Bucket(srv.TenantID, srv.WorkspaceID), 16)
			if err != nil || len(res.Lost) != 1 {
				t.Fatalf("Sweep lost = (%+v, %v)", res.Lost, err)
			}
			if err = srv.API.PublishAndAck(t.Context(), toTestProcessNotif(res.Lost[0])); err != nil {
				t.Fatal(err)
			}
			notices := srv.Events.Snapshot()
			hint := public.ProcessResultAvailableV1{
				TenantID: execution.TenantID, WorkspaceID: execution.WorkspaceID.UUID(),
				ExecutionID: execution.ID.String(),
			}
			if len(notices) != 1 || notices[0].Type != public.EventProcessResultAvailableV1 || notices[0].Data != hint {
				t.Fatal("expected one result notification on loss")
			}

			// The same credential on a replacement boot cannot confirm the original run's loss.
			replacement.sendEvent(t, event)
			replacement.barrier(t)
			if got := linkGetExecutionRecord(t, srv, srv.WorkspaceID, execution.ID); got.Result == nil || got.Result.Result != domain.ResultLost || got.FinalEventID != "" || srv.Events.Len() != 1 {
				t.Fatalf("replacement run altered the lost result: %+v", got.Result)
			}

			original.sendEvent(t, event)
			linkRequireEventually(t, "original run corrects retained loss", func() bool {
				got := linkGetExecutionRecord(t, srv, srv.WorkspaceID, execution.ID)
				return got.Result != nil && got.Result.Result == domain.ResultExit
			})
			confirmed := linkGetExecutionRecord(t, srv, srv.WorkspaceID, execution.ID)
			want := domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(tc.exitCode), StdoutOffset: tc.stdout}
			if !confirmed.SameAttempt(execution) || !domain.StoresEvent(confirmed, event.GetEventId(), want) {
				t.Fatalf("original run did not confirm the exit: got %+v, want %+v", confirmed.Result, want)
			}
			// Late correction does not emit a second notification.
			if n := srv.Events.Len(); n != 1 {
				t.Fatalf("published %d notifications, want 1", n)
			}

			original.sendEvent(t, event)
			original.sendExit(t, execution.ID)
			original.barrier(t)
			got := linkGetExecutionRecord(t, srv, srv.WorkspaceID, execution.ID)
			if !domain.StoresEvent(got, confirmed.FinalEventID, *confirmed.Result) || !got.Result.FinishedAt.Equal(confirmed.Result.FinishedAt) {
				t.Fatalf("replay changed the confirmed result: %+v", got.Result)
			}
			if !got.SameAttempt(execution) || srv.SpawnCount(execution.ID) != 1 || srv.Events.Len() != 1 {
				t.Fatal("correction changed the original execution, repeated dispatch, or re-notified")
			}
		})
	}
}
