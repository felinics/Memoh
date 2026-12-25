package integration_test

import (
	"context"
	"errors"
	"slices"
	"strings"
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
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

type (
	registryService   = registry.Service
	terminalService   = service.Service
	credentialService = credential.Service
)

type api struct {
	*registryService
	*terminalService
	*credentialService
}

// workspaceFixture is a Workspace with an active credential.
type workspaceFixture struct {
	domain.WorkspaceInfo
	credentialID domain.CredentialID
	token        string
}

// fakeTenants reports the configured record for every tenant.
type fakeTenants struct {
	demoted uuid.UUID
	tenant  iampub.Tenant
	err     error
}

// closedCredentials records the credentials whose connections were closed.
type closedCredentials struct{ ids []domain.CredentialID }

type fakeDaemon struct {
	pty          bool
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
	db      *dbtest.TestDatabase
	svc     api
	pools   dbtest.RolePools
	store   *store.Store
	daemon  *fakeDaemon
	events  *eventstest.FakePublisher
	tenants *fakeTenants
	closed  *closedCredentials
	jobs    jobs.Enqueuer
	keyring *crypto.Keyring
}

func (f *fakeDaemon) CurrentBoot(_ context.Context, _ uuid.UUID, id public.WorkspaceID) (service.Boot, error) {
	f.bootCalls++
	if f.bootErr != nil {
		return service.Boot{}, f.bootErr
	}
	boot := service.Boot{Epoch: f.epoch, SupportsPTY: f.pty, Sequence: f.bootSequence, CredentialID: f.credentials[id]}
	if f.onBoot != nil {
		f.onBoot()
	}
	return boot, nil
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
	return f.output, nil
}

func (f *fakeTenants) GetTenantByIDGlobal(context.Context, iampub.TenantID) (iampub.Tenant, error) {
	return f.tenant, f.err
}

func (f *fakeTenants) MemberAccessTx(ctx context.Context, _ db.Reader, actor iampub.TenantActor) (iampub.MemberAccess, error) {
	ac, _ := authctx.FromContext(ctx)
	perms := public.DefaultOwnerPermissions()
	if actor.ActorID.UUID() == f.demoted {
		perms = slices.DeleteFunc(perms, func(p authctx.Permission) bool { return p == public.PermTeam })
	}
	return iampub.MemberAccess{Active: !actor.ActorID.IsZero() && f.tenant.Status == iampub.TenantActive && !f.tenant.IsSuspended(), Owner: actor.ActorID.UUID() == ac.ActorID && actor.ActorID.UUID() != f.demoted, Permissions: perms}, f.err
}

func (f *fakeTenants) LockMembersTx(_ context.Context, _ db.Tx, _ iampub.TenantID, users ...iampub.UserID) (bool, error) {
	return len(users) > 0 && f.tenant.Status == iampub.TenantActive && !f.tenant.IsSuspended(), f.err
}

func (c *closedCredentials) CloseCredential(id domain.CredentialID) { c.ids = append(c.ids, id) }

func newFixture(t *testing.T) fixture {
	t.Helper()
	dbtest.RequirePostgres(t)
	database := workspaceCluster.NewDatabase(t)
	pools := database.OpenRolePools(t)
	f := fixture{
		db: database, pools: pools, store: store.New(), daemon: &fakeDaemon{bootSequence: 1, epoch: 1, credentials: make(map[public.WorkspaceID]domain.CredentialID)}, events: &eventstest.FakePublisher{},
		tenants: &fakeTenants{tenant: iampub.Tenant{Status: iampub.TenantActive}}, closed: &closedCredentials{},
	}
	queue, err := jobs.NewEnqueuer(pools.App)
	if err != nil {
		t.Fatalf("NewEnqueuer: %v", err)
	}
	f.jobs = queue
	if f.keyring, err = crypto.NewKeyringFromSecret("test", "0123456789abcdef0123456789abcdef", nil); err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	f.svc = f.withFlags(enabledFlags())
	return f
}

// withFlags returns the services over the same database with other flags.
func (f fixture) withFlags(store *flags.Store) api { return f.withPool(f.pools.App, store) }

// inWorker returns the services as a separate worker process builds them, over a pool with the worker's role.
func (f fixture) inWorker() api { return f.withPool(f.pools.Worker, enabledFlags()) }

func (f fixture) withPool(pool *db.Pool, store *flags.Store) api {
	base := shared.New(shared.Deps{
		Members: f.tenants, TenantTx: pool, Store: f.store, Flags: store,
		Now: func() time.Time { return time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC) },
	})
	credentials := credential.New(credential.Dependencies{
		Base: base, GlobalRead: f.pools.App, Tenants: f.tenants, Connections: f.closed, Events: f.events, Environment: iampub.EnvTest,
	})
	resources := registry.New(registry.Dependencies{Base: base, Credentials: credentials})
	return api{
		registryService:   resources,
		terminalService:   service.New(service.Dependencies{Base: base, Daemon: f.daemon, Events: f.events, System: f.pools.Worker, Keyring: f.keyring}),
		credentialService: credentials,
	}
}

