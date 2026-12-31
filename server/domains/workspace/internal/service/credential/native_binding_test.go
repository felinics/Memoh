package credential_test

import (
	"context"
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
	sessions    map[iampub.SessionID]spi.NativeSessionState
	lockCalls   int
	getCalls    int
	boundTenant map[iampub.SessionID]iampub.TenantID
}

type fakeNativeBindingStore struct {
	workspaces   map[public.WorkspaceID]domain.Registration
	credentials  map[domain.CredentialID]domain.WorkspaceCredential
	hasDigest    map[domain.CredentialID]bool
	insertEvents []string
}

type fakeConnections struct {
	closed []domain.CredentialID
}

type fakeRevocationPublisher struct {
	published []domain.CredentialID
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
	state.LinkTenantID = tenantID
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
		hasDigest:   make(map[domain.CredentialID]bool),
	}
}

func (f *fakeNativeBindingStore) LockRegistration(_ context.Context, _ db.Tx, tenant uuid.UUID, id public.WorkspaceID) (domain.Registration, error) {
	w, ok := f.workspaces[id]
	if !ok || w.TenantID != tenant || w.Lifecycle == domain.Deleted {
		return domain.Registration{}, public.ErrNotFound()
	}
	return w, nil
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
	f.hasDigest[cred.ID] = false
	f.insertEvents = append(f.insertEvents, "insert_native_null_digest")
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
	existingStaticID := domain.NewCredentialID()

	st := newFakeNativeBindingStore()
	st.workspaces[wsPrivate] = domain.Registration{
		ID: wsPrivate, TenantID: tenantID, Name: "dev", Lifecycle: domain.Registered,
		OwnerScope: domain.OwnerScopeUser, OwnerUserID: userID, CreatedAt: now,
	}
	st.workspaces[wsShared] = domain.Registration{
		ID: wsShared, TenantID: tenantID, Name: "shared", Lifecycle: domain.Registered,
		OwnerScope: domain.OwnerScopeTenant, CreatedAt: now,
	}
	st.credentials[existingStaticID] = domain.WorkspaceCredential{
		ID: existingStaticID, TenantID: tenantID, WorkspaceID: wsPrivate,
		TokenPrefix: "mc_wk_live_old", Environment: iampub.EnvLive, CreatedBy: userID, CreatedAt: now,
	}
	st.hasDigest[existingStaticID] = true

	verifier := &fakeNativeSessionVerifier{
		sessions: map[iampub.SessionID]spi.NativeSessionState{
			sessionID: {
				Found: true, SessionID: sessionID, UserID: iampub.UserIDFromUUID(userID),
				Active: true, ExpiresAt: now.Add(time.Hour),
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

	// Reject mc_wk_* machine credentials, tenant API keys, and legacy PATs without a bound session.
	legacyPAT := authctxtest.Machine(userID, tenantID, authctx.CredentialPAT, public.PermUse)
	legacyPAT.CredentialID = iampub.NewPersonalAccessTokenID().String()
	keyID := iampub.NewTenantAPIKeyID()
	tenantKey := authctxtest.Machine(keyID.UUID(), tenantID, authctx.CredentialTenantAPIKey, public.PermUse)
	tenantKey.CredentialID, tenantKey.CredentialIssuerID = keyID.String(), userID
	for name, ac := range map[string]authctx.AuthContext{
		"machine mc_wk":     authctxtest.Machine(existingStaticID.UUID(), tenantID, authctx.CredentialMachine, public.PermConnect),
		"machine with use":  authctxtest.Machine(existingStaticID.UUID(), tenantID, authctx.CredentialMachine, public.PermUse),
		"tenant api key":    tenantKey,
		"legacy pat":        legacyPAT,
		"wrong tenant":      authctxtest.Customer(userID, uuid.NewV7(), public.PermUse),
		"missing workspace": authctxtest.Customer(userID, tenantID),
	} {
		t.Run("reject_"+name, func(t *testing.T) {
			_, err := svc.BindNativeSession(authctx.WithContext(t.Context(), ac), credential.BindNativeSessionInput{
				TenantID: tenantID, WorkspaceID: wsPrivate, ExpectedCredentialID: existingStaticID, NativeSessionID: sessionID,
			})
			_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
		})
	}

	// Target drift: empty expected_credential_id rejected when an active credential already exists.
	ownerCtx := authctxtest.WithCustomer(t.Context(), userID, tenantID, public.PermUse)
	_, err := svc.BindNativeSession(ownerCtx, credential.BindNativeSessionInput{
		TenantID: tenantID, WorkspaceID: wsPrivate, NativeSessionID: sessionID,
	})
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)

	// Target drift: mismatched expected_credential_id rejected without revoking existingStaticID.
	_, err = svc.BindNativeSession(ownerCtx, credential.BindNativeSessionInput{
		TenantID: tenantID, WorkspaceID: wsPrivate, ExpectedCredentialID: domain.NewCredentialID(), NativeSessionID: sessionID,
	})
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	if st.credentials[existingStaticID].RevokedAt != nil || len(conns.closed) != 0 {
		t.Fatal("target drift failure mutated or closed existing credential")
	}

	// Target drift: non-empty expected_credential_id rejected when workspace currently has no active credential.
	managerCtx := authctxtest.WithCustomer(t.Context(), userID, tenantID, public.PermUse, public.PermManage)
	members.perms[public.PermManage] = true
	_, err = svc.BindNativeSession(managerCtx, credential.BindNativeSessionInput{
		TenantID: tenantID, WorkspaceID: wsShared, ExpectedCredentialID: domain.NewCredentialID(), NativeSessionID: sessionID,
	})
	_ = apperrtest.RequireCode(t, err, public.CodeConflict)

	// Shared tenant workspace requires workspace:manage.
	members.perms[public.PermManage] = false
	_, err = svc.BindNativeSession(ownerCtx, credential.BindNativeSessionInput{
		TenantID: tenantID, WorkspaceID: wsShared, NativeSessionID: sessionID,
	})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)

	// Another user cannot bind a private workspace or someone else's native session.
	otherCtx := authctxtest.WithCustomer(t.Context(), otherUserID, tenantID, public.PermUse, public.PermManage)
	_, err = svc.BindNativeSession(otherCtx, credential.BindNativeSessionInput{
		TenantID: tenantID, WorkspaceID: wsPrivate, ExpectedCredentialID: existingStaticID, NativeSessionID: sessionID,
	})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)

	// Exact CAS replacement succeeds via short-lived native API ticket (session-bound) with NULL token_sha256,
	// revokes prior static credential in tx, and notifies post-commit.
	apiTicket := authctxtest.Machine(userID, tenantID, authctx.CredentialPAT, public.PermUse)
	apiTicket.SessionID = sessionID.String()
	apiTicket.CredentialID = uuid.NewV7().String()
	bound, err := svc.BindNativeSession(authctx.WithContext(t.Context(), apiTicket), credential.BindNativeSessionInput{
		TenantID: tenantID, WorkspaceID: wsPrivate, ExpectedCredentialID: existingStaticID, NativeSessionID: sessionID,
	})
	if err != nil {
		t.Fatalf("BindNativeSession failed: %v", err)
	}
	if bound.ID.IsZero() || bound.ID == existingStaticID || bound.WorkspaceID != wsPrivate {
		t.Fatalf("unexpected bound credential: %+v", bound)
	}
	if !bound.IsNativeBinding() || *bound.NativeSessionID != sessionID.UUID() {
		t.Fatalf("expected non-nil native_session_id=%s, got %+v", sessionID.UUID(), bound.NativeSessionID)
	}
	if st.hasDigest[bound.ID] {
		t.Fatal("native binding credential must keep token_sha256 NULL")
	}
	if st.credentials[existingStaticID].RevokedAt == nil {
		t.Fatal("replaced static credential was not revoked in tx")
	}
	if !slices.Equal(conns.closed, []domain.CredentialID{existingStaticID}) ||
		!slices.Equal(revPub.published, []domain.CredentialID{existingStaticID}) {
		t.Fatalf("post-commit revocation notices = (closed=%v, published=%v), want [%s]", conns.closed, revPub.published, existingStaticID)
	}
	if verifier.boundTenant[sessionID].UUID() != tenantID {
		t.Fatalf("link_tenant_id = %s, want %s", verifier.boundTenant[sessionID], tenantID)
	}
	if len(evPub.Events) != 1 || evPub.Events[0].Type != public.EventAccessRevokedV1 {
		t.Fatalf("expected 1 access revoked event for replacement, got %+v", evPub.Events)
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
		ID: credA, TenantID: tenantID, WorkspaceID: wsDeviceA, TokenPrefix: "native_session",
		Environment: iampub.EnvLive, CreatedBy: userID, CreatedAt: now, NativeSessionID: &sidA,
	}
	st.credentials[credB] = domain.WorkspaceCredential{
		ID: credB, TenantID: tenantID, WorkspaceID: wsDeviceB, TokenPrefix: "native_session",
		Environment: iampub.EnvLive, CreatedBy: userID, CreatedAt: now, NativeSessionID: &sidB,
	}
	st.credentials[credStatic] = domain.WorkspaceCredential{
		ID: credStatic, TenantID: tenantID, WorkspaceID: wsStatic, TokenPrefix: "mc_wk_live_keep",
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
