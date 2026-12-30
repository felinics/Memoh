package integration_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	service "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/wiring"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type (
	registryService   = registry.Service
	processService    = service.Service
	credentialService = credential.Service
)

type api struct {
	*registryService
	*processService
	*credentialService
}

// workspaceFixture is a Workspace with an active credential.
type workspaceFixture struct {
	domain.WorkspaceInfo
	credentialID domain.CredentialID
	token        string
}

// Workspace only receives IAM's decision, not the role or reason for denial.
type fakeTenants struct {
	denied          sync.Map
	toolCredentials sync.Map
	tenant          iampub.Tenant
	err             error
}

// closedCredentials records the credentials whose connections were closed.
type closedCredentials struct{ ids []domain.CredentialID }

type fakeDaemon struct {
	pty          bool
	cli          bool
	spawns       []service.SpawnRequest
	kills        []service.KillRequest
	reads        []service.ReadOutputRequest
	output       domain.OutputChunk
	bootSequence uint64
	epoch        uint64
	// credentials holds the credential each Workspace's daemon connected with.
	credentials map[public.WorkspaceID]domain.CredentialID
	bootCalls   int
	// bootErr and spawnErr are returned instead of a boot or a reply. onSpawn runs before a spawn is answered.
	bootErr, spawnErr error
	onSpawn           func(service.SpawnRequest)
	// killErr is returned instead of a reply to a kill, and onKill runs before it.
	killErr error
	onKill  func(service.KillRequest)
	// writeReplies answers the attempts to write in order.
	writeReplies []writeReply
	writes       []service.WriteRequest
	// onBoot runs after the boot is resolved.
	onBoot func()
}

type fixture struct {
	memberID    uuid.UUID
	db          *dbtest.TestDatabase
	redis       *redis.Client
	terminals   *terminals.Store
	termAdapter *wiring.TerminalStoreAdapter
	toolIndex   *wiring.RedisToolIndex
	svc         api
	pools       dbtest.RolePools
	store       *store.Store
	daemon      *fakeDaemon
	events      *eventstest.FakePublisher
	tenants     *fakeTenants
	closed      *closedCredentials
	jobs        jobs.Enqueuer
	keyring     *crypto.Keyring
}

func (f *fakeDaemon) CurrentBoot(_ context.Context, _ uuid.UUID, id public.WorkspaceID) (service.Boot, error) {
	f.bootCalls++
	if f.bootErr != nil {
		return service.Boot{}, f.bootErr
	}
	boot := service.Boot{Epoch: f.epoch, SupportsExec: f.pty, SupportsPTY: f.pty, SupportsCLI: f.cli, Sequence: f.bootSequence, CredentialID: f.credentials[id]}
	if f.onBoot != nil {
		f.onBoot()
	}
	return boot, nil
}

func (*fakeDaemon) Forwarding() bool { return false }

func (*fakeDaemon) DispatchSpawn(_ service.Boot, local func() error, _ func(service.ForwardSpawn) error) error {
	return local()
}

func (f *fakeDaemon) Spawn(_ context.Context, req service.SpawnRequest) error {
	f.spawns = append(f.spawns, req)
	if f.onSpawn != nil {
		f.onSpawn(req)
	}
	return f.spawnErr
}

func (f *fakeDaemon) Kill(_ context.Context, req service.KillRequest) error {
	f.kills = append(f.kills, req)
	if f.onKill != nil {
		f.onKill(req)
	}
	return f.killErr
}

func (f *fakeDaemon) ReadOutput(_ context.Context, req service.ReadOutputRequest) (domain.OutputChunk, error) {
	f.reads = append(f.reads, req)
	out := f.output
	if len(out.Data) > 0 && out.Segments == nil {
		out.Segments = stdoutSegment(len(out.Data))
	}
	return out, nil
}

func stdoutSegment(n int) []public.OutputSegment {
	return []public.OutputSegment{{Stream: public.StreamStdout, Length: n}}
}

func (f *fakeDaemon) routeLookup(_ context.Context, _ uuid.UUID, id public.WorkspaceID) (shared.Route, bool, error) {
	cred := f.credentials[id]
	if cred.IsZero() || f.bootSequence == 0 || f.epoch == 0 {
		return shared.Route{}, false, nil
	}
	return shared.Route{Credential: cred, Start: f.bootSequence, Epoch: f.epoch}, true, nil
}

