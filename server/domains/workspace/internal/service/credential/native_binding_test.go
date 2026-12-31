package credential_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
)

type fakeMemberReader struct {
	perms map[authctx.Permission]bool
}

type fakeNativeSessionVerifier struct {
	readErr     error
	sessions    map[iampub.SessionID]spi.NativeSessionState
	lockCalls   int
	getCalls    int
	boundTenant map[iampub.SessionID]iampub.TenantID
}

type fakeNativeBindingStore struct {
	shared.CredentialLockStore
	workspaces   map[public.WorkspaceID]domain.Registration
	credentials  map[domain.CredentialID]domain.WorkspaceCredential
	insertEvents []string
}

type fakeConnections struct {
	closed []domain.CredentialID
}

type fakeRevocationPublisher struct {
	published []domain.CredentialID
}

func (f *fakeNativeSessionVerifier) ListNativeSessionAuthSnapshots(context.Context, db.Reader, iampub.TenantID, []iampub.SessionID, time.Time) (map[iampub.SessionID]spi.NativeSessionState, error) {
	return f.sessions, f.readErr
}

func (f *fakeMemberReader) HasMemberPermissionTx(_ context.Context, _ db.Reader, _ iampub.TenantActor, required authctx.Permission) (bool, error) {
	return f.perms[required], nil
}

func (f *fakeMemberReader) LockMemberForPermissionTx(ctx context.Context, tx db.Tx, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	return f.HasMemberPermissionTx(ctx, tx, actor, required)
}

func (f *fakeNativeSessionVerifier) GetNativeSessionTx(_ context.Context, _ db.GlobalReader, sessionID iampub.SessionID, _ time.Time) (spi.NativeSessionState, error) {
	f.getCalls++
	return f.sessions[sessionID], nil
}

func (f *fakeNativeSessionVerifier) LockAndBindLinkTenantTx(
	_ context.Context,
	_ db.GlobalTx,
	sessionID iampub.SessionID,
	expectedUserID iampub.UserID,
	tenantID iampub.TenantID,
	now time.Time,
) (spi.NativeSessionState, error) {
	f.lockCalls++
	state, ok := f.sessions[sessionID]
	if !ok || !state.Found || !state.Active || state.UserID != expectedUserID {
		return spi.NativeSessionState{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "native session unavailable")
	}
	if !state.ExpiresAt.IsZero() && !now.Before(state.ExpiresAt) {
		return spi.NativeSessionState{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "native session expired")
	}
	state.PreviousLinkTenantID, state.LinkTenantID = state.LinkTenantID, tenantID
	f.sessions[sessionID] = state
	if f.boundTenant == nil {
		f.boundTenant = make(map[iampub.SessionID]iampub.TenantID)
	}
	f.boundTenant[sessionID] = tenantID
	return state, nil
}

func newFakeNativeBindingStore() *fakeNativeBindingStore {
	return &fakeNativeBindingStore{
		workspaces:  make(map[public.WorkspaceID]domain.Registration),
		credentials: make(map[domain.CredentialID]domain.WorkspaceCredential),
	}
}

func (f *fakeNativeBindingStore) LockRegistration(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID) (domain.Registration, error) {
	return f.GetWorkspace(ctx, tx, tenant, id)
}

func (f *fakeNativeBindingStore) GetWorkspace(_ context.Context, _ db.Reader, tenant uuid.UUID, id public.WorkspaceID) (domain.Registration, error) {
	w, ok := f.workspaces[id]
	if !ok || w.TenantID != tenant || w.Lifecycle == domain.Deleted {
		return domain.Registration{}, public.ErrNotFound()
	}
	return w, nil
}

func (f *fakeNativeBindingStore) GetCredential(_ context.Context, _ db.Reader, tenant uuid.UUID, id domain.CredentialID) (domain.WorkspaceCredential, error) {
	row, ok := f.credentials[id]
	if !ok || row.TenantID != tenant {
		return domain.WorkspaceCredential{}, public.ErrNotFound()
	}
	return row, nil
}

