package daemon_test

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/daemon"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/routing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type socket struct {
	connections.Peer
	closed bool
}

type holder struct {
	daemon.Forwarder
	machine   shared.Machine
	lookupErr error
	lookups   int
	probes    []shared.Route
	member    shared.ForwardAccess
	starts    []shared.Route
	startID   domain.ExecutionID
	writes    []shared.Route
	reads     []shared.Route
}

func (*socket) Capabilities() connections.Capabilities {
	return connections.Capabilities{SupportsFiles: true}
}

func (p *socket) Closed() bool { return p.closed }

func (p *socket) Close(connections.CloseReason) { p.closed = true }

func (h *holder) Lookup(context.Context, uuid.UUID, public.WorkspaceID) (shared.Route, bool, error) {
	h.lookups++
	if h.lookupErr != nil || h.machine.Workspace.IsZero() {
		return shared.Route{}, false, h.lookupErr
	}
	return h.machine.Route(), true, nil
}

func (h *holder) HasPeer(id uuid.UUID) bool { return id == h.machine.Holder }

func (h *holder) Machine(_ context.Context, route shared.Route, tenant uuid.UUID, id public.WorkspaceID) (shared.Machine, error) {
	h.probes = append(h.probes, route)
	if route != h.machine.Route() || tenant != h.machine.Tenant || id != h.machine.Workspace {
		return shared.Machine{}, public.ErrWorkspaceOffline
	}
	return h.machine, nil
}

func (h *holder) ClientMachine(ctx context.Context, route shared.Route, id public.WorkspaceID, access shared.ForwardAccess) (shared.Machine, error) {
	h.member = access
	return h.Machine(ctx, route, access.Tenant, id)
}

func (h *holder) ForwardSpawn(_ context.Context, target shared.Route, workspace public.WorkspaceID, job shared.ForwardedSpawn) (bool, error) {
	h.starts = append(h.starts, target)
	if workspace != h.machine.Workspace || job.TenantID != h.machine.Tenant {
		return false, shared.Forbidden()
	}
	h.startID = job.ExecutionID
	return true, public.ErrOutcomeUnknown
}

func (h *holder) FileCall(_ context.Context, target shared.Machine, _ files.Request) (files.Result, error) {
	h.writes = append(h.writes, target.Route())
	return files.Result{}, public.ErrOutcomeUnknown
}

func (h *holder) ReadOutput(_ context.Context, target shared.Route, _ process.ReadOutputRequest) (domain.OutputChunk, error) {
	h.reads = append(h.reads, target)
	return domain.OutputChunk{}, public.ErrOutputLost
}

func TestUnknownHolderCannotReportARunChange(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := shared.Machine{
		Tenant: uuid.NewV7(), Workspace: public.NewWorkspaceID(), Holder: uuid.NewV7(),
		Credential: domain.NewCredentialID(), Start: 2, Epoch: 3,
	}
	routes, peer := &holder{machine: m}, &holder{machine: m}
	routes.machine.Holder = uuid.NewV7()
	client := daemon.NewClient(nil).WithForwarder(routes, peer)
	req := process.KillRequest{
		TenantID: m.Tenant, WorkspaceID: m.Workspace, CredentialID: m.Credential,
		BootSequence: 1, ExecutionID: domain.NewExecutionID(),
	}
	if err := client.Kill(ctx, req); !errors.Is(err, process.ErrNotConnected) {
		t.Fatal("unconfigured holder was treated as a known run", err)
	}
	routes.machine.Holder = m.Holder
	if err := client.Kill(ctx, req); !errors.Is(err, process.ErrBootChanged) {
		t.Fatal("a newer run accepted a stop for its predecessor", err)
	}
	if routes.lookups != 2 || peer.lookups != 0 || len(peer.probes) != 0 {
		t.Fatal("stop request used a second route source or probed the daemon")
	}
}

func TestRemoteOutputRequiresOriginalBootAndCredential(t *testing.T) {
	t.Parallel()
	m := shared.Machine{
		Tenant: uuid.NewV7(), Workspace: public.NewWorkspaceID(), Holder: uuid.NewV7(),
		Credential: domain.NewCredentialID(), Start: 2, Epoch: 3,
	}
	routes, peer := &holder{machine: m}, &holder{machine: m}
	client := daemon.NewClient(nil).WithForwarder(routes, peer)
	req := process.ReadOutputRequest{
		TenantID: m.Tenant, WorkspaceID: m.Workspace, ExecutionID: domain.NewExecutionID(),
		CredentialID: m.Credential, BootSequence: 2, Limit: 8,
	}
	if _, err := client.ReadOutput(t.Context(), req); !errors.Is(err, public.ErrOutputLost) || len(peer.reads) != 1 || peer.reads[0] != m.Route() {
		t.Fatal("output was not requested from the matching boot", err)
	}
	req.BootSequence = 1
	if _, err := client.ReadOutput(t.Context(), req); !errors.Is(err, process.ErrBootChanged) || len(peer.reads) != 1 {
		t.Fatal("newer boot received an output request for an older boot", err)
	}
	req.BootSequence = 2
	routes.machine.Credential = domain.NewCredentialID()
	if _, err := client.ReadOutput(t.Context(), req); !errors.Is(err, process.ErrBootChanged) || len(peer.reads) != 1 {
		t.Fatal("replacement credential received an output request", err)
	}
	routes.machine.Credential, req.CredentialID = domain.CredentialID{}, domain.CredentialID{}
	if _, err := client.ReadOutput(t.Context(), req); !errors.Is(err, process.ErrNotConnected) || len(peer.reads) != 1 {
		t.Fatal("credential-free route received an output request", err)
	}
}

