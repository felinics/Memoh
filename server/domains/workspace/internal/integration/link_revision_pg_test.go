package integration_test

import (
	"errors"
	"sync/atomic"
	"testing"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
)

type revisionLink struct {
	server *linkServer
	caller *process.Service
	sent   atomic.Int32
}

func newRevisionLink(t *testing.T, path string) *revisionLink {
	t.Helper()
	f := &revisionLink{}
	answer := func(cmd *linkv1.Command) *linkv1.CommandReply {
		if cmd.GetWriteStdin() != nil {
			f.sent.Add(1)
		}
		return linkDefaultReply(cmd)
	}
	if path == "forwarded" {
		f.server, f.caller, _ = remoteOperations(t, func(p *linkPeer) {
			p.capabilities, p.answer = []string{"pty", "exec_v1"}, answer
		})
	} else {
		srv := newLinkServer(t)
		connectLinkAnswering(t, srv, "same-run", answer)
		f.server = srv
		f.caller = process.New(process.Dependencies{
			Base: srv.executions.Base, Daemon: srv.Daemon, Events: srv.Events,
			Terminals: srv.TermAdapter, ToolIndex: srv.ToolIndex, Routes: srv.Receiver.Daemon.LookupRoute,
		})
	}
	base := *f.caller.Base
	f.caller.Base = &base
	return f
}

func (f *revisionLink) rejectAfterReenable(t *testing.T, action string, send func() error) {
	t.Helper()
	before := f.sent.Load()
	tx := f.caller.Tx
	changed := false
	f.caller.Tx = afterCommit{TenantTransactor: tx, check: func() {
		f.caller.Tx = tx
		ctx := f.server.Member(t.Context())
		for _, change := range []domain.Change{domain.Disable, domain.Enable} {
			if _, err := f.server.API.ChangeWorkspace(ctx, f.server.WorkspaceID, change, ""); err != nil {
				t.Fatal(err)
			}
		}
		changed = true
	}}
	if err := send(); !changed || err == nil || f.sent.Load() != before {
		t.Fatalf("%s: changed=%t, commands=%d, err=%v", action, changed, f.sent.Load()-before, err)
	}
}

func TestTerminalInputKeepsOpeningRevision(t *testing.T) {
	for _, path := range []string{"local", "forwarded"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			f := newRevisionLink(t, path)
			ctx := f.server.Member(t.Context())
			record, err := f.server.API.Launch(ctx, f.server.Attempt("cat"))
			if err != nil {
				t.Fatal(err)
			}
			key := spi.ProcessKey{WorkspaceID: record.WorkspaceID, ExecutionID: record.ID}
			old := attachProcess(ctx, t, f.caller, record, 0)
			f.rejectAfterReenable(t, "handle input", func() error { return old.SendInput(ctx, []byte("old")) })
			if err = old.SendInput(ctx, []byte("still old")); !errors.Is(err, public.ErrWorkspaceRestarted) {
				t.Fatal("a rejected handle acquired the new revision", err)
			}
			f.rejectAfterReenable(t, "unary input", func() error { return f.caller.SendInput(ctx, key, []byte("old"), false) })
			fresh := attachProcess(ctx, t, f.caller, record, 0)
			if err = fresh.SendInput(ctx, []byte("new")); err != nil || f.sent.Load() != 1 {
				t.Fatal("reopened terminal did not write exactly once", err)
			}
		})
	}
}