func (f *fakeNativeBindingStore) GetActiveCredential(_ context.Context, _ db.Reader, tenantID uuid.UUID, workspaceID public.WorkspaceID) (domain.WorkspaceCredential, error) {
	for _, c := range f.credentials {
		if c.TenantID == tenantID && c.WorkspaceID == workspaceID && c.RevokedAt == nil {
			return c, nil
		}
	}
	return domain.WorkspaceCredential{}, public.ErrNotFound()
}

func (f *fakeNativeBindingStore) RevokeCredential(_ context.Context, _ db.Tx, tenantID uuid.UUID, id domain.CredentialID, now time.Time) (domain.WorkspaceCredential, bool, error) {
	c, ok := f.credentials[id]
	if !ok || c.TenantID != tenantID {
		return domain.WorkspaceCredential{}, false, public.ErrNotFound()
	}
	if c.RevokedAt != nil {
		return c, false, nil
	}
	ts := now.UTC()
	c.RevokedAt = &ts
	f.credentials[id] = c
	return c, true, nil
}

func (f *fakeNativeBindingStore) InsertNativeBindingCredential(_ context.Context, _ db.Tx, cred domain.WorkspaceCredential, nativeSessionID uuid.UUID) (domain.WorkspaceCredential, error) {
	for _, existing := range f.credentials {
		if existing.RevokedAt == nil && existing.TenantID == cred.TenantID && existing.WorkspaceID == cred.WorkspaceID {
			return domain.WorkspaceCredential{}, apperr.New(apperr.KindConflict, public.CodeConflict, "active credential exists")
		}
		if existing.RevokedAt == nil && existing.IsNativeBinding() && *existing.NativeSessionID == nativeSessionID {
			return domain.WorkspaceCredential{}, apperr.New(apperr.KindConflict, public.CodeConflict, "native session already bound")
		}
	}
	sid := nativeSessionID
	cred.NativeSessionID = &sid
	f.credentials[cred.ID] = cred
	f.insertEvents = append(f.insertEvents, "insert")
	return cred, nil
}

func (f *fakeNativeBindingStore) RevokeActiveCredentialByNativeSession(_ context.Context, _ db.Tx, tenantID, nativeSessionID uuid.UUID, revokedAt time.Time) (domain.WorkspaceCredential, bool, error) {
	for id, c := range f.credentials {
		if c.TenantID == tenantID && c.RevokedAt == nil && c.IsNativeBinding() && *c.NativeSessionID == nativeSessionID {
			ts := revokedAt.UTC()
			c.RevokedAt = &ts
			f.credentials[id] = c
			return c, true, nil
		}
	}
	return domain.WorkspaceCredential{}, false, nil
}

func (f *fakeConnections) CloseCredential(id domain.CredentialID) {
	f.closed = append(f.closed, id)
}

func (f *fakeNativeBindingStore) GetActiveCredentialByNativeSession(_ context.Context, _ db.Reader, tenantID, session uuid.UUID) (domain.WorkspaceCredential, error) {
	for _, c := range f.credentials {
		if c.TenantID == tenantID && c.RevokedAt == nil && c.IsNativeBinding() && *c.NativeSessionID == session {
			return c, nil
		}
	}
	return domain.WorkspaceCredential{}, public.ErrNotFound()
}

func (f *fakeNativeBindingStore) RevokeActiveCredentialByWorkspace(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID, at time.Time) (domain.WorkspaceCredential, bool, error) {
	cred, err := f.GetActiveCredential(ctx, tx, tenant, id)
	if err != nil {
		return domain.WorkspaceCredential{}, false, err
	}
	return f.RevokeCredential(ctx, tx, tenant, cred.ID, at)
}

func (f *fakeNativeBindingStore) RevokeLegacyStaticActiveCredentialByWorkspace(context.Context, db.Tx, uuid.UUID, public.WorkspaceID, time.Time) error {
	f.insertEvents = append(f.insertEvents, "retire")
	return nil
}

