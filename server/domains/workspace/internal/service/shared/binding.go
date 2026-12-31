package shared

import (
	"context"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type bindingAuth struct {
	tenant uuid.UUID
	now    time.Time
	states map[iampub.SessionID]spi.NativeSessionState
}

// VerifyBindingAuthorizationTx checks a binding and its registration against
// current IAM authority without acquiring IAM locks or opening a transaction.
func (b *Base) VerifyBindingAuthorizationTx(ctx context.Context, r db.Reader, tenantID uuid.UUID, cred domain.WorkspaceCredential, ws domain.Registration) (bool, error) {
	return b.verifyBindingAuthorizationTx(ctx, r, tenantID, cred, ws, false)
}

// VerifyBindingForConnectedExitTx allows an already-connected daemon on a
// disabled (paused, non-deleted) registration to keep its binding unrevoked
// and report final exit events for in-flight executions.
func (b *Base) VerifyBindingForConnectedExitTx(ctx context.Context, r db.Reader, tenantID uuid.UUID, cred domain.WorkspaceCredential, ws domain.Registration) (bool, error) {
	return b.verifyBindingAuthorizationTx(ctx, r, tenantID, cred, ws, true)
}

func (b *Base) verifyBindingAuthorizationTx(ctx context.Context, r db.Reader, tenantID uuid.UUID, cred domain.WorkspaceCredential, ws domain.Registration, allowDisabled bool) (bool, error) {
	lifecycleOK := ws.Lifecycle == domain.Registered || (allowDisabled && ws.Lifecycle == domain.Disabled)
	if tenantID == uuid.Nil() || cred.TenantID != tenantID || ws.TenantID != tenantID ||
		ws.ID.IsZero() || cred.WorkspaceID != ws.ID || !lifecycleOK ||
		cred.ID.IsZero() || cred.RevokedAt != nil || !cred.IsNativeBinding() {
		return false, nil
	}
	return b.VerifyNativeSessionActiveTx(ctx, r, tenantID, cred.CreatedBy, *cred.NativeSessionID, ws.OwnerScope, ws.OwnerUserID)
}

// VerifyNativeSessionActiveTx verifies one parent with the same read-only IAM
// projection and permission checks as a page of route candidates.
func (b *Base) VerifyNativeSessionActiveTx(ctx context.Context, r db.Reader, tenantID, creator, parent uuid.UUID, scope domain.OwnerScope, owner uuid.UUID) (bool, error) {
	if tenantID == uuid.Nil() || parent == uuid.Nil() || creator == uuid.Nil() {
		return false, nil
	}
	session := iampub.SessionIDFromUUID(parent)
	auth, err := b.bindingSnapshots(ctx, r, tenantID, []iampub.SessionID{session})
	if err != nil {
		return false, err
	}
	return auth.allows(session, creator, scope, owner), nil
}

// ActiveVerifiedRoutes filters a page of registered, unrevoked route sources
// with one IAM read on the same reader. A missing snapshot denies only its route.
func (b *Base) ActiveVerifiedRoutes(ctx context.Context, r db.Reader, tenantID uuid.UUID, ids []uuid.UUID) (map[public.WorkspaceID]store.RouteSource, error) {
	if len(ids) == 0 || tenantID == uuid.Nil() {
		return map[public.WorkspaceID]store.RouteSource{}, nil
	}
	cs, err := b.credentialLockStore()
	if err != nil {
		return nil, err
	}
	sources, err := cs.ListActiveSources(ctx, r, tenantID, ids)
	if err != nil {
		return nil, err
	}
	sessions := make([]iampub.SessionID, 0, len(sources))
	for id, source := range sources {
		if source.NativeSessionID == nil || *source.NativeSessionID == uuid.Nil() || source.CredentialID.IsZero() {
			delete(sources, id)
			continue
		}
		sessions = append(sessions, iampub.SessionIDFromUUID(*source.NativeSessionID))
	}
	if len(sessions) == 0 {
		return sources, nil
	}
	auth, err := b.bindingSnapshots(ctx, r, tenantID, sessions)
	if err != nil {
		return nil, err
	}
	for id, source := range sources {
		var owner uuid.UUID
		if source.OwnerUserID != nil {
			owner = *source.OwnerUserID
		}
		if !auth.allows(iampub.SessionIDFromUUID(*source.NativeSessionID), source.CreatedBy, source.OwnerScope, owner) {
			delete(sources, id)
		}
	}
	return sources, nil
}

func (b *Base) lockBinding(ctx context.Context, tx db.Tx, cs CredentialLockStore, tenant uuid.UUID, id public.WorkspaceID, credential domain.CredentialID, allowDisabled bool) error {
	ws, err := cs.LockRegistration(ctx, tx, tenant, id)
	if err != nil {
		return err
	}
	locked, err := cs.LockCredentialDetail(ctx, tx, tenant, credential)
	if err != nil {
		return err
	}
	if locked.WorkspaceID != id {
		return apperr.New(apperr.KindPermissionDenied, public.CodeWorkspaceMismatch, "credential is not bound to this Workspace")
	}
	cred := domain.WorkspaceCredential{
		ID: credential, TenantID: tenant, WorkspaceID: locked.WorkspaceID,
		CreatedBy: locked.CreatedBy, NativeSessionID: locked.NativeSessionID,
	}
	active, err := b.verifyBindingAuthorizationTx(ctx, tx, tenant, cred, ws, allowDisabled)
	if err != nil {
		return err
	}
	if !active {
		return public.ErrCredentialRevoked()
	}
	return nil
}

func (b *Base) bindingSnapshots(ctx context.Context, r db.Reader, tenant uuid.UUID, ids []iampub.SessionID) (bindingAuth, error) {
	verifier := b.NativeSessionVerifier()
	if verifier == nil {
		return bindingAuth{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "native session verifier is not configured")
	}
	now := b.Now()
	states, err := verifier.ListNativeSessionAuthSnapshots(ctx, r, iampub.TenantIDFromUUID(tenant), ids, now)
	if err != nil {
		return bindingAuth{}, err
	}
	return bindingAuth{tenant: tenant, now: now, states: states}, nil
}

func (a bindingAuth) allows(session iampub.SessionID, creator uuid.UUID, scope domain.OwnerScope, owner uuid.UUID) bool {
	state := a.states[session]
	if !state.Found || !state.Active || !state.CanUse || !a.now.Before(state.ExpiresAt) ||
		state.SessionID != session || creator == uuid.Nil() || state.UserID.UUID() != creator ||
		state.LinkTenantID.UUID() != a.tenant {
		return false
	}
	switch scope {
	case domain.OwnerScopeUser:
		return owner == creator
	case domain.OwnerScopeTenant:
		return owner == uuid.Nil() && state.CanManage
	default:
		return false
	}
}
