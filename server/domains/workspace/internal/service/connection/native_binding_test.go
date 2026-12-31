package connection

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

type bindingFixture struct {
	spi.NativeSessionVerifier // Only the read-only snapshot method may be called.
	svc                       *Service
	now                       time.Time
	cred                      domain.WorkspaceCredential
	ws                        domain.Registration
	lockedID                  public.WorkspaceID
	state                     spi.NativeSessionState
	sources                   map[public.WorkspaceID]store.RouteSource
	states                    map[iampub.SessionID]spi.NativeSessionState
	reader                    db.Reader
	calls                     []string
	request                   []iampub.SessionID
	err                       error
}

func newBindingFixture() *bindingFixture {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	user, tenant, session := iampub.NewUserID(), iampub.NewTenantID(), iampub.NewSessionID()
	ws := domain.Registration{
		ID: public.NewWorkspaceID(), TenantID: tenant.UUID(), Lifecycle: domain.Registered,
		OwnerScope: domain.OwnerScopeUser, OwnerUserID: user.UUID(),
	}
	f := &bindingFixture{
		ws: ws, lockedID: ws.ID, now: now,
		cred: domain.WorkspaceCredential{
			ID: domain.NewCredentialID(), TenantID: ws.TenantID, WorkspaceID: ws.ID,
			CreatedBy: user.UUID(), NativeSessionID: new(session.UUID()),
		},
		state: spi.NativeSessionState{
			Found: true, Active: true, CanUse: true, SessionID: session, UserID: user,
			LinkTenantID: tenant, ActiveTenantID: iampub.NewTenantID(), ExpiresAt: now.Add(time.Hour),
		},
	}
	f.svc = New(shared.New(shared.Deps{
		TenantTx: dbtest.NewFakeTransactor(), CredStore: f, NativeSessions: f,
		Now: func() time.Time { return now },
	}), nil)
	return f
}

func (f *bindingFixture) GetCredential(_ context.Context, _ db.Reader, tenant uuid.UUID, id domain.CredentialID) (domain.WorkspaceCredential, error) {
	f.calls = append(f.calls, "resolve")
	if tenant != f.cred.TenantID || id != f.cred.ID {
		return domain.WorkspaceCredential{}, public.ErrNotFound()
	}
	return f.cred, nil
}

func (f *bindingFixture) GetWorkspace(_ context.Context, r db.Reader, tenant uuid.UUID, id public.WorkspaceID) (domain.Registration, error) {
	f.reader = r
	if tenant != f.ws.TenantID || id != f.ws.ID || f.ws.Lifecycle == domain.Deleted {
		return domain.Registration{}, public.ErrNotFound()
	}
	return f.ws, nil
}

func (f *bindingFixture) LockRegistration(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID) (domain.Registration, error) {
	f.calls = append(f.calls, "registration")
	return f.GetWorkspace(ctx, tx, tenant, id)
}

func (f *bindingFixture) LockCredentialDetail(_ context.Context, _ db.Tx, tenant uuid.UUID, id domain.CredentialID) (store.LockedCredential, error) {
	f.calls = append(f.calls, "binding")
	if tenant != f.cred.TenantID || id != f.cred.ID || f.cred.RevokedAt != nil {
		return store.LockedCredential{}, public.ErrCredentialRevoked()
	}
	return store.LockedCredential{WorkspaceID: f.lockedID, CreatedBy: f.cred.CreatedBy, NativeSessionID: f.cred.NativeSessionID}, nil
}

func (f *bindingFixture) ListActiveSources(_ context.Context, r db.Reader, tenant uuid.UUID, ids []uuid.UUID) (map[public.WorkspaceID]store.RouteSource, error) {
	f.calls = append(f.calls, "sources")
	f.reader = r
	if tenant != f.ws.TenantID || len(ids) != len(f.sources) {
		return nil, shared.Forbidden()
	}
	return maps.Clone(f.sources), nil
}

