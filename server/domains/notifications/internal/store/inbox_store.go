package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/notifications/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// InsertInboxItem persists a personal inbox item (with optional template metadata) in public.notif_inbox_items,
// returning (existing, true, nil) idempotently when dedupKey collides.
func (s *Store) InsertInboxItem(ctx context.Context, exec db.GlobalExec, stored ports.StoredInboxItem, dedupKey string) (ports.StoredInboxItem, bool, error) {
	dbtx := raw.UnwrapGlobalExec(exec)
	item := stored.Item
	dedupPtr := optionalNonEmptyString(dedupKey)
	row, err := s.q.InsertInboxItem(ctx, dbtx, sqlcgen.InsertInboxItemParams{
		CreatedAt:       item.CreatedAt,
		ID:              item.ID.UUID(),
		RecipientUserID: item.RecipientUserID,
		ScopeTenantID:   item.ScopeTenantID,
		Category:        string(item.Category),
		Severity:        string(item.Severity),
		Locale:          item.Locale,
		Title:           item.Title,
		Body:            item.Body,
		TemplateID:      optionalNonEmptyString(stored.TemplateID),
		TemplateParams:  optionalNonEmptyBytes(stored.TemplateParams),
		ActionPath:      optionalNonEmptyString(item.ActionPath),
		ReadAt:          item.ReadAt,
		DedupKey:        dedupPtr,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) && dedupPtr != nil {
			existing, getErr := s.q.GetInboxItemByDedupKey(ctx, dbtx, sqlcgen.GetInboxItemByDedupKeyParams{
				RecipientUserID: item.RecipientUserID,
				DedupKey:        dedupPtr,
			})
			if getErr != nil {
				return ports.StoredInboxItem{}, false, apperr.Wrap(getErr, apperr.KindInternal, public.CodeStoreFailed, "failed to resolve deduplicated inbox item")
			}
			return toStoredInboxItem(existing), true, nil
		}
		return ports.StoredInboxItem{}, false, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to create inbox item")
	}
	return toStoredInboxItem(row), false, nil
}

// CountUnreadInboxItems returns the unread badge count for recipientUserID.
func (s *Store) CountUnreadInboxItems(ctx context.Context, r db.GlobalReader, recipientUserID uuid.UUID, scopeTenantID *uuid.UUID) (int64, error) {
	dbtx := raw.UnwrapGlobalReader(r)
	n, err := s.q.CountUnreadInboxItems(ctx, dbtx, sqlcgen.CountUnreadInboxItemsParams{
		RecipientUserID: recipientUserID,
		ScopeTenantID:   scopeTenantID,
	})
	if err != nil {
		return 0, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to count unread inbox items")
	}
	return n, nil
}

// ListInboxItems lists filtered, keyset-paginated personal inbox items ordered (created_at DESC, id DESC),
// or reversed (created_at ASC, id ASC) when seeking backward.
func (s *Store) ListInboxItems(ctx context.Context, r db.GlobalReader, query ports.InboxListQuery) ([]ports.StoredInboxItem, error) {
	dbtx := raw.UnwrapGlobalReader(r)
	cats := nonNilStrings(query.Categories)
	sevs := nonNilStrings(query.Severities)
	var (
		rows []sqlcgen.NotifInboxItem
		err  error
	)
	switch {
	case query.CursorTS == nil || query.CursorID == nil:
		rows, err = s.q.ListInboxItemsFirst(ctx, dbtx, sqlcgen.ListInboxItemsFirstParams{
			RecipientUserID: query.RecipientUserID,
			ReadState:       string(query.ReadState),
			ScopeTenantID:   query.ScopeTenantID,
			Categories:      cats,
			Severities:      sevs,
			PageLimit:       query.PageLimit,
		})
	case query.Backward:
		rows, err = s.q.ListInboxItemsAscSeek(ctx, dbtx, sqlcgen.ListInboxItemsAscSeekParams{
			RecipientUserID: query.RecipientUserID,
			ReadState:       string(query.ReadState),
			ScopeTenantID:   query.ScopeTenantID,
			Categories:      cats,
			Severities:      sevs,
			CursorTs:        *query.CursorTS,
			CursorID:        *query.CursorID,
			PageLimit:       query.PageLimit,
		})
	default:
		rows, err = s.q.ListInboxItemsDescSeek(ctx, dbtx, sqlcgen.ListInboxItemsDescSeekParams{
			RecipientUserID: query.RecipientUserID,
			ReadState:       string(query.ReadState),
			ScopeTenantID:   query.ScopeTenantID,
			Categories:      cats,
			Severities:      sevs,
			CursorTs:        *query.CursorTS,
			CursorID:        *query.CursorID,
			PageLimit:       query.PageLimit,
		})
	}
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to list inbox items")
	}
	out := make([]ports.StoredInboxItem, 0, len(rows))
	for _, row := range rows {
		out = append(out, toStoredInboxItem(row))
	}
	return out, nil
}

