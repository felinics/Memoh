// Package store implements PostgreSQL persistence for OSS notif_inbox_items and 4NF notif_preferences tables
// using sqlc and kernel/db/raw.
package store

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/notifications/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// StoredInboxItem pairs a personal inbox item snapshot with optional template metadata
// used for read-time locale re-rendering. Both TemplateID and TemplateParams are empty for free-text items.
type StoredInboxItem struct {
	Item           public.InboxItem
	TemplateID     string
	TemplateParams []byte
}

// InboxListQuery holds validated filter and keyset cursor parameters for ListInboxItems.
type InboxListQuery struct {
	RecipientUserID uuid.UUID
	ReadState       public.ReadStateFilter
	ScopeTenantID   *uuid.UUID
	Categories      []string
	Severities      []string
	CursorTS        *time.Time
	CursorID        *uuid.UUID
	Backward        bool
	PageLimit       int32
}

// Store adapts sqlcgen.Queries to pure notifications domain models and safe apperr values.
type Store struct {
	q *sqlcgen.Queries
}

// New constructs a notifications Store.
func New() *Store {
	return &Store{q: sqlcgen.New()}
}

// EraseUserNotifications hard-deletes the customer's personal inbox items and 4NF notification preferences.
func (s *Store) EraseUserNotifications(ctx context.Context, tx db.GlobalTx, userID uuid.UUID) error {
	conn := raw.UnwrapGlobalTx(tx)
	if err := s.q.EraseUserInbox(ctx, conn, userID); err != nil {
		return apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to erase personal inbox")
	}
	if err := s.q.EraseUserPreferences(ctx, conn, userID); err != nil {
		return apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to erase notification preferences")
	}
	return nil
}

// PurgeAgedInboxItems deletes up to batchLimit personal inbox items strictly older than before.
func (s *Store) PurgeAgedInboxItems(ctx context.Context, tx db.GlobalTx, before time.Time, batchLimit int32) (int64, error) {
	if batchLimit <= 0 {
		return 0, nil
	}
	n, err := s.q.PurgeAgedInboxItems(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.PurgeAgedInboxItemsParams{
		Before:     before.UTC(),
		BatchLimit: batchLimit,
	})
	if err != nil {
		return 0, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to purge aged inbox items")
	}
	return n, nil
}

// DeleteTenantInboxItems deletes up to batchLimit personal inbox items scoped to tenantID.
func (s *Store) DeleteTenantInboxItems(ctx context.Context, tx db.GlobalTx, tenantID uuid.UUID, batchLimit int32) (int64, error) {
	if batchLimit <= 0 {
		return 0, nil
	}
	n, err := s.q.DeleteTenantInboxItems(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.DeleteTenantInboxItemsParams{
		ScopeTenantID: tenantID,
		BatchLimit:    batchLimit,
	})
	if err != nil {
		return 0, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to delete tenant inbox items")
	}
	return n, nil
}

// DeleteTenantPreferences deletes up to batchLimit 4NF preference rows scoped to tenantID.
func (s *Store) DeleteTenantPreferences(ctx context.Context, tx db.GlobalTx, tenantID uuid.UUID, batchLimit int32) (int64, error) {
	if batchLimit <= 0 {
		return 0, nil
	}
	n, err := s.q.DeleteTenantPreferences(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.DeleteTenantPreferencesParams{
		ScopeTenantID: tenantID,
		BatchLimit:    batchLimit,
	})
	if err != nil {
		return 0, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to delete tenant preferences")
	}
	return n, nil
}

func nonNilStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	return in
}