func enabledFlags() *flags.Store {
	return flags.NewStore(nil, []flags.ReleaseRule{{Key: shared.FlagEnabled, Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints}})
}

func (f fixture) storedTerminal(t *testing.T, tenantID uuid.UUID, id domain.TerminalID) domain.Terminal {
	t.Helper()
	var stored domain.Terminal
	if err := f.pools.App.WithinTenantRead(t.Context(), tenantID, func(ctx context.Context, r db.Reader) error {
		var err error
		stored, err = f.store.GetTerminal(ctx, r, tenantID, id)
		return err
	}); err != nil {
		t.Fatalf("read stored terminal: %v", err)
	}
	return stored
}

func (f fixture) createWorkspace(t *testing.T, tenantID uuid.UUID) workspaceFixture {
	t.Helper()
	w := f.registerWorkspace(t, tenantID)
	service := connection.New(shared.New(shared.Deps{TenantTx: f.pools.App, Store: f.store, Flags: enabledFlags()}), f.events)
	boot, err := service.Allocate(t.Context(), connection.AllocateInput{TenantID: tenantID, WorkspaceID: w.ID, CredentialID: w.credentialID, InstanceID: "first"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, activateErr := service.Activate(t.Context(), connection.ActivateInput{TenantID: tenantID, CredentialID: w.credentialID, Epoch: boot.Epoch}); activateErr != nil || !ok {
		t.Fatal(activateErr)
	}
	f.daemon.epoch, f.daemon.bootSequence = boot.Epoch, boot.StartSequence
	return w
}

func teamManager(ctx context.Context, tenantID uuid.UUID) context.Context {
	return authctxtest.WithCustomer(ctx, uuid.NewV7(), tenantID, public.DefaultOwnerPermissions()...)
}

func (f fixture) registerWorkspace(t *testing.T, tenantID uuid.UUID) workspaceFixture {
	t.Helper()
	w, err := f.svc.CreateWorkspace(teamManager(t.Context(), tenantID), registry.CreateWorkspaceInput{Ownership: domain.Team, TenantID: tenantID, Name: "  Build host  "})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	issued, err := f.svc.IssueCredential(teamManager(t.Context(), tenantID), credential.IssueCredentialInput{TenantID: tenantID, WorkspaceID: w.ID})
	if err != nil {
		t.Fatalf("IssueCredential: %v", err)
	}
	f.daemon.credentials[w.ID] = issued.Credential.ID
	return workspaceFixture{WorkspaceInfo: w, credentialID: issued.Credential.ID, token: issued.Token}
}

func (f fixture) createTerminal(t *testing.T, tenantID uuid.UUID, workspaceID public.WorkspaceID, terminalID domain.TerminalID) domain.Terminal {
	t.Helper()
	terminal, err := f.svc.Launch(teamManager(t.Context(), tenantID), service.LaunchInput{TenantID: tenantID, TerminalID: terminalID, WorkspaceID: workspaceID, Argv: []string{"go", "test", "./..."}})
	if err != nil {
		t.Fatalf("CreateTerminal: %v", err)
	}
	return terminal
}

func TestCreateAndGetWorkspace(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	created := f.createWorkspace(t, tenantID)
	if !strings.HasPrefix(created.ID.String(), "wks_") || created.Name != "Build host" || created.TenantID != tenantID {
		t.Fatalf("unexpected Workspace: %+v", created)
	}
	got, err := f.svc.GetWorkspace(teamManager(t.Context(), tenantID), registry.GetWorkspaceInput{TenantID: tenantID, WorkspaceID: created.ID})
	if err != nil || got != created.WorkspaceInfo {
		t.Fatalf("GetWorkspace = (%+v, %v), want %+v", got, err, created)
	}
}

func TestLaunchRejectsAnInternalIDCollision(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	id := domain.NewTerminalID()
	first := f.createTerminal(t, tenantID, w.ID, id)
	other, err := f.svc.Launch(teamManager(t.Context(), tenantID), service.LaunchInput{TenantID: tenantID, WorkspaceID: w.ID, TerminalID: id, Argv: []string{"different"}})
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	if other.Ref != "" || first.Ref == "" || f.storedTerminal(t, tenantID, id) != first || len(f.daemon.spawns) != 1 {
		t.Fatal("collision revealed the original reference or dispatched again")
	}
	if !first.SpawnMayHaveBeenSent || first.KillRequested || first.BootSequence != f.daemon.bootSequence {
		t.Fatalf("unexpected dispatch fields: %+v", first)
	}
}

func TestSpawnAndReadOutputUseDaemonPort(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	terminal := f.createTerminal(t, tenantID, w.ID, domain.NewTerminalID())
	if len(f.daemon.spawns) != 1 {
		t.Fatalf("spawn calls = %d, want 1", len(f.daemon.spawns))
	}
	spawn := f.daemon.spawns[0]
	if spawn.TerminalID != terminal.ID || spawn.WorkspaceID != w.ID || spawn.BootSequence != f.daemon.bootSequence || strings.Join(spawn.Argv, " ") != "go test ./..." {
		t.Fatalf("unexpected spawn: %+v", spawn)
	}
	f.daemon.output = domain.OutputChunk{Data: []byte("world"), NextOffset: 10}
	out, err := f.svc.ReadProcessOutput(teamManager(t.Context(), tenantID), terminal, public.StreamStdout, 5, 1024)
	if err != nil || string(out.Data) != "world" || out.Offset != 5 || out.Offset+int64(len(out.Data)) != 10 {
		t.Fatalf("ReadOutput = (%+v, %v)", out, err)
	}
	if len(f.daemon.reads) != 1 || f.daemon.reads[0].Offset != 5 || f.daemon.reads[0].Channel != domain.ChannelStdout {
		t.Fatalf("unexpected daemon reads: %+v", f.daemon.reads)
	}
}

func TestRecordExitLatchesFirstResultAndPublishesMetadata(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	terminal := f.createTerminal(t, tenantID, w.ID, domain.NewTerminalID())
	code, stdout, stderr := int32(0), int64(12), int64(3)
	final, err := f.svc.RecordExit(t.Context(), service.RecordExitInput{TenantID: tenantID, CredentialID: w.credentialID, TerminalID: terminal.ID, Result: domain.TerminalResult{Result: domain.ResultExit, ExitCode: &code, StdoutOffset: &stdout, StderrOffset: &stderr, OutputMayBeIncomplete: true, FinishedAt: time.Date(2026, 6, 1, 9, 1, 0, 0, time.UTC)}})
	if err != nil || final.Result == nil || final.Result.Result != domain.ResultExit {
		t.Fatalf("RecordExit = (%+v, %v)", final, err)
	}
	duplicate, err := f.svc.RecordExit(t.Context(), service.RecordExitInput{TenantID: tenantID, CredentialID: w.credentialID, TerminalID: terminal.ID, Result: domain.TerminalResult{Result: domain.ResultKill}})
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
	if payload.Ref == "" || payload.Ref != terminal.Ref || payload.WorkspaceID != w.ID.UUID() || payload.TenantID != tenantID || final.Result.StdoutOffset == nil || *final.Result.StdoutOffset != 12 || !final.Result.OutputMayBeIncomplete {
		t.Fatalf("unexpected event payload: %+v", payload)
	}
}

func TestRecordExitRollsBackResultWhenEventPublicationFails(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	terminal := f.createTerminal(t, tenantID, w.ID, domain.NewTerminalID())
	f.events.Err = errors.New("outbox unavailable")
	_, err := f.svc.RecordExit(t.Context(), service.RecordExitInput{TenantID: tenantID, CredentialID: w.credentialID, TerminalID: terminal.ID, Result: domain.TerminalResult{Result: domain.ResultDied}})
	if err == nil {
		t.Fatal("RecordExit succeeded with failed event publication")
	}
	if stored := f.storedTerminal(t, tenantID, terminal.ID); stored.Result != nil {
		t.Fatalf("result survived rollback: %+v", stored.Result)
	}
}

func TestAllResultValuesAreAccepted(t *testing.T) {
	t.Parallel()
	results := []domain.Result{domain.ResultExit, domain.ResultStartFailed, domain.ResultKill, domain.ResultTimeout, domain.ResultDied, domain.ResultLost, domain.ResultCanceled}
	for _, result := range results {
		t.Run(string(result), func(t *testing.T) {
			f, tenantID := newFixture(t), uuid.NewV7()
			w := f.createWorkspace(t, tenantID)
			terminal := f.createTerminal(t, tenantID, w.ID, domain.NewTerminalID())
			r := domain.TerminalResult{Result: result}
			if result == domain.ResultStartFailed {
				r.FailureReason = "reason"
			}
			final, err := f.svc.RecordExit(t.Context(), service.RecordExitInput{TenantID: tenantID, CredentialID: w.credentialID, TerminalID: terminal.ID, Result: r})
			if err != nil || final.Result == nil || final.Result.Result != result {
				t.Fatalf("RecordExit(%s) = (%+v, %v)", result, final, err)
			}
		})
	}
}

func TestTerminalRejectsInvalidDaemonBootSequenceAndMissingStartFailureReason(t *testing.T) {
	t.Parallel()
	f, tenantID := newFixture(t), uuid.NewV7()
	w := f.createWorkspace(t, tenantID)
	f.daemon.bootSequence = domain.MaxBootSequence + 1
	_, err := f.svc.Launch(teamManager(t.Context(), tenantID), service.LaunchInput{TenantID: tenantID, TerminalID: domain.NewTerminalID(), WorkspaceID: w.ID, Argv: []string{"true"}})
	_ = apperrtest.RequireCode(t, err, public.CodeDaemonFailed)
	f.daemon.bootSequence = 1
	terminal := f.createTerminal(t, tenantID, w.ID, domain.NewTerminalID())
	_, err = f.svc.RecordExit(t.Context(), service.RecordExitInput{TenantID: tenantID, CredentialID: w.credentialID, TerminalID: terminal.ID, Result: domain.TerminalResult{Result: domain.ResultStartFailed}})
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
	if stored := f.storedTerminal(t, tenantID, terminal.ID); stored.Result != nil {
		t.Fatalf("invalid start failure was stored: %+v", stored.Result)
	}
}
