package ports

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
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

// InboxStore is the narrow persistence port required by service/inbox for personal inbox items and 4NF preferences.
type InboxStore interface {
	InsertInboxItem(ctx context.Context, exec db.GlobalExec, item StoredInboxItem, dedupKey string) (inserted StoredInboxItem, deduplicated bool, err error)
	CountUnreadInboxItems(ctx context.Context, r db.GlobalReader, recipientUserID uuid.UUID, scopeTenantID *uuid.UUID) (int64, error)
	ListInboxItems(ctx context.Context, r db.GlobalReader, query InboxListQuery) ([]StoredInboxItem, error)
	MarkInboxItemRead(ctx context.Context, exec db.GlobalExec, recipientUserID uuid.UUID, itemID public.InboxItemID, readAt time.Time) (StoredInboxItem, error)
	MarkAllInboxRead(ctx context.Context, exec db.GlobalExec, recipientUserID uuid.UUID, scopeTenantID *uuid.UUID, readAt time.Time) (int64, error)
	DeleteInboxItem(ctx context.Context, exec db.GlobalExec, recipientUserID uuid.UUID, itemID public.InboxItemID) (bool, error)

	ListUserPreferencesForScopes(ctx context.Context, r db.GlobalReader, userID uuid.UUID, scopeTenantID *uuid.UUID) ([]public.ChannelPreferenceEntry, error)
	ListScopePreferences(ctx context.Context, r db.GlobalReader, userID uuid.UUID, scopeTenantID *uuid.UUID) ([]public.ChannelPreferenceEntry, error)
	GetEffectiveChannelPreference(ctx context.Context, r db.GlobalReader, userID uuid.UUID, scopeTenantID *uuid.UUID, category public.Category, channel public.Channel) (public.ChannelPreferenceEntry, bool, error)
	UpsertChannelPreference(ctx context.Context, exec db.GlobalExec, entry public.ChannelPreferenceEntry) (public.ChannelPreferenceEntry, error)
	DeleteChannelPreference(ctx context.Context, exec db.GlobalExec, userID uuid.UUID, scopeTenantID *uuid.UUID, category public.Category, channel public.Channel) (bool, error)
	DeleteCategoryScopePreferences(ctx context.Context, exec db.GlobalExec, userID uuid.UUID, scopeTenantID *uuid.UUID, category public.Category) (int64, error)
	DeleteScopePreferences(ctx context.Context, exec db.GlobalExec, userID uuid.UUID, scopeTenantID *uuid.UUID) (int64, error)
}

// EventsStore is the narrow persistence port required by service/events for erasure, tenant cleanup, and inbox retention.
type EventsStore interface {
	EraseUserNotifications(ctx context.Context, tx db.GlobalTx, userID uuid.UUID) error
	DeleteTenantInboxItems(ctx context.Context, tx db.GlobalTx, tenantID uuid.UUID, batchLimit int32) (int64, error)
	DeleteTenantPreferences(ctx context.Context, tx db.GlobalTx, tenantID uuid.UUID, batchLimit int32) (int64, error)
	PurgeAgedInboxItems(ctx context.Context, tx db.GlobalTx, before time.Time, batchLimit int32) (int64, error)
}
