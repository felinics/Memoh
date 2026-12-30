package integration_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/clientops"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const clientPatchInput = `*** Begin Patch
*** Add File: notes
+first
*** Update File: draft
*** Move to: final
@@
-old
+new
*** Delete File: obsolete
*** End Patch`

type patchReservation struct {
	request sessionpub.Invocation
	intent  sessionpub.PatchIntent
}

type patchAuthority struct {
	*clientLease[patchReservation]
	gate *pausedClientCheck
}

// The requesting connector can resolve the same reservation but cannot claim it.
type patchHolder struct {
	patchAuthority
	claims atomic.Int32
}

type workerBinding struct {
	request sessionpub.BindingRequest
	actor   uuid.UUID
}

type bindingAuthority struct {
	clientLease[workerBinding]
	gate *pausedClientCheck
}

type discoveryMembers struct {
	*fakeTenants
	chat iampub.TenantActor
}

func reservePatch(tenant uuid.UUID, workspace public.WorkspaceID, actor uuid.UUID) patchReservation {
	return patchReservation{
		request: clientInvocation(tenant, workspace),
		intent:  sessionpub.PatchIntent{ActorID: actor, Directory: "project with spaces", Patch: clientPatchInput},
	}
}

func (a *patchAuthority) ResolvePatch(ctx context.Context, req sessionpub.Invocation) (sessionpub.PatchIntent, func(context.Context) error, error) {
	r := a.current.Load()
	verify, err := a.check(ctx, r, req == r.request, a.gate)
	if err != nil {
		return sessionpub.PatchIntent{}, nil, err
	}
	return r.intent, verify, nil
}

func (h *patchHolder) ClaimDispatch(ctx context.Context, req sessionpub.Invocation) error {
	if h.claims.Add(1) != 1 || req != h.current.Load().request {
		return shared.Forbidden()
	}
	return ctx.Err()
}

func (h *patchHolder) answerPatch(t *testing.T, req *linkv1.FileSystemRequest) *linkv1.FileSystemReply {
	t.Helper()
	intent := h.current.Load().intent
	if h.claims.Load() != 1 || req.GetId() == "" || req.GetApplyPatch().GetPatch() != intent.Patch ||
		!slices.Equal(req.GetDirectories(), []string{intent.Directory}) {
		t.Error("expected one claimed whole patch in the bound directory")
	}
	return &linkv1.FileSystemReply{
		Id: req.GetId(), Status: linkv1.FileStatus_FILE_STATUS_OK,
		Patch: &linkv1.FilePatchResult{Changes: []*linkv1.FilePatchChange{
			{Operation: "add", Status: "applied", Added: 1},
			{Operation: "move", Status: "conflict", Moved: true},
			{Operation: "delete", Status: "unattempted"},
		}},
	}
}

func (a *bindingAuthority) ResolveBinding(ctx context.Context, req sessionpub.BindingRequest) (sessionpub.BindingIntent, func(context.Context) error, error) {
	b := a.current.Load()
	verify, err := a.check(ctx, b, req == b.request, a.gate)
	if err != nil {
		return sessionpub.BindingIntent{}, nil, err
	}
	return sessionpub.BindingIntent{ActorID: b.actor, Directory: "."}, verify, nil
}

func (m *discoveryMembers) HasMemberPermissionTx(ctx context.Context, r db.Reader, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	if required == sessionpub.PermChatUse {
		return actor == m.chat, nil
	}
	return m.fakeTenants.HasMemberPermissionTx(ctx, r, actor, required)
}

func TestWorkspaceOperationWorkerCapabilities(t *testing.T) {
	t.Parallel()
	f, tenant := newFixture(t), uuid.NewV7()
	f.tenants.tenant.ID = iampub.TenantIDFromUUID(tenant)
	ws := f.registerWorkspace(t, tenant)
	id := ws.ID
	routes := terminalRouteTable(t)
	forward := f.terminalForwarder(routes)
	holder, peer, _ := startTerminalHolder(t, f, ws, routes, forward)
	guest := holder.connect(t, "discovery", []string{"pty", "exec_v1", "files_v3", "cli_v3"})
	client := remoteDaemon(routes, forward)
	members := &discoveryMembers{fakeTenants: f.tenants, chat: tenantActor(tenant, f.memberID)}
	base := *f.svc.processService.Base
	base.Members = members
	caller := process.New(process.Dependencies{
		Base: &base, Daemon: client, Events: f.events,
		Terminals: f.termAdapter, ToolIndex: f.toolIndex, Routes: routes.Lookup,
	})
	req := sessionpub.BindingRequest{TenantID: tenant, SessionID: sessionpub.NewSessionID(), WorkspaceID: id, WorkerFence: strings.Repeat("a", 64)}
	var authority bindingAuthority
	binding := workerBinding{request: req, actor: f.memberID}
	authority.publish(binding)
	operations := clientops.New(caller, client, &authority)
	hidden, err := f.svc.RegisterMachine(tenantMember(t.Context(), tenant), registry.RegisterMachineInput{TenantID: tenant, Name: "other private device"})
	if err != nil {
		t.Fatal(err)
	}
	checkCatalog := func(got *sessionpub.WorkspaceCapabilities) {
		t.Helper()
		if got.Catalog == nil || len(got.Catalog.Workspaces) != 1 || got.Catalog.Workspaces[0].ID != id.String() || got.Catalog.Workspaces[0].ID == hidden.ID.String() {
			t.Fatalf("unexpected catalog: %+v", got.Catalog)
		}
		got.Catalog = nil
	}
	want := sessionpub.WorkspaceCapabilities{CLI: true, CanStart: true, CanInspect: true, CanReadOutput: true, CanStop: true, CanWriteStdin: true, CanPatch: true}
	got, err := operations.WorkspaceCapabilities(t.Context(), req)
	checkCatalog(&got)
	want.Name, want.Shell, want.Directory, want.Source = ws.Name, "/bin/sh", ".", got.Source
	if err != nil || got != want || got.Source == "" || peer.calls != 1 {
		t.Fatalf("capabilities %+v, want %+v after one probe, got %d: %v", got, want, peer.calls, err)
	}
	operations.ManagedAsksEnabled = true
	for _, permitted := range []bool{true, false} {
		want.CanAsk = permitted
		got, err = operations.WorkspaceCapabilities(t.Context(), req)
		checkCatalog(&got)
		if err != nil || got != want {
			t.Fatalf("ask offer did not follow the original member's permission: %+v, %v", got, err)
		}
		members.chat = iampub.TenantActor{}
	}
	probes := peer.calls
	other := req
	other.SessionID = sessionpub.NewSessionID()
	f.tenants.removeMember(tenant, binding.actor)
	got, err = operations.WorkspaceCapabilities(t.Context(), req)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	if got != (sessionpub.WorkspaceCapabilities{}) || peer.calls != probes {
		t.Fatal("removed member probed the holder or received capabilities")
	}
	f.tenants.restoreMember(tenant, binding.actor)
	got, err = operations.WorkspaceCapabilities(t.Context(), other)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	if got != (sessionpub.WorkspaceCapabilities{}) || peer.calls != probes {
		t.Fatal("a different session probed the holder or received capabilities")
	}

	// Replace the binding revision after the probe, preserving every request field.
	authority.gate = pauseCheck(3)
	done := pauseClientCall(t, authority.gate, operations.WorkspaceCapabilities, req)
	authority.publish(binding)
	close(authority.gate.resume)
	reply := checkedReply(t, authority.gate, done)
	_ = apperrtest.RequireCode(t, reply.err, authctx.CodeForbidden)
	if reply.result != (sessionpub.WorkspaceCapabilities{}) || peer.calls != probes+1 {
		t.Fatal("discovery failed to fence the original session after a single probe")
	}
	guest.barrier(t)
}

func TestWorkspaceOperationPatchHolder(t *testing.T) {
	t.Parallel()
	f, tenant := newFixture(t), uuid.NewV7()
	f.tenants.tenant.ID = iampub.TenantIDFromUUID(tenant)
	ws := f.registerWorkspace(t, tenant)
	id := ws.ID
	base := f.svc.processService.Base
	editor, absent := uuid.NewV7(), uuid.NewV7()
	f.tenants.removeMember(tenant, absent)
	routes := terminalRouteTable(t)
	forward := f.terminalForwarder(routes)
	holder, peer, _ := startTerminalHolder(t, f, ws, routes, forward)
	guest := holder.connect(t, "editor", []string{"pty", "exec_v1", "files_v3"})
	client := remoteDaemon(routes, forward)
	caller := process.New(process.Dependencies{Base: base, Daemon: client, Events: f.events})
	authority := patchAuthority{clientLease: new(clientLease[patchReservation])}
	h := patchHolder{patchAuthority: authority}
	holderOperations(holder.links, holder.Service, &h)
	operations := clientops.New(caller, client, &authority)
	unauthorized := reservePatch(tenant, id, absent)
	h.publish(unauthorized)
	result, accessErr := operations.ApplyPatch(t.Context(), unauthorized.request)
	_ = apperrtest.RequireCode(t, accessErr, authctx.CodeForbidden)
	if result != nil || peer.calls != 0 || h.claims.Load() != 0 {
		t.Fatal("unauthorized patch reached the holder")
	}

	// Only the holder pauses, after forwarding and under the link send lock.
	h.gate = pauseCheck(1)
	revoked := reservePatch(tenant, id, editor)
	h.publish(revoked)
	denied := pauseClientCall(t, h.gate, operations.ApplyPatch, revoked.request)
	f.tenants.removeMember(tenant, editor)
	close(h.gate.resume)
	if reply := checkedReply(t, h.gate, denied); reply.err == nil || reply.result != nil || h.claims.Load() != 0 {
		t.Fatal("revoked patch was claimed or returned evidence")
	}
	guest.barrier(t)

	f.tenants.restoreMember(tenant, editor)
	r := reservePatch(tenant, id, editor)
	h.publish(r)
	ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
	defer cancel()
	done := runClientCall(ctx, operations.ApplyPatch, r.request)
	select {
	case frame := <-guest.received:
		if frame.GetFileRequest() == nil {
			t.Fatalf("expected a file request, got %T", frame.GetBody())
		}
		answer := h.answerPatch(t, frame.GetFileRequest())
		guest.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_FileReply{FileReply: answer}})
	case reply := <-done:
		t.Fatal("operation returned before reaching the holder", reply.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	reply := <-done
	want := []patch.Change{
		{Operation: "add", Status: patch.Applied, Added: 1},
		{Operation: "move", Status: patch.Conflict, Moved: true},
		{Operation: "delete", Status: patch.Unattempted},
	}
	got := reply.result
	if reply.err != nil || got == nil || !slices.Equal(got.Changes, want) || h.claims.Load() != 1 {
		t.Fatal("connection holder lost partial changes or returned execution evidence", reply.err)
	}
	guest.barrier(t)
	catalog := registry.New(registry.Dependencies{Base: base, Credentials: f.svc.credentialService, CursorSealer: catalogSealer(t, f), Executions: f.termAdapter})
	page, err := catalog.ListExecutions(authctxtest.WithCustomer(t.Context(), editor, tenant, public.PermUse), id, 1, "")
	if err != nil || len(page.Items) != 0 {
		t.Fatal("expected an empty execution history after patch dispatch", err)
	}
}

func TestWorkspaceOperationPatchLostHolderReply(t *testing.T) {
	t.Parallel()
	authority := patchAuthority{clientLease: new(clientLease[patchReservation])}
	h := patchHolder{patchAuthority: authority}
	var sends atomic.Int32
	srv, client, peer := remoteOperationLink(t, func(p *linkPeer) {
		p.capabilities = []string{"files_v3"}
		p.fileReply = func(req *linkv1.FileSystemRequest) *linkv1.FileSystemReply {
			sends.Add(1)
			return h.answerPatch(t, req)
		}
		p.answer = func(cmd *linkv1.Command) *linkv1.CommandReply {
			t.Error("patch dispatched a process command")
			return linkDefaultReply(cmd)
		}
	})
	r := reservePatch(srv.TenantID, srv.WorkspaceID, uuid.NewV7())
	h.publish(r)
	holderOperations(srv.links, srv.executions, &h)
	operations := clientops.New(srv.caller(client), client, &authority)
	// Deliver the capability probe, then lose the reply to the mutation.
	peer.dropAfter = 2
	got, err := operations.ApplyPatch(t.Context(), r.request)
	if !errors.Is(err, public.ErrOutcomeUnknown) || got != nil {
		t.Fatal("lost reply did not produce an unknown outcome without evidence", err)
	}
	if peer.calls != 2 || peer.reply == nil || peer.last.GetTarget().GetHolderId() != srv.Receiver.Holder.String() || h.claims.Load() != 1 || sends.Load() != 1 {
		t.Fatalf("expected one probe and one patch on the selected holder: calls=%d claims=%d sends=%d", peer.calls, h.claims.Load(), sends.Load())
	}
}