func TestClientMachineRequiresBoundMemberBeforeLookup(t *testing.T) {
	t.Parallel()
	actor := uuid.NewV7()
	h := &holder{machine: shared.Machine{
		Tenant: uuid.NewV7(), Workspace: public.NewWorkspaceID(), Holder: uuid.NewV7(), Start: 1, Epoch: 2,
		Credential: domain.NewCredentialID(), Environment: public.EnvironmentInfo{Availability: public.Online},
	}}
	client := daemon.NewClient(nil).WithForwarder(h, h)
	access := shared.ForwardAccess{
		Tenant: h.machine.Tenant, Principal: actor, Revision: 7,
		Scope: domain.Caller{MemberID: actor, Session: true},
	}
	login := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession, ActorID: actor, TenantID: access.Tenant,
	})
	if _, err := client.ClientMachine(login, h.machine.Workspace, access); err == nil {
		t.Fatal("mixed login and connector identities")
	}
	other := access
	other.Scope.MemberID = uuid.NewV7()
	if _, err := client.ClientMachine(t.Context(), h.machine.Workspace, other); err == nil || h.lookups != 0 {
		t.Fatal("unbound probe resolved a route")
	}
	other = access
	other.Scope.Session = false
	if _, err := client.ClientMachine(t.Context(), h.machine.Workspace, other); err == nil || h.lookups != 0 {
		t.Fatal("a non-session probe resolved a route")
	}
	for i, revision := range []int64{0, 7, 8} {
		access.Revision = revision
		m, err := client.ClientMachine(t.Context(), h.machine.Workspace, access)
		if err != nil || m != h.machine || h.member != access || h.lookups != i+1 || len(h.probes) != i+1 || h.probes[i] != h.machine.Route() {
			t.Fatalf("probe %d lost its route, member or revision: %v", i, err)
		}
	}
}

func TestRemoteOnlyDispatchKeepsOriginalHolder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	id, tenant := public.NewWorkspaceID(), uuid.NewV7()
	port := daemon.NewClient(nil)
	if _, err := port.CurrentBoot(ctx, tenant, id); !errors.Is(err, process.ErrNotConnected) {
		t.Fatal("unconfigured caller selected a target", err)
	}
	h := &holder{machine: shared.Machine{
		Tenant: tenant, Workspace: id, Holder: uuid.NewV7(), Start: 1, Epoch: 2,
		Credential:  domain.NewCredentialID(),
		Environment: public.EnvironmentInfo{Availability: public.Online, Process: true, PTY: true},
	}}
	caller := port.WithForwarder(h, h)
	boot, err := caller.CurrentBoot(ctx, tenant, id)
	if err != nil || boot.Route() != h.machine.Route() || !boot.SupportsExec || !boot.SupportsPTY {
		t.Fatal("missing holder or source binding", err)
	}
	h.machine.Holder, h.machine.Epoch = uuid.NewV7(), 3
	local := func() error {
		t.Fatal("remote caller attempted to claim a local start")
		return nil
	}
	job := shared.ForwardedSpawn{TenantID: tenant, ExecutionID: domain.NewExecutionID()}
	forward := func(send process.ForwardSpawn) error {
		_, sendErr := send(ctx, id, job)
		return sendErr
	}
	if err = caller.DispatchSpawn(boot, local, forward); !errors.Is(err, public.ErrOutcomeUnknown) {
		t.Fatal("lost reply treated as a known outcome", err)
	}
	if h.lookups != 1 || len(h.starts) != 1 || h.starts[0] != boot.Route() || h.startID != job.ExecutionID {
		t.Fatal("start was retried, redirected or changed execution")
	}
	boot.Holder = uuid.Nil()
	if err = caller.DispatchSpawn(boot, local, forward); !errors.Is(err, process.ErrNotSent) || len(h.starts) != 1 {
		t.Fatal("a target without a holder reached dispatch", err)
	}
}