func (f *fakeNativeBindingStore) RevokeActiveCredentialsByCreator(ctx context.Context, tx db.Tx, tenant, user uuid.UUID, sharedOnly bool, at time.Time) ([]domain.WorkspaceCredential, error) {
	var rows []domain.WorkspaceCredential
	for id, c := range f.credentials {
		if c.CreatedBy == user && c.TenantID == tenant && c.RevokedAt == nil && (!sharedOnly || f.workspaces[c.WorkspaceID].OwnerScope == domain.OwnerScopeTenant) {
			row, _, err := f.RevokeCredential(ctx, tx, tenant, id, at)
			if err != nil {
				return nil, err
			}
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func (f *fakeRevocationPublisher) PublishRevocation(_ context.Context, _ uuid.UUID, _ public.WorkspaceID, id domain.CredentialID) error {
	f.published = append(f.published, id)
	return nil
}

func TestBindNativeSessionRejectsUnauthorizedCallersAndTargetDrift(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	tenantID, userID, otherUserID := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	wsPrivate := public.NewWorkspaceID()
	wsShared := public.NewWorkspaceID()
	sessionID := iampub.NewSessionID()
	oldID := domain.NewCredentialID()
	oldSession := iampub.NewSessionID()

	st := newFakeNativeBindingStore()
	st.workspaces[wsPrivate] = domain.Registration{
		ID: wsPrivate, TenantID: tenantID, Name: "dev", Lifecycle: domain.Registered,
		OwnerScope: domain.OwnerScopeUser, OwnerUserID: userID, CreatedAt: now,
	}
	st.workspaces[wsShared] = domain.Registration{
		ID: wsShared, TenantID: tenantID, Name: "shared", Lifecycle: domain.Registered,
		OwnerScope: domain.OwnerScopeTenant, CreatedAt: now,
	}
	st.credentials[oldID] = domain.WorkspaceCredential{
		ID: oldID, TenantID: tenantID, WorkspaceID: wsPrivate, NativeSessionID: new(oldSession.UUID()),
		Environment: iampub.EnvLive, CreatedBy: userID, CreatedAt: now,
	}

	verifier := &fakeNativeSessionVerifier{
		sessions: map[iampub.SessionID]spi.NativeSessionState{
			sessionID: {
				Found: true, SessionID: sessionID, UserID: iampub.UserIDFromUUID(userID),
				Active: true, ExpiresAt: now.Add(time.Hour), CanUse: true, CanManage: true,
				ActiveTenantID: iampub.TenantIDFromUUID(tenantID), ContextGeneration: 1,
			},
			oldSession: {
				Found: true, SessionID: oldSession, UserID: iampub.UserIDFromUUID(userID),
				Active: true, ExpiresAt: now.Add(time.Hour), CanUse: true, LinkTenantID: iampub.TenantIDFromUUID(tenantID),
			},
		},
	}
	tx := dbtest.NewFakeTransactor()
	conns := &fakeConnections{}
	revPub := &fakeRevocationPublisher{}
	evPub := &eventstest.FakePublisher{}
	members := &fakeMemberReader{perms: map[authctx.Permission]bool{public.PermUse: true}}

	base := shared.New(shared.Deps{
		Events: evPub, Members: members, TenantTx: tx,
		NativeSessions: verifier, Now: func() time.Time { return now },
	})
	svc := credential.New(credential.Dependencies{
		Base: base, GlobalTx: tx, NativeStore: st,
		Connections: conns, Revocations: revPub, Events: evPub, Environment: iampub.EnvLive,
	})

	// A PAT must not impersonate a session even if it carries a session ID.
	legacyPAT := authctxtest.Machine(userID, tenantID, authctx.CredentialPAT, public.PermUse)
	legacyPAT.SessionID = sessionID.String()
	legacyPAT.CredentialID = iampub.NewPersonalAccessTokenID().String()
	keyID := iampub.NewTenantAPIKeyID()
	tenantKey := authctxtest.Machine(keyID.UUID(), tenantID, authctx.CredentialTenantAPIKey, public.PermUse)
	tenantKey.CredentialID, tenantKey.CredentialIssuerID = keyID.String(), userID
	for name, ac := range map[string]authctx.AuthContext{
		"machine mc_wk":     authctxtest.Machine(oldID.UUID(), tenantID, authctx.CredentialMachine, public.PermConnect),
		"machine with use":  authctxtest.Machine(oldID.UUID(), tenantID, authctx.CredentialMachine, public.PermUse),
		"tenant api key":    tenantKey,
		"legacy pat":        legacyPAT,
		"wrong tenant":      authctxtest.Customer(userID, uuid.NewV7(), public.PermUse),
		"missing workspace": authctxtest.Customer(userID, tenantID),
	} {
		t.Run("reject_"+name, func(t *testing.T) {
			_, err := svc.BindNativeSession(authctx.WithContext(t.Context(), ac), credential.BindNativeSessionInput{
				TenantID: tenantID, WorkspaceID: wsPrivate, ExpectedCredentialID: oldID, NativeSessionID: sessionID,
			})
			_ = apperrtest.RequireCode(t, err, rejectionCode(ac))
		})
	}

	// Target drift: empty expected_credential_id rejected when an active credential already exists.
	apiTicket := authctxtest.Customer(userID, tenantID, public.PermUse)
	apiTicket.SessionID = sessionID.String()
	ownerCtx := authctx.WithContext(t.Context(), apiTicket)
	in := credential.BindNativeSessionInput{
		TenantID: tenantID, WorkspaceID: wsPrivate, NativeSessionID: sessionID,
		ExpectedOwnerScope: domain.OwnerScopeUser, ExpectedContextGeneration: 1, ExpectedAccessRevision: new(int64),
	}
	_, err := svc.BindNativeSession(ownerCtx, in)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)

	bad := in
	bad.ExpectedCredentialID = domain.NewCredentialID()
	_, err = svc.BindNativeSession(ownerCtx, bad)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	bad = in
	bad.ExpectedAccessRevision = nil
	_, err = svc.BindNativeSession(ownerCtx, bad)
	_ = apperrtest.RequireCode(t, err, public.CodeInvalidInput)
	bad = in
	bad.ExpectedCredentialID, bad.ExpectedContextGeneration = oldID, 2
	_, err = svc.BindNativeSession(ownerCtx, bad)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	bad.ExpectedContextGeneration, bad.ExpectedAccessRevision = 1, new(int64(1))
	_, err = svc.BindNativeSession(ownerCtx, bad)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	bad.ExpectedAccessRevision, bad.ExpectedOwnerScope = new(int64), domain.OwnerScopeTenant
	_, err = svc.BindNativeSession(ownerCtx, bad)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	verifier.readErr = errors.New("IAM unavailable")
	_, err = svc.BindNativeSession(ownerCtx, in)
	if !errors.Is(err, verifier.readErr) {
		t.Fatalf("lost verification failure: %v", err)
	}
	verifier.readErr = nil
	if st.credentials[oldID].RevokedAt != nil || len(conns.closed) != 0 {
		t.Fatal("target drift failure mutated or closed existing credential")
	}

	// Target drift: non-empty expected_credential_id rejected when workspace currently has no active credential.
	manager := authctxtest.Customer(userID, tenantID, public.PermUse, public.PermManage)
	manager.SessionID = sessionID.String()
	managerCtx := authctx.WithContext(t.Context(), manager)
	members.perms[public.PermManage] = true
	team := in
	team.WorkspaceID, team.ExpectedOwnerScope, team.ExpectedCredentialID = wsShared, domain.OwnerScopeTenant, domain.NewCredentialID()
	_, err = svc.BindNativeSession(managerCtx, team)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)

	// Shared tenant workspace requires workspace:manage.
	members.perms[public.PermManage] = false
	team.ExpectedCredentialID = domain.CredentialID{}
	_, err = svc.BindNativeSession(ownerCtx, team)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)

	// Another user cannot bind a private workspace or someone else's native session.
	otherCtx := authctxtest.WithCustomer(t.Context(), otherUserID, tenantID, public.PermUse, public.PermManage)
	_, err = svc.BindNativeSession(otherCtx, in)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	bad = in
	bad.NativeSessionID = oldSession
	_, err = svc.BindNativeSession(ownerCtx, bad)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	in.ExpectedCredentialID = oldID
	bound, err := svc.BindNativeSession(ownerCtx, in)
	if err != nil {
		t.Fatalf("BindNativeSession failed: %v", err)
	}
	if bound.ID.IsZero() || bound.ID == oldID || bound.WorkspaceID != wsPrivate {
		t.Fatalf("unexpected bound credential: %+v", bound)
	}
	if !bound.IsNativeBinding() || *bound.NativeSessionID != sessionID.UUID() {
		t.Fatalf("expected non-nil native_session_id=%s, got %+v", sessionID.UUID(), bound.NativeSessionID)
	}
	if st.credentials[oldID].RevokedAt == nil {
		t.Fatal("replaced binding was not revoked in tx")
	}
	again, err := svc.BindNativeSession(ownerCtx, in)
	if err != nil || again.ID != bound.ID {
		t.Fatalf("idempotent retry: %v, %v", again, err)
	}
	if !slices.Equal(conns.closed, []domain.CredentialID{oldID}) ||
		!slices.Equal(revPub.published, []domain.CredentialID{oldID}) {
		t.Fatalf("post-commit revocation notices = (closed=%v, published=%v), want [%s]", conns.closed, revPub.published, oldID)
	}
	if verifier.boundTenant[sessionID].UUID() != tenantID {
		t.Fatalf("link_tenant_id = %s, want %s", verifier.boundTenant[sessionID], tenantID)
	}
	if len(evPub.Events) != 1 || evPub.Events[0].Type != public.EventAccessRevokedV1 {
		t.Fatalf("expected 1 access revoked event for replacement, got %+v", evPub.Events)
	}
	members.perms[public.PermManage] = true
	_, err = svc.BindNativeSession(managerCtx, team)
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	team.ReplaceSessionWorkspaceID, team.ReplaceSessionCredentialID = wsPrivate, bound.ID
	moved, err := svc.BindNativeSession(managerCtx, team)
	if err != nil || moved.WorkspaceID != wsShared || st.credentials[bound.ID].RevokedAt == nil || !slices.Equal(st.insertEvents, []string{"insert", "retire", "insert"}) {
		t.Fatalf("session move: %v, %v, events=%v", moved, err, st.insertEvents)
	}
}

