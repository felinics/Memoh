package integration_test

import (
	"testing"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestFinalEventForAnotherWorkspaceIsNotRecordedOrAcknowledged(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	owner, other := srv.NewWorkspace(t), srv.NewWorkspace(t)
	connectLinkDaemon(t, srv, owner)
	attacker := connectLinkDaemon(t, srv, other)
	terminal := linkCreateTerminal(t, srv, owner.WorkspaceID)

	attacker.sendExit(t, terminal.ID)
	attacker.requireEventReject(t, terminal.ID, linkv1.EventRejectReason_EVENT_REJECT_REASON_TERMINAL_UNAVAILABLE)
	if got := linkGetTerminal(t, srv, terminal.ID); got.Result != nil {
		t.Fatalf("another Workspace wrote the terminal result: %+v", got.Result)
	}
}

func TestFinalEventForAnotherWorkspacesFinishedTerminalIsNotAcknowledged(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	owner, other := srv.NewWorkspace(t), srv.NewWorkspace(t)
	ownerPeer := connectLinkDaemon(t, srv, owner)
	attacker := connectLinkDaemon(t, srv, other)
	terminal := linkCreateTerminal(t, srv, owner.WorkspaceID)
	ownerPeer.sendExit(t, terminal.ID)
	if ack := ownerPeer.next(t).GetEventAck(); ack == nil {
		t.Fatal("the owning Workspace's event was not acknowledged")
	}

	attacker.sendExit(t, terminal.ID)
	attacker.requireEventReject(t, terminal.ID, linkv1.EventRejectReason_EVENT_REJECT_REASON_TERMINAL_UNAVAILABLE)
}

func TestOutputForAnotherWorkspaceIsNotCached(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	owner, other := srv.NewWorkspace(t), srv.NewWorkspace(t)
	ownerPeer := connectLinkDaemon(t, srv, owner)
	attacker := connectLinkDaemon(t, srv, other)
	terminal := linkCreateTerminal(t, srv, owner.WorkspaceID)

	attacker.sendOutput(t, terminal.ID, "forged")
	attacker.requireOutputReject(t, linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_TERMINAL_UNAVAILABLE)
	if got := srv.Output.Read(t.Context(), terminal, domain.ChannelStdout, 0, 64); got != nil {
		t.Fatalf("another Workspace wrote terminal output: %q", got)
	}
	ownerPeer.sendOutput(t, terminal.ID, "real")
	if ack := ownerPeer.next(t).GetOutputAck(); !ack.GetAccepted() || ack.GetLength() != 4 {
		t.Fatalf("owner output ack = %+v, want accepted with length 4", ack)
	}
}

func TestCreateTerminalWithAnIDUsedByAnotherWorkspaceIsRejected(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	first, second := srv.NewWorkspace(t), srv.NewWorkspace(t)
	connectLinkDaemon(t, srv, first)
	connectLinkDaemon(t, srv, second)
	terminal := linkCreateTerminal(t, srv, first.WorkspaceID)

	_, err := srv.API.Launch(srv.Manager(t.Context()), process.LaunchInput{
		TenantID: srv.TenantID, TerminalID: terminal.ID, WorkspaceID: second.WorkspaceID, Argv: []string{"true"},
	})
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
}