func TestMachineDistinguishesRouteFailureFromAbsence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tenant, id := uuid.NewV7(), public.NewWorkspaceID()
	h := &holder{}
	client := daemon.NewClient(nil).WithForwarder(h, h)
	if m, err := client.Machine(ctx, tenant, id); !errors.Is(err, public.ErrWorkspaceOffline) || m != (shared.Machine{}) {
		t.Fatal("missing route did not report offline", err)
	}
	h.lookupErr = context.DeadlineExceeded
	want := shared.Machine{Tenant: tenant, Workspace: id, Environment: public.EnvironmentInfo{Availability: public.UnknownAvailability}}
	got, err := client.Machine(ctx, tenant, id)
	if err != nil || got != want {
		t.Fatal("route timeout must leave availability unknown without a target", err)
	}
	if _, err = client.FileCall(ctx, got, files.Request{}); !errors.Is(err, public.ErrWorkspaceOffline) {
		t.Fatal("an unknown observation allowed file delivery", err)
	}
	if _, err = client.CurrentBoot(ctx, tenant, id); !errors.Is(err, process.ErrNotConnected) {
		t.Fatal("a start requires a connection", err)
	}
	if err = client.Kill(ctx, process.KillRequest{TenantID: tenant, WorkspaceID: id}); !errors.Is(err, process.ErrNotConnected) {
		t.Fatal("a stop requires a connection", err)
	}
	actor := uuid.NewV7()
	access := shared.ForwardAccess{Tenant: tenant, Principal: actor, Scope: domain.Caller{MemberID: actor, Session: true}}
	if _, err = client.ClientMachine(ctx, id, access); !errors.Is(err, public.ErrWorkspaceOffline) {
		t.Fatal("a member probe requires a connection", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = client.Machine(canceled, tenant, id); !errors.Is(err, context.Canceled) {
		t.Fatal("caller cancellation became a successful observation", err)
	}
	if len(h.probes) != 0 || len(h.writes) != 0 || len(h.starts) != 0 {
		t.Fatal("an absent or unreadable route reached the holder")
	}
}

func TestNonOnlineSnapshotCannotDispatch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, status := range []public.Availability{public.Offline, public.UnknownAvailability} {
		m := shared.Machine{
			Tenant: uuid.NewV7(), Workspace: public.NewWorkspaceID(), Holder: uuid.NewV7(),
			Credential: domain.NewCredentialID(), Start: 1, Epoch: 2,
			Environment: public.EnvironmentInfo{Availability: status, Files: true, Process: true, PTY: true},
		}
		h := &holder{machine: m}
		client := daemon.NewClient(nil).WithForwarder(h, h)
		if boot, err := client.CurrentBoot(ctx, m.Tenant, m.Workspace); !errors.Is(err, process.ErrNotConnected) || boot != (process.Boot{}) {
			t.Fatalf("%s snapshot selected a boot: %v", status, err)
		}
		if _, err := client.FileCall(ctx, m, files.Request{Action: files.Write, Path: "x"}); !errors.Is(err, public.ErrWorkspaceOffline) {
			t.Fatalf("%s snapshot allowed file delivery: %v", status, err)
		}
		if h.lookups != 1 || len(h.probes) != 1 || h.probes[0] != m.Route() || len(h.writes) != 0 || len(h.starts) != 0 {
			t.Fatalf("%s snapshot triggered another probe or dispatch", status)
		}
	}
}

func TestMachinePageKeepsLocalObservationsOnRouteFailure(t *testing.T) {
	t.Parallel()
	tenant := uuid.NewV7()
	ids := []public.WorkspaceID{public.NewWorkspaceID(), public.NewWorkspaceID()}
	registry := connections.NewRegistry()
	for i, tenantID := range []uuid.UUID{tenant, uuid.NewV7()} {
		e := &connections.Entry{Peer: &socket{}, TenantID: tenantID, CredentialID: domain.NewCredentialID()}
		registry.Track(e)
		registry.Assign(e, ids[i], connection.Assignment{StartSequence: 1, Epoch: 1})
		if !registry.Adopt(e) {
			t.Fatal("connection not adopted")
		}
	}
	local := daemon.NewClient(registry)
	page := local.Machines(t.Context(), tenant, ids)
	if !page[ids[0]].Environment.Files || page[ids[1]].Environment != (public.EnvironmentInfo{Availability: public.Offline}) {
		t.Fatal("the local page must exclude another tenant's connection")
	}
	peer := &holder{}
	partial := local.WithForwarder(routing.Table{}, peer).Machines(t.Context(), tenant, ids)
	if len(partial) != 1 || partial[ids[0]] != page[ids[0]] || len(peer.probes) != 0 {
		t.Fatal("an unavailable route table must leave remote entries unknown without probing")
	}
}