func TestMoveAcrossTenantsAndRecoverExpiredTarget(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	user := iampub.NewUserID()
	oldTeam, team := iampub.NewTenantID(), iampub.NewTenantID()
	session, expired := iampub.NewSessionID(), iampub.NewSessionID()
	source, target := public.NewWorkspaceID(), public.NewWorkspaceID()
	st := newFakeNativeBindingStore()
	add := func(tenant iampub.TenantID, id public.WorkspaceID, parent iampub.SessionID) domain.CredentialID {
		st.workspaces[id] = domain.Registration{ID: id, TenantID: tenant.UUID(), OwnerScope: domain.OwnerScopeUser, OwnerUserID: user.UUID(), Lifecycle: domain.Registered}
		binding := domain.NewCredentialID()
		st.credentials[binding] = domain.WorkspaceCredential{
			ID: binding, TenantID: tenant.UUID(), WorkspaceID: id, NativeSessionID: new(parent.UUID()),
			CreatedAt: now.Add(-time.Hour), CreatedBy: user.UUID(), Environment: iampub.EnvLive,
		}
		return binding
	}
	previous, orphan := add(oldTeam, source, session), add(team, target, expired)
	state := spi.NativeSessionState{
		Found: true, Active: true, UserID: user, SessionID: session, CanUse: true,
		ActiveTenantID: team, LinkTenantID: oldTeam, ContextGeneration: 3, ExpiresAt: now.Add(time.Hour),
	}
	verifier := &fakeNativeSessionVerifier{sessions: map[iampub.SessionID]spi.NativeSessionState{
		session: state,
		expired: {Found: true, Active: true, CanUse: true, SessionID: expired, UserID: user, ExpiresAt: now, LinkTenantID: team},
	}}
	tx := dbtest.NewFakeTransactor()
	tx.OnGlobalRollback = func(context.Context, error) { verifier.sessions[session] = state }
	conns := &fakeConnections{}
	svc := credential.New(credential.Dependencies{
		Base: shared.New(shared.Deps{
			NativeSessions: verifier, Now: func() time.Time { return now },
			Members: &fakeMemberReader{perms: map[authctx.Permission]bool{public.PermUse: true}},
		}),
		GlobalTx: tx, NativeStore: st, Connections: conns, Events: &eventstest.FakePublisher{},
	})
	ac := authctxtest.Customer(user.UUID(), team.UUID(), public.PermUse)
	ac.SessionID = session.String()
	ctx := authctx.WithContext(t.Context(), ac)
	in := credential.BindNativeSessionInput{
		TenantID: team.UUID(), WorkspaceID: target, NativeSessionID: session,
		ExpectedOwnerScope: domain.OwnerScopeUser, ExpectedContextGeneration: 3, ExpectedAccessRevision: new(int64),
	}
	for _, wrong := range []domain.CredentialID{{}, domain.NewCredentialID()} {
		if !wrong.IsZero() {
			in.ReplaceSessionWorkspaceID, in.ReplaceSessionCredentialID = source, wrong
		}
		_, err := svc.BindNativeSession(ctx, in)
		_ = apperrtest.RequireCode(t, err, public.CodeConflict)
		if len(conns.closed) != 0 || st.credentials[previous].RevokedAt != nil || st.credentials[orphan].RevokedAt != nil {
			t.Fatal("unconfirmed move changed bindings")
		}
	}
	in.ReplaceSessionCredentialID = previous
	got, err := svc.BindNativeSession(ctx, in)
	if err != nil || got.WorkspaceID != target || got.TenantID != team.UUID() || !got.IsNativeBinding() || *got.NativeSessionID != session.UUID() {
		t.Fatalf("move failed: %+v, %v", got, err)
	}
	if !slices.Equal(conns.closed, []domain.CredentialID{previous, orphan}) || verifier.sessions[session].LinkTenantID != team {
		t.Fatalf("expected exact source and orphan revocations, closed=%v", conns.closed)
	}
}

