package integration_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	routes "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// Keep an old connection visible while the committed notification is delayed.
type lingeringMachine struct {
	*fakeDaemon
	route routes.Machine
}

func (m *lingeringMachine) Machine(context.Context, uuid.UUID, public.WorkspaceID) (routes.Machine, error) {
	return m.route, nil
}

func (m *lingeringMachine) Machines(context.Context, uuid.UUID, []public.WorkspaceID) map[public.WorkspaceID]routes.Machine {
	return map[public.WorkspaceID]routes.Machine{m.route.Workspace: m.route}
}

func TestWorkspaceLifecycleDoesNotReuseClosingRoute(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := tenantMember(t.Context(), p.tenantID)
	m := &lingeringMachine{fakeDaemon: p.daemon, route: routes.Machine{Tenant: p.tenantID, Workspace: p.ID, Credential: p.credentialID, Start: 1, Epoch: 1, Environment: public.EnvironmentInfo{Availability: public.Online, Files: true, Process: true}}}
	p.svc.registryService = registry.New(registry.Dependencies{Base: p.svc.registryService.Base, Credentials: p.svc.credentialService, Machines: m})
	svc := process.New(process.Dependencies{Base: p.svc.processService.Base, Daemon: m})
	get := registry.GetWorkspaceInput{TenantID: p.tenantID, WorkspaceID: p.ID}
	if initial, err := p.svc.GetWorkspace(ctx, get); err != nil || !initial.Environment.Process {
		t.Fatal("machine was not initially online", err)
	}
	if _, err := p.svc.ChangeWorkspace(ctx, p.ID, domain.Disable, ""); err != nil {
		t.Fatal(err)
	}
	info, err := p.svc.ChangeWorkspace(ctx, p.ID, domain.Enable, "")
	if err != nil || info.Environment.Availability != public.Online || !info.Environment.Process || !info.Environment.Files {
		t.Fatal("pause discarded a valid route", info, err)
	}
	if _, err = p.svc.RevokeNativeBinding(p.device.ctx, p.tenantID, p.ID, p.credentialID); err != nil {
		t.Fatal(err)
	}
	info, err = p.svc.GetWorkspace(ctx, get)
	if err != nil || info.Environment.Availability != public.Offline || info.Environment.Process || info.Environment.Files {
		t.Fatal("stale connection was advertised", info, err)
	}
	opened, err := svc.Open(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	reader, ok := opened.(public.EnvironmentReader)
	if !ok {
		t.Fatal("missing environment reader")
	}
	if env, e := reader.Environment(ctx); e != nil || env.Availability != public.Offline || env.Files || env.Process {
		t.Fatal("old connection bound to a new handle", env, e)
	}
	if _, e := opened.Command("true").Spawn(ctx); e == nil || len(p.daemon.spawns) != 0 {
		t.Fatal("sent to revoked route", e)
	}
	replacement := p.devices.bind(t, p.svc.credentialService, p.device, p.ID)
	m.route.Credential = replacement.credentialID
	if env, e := reader.Environment(ctx); e != nil || env.Availability != public.Online || !env.Process {
		t.Fatal("fresh machine did not bind", env, e)
	}
	// A forged boot sequence that was never accepted in PostgreSQL is offline.
	m.route.Start++
	if env, e := reader.Environment(ctx); e != nil || env.Availability != public.Offline || env.Files || env.Process {
		t.Fatal("unaccepted boot sequence was treated as online", env, e)
	}
	// A fresh daemon run accepted in PostgreSQL cannot replace the one bound to this handle.
	next, err := p.connections.Allocate(ctx, connection.AllocateInput{
		TenantID: p.tenantID, CredentialID: replacement.credentialID, WorkspaceID: p.ID, InstanceID: "second",
	})
	if err != nil {
		t.Fatal(err)
	}
	if ok, actErr := p.connections.Activate(ctx, connection.ActivateInput{
		TenantID: p.tenantID, CredentialID: replacement.credentialID, Epoch: next.Epoch,
	}); actErr != nil || !ok {
		t.Fatal("failed to activate second run", actErr)
	}
	m.route.Start, m.route.Epoch = next.StartSequence, next.Epoch
	if _, e := reader.Environment(ctx); !errors.Is(e, public.ErrWorkspaceRestarted) {
		t.Fatal("newer route reported as an offline machine", e)
	}
}

func TestInactiveRegistrationRejectsCredentialInserts(t *testing.T) {
	t.Parallel()
	f, tenant := newFixture(t), uuid.NewV7()
	ctx := tenantMember(t.Context(), tenant)
	item, err := f.svc.RegisterMachine(ctx, registry.RegisterMachineInput{TenantID: tenant, Name: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	device := f.devices.approve(t, tenant, item.OwnerUserID)
	for _, op := range []domain.Change{domain.Disable, domain.Delete} {
		if _, err = f.svc.ChangeWorkspace(ctx, item.ID, op, ""); err != nil {
			t.Fatal(err)
		}
		err = f.pools.App.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
			_, insertErr := f.store.InsertNativeBindingCredential(c, tx, domain.WorkspaceCredential{ID: domain.NewCredentialID(), TenantID: tenant, WorkspaceID: item.ID, Environment: "test", CreatedBy: item.OwnerUserID, CreatedAt: time.Now(), NativeSessionID: device.input.NativeSessionID.UUID()})
			return insertErr
		})
		dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	}
}

func TestWorkspaceLifecycleRollsBackWithRevocation(t *testing.T) {
	for _, initial := range []domain.Lifecycle{domain.Registered, domain.Disabled} {
		t.Run(string(initial), func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			running := p.start(t)
			finished := p.start(t)
			p.finish(t, finished)
			ctx := tenantMember(t.Context(), p.tenantID)
			get := registry.GetWorkspaceInput{TenantID: p.tenantID, WorkspaceID: p.ID}
			viewer := uuid.NewV7()
			shared := authctxtest.WithCustomer(ctx, viewer, p.tenantID, public.PermUse)
			p.events.Reset()
			p.events.Err = errors.New("outbox unavailable")
			var revision int64
			if initial == domain.Disabled {
				for range 2 {
					paused, e := p.svc.ChangeWorkspace(ctx, p.ID, domain.Disable, "")
					if e != nil || paused.Lifecycle != initial || paused.AccessRevision != 1 || p.events.Len() != 0 || len(p.closed.ids) != 0 {
						t.Fatal("pause changed machine or published revocation", e)
					}
				}
				revision = 1
				_, denied := p.devices.Authenticate(ctx, p.token)
				_ = apperrtest.RequireCode(t, denied, public.CodeWorkspaceDisabled)
			}
			if _, err := p.svc.ChangeWorkspace(ctx, p.ID, domain.Delete, ""); !errors.Is(err, p.events.Err) {
				t.Fatal("expected publication failure", err)
			}
			info, err := p.svc.GetWorkspace(shared, get)
			if err != nil || info.Lifecycle != initial || info.AccessRevision != revision || len(p.closed.ids) != 0 {
				t.Fatal("partially committed registration change", info, err)
			}
			if row := p.bindingRow(t, p.tenantID, p.credentialID); row.RevokedAt != nil {
				t.Fatal("rollback left a revoked binding")
			}
			if _, err = p.devices.Authenticate(ctx, p.token); initial != domain.Disabled && err != nil {
				t.Fatal("credential lost on rollback", err)
			}
			if got := p.storedExecution(t, p.tenantID, running); got.Result != nil {
				t.Fatal("execution changed on rollback")
			}
			p.events.Err = nil
			p.events.Reset()
			if _, err = p.svc.ChangeWorkspace(ctx, p.ID, domain.Delete, ""); err != nil {
				t.Fatal(err)
			}
			if got := p.storedExecution(t, p.tenantID, running); got.Result != nil {
				t.Fatal("deletion fabricated an exit")
			}
			if got := p.storedExecution(t, p.tenantID, finished); got.Result == nil {
				t.Fatal("confirmed result changed")
			}
			if len(p.closed.ids) != 1 || p.closed.ids[0] != p.credentialID || p.events.Len() != 1 {
				t.Fatal("wrong revocation side effects")
			}
			_, err = p.devices.Authenticate(ctx, p.token)
			_ = apperrtest.RequireCode(t, err, authctx.CodeInvalidToken)
			_, err = p.svc.ChangeWorkspace(ctx, p.ID, domain.Delete, "")
			_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
			if p.events.Len() != 1 || len(p.closed.ids) != 1 {
				t.Fatal("duplicate revocation")
			}
		})
	}
}

