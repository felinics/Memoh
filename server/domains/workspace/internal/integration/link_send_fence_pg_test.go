package integration_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/routing"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type pausedMaintenance struct {
	routing.Table
	resume chan struct{}
}

func (p pausedMaintenance) Maintain(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, r shared.Route, renewed func(bool)) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.resume:
		return p.Table.Maintain(ctx, tenant, workspace, r, renewed)
	}
}

func TestMachineFileWriteFencedByNewEpoch(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	routes := srv.redisRoutes(redistest.Connect(t).NewClient(t), 0)
	srv.StartRoutedHolder(t, pausedMaintenance{Table: routes, resume: make(chan struct{})})
	former := srv.Receiver.Daemon
	var writes atomic.Int32
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.capabilities = []string{"files_v3"}
	p.fileReply = func(req *linkv1.FileSystemRequest) *linkv1.FileSystemReply {
		writes.Add(1)
		return &linkv1.FileSystemReply{Id: req.GetId(), Status: linkv1.FileStatus_FILE_STATUS_OK}
	}
	p.handshake(t, srv.WorkspaceID, "same")
	p.hello(t, p.next(t).GetWelcome().GetStartSequence())
	waitForConnectionRoute(t, srv, srv.WorkspaceID)
	ctx, cancel := context.WithTimeout(srv.Member(t.Context()), linkWaitTimeout)
	defer cancel()
	target, err := former.Machine(ctx, srv.TenantID, srv.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	req := files.Request{Action: files.Write, Path: "target", Data: []byte("content")}
	srv.StartAnotherHolder(t)
	next, boot := linkNewRun(t, srv, "same")
	if _, err = former.FileCall(ctx, target, req); err != nil || writes.Load() != 1 {
		t.Fatal("a handshake alone displaced the active connection", err)
	}
	// Only PostgreSQL sees the new Hello. The old socket and route table
	// still point at the selected connection on the same daemon boot.
	next.hello(t, boot)
	waitForConnectionRoute(t, srv, srv.WorkspaceID)
	if current, e := srv.Daemon.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID); e != nil || current.Sequence != target.Start || current.Epoch <= target.Epoch {
		t.Fatalf("expected a later epoch on the same boot: %+v, %v", current, e)
	}
	if old, e := former.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID); e != nil || old.Epoch != target.Epoch {
		t.Fatal("former holder lost its local connection before the write", e)
	}
	if _, err = former.FileCall(ctx, target, req); !errors.Is(err, public.ErrWorkspaceOffline) || errors.Is(err, public.ErrOutcomeUnknown) || writes.Load() != 1 {
		t.Fatalf("stale file write: writes=%d, err=%v", writes.Load(), err)
	}
}