func TestBindingMetadataAndExactRevocation(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	user, tenant, session := iampub.NewUserID(), iampub.NewTenantID(), iampub.NewSessionID()
	ws, id := public.NewWorkspaceID(), domain.NewCredentialID()
	st := newFakeNativeBindingStore()
	st.workspaces[ws] = domain.Registration{
		ID: ws, TenantID: tenant.UUID(), Lifecycle: domain.Registered, OwnerScope: domain.OwnerScopeUser,
		OwnerUserID: user.UUID(), AccessRevision: 7,
	}
	st.credentials[id] = domain.WorkspaceCredential{
		ID: id, WorkspaceID: ws, TenantID: tenant.UUID(), NativeSessionID: new(session.UUID()), Environment: iampub.EnvLive,
		CreatedAt: now, CreatedBy: user.UUID(),
	}
	state := spi.NativeSessionState{SessionID: session, LinkTenantID: tenant, UserID: user, Active: true, Found: true, CanUse: true, ExpiresAt: now.Add(time.Hour)}
	parents := &fakeNativeSessionVerifier{sessions: map[iampub.SessionID]spi.NativeSessionState{session: state}}
	conns := &fakeConnections{}
	svc := credential.New(credential.Dependencies{
		Base: shared.New(shared.Deps{
			CredStore: st, NativeSessions: parents, Now: func() time.Time { return now }, TenantTx: dbtest.NewFakeTransactor(),
			Members: &fakeMemberReader{perms: map[authctx.Permission]bool{public.PermUse: true}},
		}),
		NativeStore: st, Events: &eventstest.FakePublisher{}, Connections: conns,
	})
	ac := authctxtest.Customer(user.UUID(), tenant.UUID(), public.PermUse)
	ac.SessionID = session.String()
	ctx := authctx.WithContext(t.Context(), ac)
	assertBinding := func(c context.Context, bound, own bool) {
		t.Helper()
		info, err := svc.GetNativeBinding(c, tenant.UUID(), ws)
		want := credential.NativeBindingInfo{WorkspaceID: ws, OwnerScope: domain.OwnerScopeUser, AccessRevision: 7, BoundToCallerSession: own}
		if bound {
			want.CredentialID, want.CreatedAt = id, now
		}
		if err != nil || info != want {
			t.Fatalf("GetNativeBinding = %+v, %v; want %+v", info, err, want)
		}
	}
	assertBinding(ctx, true, true)
	ac.SessionID = iampub.NewSessionID().String()
	assertBinding(authctx.WithContext(t.Context(), ac), true, false)
	delete(parents.sessions, session)
	assertBinding(ctx, false, false)
	parents.sessions[session] = state
	_, err := svc.RevokeNativeBinding(ctx, tenant.UUID(), ws, domain.NewCredentialID())
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	assertBinding(ctx, true, true)
	revoked, err := svc.RevokeNativeBinding(ctx, tenant.UUID(), ws, id)
	if err != nil || !revoked || !slices.Equal(conns.closed, []domain.CredentialID{id}) || parents.sessions[session] != state {
		t.Fatalf("RevokeNativeBinding = %t, %v, closed=%v", revoked, err, conns.closed)
	}
	assertBinding(ctx, false, false)
}