func (f *bindingFixture) ListNativeSessionAuthSnapshots(_ context.Context, r db.Reader, tenant iampub.TenantID, ids []iampub.SessionID, now time.Time) (map[iampub.SessionID]spi.NativeSessionState, error) {
	f.calls = append(f.calls, "snapshots")
	f.request = slices.Clone(ids)
	if r != f.reader || tenant.UUID() != f.ws.TenantID || now != f.now {
		return nil, shared.Forbidden()
	}
	if f.states != nil {
		return f.states, f.err
	}
	return map[iampub.SessionID]spi.NativeSessionState{ids[0]: f.state}, f.err
}

func TestBindingAuthorization(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		allowed bool
		change  func(*bindingFixture)
	}{
		{"private owner with different CLI team", true, func(*bindingFixture) {}},
		{"shared manager", true, func(f *bindingFixture) {
			f.ws.OwnerScope, f.ws.OwnerUserID, f.state.CanManage = domain.OwnerScopeTenant, uuid.Nil(), true
		}},
		{"demoted manager", false, func(f *bindingFixture) {
			f.ws.OwnerScope, f.ws.OwnerUserID = domain.OwnerScopeTenant, uuid.Nil()
		}},
		{"another private owner", false, func(f *bindingFixture) { f.ws.OwnerUserID, f.state.CanManage = uuid.NewV7(), true }},
		{"unknown scope", false, func(f *bindingFixture) { f.ws.OwnerScope = "" }},
		{"missing parent", false, func(f *bindingFixture) { f.cred.NativeSessionID = nil }},
		{"zero parent", false, func(f *bindingFixture) { f.cred.NativeSessionID = new(uuid.UUID) }},
		{"zero creator", false, func(f *bindingFixture) { f.cred.CreatedBy = uuid.Nil() }},
		{"revoked binding", false, func(f *bindingFixture) { f.cred.RevokedAt = &f.now }},
		{"missing snapshot", false, func(f *bindingFixture) { f.states = map[iampub.SessionID]spi.NativeSessionState{} }},
		{"not found", false, func(f *bindingFixture) { f.state.Found = false }},
		{"inactive", false, func(f *bindingFixture) { f.state.Active = false }},
		{"expired", false, func(f *bindingFixture) { f.state.ExpiresAt = f.now }},
		{"membership lost", false, func(f *bindingFixture) { f.state.CanUse = false }},
		{"wrong team", false, func(f *bindingFixture) { f.state.LinkTenantID = iampub.NewTenantID() }},
		{"wrong creator", false, func(f *bindingFixture) { f.state.UserID = iampub.NewUserID() }},
		{"wrong session", false, func(f *bindingFixture) { f.state.SessionID = iampub.NewSessionID() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBindingFixture()
			tc.change(f)
			tenant, id := f.ws.TenantID, f.cred.ID
			workspace, lockErr := LockDaemon(t.Context(), dbtest.FakeTx(), f.svc.Base, tenant, id)
			sourceErr := f.svc.LockSource(t.Context(), dbtest.FakeTx(), tenant, f.ws.ID, id)
			revoked, err := f.svc.CredentialRevoked(t.Context(), tenant, f.ws.ID, id)
			if err != nil || revoked == tc.allowed {
				t.Fatalf("CredentialRevoked = (%t, %v), want (%t, nil)", revoked, err, !tc.allowed)
			}
			if !tc.allowed {
				_ = apperrtest.RequireCode(t, lockErr, public.CodeCredentialRevoked)
				_ = apperrtest.RequireCode(t, sourceErr, public.CodeCredentialRevoked)
				return
			}
			if lockErr != nil || sourceErr != nil || workspace != f.ws.ID {
				t.Fatalf("LockDaemon = (%v, %v), LockSource = %v", workspace, lockErr, sourceErr)
			}
			want := []string{"resolve", "registration", "binding", "snapshots", "registration", "binding", "snapshots", "resolve", "snapshots"}
			if !slices.Equal(f.calls, want) || !slices.Equal(f.request, []iampub.SessionID{f.state.SessionID}) {
				t.Fatalf("unexpected revalidation: calls=%v sessions=%v", f.calls, f.request)
			}
		})
	}
}