func newActiveTenants() *fakeTenants {
	return &fakeTenants{tenant: iampub.Tenant{Status: iampub.TenantActive}}
}

func (f *fakeTenants) GetTenantByIDGlobal(_ context.Context, id iampub.TenantID) (iampub.Tenant, error) {
	tenant := f.tenant
	if tenant.ID.IsZero() {
		tenant.ID = id
	}
	return tenant, f.err
}

func (f *fakeTenants) HasMemberPermissionTx(_ context.Context, _ db.Reader, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	if f.err != nil || actor.TenantID.IsZero() || actor.ActorID.IsZero() || (required != public.PermUse && required != public.PermManage) {
		return false, f.err
	}
	if f.tenant.Status != iampub.TenantActive || f.tenant.IsSuspended() || (!f.tenant.ID.IsZero() && f.tenant.ID != actor.TenantID) {
		return false, nil
	}
	_, denied := f.denied.Load(actor)
	return !denied, nil
}

func (f *fakeTenants) LockMemberForPermissionTx(ctx context.Context, tx db.Tx, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	return f.HasMemberPermissionTx(ctx, tx, actor, required)
}

func tenantActor(tenant, user uuid.UUID) iampub.TenantActor {
	return iampub.TenantActor{TenantID: iampub.TenantIDFromUUID(tenant), ActorID: iampub.UserIDFromUUID(user)}
}

func (f *fakeTenants) removeMember(tenant, user uuid.UUID) {
	f.denied.Store(tenantActor(tenant, user), struct{}{})
}

func (f *fakeTenants) restoreMember(tenant, user uuid.UUID) {
	f.denied.Delete(tenantActor(tenant, user))
}

func (c *closedCredentials) CloseCredential(id domain.CredentialID) { c.ids = append(c.ids, id) }

func newFixture(t *testing.T) fixture {
	t.Helper()
	dbtest.RequirePostgres(t)
	database := workspaceCluster.NewDatabase(t)
	pools := database.OpenRolePools(t)
	redisClient := redistest.Connect(t).NewClient(t)
	termStore := terminals.New(redisClient)
	f := fixture{
		db:          database,
		redis:       redisClient,
		terminals:   termStore,
		termAdapter: wiring.NewTerminalStoreAdapter(termStore, true),
		toolIndex:   wiring.NewRedisToolIndex(redisClient),
		pools:       pools,
		store:       store.New(),
		daemon: &fakeDaemon{
			pty:          true,
			bootSequence: 1,
			epoch:        1,
			credentials:  make(map[public.WorkspaceID]domain.CredentialID),
		},
		events:   &eventstest.FakePublisher{},
		memberID: uuid.NewV7(),
		tenants:  newActiveTenants(),
		closed:   &closedCredentials{},
	}
	queue, err := jobs.NewEnqueuer(pools.App)
	if err != nil {
		t.Fatalf("NewEnqueuer: %v", err)
	}
	f.jobs = queue
	if f.keyring, err = crypto.NewKeyringFromSecret("test", "0123456789abcdef0123456789abcdef", nil); err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	f.svc = f.buildAPI()
	return f
}

func (f fixture) buildAPI() api {
	base := shared.New(shared.Deps{
		Members: f.tenants, TenantTx: f.pools.App, Store: f.store,
		Now: func() time.Time { return time.Now().UTC().Truncate(time.Microsecond) },
	})
	credentials := credential.New(credential.Dependencies{
		Base: base, GlobalRead: f.pools.App, Tenants: f.tenants, Connections: f.closed, Events: f.events, Environment: iampub.EnvTest,
	})
	resources := registry.New(registry.Dependencies{Base: base, Credentials: credentials, Executions: f.termAdapter})
	return api{
		registryService: resources,
		processService: service.New(service.Dependencies{
			Base: base, Daemon: f.daemon, Events: f.events,
			Terminals: f.termAdapter, ToolIndex: f.toolIndex, Routes: f.daemon.routeLookup,
		}),
		credentialService: credentials,
	}
}