func TestLinkIssuanceAndMemberRevocationUseCurrentAuthority(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	tenant, user := iampub.NewTenantID(), iampub.NewUserID()
	verifier := &fakeNativeSessionVerifier{sessions: make(map[iampub.SessionID]spi.NativeSessionState)}
	st := newFakeNativeBindingStore()
	session, personal := iampub.NewSessionID(), iampub.NewSessionID()
	for _, parent := range []iampub.SessionID{session, personal} {
		ws := domain.Registration{ID: public.NewWorkspaceID(), TenantID: tenant.UUID(), OwnerScope: domain.OwnerScopeTenant, Lifecycle: domain.Registered}
		if parent == personal {
			ws.OwnerScope, ws.OwnerUserID = domain.OwnerScopeUser, user.UUID()
		}
		st.workspaces[ws.ID] = ws
		id := domain.NewCredentialID()
		st.credentials[id] = domain.WorkspaceCredential{ID: id, TenantID: tenant.UUID(), WorkspaceID: ws.ID, CreatedBy: user.UUID(), NativeSessionID: new(parent.UUID()), Environment: iampub.EnvLive}
		verifier.sessions[parent] = spi.NativeSessionState{SessionID: parent, UserID: user, LinkTenantID: tenant, Active: true, Found: true, CanUse: true, CanManage: true, ExpiresAt: now.Add(time.Hour)}
	}
	conns := &fakeConnections{}
	svc := credential.New(credential.Dependencies{
		Base:        shared.New(shared.Deps{CredStore: st, NativeSessions: verifier, Now: func() time.Time { return now }}),
		NativeStore: st, Connections: conns, Events: &eventstest.FakePublisher{},
	})
	tx, ctx := dbtest.FakeTx(), t.Context()
	row, err := st.GetActiveCredentialByNativeSession(ctx, tx, tenant.UUID(), session.UUID())
	if err != nil {
		t.Fatal(err)
	}
	check := func(parent iampub.SessionID, want bool) {
		t.Helper()
		valid, verifyErr := svc.VerifyNativeLinkCredentialTx(ctx, tx, tenant, parent, row.ID.UUID())
		if verifyErr != nil || valid != want {
			t.Fatalf("LINK authorization = %t, %v; want %t", valid, verifyErr, want)
		}
	}
	check(session, true)
	check(personal, false)
	state := verifier.sessions[session]
	state.CanManage = false
	verifier.sessions[session] = state
	check(session, false)
	revoked, err := svc.RevokeMemberBindingsTx(ctx, tx, tenant, user, true)
	if err != nil || len(revoked) != 1 || revoked[0].NativeSessionID != session || len(conns.closed) != 0 {
		t.Fatalf("demotion = %+v, %v, closed=%v", revoked, err, conns.closed)
	}
	state.CanManage = true
	verifier.sessions[session] = state
	check(session, false)
	revoked, err = svc.RevokeMemberBindingsTx(ctx, tx, tenant, user, false)
	if err != nil || len(revoked) != 1 || revoked[0].NativeSessionID != personal || len(conns.closed) != 0 {
		t.Fatalf("removal = %+v, %v, closed=%v", revoked, err, conns.closed)
	}
}

