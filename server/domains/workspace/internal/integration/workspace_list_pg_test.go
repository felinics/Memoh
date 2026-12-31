package integration_test

import (
	"context"
	"strings"
	"testing"
	"uuid"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/routing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type staticMachineReader struct {
	process.Daemon
	machine shared.Machine
	calls   int
}

// OnStart is synchronous: hold the real Redis batch until the change commits.
type pageReadBarrier struct {
	*tracetest.SpanRecorder
	change func()
}

func (b *pageReadBarrier) OnStart(_ context.Context, span sdktrace.ReadWriteSpan) {
	if strings.HasPrefix(span.Name(), "HGETALL ") && b.change != nil {
		change := b.change
		b.change = nil
		change()
	}
}

func TestListWorkspacesBatchesRemoteDiscovery(t *testing.T) {
	t.Parallel()
	const size = 20
	cfg, srv, holder := startSpawnHolder(t, "operations")
	ctx := srv.Member(t.Context())
	ids := make([]public.WorkspaceID, size)
	for i := range ids {
		w := srv.linkWorkspace
		if i != 0 {
			w = srv.NewWorkspace(t)
		}
		ids[i] = w.WorkspaceID
		p := openLinkPeer(t, srv, w)
		if i == 0 {
			p.capabilities = []string{"files_v3", "pty", "exec_v1"}
		}
		p.handshake(t, w.WorkspaceID, "instance")
		p.hello(t, p.next(t).GetWelcome().GetStartSequence())
	}
	linkRequireEventually(t, "all adopted route snapshots", func() bool {
		page := holder.LookupPage(ctx, srv.TenantID, ids)
		for _, id := range ids {
			if page[id].Environment.Availability != public.Online {
				return false
			}
		}
		return true
	})

	// Trace only the caller, not the holder's independent route renewals.
	trace := telemetrytest.NewProviders(t)
	options := redistest.Connect(t).NewConfig()
	options.KeyPrefix, options.TracerProvider = cfg.RedisPrefix, trace.TracerProvider
	client, err := redis.Open(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	routes := routing.Table{Client: client}
	sql := &executionTrace{}
	base := shared.New(shared.Deps{
		Members: srv.tenants, Store: srv.executions.Store, TenantTx: sql.pool(t, srv.app),
		NativeSessions: &sessionReader{pool: sql.pool(t, srv.devices.pool)},
	})
	peer := &callPeer{HolderServiceClient: cfg.client(t)}
	remote := link.Forwarder{
		Base: base, Keyring: srv.keyring, RouteCurrent: routes.Current,
		Peers: map[uuid.UUID]forwardingv1connect.HolderServiceClient{cfg.Holder: peer},
	}
	forward := &terminalForwarder{Forwarder: remote}
	catalog := registry.New(registry.Dependencies{
		Base: base, Machines: remoteDaemon(routes, forward), CursorSealer: catalogSealer(t, fixture{keyring: srv.keyring}),
	})
	for _, limit := range []int32{1, size} {
		trace.ResetSpans()
		sql.sourceTrace = sourceTrace{}
		page, listErr := catalog.ListWorkspaces(ctx, limit, "")
		if listErr != nil || len(page.Items) != int(limit) {
			t.Fatalf("list %d: got %d registrations: %v", limit, len(page.Items), listErr)
		}
		for _, item := range page.Items {
			e := item.Environment
			want := item.ID == srv.WorkspaceID
			if e.Availability != public.Online || e.Process != want || e.Files != want || e.PTY != want {
				t.Fatalf("wrong capabilities for %s: %+v", item.ID, e)
			}
		}
		var batches, singles int
		for _, span := range trace.Spans() {
			if strings.HasPrefix(span.Name, "HGETALL ") {
				batches++
			} else if span.Name == "HGETALL" {
				singles++
			}
		}
		t.Logf("visible=%d SQL=%d Redis pipelines=%d individual reads=%d probes=%d holder RPCs=%d", limit, sql.reads, batches, singles, forward.probes, peer.calls)
		// One seek, one registration recheck, one source batch and one IAM batch.
		if sql.reads != 4 || sql.sources != 1 || sql.snapshots != 1 || !strings.HasPrefix(sql.query.SQL, "-- name: ListNativeSessionAuthSnapshots ") ||
			!strings.Contains(sql.query.SQL, "LIMIT cardinality(") ||
			batches != 1 || singles != 0 || forward.probes != 0 || peer.calls != 0 {
			t.Fatal("expected one discovery batch and no holder probes")
		}
	}
	detail, err := catalog.GetWorkspace(ctx, registry.GetWorkspaceInput{TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID})
	if err != nil || !detail.Environment.Files || !detail.Environment.PTY || forward.probes != 1 || peer.calls != 1 {
		t.Fatalf("detail must probe the holder: probes=%d calls=%d: %v", forward.probes, peer.calls, err)
	}
}

func advertisePageMachine(t *testing.T, routes routing.Table, m shared.Machine) {
	t.Helper()
	ctx := t.Context()
	if ok, err := routes.Publish(ctx, m.Tenant, m.Workspace, m.Route()); err != nil || !ok {
		t.Fatal("publish page route", err)
	}
	if err := routes.Advertise(ctx, m); err != nil {
		t.Fatal(err)
	}
	if got := routes.LookupPage(ctx, m.Tenant, []public.WorkspaceID{m.Workspace}); got[m.Workspace] != m {
		t.Fatal("Redis did not return the advertised snapshot")
	}
}

func TestListWorkspacesRechecksAccessDuringDiscovery(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	first, last := p.createWorkspace(t, p.tenantID), p.workspaceFixture
	if first.ID.UUID().Compare(last.ID.UUID()) < 0 {
		first, last = last, first
	}
	manager := tenantMember(t.Context(), p.tenantID)
	user := uuid.NewV7()
	reader := authctxtest.WithCustomer(t.Context(), user, p.tenantID, public.PermUse)
	barrier := &pageReadBarrier{SpanRecorder: tracetest.NewSpanRecorder()}
	trace := telemetrytest.NewProviders(t)
	trace.TracerProvider.RegisterSpanProcessor(barrier)
	cfg := redistest.Connect(t).NewConfig()
	cfg.TracerProvider = trace.TracerProvider
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	routes := routing.Table{Client: client, MachineCurrent: p.connections.MachineRouteCurrent}
	route := shared.Route{Holder: uuid.NewV7(), Credential: first.credentialID, Start: p.daemon.bootSequence, Epoch: p.daemon.epoch}
	online := public.EnvironmentInfo{Availability: public.Online, Files: true, Process: true}
	advertisePageMachine(t, routes, route.Snapshot(p.tenantID, first.ID, online))
	catalog := registry.New(registry.Dependencies{
		Base: p.svc.registryService.Base, CursorSealer: catalogSealer(t, p.fixture), Machines: remoteDaemon(routes, spawnPeer{p: p, holder: route.Holder}),
	})
	before, err := catalog.ListWorkspaces(reader, 1, "")
	if err != nil || len(before.Items) != 1 || before.Items[0].ID != first.ID || before.Items[0].Environment != online {
		t.Fatal("expected a fully accessible online workspace before the change", err)
	}
	barrier.change = func() { p.tenants.removeMember(p.tenantID, user) }
	denied, err := catalog.ListWorkspaces(reader, 1, "")
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	if barrier.change != nil || len(denied.Items) != 0 || denied.NextPageToken != "" || denied.PrevPageToken != "" {
		t.Fatal("revocation must reject the original page and its cursors, not substitute the next row")
	}
	p.tenants.restoreMember(p.tenantID, user)
	barrier.change = func() {
		if _, e := p.svc.ChangeWorkspace(manager, first.ID, domain.Rename, "updated"); e != nil {
			t.Fatal(e)
		}
	}
	page, err := catalog.ListWorkspaces(reader, 1, "")
	if err != nil || barrier.change != nil || len(page.Items) != 1 || page.NextPageToken == "" || page.Items[0].ID != first.ID ||
		page.Items[0].Name != "updated" || page.Items[0].Environment != online {
		t.Fatal("expected the current name and the original page boundary", err)
	}
	next, err := catalog.ListWorkspaces(reader, 1, page.NextPageToken)
	if err != nil || len(next.Items) != 1 || next.Items[0].ID != last.ID || next.PrevPageToken == "" {
		t.Fatal("the next page skipped or repeated a registration", err)
	}

	barrier.change = func() {
		if _, e := p.svc.ChangeWorkspace(manager, first.ID, domain.Disable, ""); e != nil {
			t.Fatal(e)
		}
	}
	back, err := catalog.ListWorkspaces(reader, 1, next.PrevPageToken)
	if err != nil || barrier.change != nil || len(back.Items) != 1 || back.Items[0].ID != first.ID || back.Items[0].Lifecycle != domain.Disabled ||
		back.Items[0].Environment != (public.EnvironmentInfo{Availability: public.UnknownAvailability}) {
		t.Fatal("disabled registration retained stale capabilities on the backward page", err)
	}
	barrier.change = func() {
		if _, e := p.svc.ChangeWorkspace(manager, last.ID, domain.Delete, ""); e != nil {
			t.Fatal(e)
		}
	}
	survived, err := catalog.ListWorkspaces(reader, 2, "")
	if err != nil || barrier.change != nil || len(survived.Items) != 1 || survived.Items[0].ID != first.ID ||
		survived.Items[0].Lifecycle != domain.Disabled || survived.NextPageToken != "" {
		t.Fatalf("concurrent deletion failed the page or leaked deleted row: %+v, %v", survived, err)
	}
	third := p.createWorkspace(t, p.tenantID)
	ordered := []public.WorkspaceID{first.ID, third.ID}
	if first.ID.UUID().Compare(third.ID.UUID()) < 0 {
		ordered[0], ordered[1] = third.ID, first.ID
	}
	barrier.change = func() {
		if _, e := p.svc.ChangeWorkspace(manager, ordered[0], domain.Delete, ""); e != nil {
			t.Fatal(e)
		}
	}
	emptyPage, err := catalog.ListWorkspaces(reader, 1, "")
	if err != nil || barrier.change != nil || len(emptyPage.Items) != 0 || emptyPage.NextPageToken == "" {
		t.Fatalf("deleting the sole row must return an empty page with its original cursor: %+v, %v", emptyPage, err)
	}
	afterEmpty, err := catalog.ListWorkspaces(reader, 1, emptyPage.NextPageToken)
	if err != nil || len(afterEmpty.Items) != 1 || afterEmpty.Items[0].ID != ordered[1] {
		t.Fatalf("next_page_token after empty page failed to advance: %+v, %v", afterEmpty, err)
	}
	_, err = catalog.GetWorkspace(reader, registry.GetWorkspaceInput{TenantID: p.tenantID, WorkspaceID: ordered[0]})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
}

func (m *staticMachineReader) Machine(context.Context, uuid.UUID, public.WorkspaceID) (shared.Machine, error) {
	m.calls++
	return m.machine, nil
}

func (m *staticMachineReader) Machines(_ context.Context, _ uuid.UUID, ids []public.WorkspaceID) map[public.WorkspaceID]shared.Machine {
	m.calls++
	out := make(map[public.WorkspaceID]shared.Machine, len(ids))
	for _, id := range ids {
		if id == m.machine.Workspace {
			out[id] = m.machine
		}
	}
	return out
}

func TestStaleEpochAndUnacceptedBootRejectedByListAndOpen(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := tenantMember(t.Context(), p.tenantID)
	online := public.EnvironmentInfo{Availability: public.Online, Files: true, Process: true}
	reader := &staticMachineReader{}
	catalog := registry.New(registry.Dependencies{
		Base: p.svc.registryService.Base, CursorSealer: catalogSealer(t, p.fixture), Machines: reader,
	})
	procSvc := process.New(process.Dependencies{Base: p.svc.processService.Base, Daemon: reader, Events: p.events})

	check := func(label string, start, epoch uint64, want public.Availability) {
		t.Helper()
		reader.calls = 0
		reader.machine = (shared.Route{Holder: uuid.NewV7(), Credential: p.credentialID, Start: start, Epoch: epoch}).Snapshot(p.tenantID, p.ID, online)
		page, err := catalog.ListWorkspaces(ctx, 10, "")
		if err != nil || len(page.Items) != 1 || page.Items[0].Environment.Availability != want {
			t.Fatalf("%s: ListWorkspaces availability = %+v, want %v (err=%v)", label, page.Items, want, err)
		}
		if want != public.Online && (page.Items[0].Environment.Files || page.Items[0].Environment.Process) {
			t.Fatalf("%s: offline observation exposed capabilities: %+v", label, page.Items[0].Environment)
		}
		handle, err := procSvc.Open(ctx, p.ID)
		if err != nil {
			t.Fatalf("%s: Open failed: %v", label, err)
		}
		envReader, ok := handle.(public.EnvironmentReader)
		if !ok {
			t.Fatalf("%s: handle does not implement public.EnvironmentReader", label)
		}
		env, err := envReader.Environment(ctx)
		if err != nil || env.Availability != want || reader.calls < 3 {
			t.Fatalf("%s: Open/Environment availability = %+v calls=%d, want %v (err=%v)", label, env, reader.calls, want, err)
		}
		if want != public.Online && (env.Files || env.Process) {
			t.Fatalf("%s: Open exposed stale capabilities: %+v", label, env)
		}
	}

	initialBoot, initialEpoch := p.daemon.bootSequence, p.daemon.epoch
	check("accepted initial route", initialBoot, initialEpoch, public.Online)

	// Same-boot Allocate advances epoch_counter without changing connection_generation.
	pendingEpoch := p.allocate(t)
	if pendingEpoch <= initialEpoch {
		t.Fatalf("expected Allocate to advance epoch past %d, got %d", initialEpoch, pendingEpoch)
	}
	check("accepted route survives pending same-boot allocate", initialBoot, initialEpoch, public.Online)
	check("pending same-boot epoch is rejected before hello", initialBoot, pendingEpoch, public.Offline)

	// Once Hello accepts pendingEpoch, the previous epoch is stale and rejected.
	if !p.activate(t, pendingEpoch) {
		t.Fatal("failed to activate pending epoch")
	}
	check("stale epoch is rejected after hello", initialBoot, initialEpoch, public.Offline)
	check("new accepted epoch is online", initialBoot, pendingEpoch, public.Online)

	// New boot Allocate changes current_instance_id before Hello completes.
	nextAssigned, err := p.connections.Allocate(t.Context(), connection.AllocateInput{
		TenantID: p.tenantID, CredentialID: p.credentialID, WorkspaceID: p.ID, InstanceID: "second",
	})
	if err != nil {
		t.Fatal(err)
	}
	check("old boot rejected after new boot allocate", initialBoot, pendingEpoch, public.Offline)
	check("new boot rejected before hello", nextAssigned.StartSequence, nextAssigned.Epoch, public.Offline)
	if !p.activate(t, nextAssigned.Epoch) {
		t.Fatal("failed to activate second boot")
	}
	check("new boot accepted after hello", nextAssigned.StartSequence, nextAssigned.Epoch, public.Online)
}