// MarkInboxItemRead marks a single personal inbox item as read for recipientUserID.
func (s *Store) MarkInboxItemRead(ctx context.Context, exec db.GlobalExec, recipientUserID uuid.UUID, itemID public.InboxItemID, readAt time.Time) (ports.StoredInboxItem, error) {
	dbtx := raw.UnwrapGlobalExec(exec)
	row, err := s.q.MarkInboxItemRead(ctx, dbtx, sqlcgen.MarkInboxItemReadParams{
		RecipientUserID: recipientUserID,
		ID:              itemID.UUID(),
		ReadAt:          &readAt,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ports.StoredInboxItem{}, apperr.Wrap(err, apperr.KindNotFound, public.CodeInboxItemNotFound, "inbox item not found")
		}
		return ports.StoredInboxItem{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to mark inbox item read")
	}
	return toStoredInboxItem(row), nil
}

// MarkAllInboxRead marks all unread inbox items for recipientUserID as read.
func (s *Store) MarkAllInboxRead(ctx context.Context, exec db.GlobalExec, recipientUserID uuid.UUID, scopeTenantID *uuid.UUID, readAt time.Time) (int64, error) {
	dbtx := raw.UnwrapGlobalExec(exec)
	n, err := s.q.MarkAllInboxRead(ctx, dbtx, sqlcgen.MarkAllInboxReadParams{
		ReadAt:          &readAt,
		RecipientUserID: recipientUserID,
		ScopeTenantID:   scopeTenantID,
	})
	if err != nil {
		return 0, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to mark all inbox items read")
	}
	return n, nil
}

// DeleteInboxItem deletes a single personal inbox item for recipientUserID, returning false when 0 rows matched.
func (s *Store) DeleteInboxItem(ctx context.Context, exec db.GlobalExec, recipientUserID uuid.UUID, itemID public.InboxItemID) (bool, error) {
	dbtx := raw.UnwrapGlobalExec(exec)
	n, err := s.q.DeleteInboxItem(ctx, dbtx, sqlcgen.DeleteInboxItemParams{
		RecipientUserID: recipientUserID,
		ID:              itemID.UUID(),
	})
	if err != nil {
		return false, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to delete inbox item")
	}
	return n > 0, nil
}

// ListUserPreferencesForScopes loads all global (scope_tenant_id IS NULL) and optional tenant-scoped 4NF preference rows for userID.
func (s *Store) ListUserPreferencesForScopes(ctx context.Context, r db.GlobalReader, userID uuid.UUID, scopeTenantID *uuid.UUID) ([]public.ChannelPreferenceEntry, error) {
	rows, err := s.q.ListUserPreferencesForScopes(ctx, raw.UnwrapGlobalReader(r), sqlcgen.ListUserPreferencesForScopesParams{
		UserID:        userID,
		ScopeTenantID: scopeTenantID,
	})
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to query notification preferences")
	}
	return toDomainPreferenceEntries(rows), nil
}

// ListScopePreferences loads persisted 4NF preference rows strictly matching (userID, scopeTenantID).
func (s *Store) ListScopePreferences(ctx context.Context, r db.GlobalReader, userID uuid.UUID, scopeTenantID *uuid.UUID) ([]public.ChannelPreferenceEntry, error) {
	rows, err := s.q.ListScopePreferences(ctx, raw.UnwrapGlobalReader(r), sqlcgen.ListScopePreferencesParams{
		UserID:        userID,
		ScopeTenantID: scopeTenantID,
	})
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to query scope notification preferences")
	}
	return toDomainPreferenceEntries(rows), nil
}

// GetEffectiveChannelPreference fetches the highest-precedence 4NF row (tenant override -> global fallback) for one channel.
func (s *Store) GetEffectiveChannelPreference(
	ctx context.Context,
	r db.GlobalReader,
	userID uuid.UUID,
	scopeTenantID *uuid.UUID,
	category public.Category,
	channel public.Channel,
) (public.ChannelPreferenceEntry, bool, error) {
	row, err := s.q.GetEffectiveChannelPreference(ctx, raw.UnwrapGlobalReader(r), sqlcgen.GetEffectiveChannelPreferenceParams{
		UserID:        userID,
		Category:      string(category),
		Channel:       string(channel),
		ScopeTenantID: scopeTenantID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return public.ChannelPreferenceEntry{}, false, nil
		}
		return public.ChannelPreferenceEntry{}, false, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to query effective channel preference")
	}
	return toDomainPreferenceEntry(row), true, nil
}

