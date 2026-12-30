package integration_test

import (
	"errors"
	"sync/atomic"
	"testing"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func TestOfflineAttachPinsTheOriginalCredentialEvenOnTheSameBoot(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	ctx := authctx.WithContext(t.Context(), authctxtest.Customer(uuid.NewV7(), srv.TenantID, public.PermUse, public.PermManage))
	connectLinkAnswering(t, srv, "same-run", nil)
	initiator, record := linkLaunchPTY(t, srv)
	srv.Restart(t)
	ws, err := srv.API.Open(initiator, srv.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	cmd := ws.Command("true")
	attached, err := ws.Attach(initiator, record.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer attached.Detach()
	if err = srv.Revoke(ctx); err != nil {
		t.Fatal(err)
	}
	srv.linkWorkspace = srv.IssueCredential(t, srv.WorkspaceID)
	var leaked atomic.Int32
	connectLinkAnswering(t, srv, "same-run", func(cmd *linkv1.Command) *linkv1.CommandReply {
		if cmd.GetKill() == nil {
			leaked.Add(1)
		}
		return linkDefaultReply(cmd)
	})
	boot, err := srv.Daemon.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID)
	if err != nil || boot.Sequence != record.BootSequence || boot.CredentialID != srv.CredentialID {
		t.Fatalf("replacement boot: %+v, %v", boot, err)
	}
	if _, err = cmd.Spawn(initiator); !errors.Is(err, public.ErrWorkspaceRestarted) {
		t.Errorf("old view followed a new credential: %v", err)
	}
	if err = attached.SendInput(initiator, []byte("private")); !errors.Is(err, public.ErrAccessRevoked) {
		t.Errorf("attached process after revocation: %v", err)
	}
	key := spi.ProcessKey{WorkspaceID: srv.WorkspaceID, ExecutionID: record.ID}
	if err = srv.API.SendInput(initiator, key, []byte("private"), false); err == nil {
		t.Errorf("stale attempt accepted input after revocation")
	}
	if leaked.Load() != 0 {
		t.Fatalf("%d stale commands reached the replacement credential", leaked.Load())
	}
	fresh, err := srv.API.Open(ctx, srv.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := fresh.Command("true").Spawn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.Detach()
	if leaked.Load() != 1 {
		t.Fatal("fresh view could not use the replacement credential")
	}
}

func TestReplacementCredentialCannotSupplyOriginalHistory(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	first := connectLinkDaemon(t, srv, srv.linkWorkspace)
	record := linkLaunchExecution(t, srv, srv.WorkspaceID)
	first.finishAndWait(t, srv, srv.WorkspaceID, exitReport(record.ID.String(), 0, 0))
	first.sendExit(t, record.ID)
	first.barrier(t)
	linkRevoke(t, srv, srv.linkWorkspace)
	next := connectLinkDaemon(t, srv, srv.IssueCredential(t, srv.WorkspaceID))
	report := exitReport(record.ID.String(), 9, 5)
	next.send(t, report)
	next.barrier(t)
	got := linkGetExecutionRecord(t, srv, srv.WorkspaceID, record.ID)
	if got.Result == nil || got.Result.ExitCode == nil || *got.Result.ExitCode != 0 || got.CredentialID != record.CredentialID {
		t.Fatalf("replacement credential altered the original result: %+v", got)
	}
}