func TestWorkspaceLifecycleSharedBetweenMembers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tenant, user, readerID := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	reader := authctxtest.WithCustomer(t.Context(), readerID, tenant, public.PermUse)
	manager := authctxtest.WithCustomer(t.Context(), user, tenant, public.PermUse, public.PermManage)
	item, err := f.svc.RegisterMachine(manager, registry.RegisterMachineInput{OwnerScope: domain.OwnerScopeTenant, TenantID: tenant, Name: "original"})
	if err != nil {
		t.Fatal(err)
	}
	get := registry.GetWorkspaceInput{TenantID: tenant, WorkspaceID: item.ID}
	denied := []context.Context{tenantMember(t.Context(), uuid.NewV7()), authctxtest.WithCustomer(t.Context(), user, tenant), authctxtest.WithMachine(t.Context(), user, tenant, authctx.CredentialTenantAPIKey, public.PermUse), authctxtest.WithMachine(t.Context(), user, tenant, authctx.CredentialPAT, public.PermUse)}
	for _, bad := range denied {
		for _, op := range []domain.Change{domain.Rename, domain.Disable, domain.Enable, domain.Delete} {
			if _, e := f.svc.ChangeWorkspace(bad, item.ID, op, "unexpected"); e == nil {
				t.Fatalf("unauthorized %s", op)
			}
		}
	}
	offline, e := f.svc.Open(reader, item.ID)
	if e != nil {
		t.Fatal(e)
	}
	if err = f.svc.CheckWorkspaceBinding(reader, item.ID); err != nil {
		t.Fatal("offline registration should be selectable", err)
	}
	prepared := offline.Command("true")
	disabled, e := f.svc.ChangeWorkspace(manager, item.ID, domain.Disable, "")
	if e != nil || disabled.Lifecycle != domain.Disabled {
		t.Fatal(disabled, e)
	}
	if info, readErr := f.svc.GetWorkspace(reader, get); readErr != nil || info.Lifecycle != domain.Disabled {
		t.Fatal(info, readErr)
	}
	_, err = f.svc.Open(reader, item.ID)
	_ = apperrtest.RequireCode(t, err, public.CodeWorkspaceDisabled)
	device := f.devices.approve(t, tenant, uuid.NewV7())
	_, err = f.svc.BindNativeSession(device.ctx, device.target(item.ID, item.OwnerScope, disabled.AccessRevision))
	_ = apperrtest.RequireCode(t, err, public.CodeWorkspaceDisabled)
	_ = apperrtest.RequireCode(t, f.svc.CheckWorkspaceBinding(reader, item.ID), public.CodeWorkspaceDisabled)

	// A former member must not learn that this registration is disabled.
	f.tenants.removeMember(tenant, readerID)
	_, err = f.svc.GetWorkspace(reader, get)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_ = apperrtest.RequireCode(t, f.svc.CheckWorkspaceBinding(reader, item.ID), authctx.CodeForbidden)
	_, err = f.svc.Open(reader, item.ID)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	f.tenants.restoreMember(tenant, readerID)
	if _, e = f.svc.ChangeWorkspace(manager, item.ID, domain.Enable, ""); e != nil {
		t.Fatal(e)
	}
	if _, e = prepared.Spawn(reader); !errors.Is(e, public.ErrWorkspaceRestarted) {
		t.Fatal("old offline handle survived", e)
	}
	if _, e = f.svc.Open(reader, item.ID); e != nil {
		t.Fatal("lost access", e)
	}
	if _, e = f.svc.ChangeWorkspace(manager, item.ID, domain.Delete, ""); e != nil {
		t.Fatal(e)
	}
	_, err = f.svc.GetWorkspace(manager, get)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	_, err = f.svc.ChangeWorkspace(manager, item.ID, domain.Enable, "")
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	_, err = f.svc.GetWorkspace(reader, get)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
}

