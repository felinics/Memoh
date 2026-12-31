// Package shared holds the service plumbing common to workspace features.
package shared

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

// CredentialLockStore locks and reads credentials within a tenant transaction.
type CredentialLockStore interface {
	LockCredentialDetail(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id domain.CredentialID) (store.LockedCredential, error)
	GetCredential(ctx context.Context, r db.Reader, tenantID uuid.UUID, id domain.CredentialID) (domain.WorkspaceCredential, error)
}

type nativeVerifierBox struct {
	verifier spi.NativeSessionVerifier
}

// Deps carries the collaborators every workspace feature needs.
type Deps struct {
	Events   events.Publisher
	Members  spi.MemberReader
	TenantTx db.TenantTransactor
	Store    *store.Store
	// CredStore optionally overrides credential lock/read queries for unit tests.
	CredStore      CredentialLockStore
	NativeSessions spi.NativeSessionVerifier
	Logger         *slog.Logger
	Now            func() time.Time
}

// Base provides transactions and shared collaborators.
type Base struct {
	Events         events.Publisher
	Members        spi.MemberReader
	Tx             db.TenantTransactor
	Store          *store.Store
	CredStore      CredentialLockStore
	Logger         *slog.Logger
	Now            func() time.Time
	nativeVerifier *atomic.Pointer[nativeVerifierBox]
}

// New returns a Base with discard logging and UTC time defaults.
func New(deps Deps) *Base {
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	now := deps.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	credStore := deps.CredStore
	if credStore == nil && deps.Store != nil {
		credStore = deps.Store
	}
	b := &Base{
		Events:         deps.Events,
		Members:        deps.Members,
		Tx:             deps.TenantTx,
		Store:          deps.Store,
		CredStore:      credStore,
		Logger:         logger,
		Now:            now,
		nativeVerifier: &atomic.Pointer[nativeVerifierBox]{},
	}
	if deps.NativeSessions != nil {
		b.SetNativeSessionVerifier(deps.NativeSessions)
	}
	return b
}

// SetNativeSessionVerifier installs or clears the parent IAM native session verifier.
func (b *Base) SetNativeSessionVerifier(v spi.NativeSessionVerifier) {
	if b == nil {
		return
	}
	if b.nativeVerifier == nil {
		b.nativeVerifier = &atomic.Pointer[nativeVerifierBox]{}
	}
	if v == nil {
		b.nativeVerifier.Store(nil)
		return
	}
	b.nativeVerifier.Store(&nativeVerifierBox{verifier: v})
}

// NativeSessionVerifier returns the currently configured parent IAM native session verifier, or nil.
func (b *Base) NativeSessionVerifier() spi.NativeSessionVerifier {
	if b == nil || b.nativeVerifier == nil {
		return nil
	}
	box := b.nativeVerifier.Load()
	if box == nil {
		return nil
	}
	return box.verifier
}

// LockCredential share-locks an active credential and, when it is bound to a parent IAM native
// session, revalidates that parent session read-only on tx without taking any IAM write lock.
func (b *Base) LockCredential(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id domain.CredentialID) (public.WorkspaceID, error) {
	cs := b.credentialLockStore()
	if cs == nil {
		return public.WorkspaceID{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace persistence is not configured")
	}
	locked, err := cs.LockCredentialDetail(ctx, tx, tenantID, id)
	if err != nil {
		return public.WorkspaceID{}, err
	}
	if locked.NativeSessionID != nil {
		active, verifyErr := b.VerifyNativeSessionActiveTx(ctx, tx, tenantID, locked.CreatedBy, *locked.NativeSessionID)
		if verifyErr != nil {
			return public.WorkspaceID{}, verifyErr
		}
		if !active {
			return public.WorkspaceID{}, public.ErrCredentialRevoked()
		}
	}
	return locked.WorkspaceID, nil
}

// LockSource verifies an active credential for the target workspace (including read-only parent
// native session liveness when bound) before locking the runtime.
func (b *Base) LockSource(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID, credential domain.CredentialID) error {
	if credential.IsZero() {
		return public.ErrWorkspaceOffline
	}
	bound, err := b.LockCredential(ctx, tx, tenant, credential)
	if err != nil {
		return err
	}
	if bound != id {
		return apperr.New(apperr.KindPermissionDenied, public.CodeWorkspaceMismatch, "credential is not bound to this Workspace")
	}
	return nil
}

// CredentialRevoked reports whether id is explicitly revoked for workspace, or (for native-session
// bindings) whether its parent IAM native session is no longer active and bound to tenant.
func (b *Base) CredentialRevoked(ctx context.Context, r db.Reader, tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID) (bool, error) {
	cs := b.credentialLockStore()
	if cs == nil {
		return false, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace persistence is not configured")
	}
	cred, err := cs.GetCredential(ctx, r, tenant, id)
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeNotFound {
			return false, nil
		}
		return false, err
	}
	if cred.WorkspaceID != workspace {
		return false, nil
	}
	if cred.RevokedAt != nil {
		return true, nil
	}
	if cred.IsNativeBinding() {
		active, verifyErr := b.VerifyNativeSessionActiveTx(ctx, r, tenant, cred.CreatedBy, *cred.NativeSessionID)
		if verifyErr != nil {
			return false, verifyErr
		}
		return !active, nil
	}
	return false, nil
}

