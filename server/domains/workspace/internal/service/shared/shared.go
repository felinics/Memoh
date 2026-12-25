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
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/flags"
)

// FlagEnabled gates all workspace domain operations and defaults to disabled.
const FlagEnabled = "workspace.enabled"

// Deps carries the collaborators every workspace feature needs.
type Deps struct {
	Members  MemberReader
	TenantTx db.TenantTransactor
	Store    *store.Store
	Flags    flags.Evaluator
	Logger   *slog.Logger
	Now      func() time.Time
}

// Base provides transactions, the enabled check, and shared collaborators.
type Base struct {
	Members MemberReader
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
	return &Base{Members: deps.Members, Tx: deps.TenantTx, Store: deps.Store, Flags: deps.Flags, Logger: logger, Now: now}
}

// Enabled rejects the request when the workspace feature flag is off.
func (b *Base) Enabled(ctx context.Context, tenantID uuid.UUID) error {
	if b.Flags == nil || !b.Flags.IsReleaseEnabled(ctx, FlagEnabled, tenantID, false) {
		return apperr.New(apperr.KindPermissionDenied, public.CodeFeatureBlocked, "workspace is currently disabled")
	}
	return nil
}

// PublishResult sends only the immutable correlation data. An early exit can
// race the start reply, so the reference is assigned before dispatch.
func PublishResult(ctx context.Context, tx db.Tx, publisher events.Publisher, record domain.Terminal) error {
	if publisher == nil || record.Ref == "" || record.Result == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "cannot notify a missing process result")
	}
	return publisher.PublishTx(ctx, tx, events.Envelope{
		ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventProcessResultAvailableV1, Subject: record.WorkspaceID.String(),
		Scope: events.ScopeTenant, TenantID: record.TenantID, Time: record.Result.FinishedAt,
		Data: public.ProcessResultAvailableV1{TenantID: record.TenantID, WorkspaceID: record.WorkspaceID.UUID(), Ref: record.Ref},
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

// AccessTx keeps the live member, registration and override in one snapshot.
// Removing a member also deletes their limits. Mixing the old role with an
// absent limit could otherwise confer rights the member never had.
func (b *Base) AccessTx(ctx context.Context, tenant uuid.UUID, fn func(context.Context, db.Tx) error) error {
	if b.Tx == nil || b.Store == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace persistence is not configured")
	}
	return b.Tx.WithinTenantTx(ctx, tenant, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, fn)
}