func (f fixture) storedExecution(t *testing.T, tenantID uuid.UUID, workspaceID public.WorkspaceID, id domain.ExecutionID) domain.Execution {
	t.Helper()
	rec, found, err := f.terminals.Get(t.Context(), tenantID, workspaceID, id)
	if err != nil {
		t.Fatalf("read stored execution: %v", err)
	}
	if !found {
		t.Fatalf("execution %s not found in Redis", id)
	}
	return rec.Execution
}

func (f fixture) terminalRecord(t *testing.T, tenantID uuid.UUID, workspaceID public.WorkspaceID, id domain.ExecutionID) terminals.Record {
	t.Helper()
	rec, found, err := f.terminals.Get(t.Context(), tenantID, workspaceID, id)
	if err != nil || !found {
		t.Fatalf("terminal record %s = (found=%t, err=%v)", id, found, err)
	}
	return rec
}

func (f fixture) createWorkspace(t *testing.T, tenantID uuid.UUID) workspaceFixture {
	t.Helper()
	w := f.registerWorkspace(t, tenantID)
	connSvc := connection.New(shared.New(shared.Deps{TenantTx: f.pools.App, Store: f.store}), f.events)
	boot, err := connSvc.Allocate(t.Context(), connection.AllocateInput{TenantID: tenantID, WorkspaceID: w.ID, CredentialID: w.credentialID, InstanceID: "first"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, activateErr := connSvc.Activate(t.Context(), connection.ActivateInput{TenantID: tenantID, CredentialID: w.credentialID, Epoch: boot.Epoch}); activateErr != nil || !ok {
		t.Fatal(activateErr)
	}
	f.daemon.epoch, f.daemon.bootSequence = boot.Epoch, boot.StartSequence
	return w
}

func tenantMember(ctx context.Context, tenantID uuid.UUID) context.Context {
	return authctxtest.WithCustomer(ctx, uuid.NewV7(), tenantID, public.PermUse, public.PermManage)
}

func (f fixture) registerWorkspace(t *testing.T, tenantID uuid.UUID) workspaceFixture {
	t.Helper()
	w, err := f.svc.RegisterMachine(tenantMember(t.Context(), tenantID), registry.RegisterMachineInput{OwnerScope: "tenant", TenantID: tenantID, Name: "  Build host  "})
	if err != nil {
		t.Fatalf("RegisterMachine: %v", err)
	}
	issued, err := f.svc.IssueCredential(tenantMember(t.Context(), tenantID), credential.IssueCredentialInput{TenantID: tenantID, WorkspaceID: w.ID})
	if err != nil {
		t.Fatalf("IssueCredential: %v", err)
	}
	f.daemon.credentials[w.ID] = issued.Credential.ID
	return workspaceFixture{WorkspaceInfo: w, credentialID: issued.Credential.ID, token: issued.Token}
}

func (f fixture) launchExecution(t *testing.T, tenantID uuid.UUID, workspaceID public.WorkspaceID, executionID domain.ExecutionID) domain.Execution {
	t.Helper()
	execution, err := f.svc.Launch(tenantMember(t.Context(), tenantID), service.LaunchInput{
		TenantID: tenantID, ExecutionID: executionID, WorkspaceID: workspaceID, Script: "go test ./...",
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	return execution
}

func TestCreateAndGetWorkspace(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	created := f.createWorkspace(t, tenantID)
	if !strings.HasPrefix(created.ID.String(), "wks_") || created.Name != "Build host" || created.TenantID != tenantID {
		t.Fatalf("unexpected Workspace: %+v", created)
	}
	got, err := f.svc.GetWorkspace(tenantMember(t.Context(), tenantID), registry.GetWorkspaceInput{TenantID: tenantID, WorkspaceID: created.ID})
	if err != nil || got != created.WorkspaceInfo {
		t.Fatalf("GetWorkspace = (%+v, %v), want %+v", got, err, created)
	}
}

func TestLaunchRejectsAnInternalIDCollision(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	id := domain.NewExecutionID()
	first := f.launchExecution(t, tenantID, w.ID, id)
	other, err := f.svc.Launch(tenantMember(t.Context(), tenantID), service.LaunchInput{
		TenantID: tenantID, WorkspaceID: w.ID, ExecutionID: id, Script: "different",
	})
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	if other != (domain.Execution{}) || first.ID != id || !f.storedExecution(t, tenantID, w.ID, id).SameAttempt(first) || len(f.daemon.spawns) != 1 {
		t.Fatal("collision returned an existing attempt or dispatched again")
	}
	if !first.SpawnMayHaveBeenSent || first.BootSequence != f.daemon.bootSequence {
		t.Fatalf("unexpected dispatch fields: %+v", first)
	}
}

func TestSpawnAndReadOutputUseDaemonPort(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	execution := f.launchExecution(t, tenantID, w.ID, domain.NewExecutionID())
	if len(f.daemon.spawns) != 1 {
		t.Fatalf("spawn calls = %d, want 1", len(f.daemon.spawns))
	}
	spawn := f.daemon.spawns[0]
	if spawn.ExecutionID != execution.ID || spawn.WorkspaceID != w.ID || spawn.BootSequence != f.daemon.bootSequence || spawn.Script != "go test ./..." {
		t.Fatalf("unexpected spawn: %+v", spawn)
	}
	f.daemon.output = domain.OutputChunk{Data: []byte("world"), Segments: []public.OutputSegment{{Stream: public.StreamStdout, Length: 5}}, Offset: 5, NextOffset: 10}
	out, err := f.svc.ReadOutput(tenantMember(t.Context(), tenantID), spi.ProcessKey{WorkspaceID: w.ID, ExecutionID: execution.ID}, 5, 1024)
	if err != nil || string(out.Data) != "world" || out.Offset != 5 || out.Lost != 0 {
		t.Fatalf("ReadOutput = (%+v, %v)", out, err)
	}
	if len(f.daemon.reads) != 1 || f.daemon.reads[0].Offset != 5 {
		t.Fatalf("unexpected daemon reads: %+v", f.daemon.reads)
	}
}

func TestRecordExitLatchesFirstResultAndPublishesMetadata(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	execution := f.launchExecution(t, tenantID, w.ID, domain.NewExecutionID())
	code, stdout := int32(0), int64(12)
	final, err := f.svc.RecordExit(t.Context(), service.RecordExitInput{
		TenantID: tenantID, WorkspaceID: w.ID, CredentialID: w.credentialID, ExecutionID: execution.ID, BootSequence: execution.BootSequence,
		EventID: "evt-1",
		Result:  domain.ExecutionResult{Result: domain.ResultExit, ExitCode: &code, StdoutOffset: &stdout, OutputMayBeIncomplete: true, FinishedAt: time.Date(2026, 6, 1, 9, 1, 0, 0, time.UTC)},
	})
	if err != nil || final.Result == nil || final.Result.Result != domain.ResultExit {
		t.Fatalf("RecordExit = (%+v, %v)", final, err)
	}
	duplicate, err := f.svc.RecordExit(t.Context(), service.RecordExitInput{
		TenantID: tenantID, WorkspaceID: w.ID, CredentialID: w.credentialID, ExecutionID: execution.ID, BootSequence: execution.BootSequence,
		EventID: "evt-2",
		Result:  domain.ExecutionResult{Result: domain.ResultKill},
	})
	if err != nil || duplicate.Result == nil || duplicate.Result.Result != domain.ResultExit {
		t.Fatalf("duplicate exit changed result: (%+v, %v)", duplicate, err)
	}
	if len(f.events.Events) != 1 {
		t.Fatalf("published events = %d, want 1", len(f.events.Events))
	}
	evt := f.events.Events[0]
	if evt.Type != public.EventProcessResultAvailableV1 {
		t.Fatalf("event type = %q", evt.Type)
	}
	payload, ok := evt.Data.(public.ProcessResultAvailableV1)
	if !ok {
		t.Fatalf("event payload type = %T", evt.Data)
	}
	if payload.ExecutionID != execution.ID.String() || payload.WorkspaceID != w.ID.UUID() || payload.TenantID != tenantID || final.Result.StdoutOffset == nil || *final.Result.StdoutOffset != 12 || !final.Result.OutputMayBeIncomplete {
		t.Fatalf("unexpected event payload: %+v", payload)
	}
}

func TestRecordExitRetainsPendingNotificationWhenPublishFails(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	execution := f.launchExecution(t, tenantID, w.ID, domain.NewExecutionID())
	f.events.Err = errors.New("outbox unavailable")
	if _, err := f.svc.RecordExit(t.Context(), service.RecordExitInput{
		TenantID: tenantID, WorkspaceID: w.ID, CredentialID: w.credentialID, ExecutionID: execution.ID, BootSequence: execution.BootSequence,
		EventID: "evt-retry",
		Result:  domain.ExecutionResult{Result: domain.ResultDied},
	}); err != nil {
		t.Fatalf("RecordExit: %v", err)
	}
	rec := f.terminalRecord(t, tenantID, w.ID, execution.ID)
	if rec.Result == nil || rec.Result.Result != domain.ResultDied || rec.NotifyAcked || rec.NotifyEventID == uuid.Nil() {
		t.Fatalf("expected unacked notification in Redis: %+v", rec)
	}
	eventID := rec.NotifyEventID
	f.events.Err = nil
	forcePendingReady(t, f.redis, tenantID, w.ID, execution.ID)
	bucket := terminals.Bucket(tenantID, w.ID)
	_, pending, err := f.termAdapter.Sweep(t.Context(), bucket, 16)
	if err != nil || len(pending) != 1 || pending[0].EventID != eventID {
		t.Fatalf("Sweep pending = (%+v, %v), want event %s", pending, err, eventID)
	}
	if err = f.svc.PublishAndAck(t.Context(), pending[0]); err != nil {
		t.Fatalf("PublishAndAck: %v", err)
	}
	if rec = f.terminalRecord(t, tenantID, w.ID, execution.ID); !rec.NotifyAcked || rec.NotifyEventID != eventID {
		t.Fatalf("expected acked notification %s, got %+v", eventID, rec)
	}
	if len(f.events.Events) != 1 || f.events.Events[0].ID != eventID {
		t.Fatalf("events = %+v, want single event %s", f.events.Events, eventID)
	}
}

func TestAllResultValuesAreAccepted(t *testing.T) {
	t.Parallel()
	results := []domain.Result{domain.ResultExit, domain.ResultStartFailed, domain.ResultKill, domain.ResultTimeout, domain.ResultDied, domain.ResultLost, domain.ResultCanceled}
	for _, result := range results {
		t.Run(string(result), func(t *testing.T) {
			p := newWorkspaceCase(t)
			execution := p.launchExecution(t, p.tenantID, p.ID, domain.NewExecutionID())
			var final domain.Execution
			var err error
			if result == domain.ResultLost {
				final = p.expireAndSweepLost(t, execution.ID)
			} else {
				r := domain.ExecutionResult{Result: result}
				if result == domain.ResultStartFailed {
					r.FailureReason = "reason"
				}
				final, err = p.svc.RecordExit(t.Context(), service.RecordExitInput{
					TenantID: p.tenantID, WorkspaceID: p.ID, CredentialID: p.credentialID, ExecutionID: execution.ID, BootSequence: execution.BootSequence,
					EventID: "evt-" + string(result),
					Result:  r,
				})
			}
			if err != nil || final.Result == nil || final.Result.Result != result {
				t.Fatalf("execution result for %s = (%+v, %v)", result, final.Result, err)
			}
		})
	}
}

func TestExecutionRejectsInvalidDaemonBootSequenceAndMissingStartFailureReason(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	f.daemon.bootSequence = domain.MaxBootSequence + 1
	_, err := f.svc.Launch(tenantMember(t.Context(), tenantID), service.LaunchInput{
		TenantID: tenantID, ExecutionID: domain.NewExecutionID(), WorkspaceID: w.ID, Script: "true",
	})
	_ = apperrtest.RequireCode(t, err, public.CodeDaemonFailed)
	f.daemon.bootSequence = 1
	execution := f.launchExecution(t, tenantID, w.ID, domain.NewExecutionID())
	_, err = f.svc.RecordExit(t.Context(), service.RecordExitInput{
		TenantID: tenantID, WorkspaceID: w.ID, CredentialID: w.credentialID, ExecutionID: execution.ID, BootSequence: execution.BootSequence,
		EventID: "evt-invalid",
		Result:  domain.ExecutionResult{Result: domain.ResultStartFailed},
	})
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
	if stored := f.storedExecution(t, tenantID, w.ID, execution.ID); stored.Result != nil {
		t.Fatalf("invalid start failure was stored: %+v", stored.Result)
	}
}