func TestRevokeNativeBindingTxIsSingleDeviceAndIdempotent(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC)
	tenantID, userID := uuid.NewV7(), uuid.NewV7()
	wsDeviceA, wsDeviceB, wsStatic := public.NewWorkspaceID(), public.NewWorkspaceID(), public.NewWorkspaceID()
	sessionA, sessionB, unboundSession := iampub.NewSessionID(), iampub.NewSessionID(), iampub.NewSessionID()
	credA, credB, credStatic := domain.NewCredentialID(), domain.NewCredentialID(), domain.NewCredentialID()

	sidA, sidB := sessionA.UUID(), sessionB.UUID()
	st := newFakeNativeBindingStore()
	st.credentials[credA] = domain.WorkspaceCredential{
		ID: credA, TenantID: tenantID, WorkspaceID: wsDeviceA,
		Environment: iampub.EnvLive, CreatedBy: userID, CreatedAt: now, NativeSessionID: &sidA,
	}
	st.credentials[credB] = domain.WorkspaceCredential{
		ID: credB, TenantID: tenantID, WorkspaceID: wsDeviceB,
		Environment: iampub.EnvLive, CreatedBy: userID, CreatedAt: now, NativeSessionID: &sidB,
	}
	st.credentials[credStatic] = domain.WorkspaceCredential{
		ID: credStatic, TenantID: tenantID, WorkspaceID: wsStatic,
		Environment: iampub.EnvLive, CreatedBy: userID, CreatedAt: now,
	}

	conns := &fakeConnections{}
	revPub := &fakeRevocationPublisher{}
	evPub := &eventstest.FakePublisher{}
	base := shared.New(shared.Deps{Events: evPub, Now: func() time.Time { return now }})
	svc := credential.New(credential.Dependencies{
		Base: base, NativeStore: st, Connections: conns, Revocations: revPub, Events: evPub,
	})

	// Unbound session is an idempotent no-op.
	none, err := svc.RevokeNativeBindingTx(t.Context(), dbtest.FakeTx(), iampub.TenantIDFromUUID(tenantID), unboundSession, now)
	if err != nil || none.Revoked || none.CredentialID != uuid.Nil() {
		t.Fatalf("unbound RevokeNativeBindingTx = (%+v, %v), want empty", none, err)
	}
	if err = svc.NotifyNativeBindingRevoked(t.Context(), none); err != nil {
		t.Fatalf("NotifyNativeBindingRevoked(empty) = %v", err)
	}
	if len(conns.closed) != 0 || len(revPub.published) != 0 || len(evPub.Events) != 0 {
		t.Fatal("no-op revocation emitted side effects")
	}

	// Revoking sessionA revokes ONLY credA; other native device credB and static credStatic remain active.
	revokedAt := now.Add(5 * time.Second)
	binding, err := svc.RevokeNativeBindingTx(t.Context(), dbtest.FakeTx(), iampub.TenantIDFromUUID(tenantID), sessionA, revokedAt)
	if err != nil {
		t.Fatalf("RevokeNativeBindingTx(sessionA) = %v", err)
	}
	if !binding.Revoked || binding.CredentialID != credA.UUID() || binding.WorkspaceID != wsDeviceA ||
		binding.TenantID.UUID() != tenantID || binding.NativeSessionID != sessionA || !binding.RevokedAt.Equal(revokedAt) {
		t.Fatalf("unexpected revoked binding: %+v", binding)
	}
	if st.credentials[credA].RevokedAt == nil {
		t.Fatal("credA was not revoked")
	}
	if st.credentials[credB].RevokedAt != nil || st.credentials[credStatic].RevokedAt != nil {
		t.Fatal("single-device revocation affected another device or static mc_wk_* credential")
	}
	if len(conns.closed) != 0 || len(revPub.published) != 0 {
		t.Fatal("RevokeNativeBindingTx must not close connections or publish network notifications before commit")
	}
	if len(evPub.Events) != 1 || evPub.Events[0].Subject != wsDeviceA.String() {
		t.Fatalf("unexpected access revoked events: %+v", evPub.Events)
	}

	// Post-commit notification closes ONLY credA.
	if err = svc.NotifyNativeBindingRevoked(t.Context(), binding); err != nil {
		t.Fatalf("NotifyNativeBindingRevoked = %v", err)
	}
	if !slices.Equal(conns.closed, []domain.CredentialID{credA}) || !slices.Equal(revPub.published, []domain.CredentialID{credA}) {
		t.Fatalf("post-commit notifications = (closed=%v, published=%v), want [%s]", conns.closed, revPub.published, credA)
	}

	// Repeating RevokeNativeBindingTx on already-revoked sessionA is idempotent.
	again, err := svc.RevokeNativeBindingTx(t.Context(), dbtest.FakeTx(), iampub.TenantIDFromUUID(tenantID), sessionA, revokedAt.Add(time.Second))
	if err != nil || again.Revoked {
		t.Fatalf("repeat RevokeNativeBindingTx = (%+v, %v), want idempotent no-op", again, err)
	}
}