func TestNewLocalSocketDoesNotTakeOverSelectedOperations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	id, tenant := public.NewWorkspaceID(), uuid.NewV7()
	h := &holder{machine: shared.Machine{
		Tenant: tenant, Workspace: id, Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 1, Epoch: 2,
		Environment: public.EnvironmentInfo{Availability: public.Online, Files: true, Process: true, PTY: true},
	}}
	registry := connections.NewRegistry()
	local := daemon.NewClient(registry)
	caller := local.WithForwarder(h, h)
	boot, err := caller.CurrentBoot(ctx, tenant, id)
	wantBoot := process.Boot{
		Holder: h.machine.Holder, CredentialID: h.machine.Credential, Sequence: h.machine.Start,
		Epoch: h.machine.Epoch, SupportsExec: true, SupportsPTY: true,
	}
	if err != nil || boot != wantBoot {
		t.Fatal("wrong remote boot or capabilities", err)
	}
	target, err := caller.Machine(ctx, tenant, id)
	if err != nil || target.Route() != boot.Route() {
		t.Fatal("file target did not name the original holder", err)
	}
	if _, err = local.LocalPeer(tenant, id); !errors.Is(err, process.ErrNotConnected) {
		t.Fatal("a holder request was redirected to another node", err)
	}
	adopt := func(epoch uint64) {
		t.Helper()
		entry := &connections.Entry{Peer: &socket{}, TenantID: tenant, CredentialID: boot.CredentialID}
		registry.Track(entry)
		registry.Assign(entry, id, connection.Assignment{StartSequence: boot.Sequence, Epoch: epoch})
		if !registry.Adopt(entry) {
			t.Fatal("failed to adopt a newer socket on the same run")
		}
	}
	adopt(3)
	h.machine.Epoch++
	job := shared.ForwardedSpawn{TenantID: tenant, ExecutionID: domain.NewExecutionID()}
	err = caller.DispatchSpawn(boot, func() error {
		t.Fatal("local claim attempted after remote selection")
		return nil
	}, func(send process.ForwardSpawn) error {
		possible, sendErr := send(ctx, id, job)
		if !possible {
			t.Fatal("lost reply ruled out a holder claim")
		}
		return sendErr
	})
	if !errors.Is(err, public.ErrOutcomeUnknown) || len(h.starts) != 1 || h.starts[0] != boot.Route() || h.startID != job.ExecutionID {
		t.Fatal("remote start did not preserve the original attempt and connection", err)
	}
	write := files.Request{Action: files.Write, Path: "project"}
	if _, err = caller.FileCall(ctx, target, write); !errors.Is(err, public.ErrOutcomeUnknown) || len(h.writes) != 1 || h.writes[0] != target.Route() {
		t.Fatal("retried or redirected a file modification", err)
	}
	selected, err := caller.Machine(ctx, tenant, id)
	if err != nil || selected.Epoch != 3 || selected.Holder != uuid.Nil() {
		t.Fatal("a new request did not select the local socket", err)
	}
	adopt(4)
	if _, err = caller.FileCall(ctx, selected, write); !errors.Is(err, public.ErrWorkspaceRestarted) {
		t.Fatal("replacement socket took over a pending file call", err)
	}
	if h.lookups != 2 || len(h.probes) != 2 || h.probes[0] != boot.Route() || h.probes[1] != target.Route() || len(h.writes) != 1 {
		t.Fatalf("unexpected forwarding: lookups=%d, probes=%v, writes=%d", h.lookups, h.probes, len(h.writes))
	}
}

func TestPatchNeverFollowsAReplacementRoute(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := shared.Machine{
		Tenant: uuid.NewV7(), Workspace: public.NewWorkspaceID(), Holder: uuid.NewV7(), Start: 1, Epoch: 2,
		Credential:  domain.NewCredentialID(),
		Environment: public.EnvironmentInfo{Availability: public.Online, Files: true},
	}
	h := &holder{machine: m}
	caller := daemon.NewClient(nil).WithForwarder(h, h)
	target, err := caller.Machine(ctx, m.Tenant, m.Workspace)
	if err != nil || !target.Environment.Files || len(h.probes) != 1 || h.probes[0] != m.Route() {
		t.Fatal("expected a single file capability probe", err)
	}
	h.machine.Holder = uuid.NewV7()
	h.machine.Epoch++
	req := files.Request{Action: files.ApplyPatch, Directories: []string{"alpha"}, Data: []byte("*** Begin Patch\n*** Delete File: x\n*** End Patch")}
	_, err = caller.FileCall(ctx, target, req)
	if !errors.Is(err, public.ErrOutcomeUnknown) || h.lookups != 1 || len(h.writes) != 1 || h.writes[0] != m.Route() {
		t.Fatal("retried or redirected an uncertain patch", err)
	}
}