// VerifyNativeSessionActiveTx checks read-only parent IAM native session liveness and tenant/user
// ownership on r without opening a nested transaction or acquiring any IAM write lock.
func (b *Base) VerifyNativeSessionActiveTx(
	ctx context.Context,
	r db.GlobalReader,
	tenantID, expectedUserID, nativeSessionID uuid.UUID,
) (bool, error) {
	if tenantID == uuid.Nil() || nativeSessionID == uuid.Nil() {
		return false, nil
	}
	verifier := b.NativeSessionVerifier()
	if verifier == nil {
		return false, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "native session verifier is not configured")
	}
	now := b.Now()
	state, err := verifier.GetNativeSessionTx(ctx, r, iampub.SessionIDFromUUID(nativeSessionID), now)
	if err != nil {
		return false, err
	}
	return nativeSessionMatches(state, tenantID, expectedUserID, nativeSessionID, now), nil
}

func nativeSessionMatches(state spi.NativeSessionState, tenantID, expectedUserID, nativeSessionID uuid.UUID, now time.Time) bool {
	if !state.Found || !state.Active {
		return false
	}
	if state.SessionID.UUID() != nativeSessionID {
		return false
	}
	if state.UserID.UUID() == uuid.Nil() || (expectedUserID != uuid.Nil() && state.UserID.UUID() != expectedUserID) {
		return false
	}
	if state.LinkTenantID.UUID() != tenantID {
		return false
	}
	if !state.ExpiresAt.IsZero() && !now.Before(state.ExpiresAt) {
		return false
	}
	return true
}

// PublishResultEvent publishes a process result wakeup with a caller-supplied
// stable event ID so retries deduplicate cleanly through the event inbox.
func PublishResultEvent(
	ctx context.Context,
	tx db.Tx,
	publisher events.Publisher,
	eventID uuid.UUID,
	tenantID uuid.UUID,
	workspaceID public.WorkspaceID,
	executionID domain.ExecutionID,
	recordedAt time.Time,
) error {
	if publisher == nil || eventID == uuid.Nil() || tenantID == uuid.Nil() || workspaceID.IsZero() || executionID.IsZero() {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "cannot notify a missing process result")
	}
	return publisher.PublishTx(ctx, tx, events.Envelope{
		ID: eventID, Source: public.EventSource, Type: public.EventProcessResultAvailableV1, Subject: workspaceID.String(),
		Scope: events.ScopeTenant, TenantID: tenantID, Time: recordedAt,
		Data: public.ProcessResultAvailableV1{
			TenantID: tenantID, WorkspaceID: workspaceID.UUID(),
			ExecutionID: executionID.String(),
		},
	})
}

// WriteTx runs fn inside one tenant write transaction.
func (b *Base) WriteTx(ctx context.Context, tenantID uuid.UUID, fn func(context.Context, db.Tx) error) error {
	if b.Tx == nil || (b.Store == nil && b.CredStore == nil) {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace persistence is not configured")
	}
	return b.Tx.WithinTenantTx(ctx, tenantID, nil, fn)
}

// ReadTx runs fn inside one tenant read transaction.
func (b *Base) ReadTx(ctx context.Context, tenantID uuid.UUID, fn func(context.Context, db.Reader) error) error {
	if b.Tx == nil || (b.Store == nil && b.CredStore == nil) {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace persistence is not configured")
	}
	return b.Tx.WithinTenantRead(ctx, tenantID, fn)
}

// AccessTx reads membership and registration in one snapshot.
func (b *Base) AccessTx(ctx context.Context, tenant uuid.UUID, fn func(context.Context, db.Tx) error) error {
	if b.Tx == nil || b.Store == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace persistence is not configured")
	}
	return b.Tx.WithinTenantTx(ctx, tenant, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, fn)
}

// MemberTx locks the tenant and checks the caller before any workspace writes.
// Read committed lets each check see revocations committed during a lock wait.
func (b *Base) MemberTx(ctx context.Context, tenant uuid.UUID, caller domain.Caller, fn func(context.Context, db.Tx) error) error {
	return b.MemberPermissionTx(ctx, tenant, caller, public.PermUse, fn)
}

// MemberPermissionTx locks the tenant and verifies the caller's live grant for required before writes.
func (b *Base) MemberPermissionTx(ctx context.Context, tenant uuid.UUID, caller domain.Caller, required authctx.Permission, fn func(context.Context, db.Tx) error) error {
	if b.Tx == nil || b.Store == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace persistence is not configured")
	}
	return b.Tx.WithinTenantTx(ctx, tenant, &db.TxOptions{IsoLevel: db.IsoReadCommitted}, func(c context.Context, tx db.Tx) error {
		if err := b.lockMember(c, tx, tenant, caller); err != nil {
			return err
		}
		if required != public.PermUse {
			if err := b.CheckMemberPermission(c, tx, tenant, caller, required); err != nil {
				return err
			}
		}
		return fn(c, tx)
	})
}

func (b *Base) credentialLockStore() CredentialLockStore {
	if b == nil {
		return nil
	}
	if b.CredStore != nil {
		return b.CredStore
	}
	if b.Store != nil {
		return b.Store
	}
	return nil
}