func TestConnectionPathsRejectInvalidParentBeforeRuntime(t *testing.T) {
	t.Parallel()
	f := newBindingFixture()
	f.state.Active = false
	ctx, tenant, ws, id := t.Context(), f.ws.TenantID, f.ws.ID, f.cred.ID
	in := AllocateInput{TenantID: tenant, WorkspaceID: ws, CredentialID: id, InstanceID: "new"}
	a := Assignment{Identity: Identity{TenantID: tenant, WorkspaceID: ws}, Epoch: 1, StartSequence: 1}
	_, err := f.svc.Identify(ctx, tenant, id)
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
	_, err = f.svc.Allocate(ctx, in)
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
	_ = apperrtest.RequireCode(t, f.svc.CheckMachineUpgrade(ctx, in), public.CodeCredentialRevoked)
	_, err = f.svc.Activate(ctx, ActivateInput{TenantID: tenant, CredentialID: id, Epoch: 1})
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
	_, err = f.svc.AdoptCurrent(ctx, a, id, func() bool { t.Fatal("adopted invalid binding"); return false })
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
	_ = apperrtest.RequireCode(t, f.svc.CheckMachineInput(ctx, a, id), public.CodeCredentialRevoked)
	current, err := f.svc.MachineRouteCurrent(ctx, tenant, ws, shared.Route{Credential: id, Start: 1, Epoch: 1})
	if err != nil || current {
		t.Fatalf("MachineRouteCurrent = (%t, %v)", current, err)
	}
}

func TestHandshakeChecksResolvedLockedAndClaimedWorkspace(t *testing.T) {
	t.Parallel()
	f := newBindingFixture()
	in := AllocateInput{TenantID: f.ws.TenantID, WorkspaceID: f.ws.ID, CredentialID: f.cred.ID, InstanceID: "new"}
	if _, err := f.svc.lockMachine(t.Context(), dbtest.FakeTx(), in); err != nil {
		t.Fatal(err)
	}
	other := public.NewWorkspaceID()
	for _, pair := range [][2]public.WorkspaceID{{other, f.ws.ID}, {f.ws.ID, other}, {other, other}} {
		in.WorkspaceID, f.lockedID = pair[0], pair[1]
		_ = apperrtest.RequireCode(t, f.svc.CheckMachineUpgrade(t.Context(), in), public.CodeWorkspaceMismatch)
	}
}

func TestVerificationFailureIsNotRevocation(t *testing.T) {
	t.Parallel()
	f := newBindingFixture()
	ctx, tenant, ws, id := t.Context(), f.ws.TenantID, f.ws.ID, f.cred.ID
	f.err = context.DeadlineExceeded
	revoked, err := f.svc.CredentialRevoked(ctx, tenant, ws, id)
	if revoked || !errors.Is(err, f.err) {
		t.Fatalf("failed read established revocation: %t, %v", revoked, err)
	}
	current, err := f.svc.MachineRouteCurrent(ctx, tenant, ws, shared.Route{Credential: id, Start: 1, Epoch: 1})
	if current || !errors.Is(err, f.err) {
		t.Fatalf("failed read authorized a route or hid the error: %t, %v", current, err)
	}
	f.svc.SetNativeSessionVerifier(nil)
	_, err = LockDaemon(ctx, dbtest.FakeTx(), f.svc.Base, tenant, id)
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
	revoked, err = f.svc.CredentialRevoked(ctx, tenant, ws, id)
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
	if revoked {
		t.Fatal("missing verifier established revocation")
	}
}