func TestWorkspaceLifecycleNeverResurrectsADeletedCursor(t *testing.T) {
	f := newFixture(t)
	tenant := uuid.NewV7()
	ctx := tenantMember(t.Context(), tenant)
	sealer, err := pagination.NewSealer(f.keyring)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.registryService = registry.New(registry.Dependencies{Base: f.svc.registryService.Base, Credentials: f.svc.credentialService, CursorSealer: sealer})
	for _, name := range []string{"first", "second", "third"} {
		if _, err = f.svc.RegisterMachine(ctx, registry.RegisterMachineInput{TenantID: tenant, Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	page := func(token string) pagination.PageResult[domain.WorkspaceInfo] {
		t.Helper()
		p, e := f.svc.ListWorkspaces(ctx, 1, token)
		if e != nil || len(p.Items) != 1 {
			t.Fatal(p, e)
		}
		return p
	}
	first := page("")
	middle := page(first.NextPageToken)
	last := page(middle.NextPageToken)
	if _, err = f.svc.ChangeWorkspace(ctx, middle.Items[0].ID, domain.Delete, ""); err != nil {
		t.Fatal(err)
	}
	if page(first.NextPageToken).Items[0].ID != last.Items[0].ID || page(last.PrevPageToken).Items[0].ID != first.Items[0].ID {
		t.Fatal("deleted registration reappeared")
	}
}

func TestWorkspaceLifecycleSerializesWithIssuance(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tenant := uuid.NewV7()
	ctx := tenantMember(t.Context(), tenant)
	for _, op := range []domain.Change{domain.Disable, domain.Delete} {
		for range 4 {
			item, err := f.svc.RegisterMachine(ctx, registry.RegisterMachineInput{TenantID: tenant, Name: "race"})
			if err != nil {
				t.Fatal(err)
			}
			device := f.devices.approve(t, tenant, item.OwnerUserID)
			start := make(chan struct{})
			changed := make(chan error, 1)
			go func() { <-start; _, e := f.svc.ChangeWorkspace(ctx, item.ID, op, ""); changed <- e }()
			close(start)
			issued, issueErr := f.svc.BindNativeSession(device.ctx, device.target(item.ID, item.OwnerScope, item.AccessRevision))
			if err = <-changed; err != nil {
				t.Fatal(err)
			}
			switch {
			case issueErr == nil:
				err = f.pools.App.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
					_, e := f.svc.VerifiedBindingTx(c, r, tenant, issued.ID, device.input.NativeSessionID)
					return e
				})
				if op == domain.Delete {
					_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
				} else {
					_ = apperrtest.RequireCode(t, err, public.CodeWorkspaceDisabled)
				}
			case op == domain.Delete:
				_ = apperrtest.RequireCode(t, issueErr, public.CodeNotFound)
			default:
				_ = apperrtest.RequireCode(t, issueErr, public.CodeConflict)
			}
			if err = f.pools.App.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
				got, e := f.store.GetActiveCredential(c, r, tenant, item.ID)
				if op == domain.Disable && issueErr == nil {
					if e != nil || got.ID != issued.ID {
						t.Fatal("wrong active credential", e)
					}
				} else {
					_ = apperrtest.RequireCode(t, e, public.CodeNotFound)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
}
