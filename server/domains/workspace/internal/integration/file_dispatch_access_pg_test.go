package integration_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/clientops"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type fileDispatchLink struct {
	*lingeringMachine
	calls []filesystem.Action
}

func (p *workspaceCase) fileLink() *fileDispatchLink {
	return &fileDispatchLink{lingeringMachine: &lingeringMachine{fakeDaemon: p.daemon, route: shared.Machine{
		Tenant: p.tenantID, Workspace: p.ID, Credential: p.credentialID, Start: p.daemon.bootSequence, Epoch: p.daemon.epoch,
		Environment: public.EnvironmentInfo{Availability: public.Online, Files: true},
	}}}
}

func (l *fileDispatchLink) FileCall(_ context.Context, _ shared.Machine, req filesystem.Request) (filesystem.Result, error) {
	l.calls = append(l.calls, req.Action)
	if req.Action == filesystem.Read {
		return filesystem.Result{Data: []byte("contents")}, nil
	}
	return filesystem.Result{}, nil
}

func (l *fileDispatchLink) ClientMachine(ctx context.Context, id public.WorkspaceID, access shared.ForwardAccess) (shared.Machine, error) {
	return l.Machine(ctx, access.Tenant, id)
}

func (p *workspaceCase) revokeDuringRouteLock(t *testing.T, request func() error) {
	t.Helper()
	err := p.whileHolding(t, func(c context.Context, tx db.Tx) error {
		_, err := p.store.LockSpawnTarget(c, tx, p.tenantID, p.ID, p.daemon.bootSequence, p.daemon.epoch)
		return err
	}, request, func() { p.tenants.removeMember(p.tenantID, p.memberID) })
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
}

func TestFileDispatchRechecksMembershipAfterRegistrationLock(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := p.dispatchMember(t)
	link := p.fileLink()
	svc := process.New(process.Dependencies{Base: p.svc.processService.Base, Daemon: link})
	w, err := svc.Open(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	files := w.Files()
	write := func() error { return files.WriteFile(ctx, "project.txt", []byte("contents"), 0o600) }
	if err = write(); err != nil {
		t.Fatal(err)
	}
	p.removeDuringDispatch(t, write)
	p.tenants.restoreMember(p.tenantID, p.memberID)
	p.revokeDuringRouteLock(t, write)
	if !slices.Equal(link.calls, []filesystem.Action{filesystem.Write}) {
		t.Fatalf("unexpected writes after member removal: %v", link.calls)
	}
	p.tenants.restoreMember(p.tenantID, p.memberID)
	if data, readErr := files.ReadFile(ctx, "project.txt"); readErr != nil || string(data) != "contents" {
		t.Fatalf("rejoined member could not read: %v", readErr)
	}

	// A check only at delivery would hide the result but still send the read.
	p.removeDuringDispatch(t, func() error {
		_, readErr := files.ReadFile(ctx, "project.txt")
		return readErr
	})
	if !slices.Equal(link.calls, []filesystem.Action{filesystem.Write, filesystem.Read}) {
		t.Fatalf("unexpected reads after member removal: %v", link.calls)
	}
}

func TestWorkspaceCapabilitiesRecheckMemberAfterRouteLock(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	link := p.fileLink()
	req := sessionpub.BindingRequest{TenantID: p.tenantID, SessionID: sessionpub.NewSessionID(), WorkspaceID: p.ID, WorkerFence: strings.Repeat("a", 64)}
	var authority bindingAuthority
	authority.publish(workerBinding{request: req, actor: p.memberID})
	operations := clientops.New(p.svc.processService, link, &authority)
	p.revokeDuringRouteLock(t, func() error {
		got, err := operations.WorkspaceCapabilities(t.Context(), req)
		if got != (sessionpub.WorkspaceCapabilities{}) {
			t.Error("capabilities reached a caller who lost access during the route lock wait")
		}
		return err
	})
}
