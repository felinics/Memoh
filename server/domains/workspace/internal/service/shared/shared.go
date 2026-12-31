// Package shared holds the service plumbing common to workspace features.
package shared

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"
	"uuid"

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
	LockRegistration(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id public.WorkspaceID) (domain.Registration, error)
	GetWorkspace(ctx context.Context, r db.Reader, tenantID uuid.UUID, id public.WorkspaceID) (domain.Registration, error)
	ListActiveSources(ctx context.Context, r db.Reader, tenantID uuid.UUID, ids []uuid.UUID) (map[public.WorkspaceID]store.RouteSource, error)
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

// LockCredential resolves the registration before locking it. Only the binding
// re-read under the subsequent share lock can authorize the connection.
func (b *Base) LockCredential(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id domain.CredentialID) (public.WorkspaceID, error) {
	return b.lockCredential(ctx, tx, tenantID, id, false)
}

// LockCredentialForExit share-locks an active native binding for reporting the
// final exit of an already-started execution, allowing paused (disabled)
// workspaces while still rejecting deleted, revoked, or unauthorized bindings.
func (b *Base) LockCredentialForExit(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id domain.CredentialID) (public.WorkspaceID, error) {
	return b.lockCredential(ctx, tx, tenantID, id, true)
}

// LockSource locks the target registration before the binding, then checks IAM
// read-only on the same transaction before the caller takes any runtime lock.
func (b *Base) LockSource(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID, credential domain.CredentialID) error {
	if credential.IsZero() {
		return public.ErrWorkspaceOffline
	}
	cs, err := b.credentialLockStore()
	if err != nil {
		return err
	}
	return b.lockBinding(ctx, tx, cs, tenant, id, credential, false)
}

// CredentialRevoked checks the exact connection's binding and current authority.
// An unavailable dependency is not evidence of revocation.
func (b *Base) CredentialRevoked(ctx context.Context, r db.Reader, tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID) (bool, error) {
	cs, err := b.credentialLockStore()
	if err != nil {
		return false, err
	}
	cred, err := cs.GetCredential(ctx, r, tenant, id)
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeNotFound {
			// The connection no longer has a native binding. This also covers
			// historical rows excluded by the native-only lookup.
			return true, nil
		}
		return false, err
	}
	if cred.WorkspaceID != workspace {
		return true, nil
	}
	if cred.RevokedAt != nil || !cred.IsNativeBinding() {
		return true, nil
	}
	ws, err := cs.GetWorkspace(ctx, r, tenant, workspace)
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeNotFound {
			return true, nil
		}
		return false, err
	}
	active, err := b.VerifyBindingForConnectedExitTx(ctx, r, tenant, cred, ws)
	return !active && err == nil, err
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
	if b.Tx == nil || (b.Store == nil && b.CredStore == nil) {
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

func (b *Base) credentialLockStore() (CredentialLockStore, error) {
	if b != nil && b.CredStore != nil {
		return b.CredStore, nil
	}
	if b != nil && b.Store != nil {
		return b.Store, nil
	}
	return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace persistence is not configured")
}

func (b *Base) lockCredential(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id domain.CredentialID, allowDisabled bool) (public.WorkspaceID, error) {
	cs, err := b.credentialLockStore()
	if err != nil {
		return public.WorkspaceID{}, err
	}
	cred, err := cs.GetCredential(ctx, tx, tenantID, id)
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeNotFound {
			return public.WorkspaceID{}, public.ErrCredentialRevoked()
		}
		return public.WorkspaceID{}, err
	}
	if err = b.lockBinding(ctx, tx, cs, tenantID, cred.WorkspaceID, id, allowDisabled); err != nil {
		return public.WorkspaceID{}, err
	}
	return cred.WorkspaceID, nil
}
