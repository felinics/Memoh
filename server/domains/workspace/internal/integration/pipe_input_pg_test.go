package integration_test

import (
	"errors"
	"io"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestWritableSpawnRejectsRedeliveryAndUnconfirmedCloses(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	run := p.connectRun(t, "pipes")
	p.daemon.bootSequence = run.StartSequence
	ctx := t.Context()
	id := domain.NewTerminalID()
	trm, err := p.svc.Launch(teamManager(ctx, p.tenantID), process.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: id, Argv: []string{"cat"}, Stdin: true})
	if err != nil || !trm.Stdin || !p.daemon.spawns[0].Stdin {
		t.Fatalf("initial pipe: %+v %v", trm, err)
	}
	p.setSpawnState(t, id, true, false)
	p.requireForwardRejected(t, run.Epoch)
	proc, err := p.svc.BindProcess(trm, nil, uuid.NewV7())
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Detach()
	p.daemon.writeReplies = []writeReply{{outcome: domain.WriteUnknown}, {outcome: domain.WriteUnknown}, {outcome: domain.WriteOK}, {outcome: domain.WriteOK}}
	if err = proc.SendInput(ctx, []byte("a")); !errors.Is(err, public.ErrOutcomeUnknown) || len(p.daemon.writes) != 1 {
		t.Fatalf("uncertain input was retried: %v", err)
	}
	if err = proc.CloseStdin(ctx); !errors.Is(err, public.ErrOutcomeUnknown) || len(p.daemon.writes) != 2 {
		t.Fatalf("unconfirmed close: %v", err)
	}
	if err = proc.SendInput(ctx, []byte("b")); err != nil {
		t.Fatalf("close falsely reported as complete: %v", err)
	}
	if err = proc.CloseStdin(ctx); err != nil {
		t.Fatal(err)
	}
	if err = proc.SendInput(ctx, []byte("later")); !errors.Is(err, io.ErrClosedPipe) || len(p.daemon.writes) != 4 {
		t.Fatalf("write after EOF: %v", err)
	}
	writes := p.daemon.writes
	if !writes[1].Close || !writes[3].Close || writes[0].WriteID == uuid.Nil() || writes[0].WriteID == writes[2].WriteID {
		t.Fatal("invalid input identities or close commands")
	}
}

func TestPipeControlsCannotAffectAReplacementOrPTY(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := t.Context()
	id := domain.NewTerminalID()
	in := process.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: id, Argv: []string{"cat"}, Stdin: true, PTY: domain.PTYSize{Rows: 24, Cols: 80}}
	p.daemon.pty = true
	if _, err := p.svc.Launch(teamManager(ctx, p.tenantID), in); err == nil || len(p.daemon.spawns) != 0 {
		t.Fatal("started a PTY with a separate pipe")
	}
	in.PTY = domain.PTYSize{}
	trm, err := p.svc.Launch(teamManager(ctx, p.tenantID), in)
	if err != nil {
		t.Fatal(err)
	}
	proc, err := p.svc.BindProcess(trm, nil, uuid.NewV7())
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Detach()
	if _, err = p.db.OpenSuperuser(t).Exec(ctx, `UPDATE public.ws_terminals SET created_at=created_at+interval '1 second' WHERE id=$1`, id.UUID()); err != nil {
		t.Fatal(err)
	}
	for _, got := range []error{proc.CloseStdin(ctx), proc.SendInput(ctx, []byte("stale"))} {
		if !errors.Is(got, public.ErrProcessNotFound) || len(p.daemon.writes) != 0 {
			t.Fatalf("stale handle reached the daemon: %v", got)
		}
	}
}

func TestOldPipeRunCannotConfirmInputOrClose(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := t.Context()
	trm, err := p.svc.Launch(teamManager(ctx, p.tenantID), process.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, TerminalID: domain.NewTerminalID(), Argv: []string{"cat"}, Stdin: true})
	if err != nil {
		t.Fatal(err)
	}
	proc, err := p.svc.BindProcess(trm, nil, uuid.NewV7())
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Detach()
	p.daemon.writeReplies = []writeReply{{err: process.ErrBootChanged}, {err: process.ErrBootChanged}}
	for _, got := range []error{proc.SendInput(ctx, []byte("line")), proc.CloseStdin(ctx)} {
		if !errors.Is(got, public.ErrOutcomeUnknown) {
			t.Errorf("old pipe status: %v", got)
		}
	}
	if len(p.daemon.writes) != 2 {
		t.Fatal("retried input on a new run")
	}
}