func TestMissingBindingOrRegistrationCannotKeepConnectionAlive(t *testing.T) {
	t.Parallel()
	f := newBindingFixture()
	ctx, tenant, ws := t.Context(), f.ws.TenantID, f.ws.ID
	missing := domain.NewCredentialID()
	revoked, err := f.svc.CredentialRevoked(ctx, tenant, ws, missing)
	if err != nil || !revoked {
		t.Fatalf("missing binding: revoked=%t, err=%v", revoked, err)
	}
	_, err = f.svc.Identify(ctx, tenant, missing)
	_ = apperrtest.RequireCode(t, err, public.CodeCredentialRevoked)
	revoked, err = f.svc.CredentialRevoked(ctx, tenant, public.NewWorkspaceID(), f.cred.ID)
	if err != nil || !revoked {
		t.Fatalf("mismatched workspace: revoked=%t, err=%v", revoked, err)
	}
	f.ws.Lifecycle = domain.Deleted
	revoked, err = f.svc.CredentialRevoked(ctx, tenant, ws, f.cred.ID)
	if err != nil || !revoked {
		t.Fatalf("deleted workspace: revoked=%t, err=%v", revoked, err)
	}
	_, err = f.svc.Identify(ctx, tenant, f.cred.ID)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
}

func TestActiveVerifiedRoutesBatchesAndFiltersSnapshots(t *testing.T) {
	t.Parallel()
	f := newBindingFixture()
	f.sources = make(map[public.WorkspaceID]store.RouteSource)
	f.states = make(map[iampub.SessionID]spi.NativeSessionState)
	var ids []uuid.UUID
	add := func(scope domain.OwnerScope, owner *uuid.UUID, state spi.NativeSessionState) public.WorkspaceID {
		ws := public.NewWorkspaceID()
		ids = append(ids, ws.UUID())
		state.SessionID = iampub.NewSessionID()
		f.sources[ws] = store.RouteSource{
			CredentialID: domain.NewCredentialID(), NativeSessionID: new(state.SessionID.UUID()),
			CreatedBy: f.cred.CreatedBy, OwnerScope: scope, OwnerUserID: owner, StartSequence: 3, Epoch: 7,
		}
		if state.Found {
			f.states[state.SessionID] = state
		}
		return ws
	}
	personal := add(domain.OwnerScopeUser, &f.cred.CreatedBy, f.state)
	add(domain.OwnerScopeTenant, nil, f.state)
	add(domain.OwnerScopeUser, &f.cred.CreatedBy, spi.NativeSessionState{})
	manager := f.state
	manager.CanManage = true
	sharedWS := add(domain.OwnerScopeTenant, nil, manager)
	add(domain.OwnerScopeUser, new(uuid.NewV7()), manager)
	manager.ExpiresAt = f.now
	add(domain.OwnerScopeTenant, nil, manager)

	r := dbtest.FakeReader()
	got, err := f.svc.ActiveVerifiedRoutes(t.Context(), r, f.ws.TenantID, ids)
	if err != nil || len(got) != 2 || got[personal] != f.sources[personal] || got[sharedWS] != f.sources[sharedWS] {
		t.Fatalf("unexpected verified sources: %v, %v", got, err)
	}
	if !slices.Equal(f.calls, []string{"sources", "snapshots"}) || len(f.request) != len(ids) {
		t.Fatalf("expected one batch, got calls=%v sessions=%v", f.calls, f.request)
	}
	for _, source := range f.sources {
		if !slices.Contains(f.request, iampub.SessionIDFromUUID(*source.NativeSessionID)) {
			t.Fatal("snapshot lookup omitted a candidate")
		}
	}
	f.err = context.DeadlineExceeded
	if got, err = f.svc.ActiveVerifiedRoutes(t.Context(), r, f.ws.TenantID, ids); !errors.Is(err, f.err) || len(got) != 0 {
		t.Fatalf("partial snapshots leaked on failure: %v, %v", got, err)
	}
	f.svc.SetNativeSessionVerifier(nil)
	got, err = f.svc.ActiveVerifiedRoutes(t.Context(), r, f.ws.TenantID, ids)
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
	if len(got) != 0 {
		t.Fatal("routes accepted without a verifier")
	}
}
