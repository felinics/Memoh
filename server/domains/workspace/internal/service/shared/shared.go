// Package shared holds the service plumbing common to workspace features.
package shared

import (
	"context"
	"log/slog"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/flags"
)

// FlagEnabled gates all workspace domain operations and defaults to disabled.
const FlagEnabled = "workspace.enabled"

// Deps carries the collaborators every workspace feature needs.
type Deps struct {
	Events   events.Publisher
	Members  spi.MemberReader
	TenantTx db.TenantTransactor
	Store    *store.Store
	Flags    flags.Evaluator
	Logger   *slog.Logger
	Now      func() time.Time
}

// Base provides transactions, the enabled check, and shared collaborators.
type Base struct {
	Events  events.Publisher
	Members spi.MemberReader
	Tx      db.TenantTransactor
	Store   *store.Store
	Flags   flags.Evaluator
	Logger  *slog.Logger
	Now     func() time.Time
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
	return &Base{Events: deps.Events, Members: deps.Members, Tx: deps.TenantTx, Store: deps.Store, Flags: deps.Flags, Logger: logger, Now: now}
}

// Enabled rejects the request when the workspace feature flag is off.
func (b *Base) Enabled(ctx context.Context, tenantID uuid.UUID) error {
	if b.Flags == nil || !b.Flags.IsReleaseEnabled(ctx, FlagEnabled, tenantID, false) {
		return apperr.New(apperr.KindPermissionDenied, public.CodeFeatureBlocked, "workspace is currently disabled")
	}
	return nil
}

// PublishResult gives each outcome change its own event ID. Loss and
// confirmation share lookup coordinates, not an inbox deduplication key.
func PublishResult(ctx context.Context, tx db.Tx, publisher events.Publisher, record domain.Execution) error {
	if record.Result == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "cannot notify a missing process result")
	}
	return PublishResultEvent(ctx, tx, publisher, uuid.NewV7(), record.TenantID, record.WorkspaceID, record.ID, record.Result.RecordedAt())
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
	if b.Tx == nil || b.Store == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace persistence is not configured")
	}
	return b.Tx.WithinTenantTx(ctx, tenantID, nil, fn)
}

// ReadTx runs fn inside one tenant read transaction.
func (b *Base) ReadTx(ctx context.Context, tenantID uuid.UUID, fn func(context.Context, db.Reader) error) error {
	if b.Tx == nil || b.Store == nil {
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
	if b.Tx == nil || b.Store == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace persistence is not configured")
	}
	return b.Tx.WithinTenantTx(ctx, tenant, &db.TxOptions{IsoLevel: db.IsoReadCommitted}, func(c context.Context, tx db.Tx) error {
		if err := b.lockMember(c, tx, tenant, caller); err != nil {
			return err
		}
		return fn(c, tx)
	})
}