// UpsertChannelPreference atomically inserts or updates one 4NF (user_id, scope_tenant_id, category, channel) row.
func (s *Store) UpsertChannelPreference(ctx context.Context, exec db.GlobalExec, entry public.ChannelPreferenceEntry) (public.ChannelPreferenceEntry, error) {
	id := entry.ID
	if id == uuid.Nil() {
		id = uuid.NewV7()
	}
	row, err := s.q.UpsertChannelPreference(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.UpsertChannelPreferenceParams{
		ID:            id,
		UserID:        entry.UserID,
		ScopeTenantID: entry.ScopeTenantID,
		Category:      string(entry.Category),
		Channel:       string(entry.Channel),
		Enabled:       entry.Enabled,
		UpdatedAt:     entry.UpdatedAt,
	})
	if err != nil {
		return public.ChannelPreferenceEntry{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to update notification preference")
	}
	return toDomainPreferenceEntry(row), nil
}

// DeleteChannelPreference removes one 4NF override row for (userID, scopeTenantID, category, channel).
func (s *Store) DeleteChannelPreference(
	ctx context.Context,
	exec db.GlobalExec,
	userID uuid.UUID,
	scopeTenantID *uuid.UUID,
	category public.Category,
	channel public.Channel,
) (bool, error) {
	n, err := s.q.DeleteChannelPreference(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.DeleteChannelPreferenceParams{
		UserID:        userID,
		ScopeTenantID: scopeTenantID,
		Category:      string(category),
		Channel:       string(channel),
	})
	if err != nil {
		return false, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to reset channel notification preference")
	}
	return n > 0, nil
}

// DeleteCategoryScopePreferences removes all persisted channel overrides for (userID, scopeTenantID, category).
func (s *Store) DeleteCategoryScopePreferences(
	ctx context.Context,
	exec db.GlobalExec,
	userID uuid.UUID,
	scopeTenantID *uuid.UUID,
	category public.Category,
) (int64, error) {
	n, err := s.q.DeleteCategoryScopePreferences(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.DeleteCategoryScopePreferencesParams{
		UserID:        userID,
		ScopeTenantID: scopeTenantID,
		Category:      string(category),
	})
	if err != nil {
		return 0, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to reset category notification preferences")
	}
	return n, nil
}

// DeleteScopePreferences removes all persisted preference overrides for (userID, scopeTenantID).
func (s *Store) DeleteScopePreferences(ctx context.Context, exec db.GlobalExec, userID uuid.UUID, scopeTenantID *uuid.UUID) (int64, error) {
	n, err := s.q.DeleteScopePreferences(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.DeleteScopePreferencesParams{
		UserID:        userID,
		ScopeTenantID: scopeTenantID,
	})
	if err != nil {
		return 0, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to reset scope notification preferences")
	}
	return n, nil
}

func optionalNonEmptyString(raw string) *string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func optionalNonEmptyBytes(raw []byte) []byte {
	if len(raw) == 0 {
		return nil
	}
	return slices.Clone(raw)
}

func toStoredInboxItem(row sqlcgen.NotifInboxItem) ports.StoredInboxItem {
	var templateID string
	if row.TemplateID != nil {
		templateID = *row.TemplateID
	}
	return ports.StoredInboxItem{
		Item:           toDomainInboxItem(row),
		TemplateID:     templateID,
		TemplateParams: slices.Clone(row.TemplateParams),
	}
}

func toDomainInboxItem(row sqlcgen.NotifInboxItem) public.InboxItem {
	var actionPath string
	if row.ActionPath != nil {
		actionPath = *row.ActionPath
	}
	return public.InboxItem{
		ID:              public.InboxItemIDFromUUID(row.ID),
		RecipientUserID: row.RecipientUserID,
		ScopeTenantID:   row.ScopeTenantID,
		Category:        public.Category(row.Category),
		Severity:        public.Severity(row.Severity),
		Locale:          row.Locale,
		Title:           row.Title,
		Body:            row.Body,
		ActionPath:      actionPath,
		CreatedAt:       row.CreatedAt,
		ReadAt:          row.ReadAt,
	}
}

func toDomainPreferenceEntries(rows []sqlcgen.NotifPreference) []public.ChannelPreferenceEntry {
	out := make([]public.ChannelPreferenceEntry, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainPreferenceEntry(row))
	}
	return out
}

func toDomainPreferenceEntry(row sqlcgen.NotifPreference) public.ChannelPreferenceEntry {
	return public.ChannelPreferenceEntry{
		ID:            row.ID,
		UserID:        row.UserID,
		ScopeTenantID: row.ScopeTenantID,
		Category:      public.Category(row.Category),
		Channel:       public.Channel(row.Channel),
		Enabled:       row.Enabled,
		UpdatedAt:     row.UpdatedAt,
	}
}
