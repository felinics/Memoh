// Package notiftest supplies a thread-safe in-memory store and reusable peer fakes
// for OSS personal inbox and 4NF preference unit tests.
package notiftest

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/notifications/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

var (
	_ ports.InboxStore  = (*MemStore)(nil)
	_ ports.EventsStore = (*MemStore)(nil)
)

type prefCellKey struct {
	userID        uuid.UUID
	hasTenant     bool
	scopeTenantID uuid.UUID
	category      public.Category
	channel       public.Channel
}

// StoreSnapshot captures a deep copy of MemStore collections for simulated transaction rollback.
type StoreSnapshot struct {
	inboxItems   []ports.StoredInboxItem
	inboxByDedup map[string]ports.StoredInboxItem
	prefs        map[prefCellKey]public.ChannelPreferenceEntry
}

// MemStore implements OSS notifications persistence ports in memory with mutex synchronization.
type MemStore struct {
	mu            sync.Mutex
	inboxItems    []ports.StoredInboxItem
	inboxByDedup  map[string]ports.StoredInboxItem
	prefs         map[prefCellKey]public.ChannelPreferenceEntry
	erasedUserIDs []uuid.UUID
	writeErr      error
}

// NewMemStore initializes an empty thread-safe in-memory notifications store.
func NewMemStore() *MemStore {
	return &MemStore{
		inboxByDedup: make(map[string]ports.StoredInboxItem),
		prefs:        make(map[prefCellKey]public.ChannelPreferenceEntry),
	}
}

// Snapshot returns a deep copy of mutable store collections for rollback testing.
func (s *MemStore) Snapshot() StoreSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return StoreSnapshot{
		inboxItems:   cloneStoredInboxItems(s.inboxItems),
		inboxByDedup: cloneStoredInboxMap(s.inboxByDedup),
		prefs:        clonePrefMap(s.prefs),
	}
}

// Restore replaces mutable store collections from snap.
func (s *MemStore) Restore(snap StoreSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inboxItems = cloneStoredInboxItems(snap.inboxItems)
	s.inboxByDedup = cloneStoredInboxMap(snap.inboxByDedup)
	s.prefs = clonePrefMap(snap.prefs)
}

// NewRollbackTransactor returns a FakeGlobalTransactor that snapshots before each tx and restores on rollback.
func (s *MemStore) NewRollbackTransactor() *dbtest.FakeGlobalTransactor {
	var snap StoreSnapshot
	return &dbtest.FakeGlobalTransactor{
		OnBeforeGlobalTx: func(context.Context, *db.TxOptions) error {
			snap = s.Snapshot()
			return nil
		},
		OnGlobalRollback: func(context.Context, error) {
			s.Restore(snap)
		},
	}
}

// SetWriteErr injects an error returned by subsequent write mutations (nil clears it).
func (s *MemStore) SetWriteErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writeErr = err
}

// SeedInboxItems appends free-text personal inbox items into the store.
func (s *MemStore) SeedInboxItems(items ...public.InboxItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range items {
		s.inboxItems = append(s.inboxItems, ports.StoredInboxItem{Item: cloneInboxItem(it)})
	}
}

// SeedStoredInboxItems appends stored inbox items (including optional template metadata) into the store.
func (s *MemStore) SeedStoredInboxItems(items ...ports.StoredInboxItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range items {
		s.inboxItems = append(s.inboxItems, cloneStoredInboxItem(it))
	}
}

// SeedPreference inserts or replaces a 4NF channel preference row in the store.
func (s *MemStore) SeedPreference(entry public.ChannelPreferenceEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := clonePrefEntry(entry)
	s.prefs[makePrefKey(cp.UserID, cp.ScopeTenantID, cp.Category, cp.Channel)] = cp
}

// InboxItems returns a snapshot copy of all stored personal inbox item snapshots.
func (s *MemStore) InboxItems() []public.InboxItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]public.InboxItem, len(s.inboxItems))
	for i, it := range s.inboxItems {
		out[i] = cloneInboxItem(it.Item)
	}
	return out
}

// StoredInboxItems returns a snapshot copy of all stored personal inbox items including template metadata.
func (s *MemStore) StoredInboxItems() []ports.StoredInboxItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneStoredInboxItems(s.inboxItems)
}

// Preferences returns a deterministic slice of all stored 4NF preference entries.
func (s *MemStore) Preferences() []public.ChannelPreferenceEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]public.ChannelPreferenceEntry, 0, len(s.prefs))
	for _, entry := range s.prefs {
		out = append(out, clonePrefEntry(entry))
	}
	slices.SortFunc(out, comparePrefEntry)
	return out
}

// ErasedUserIDs returns a copy of user IDs passed to EraseUserNotifications.
func (s *MemStore) ErasedUserIDs() []uuid.UUID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.erasedUserIDs)
}

// --- ports.InboxStore (Inbox items) ---

func (s *MemStore) InsertInboxItem(
	_ context.Context,
	_ db.GlobalExec,
	stored ports.StoredInboxItem,
	dedupKey string,
) (ports.StoredInboxItem, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return ports.StoredInboxItem{}, false, s.writeErr
	}
	trimmedDedup := strings.TrimSpace(dedupKey)
	if trimmedDedup != "" {
		k := stored.Item.RecipientUserID.String() + "|" + trimmedDedup
		if existing, exists := s.inboxByDedup[k]; exists {
			return cloneStoredInboxItem(existing), true, nil
		}
		cp := cloneStoredInboxItem(stored)
		s.inboxByDedup[k] = cp
		s.inboxItems = append(s.inboxItems, cp)
		return cloneStoredInboxItem(cp), false, nil
	}
	cp := cloneStoredInboxItem(stored)
	s.inboxItems = append(s.inboxItems, cp)
	return cloneStoredInboxItem(cp), false, nil
}

func (s *MemStore) CountUnreadInboxItems(_ context.Context, _ db.GlobalReader, recipientUserID uuid.UUID, scopeTenantID *uuid.UUID) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	var count int64
	for _, row := range s.inboxItems {
		it := row.Item
		if it.RecipientUserID != recipientUserID || it.ReadAt != nil {
			continue
		}
		if normTenant != nil && !uuidPtrEqual(it.ScopeTenantID, normTenant) {
			continue
		}
		count++
	}
	return count, nil
}

func (s *MemStore) ListInboxItems(_ context.Context, _ db.GlobalReader, q ports.InboxListQuery) ([]ports.StoredInboxItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var filtered []ports.StoredInboxItem
	for _, row := range s.inboxItems {
		if !matchesInboxQuery(row.Item, q) {
			continue
		}
		filtered = append(filtered, cloneStoredInboxItem(row))
	}
	slices.SortFunc(filtered, func(a, b ports.StoredInboxItem) int {
		if q.Backward && q.CursorTS != nil && q.CursorID != nil {
			if c := a.Item.CreatedAt.Truncate(time.Microsecond).Compare(b.Item.CreatedAt.Truncate(time.Microsecond)); c != 0 {
				return c
			}
			return cmp.Compare(a.Item.ID.UUID().String(), b.Item.ID.UUID().String())
		}
		if c := b.Item.CreatedAt.Truncate(time.Microsecond).Compare(a.Item.CreatedAt.Truncate(time.Microsecond)); c != 0 {
			return c
		}
		return cmp.Compare(b.Item.ID.UUID().String(), a.Item.ID.UUID().String())
	})
	if q.PageLimit > 0 && len(filtered) > int(q.PageLimit) {
		filtered = filtered[:q.PageLimit]
	}
	return filtered, nil
}

func (s *MemStore) MarkInboxItemRead(_ context.Context, _ db.GlobalExec, recipientUserID uuid.UUID, itemID public.InboxItemID, readAt time.Time) (ports.StoredInboxItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return ports.StoredInboxItem{}, s.writeErr
	}
	for i := range s.inboxItems {
		if s.inboxItems[i].Item.RecipientUserID == recipientUserID && s.inboxItems[i].Item.ID == itemID {
			if s.inboxItems[i].Item.ReadAt == nil {
				ts := readAt.UTC()
				s.inboxItems[i].Item.ReadAt = &ts
			}
			return cloneStoredInboxItem(s.inboxItems[i]), nil
		}
	}
	return ports.StoredInboxItem{}, apperr.New(apperr.KindNotFound, public.CodeInboxItemNotFound, "inbox item not found")
}

func (s *MemStore) MarkAllInboxRead(_ context.Context, _ db.GlobalExec, recipientUserID uuid.UUID, scopeTenantID *uuid.UUID, readAt time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	var marked int64
	ts := readAt.UTC()
	for i := range s.inboxItems {
		if s.inboxItems[i].Item.RecipientUserID != recipientUserID || s.inboxItems[i].Item.ReadAt != nil {
			continue
		}
		if normTenant != nil && !uuidPtrEqual(s.inboxItems[i].Item.ScopeTenantID, normTenant) {
			continue
		}
		cp := ts
		s.inboxItems[i].Item.ReadAt = &cp
		marked++
	}
	return marked, nil
}

func (s *MemStore) DeleteInboxItem(_ context.Context, _ db.GlobalExec, recipientUserID uuid.UUID, itemID public.InboxItemID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return false, s.writeErr
	}
	idx := slices.IndexFunc(s.inboxItems, func(row ports.StoredInboxItem) bool {
		return row.Item.RecipientUserID == recipientUserID && row.Item.ID == itemID
	})
	if idx < 0 {
		return false, nil
	}
	s.inboxItems = slices.Delete(s.inboxItems, idx, idx+1)
	for k, existing := range s.inboxByDedup {
		if existing.Item.ID == itemID && existing.Item.RecipientUserID == recipientUserID {
			delete(s.inboxByDedup, k)
		}
	}
	return true, nil
}

// --- ports.InboxStore (4NF Preferences) ---

func (s *MemStore) ListUserPreferencesForScopes(_ context.Context, _ db.GlobalReader, userID uuid.UUID, scopeTenantID *uuid.UUID) ([]public.ChannelPreferenceEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	var out []public.ChannelPreferenceEntry
	for _, entry := range s.prefs {
		if entry.UserID != userID {
			continue
		}
		if entry.ScopeTenantID == nil || (normTenant != nil && uuidPtrEqual(entry.ScopeTenantID, normTenant)) {
			out = append(out, clonePrefEntry(entry))
		}
	}
	slices.SortFunc(out, comparePrefEntry)
	return out, nil
}

func (s *MemStore) ListScopePreferences(_ context.Context, _ db.GlobalReader, userID uuid.UUID, scopeTenantID *uuid.UUID) ([]public.ChannelPreferenceEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	var out []public.ChannelPreferenceEntry
	for _, entry := range s.prefs {
		if entry.UserID == userID && uuidPtrEqual(entry.ScopeTenantID, normTenant) {
			out = append(out, clonePrefEntry(entry))
		}
	}
	slices.SortFunc(out, comparePrefEntry)
	return out, nil
}

func (s *MemStore) GetEffectiveChannelPreference(
	_ context.Context,
	_ db.GlobalReader,
	userID uuid.UUID,
	scopeTenantID *uuid.UUID,
	category public.Category,
	channel public.Channel,
) (public.ChannelPreferenceEntry, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	if normTenant != nil {
		if entry, ok := s.prefs[makePrefKey(userID, normTenant, category, channel)]; ok {
			return clonePrefEntry(entry), true, nil
		}
	}
	if entry, ok := s.prefs[makePrefKey(userID, nil, category, channel)]; ok {
		return clonePrefEntry(entry), true, nil
	}
	return public.ChannelPreferenceEntry{}, false, nil
}

func (s *MemStore) UpsertChannelPreference(_ context.Context, _ db.GlobalExec, entry public.ChannelPreferenceEntry) (public.ChannelPreferenceEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return public.ChannelPreferenceEntry{}, s.writeErr
	}
	cp := clonePrefEntry(entry)
	cp.ScopeTenantID = domain.NormalizeOptionalUUID(cp.ScopeTenantID)
	if cp.ID == uuid.Nil() {
		cp.ID = uuid.NewV7()
	}
	cp.UpdatedAt = cp.UpdatedAt.UTC()
	k := makePrefKey(cp.UserID, cp.ScopeTenantID, cp.Category, cp.Channel)
	if existing, ok := s.prefs[k]; ok {
		cp.ID = existing.ID
	}
	s.prefs[k] = cp
	return clonePrefEntry(cp), nil
}

func (s *MemStore) DeleteChannelPreference(
	_ context.Context,
	_ db.GlobalExec,
	userID uuid.UUID,
	scopeTenantID *uuid.UUID,
	category public.Category,
	channel public.Channel,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return false, s.writeErr
	}
	k := makePrefKey(userID, scopeTenantID, category, channel)
	if _, ok := s.prefs[k]; !ok {
		return false, nil
	}
	delete(s.prefs, k)
	return true, nil
}

func (s *MemStore) DeleteCategoryScopePreferences(
	_ context.Context,
	_ db.GlobalExec,
	userID uuid.UUID,
	scopeTenantID *uuid.UUID,
	category public.Category,
) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	var deleted int64
	for k, entry := range s.prefs {
		if entry.UserID == userID && entry.Category == category && uuidPtrEqual(entry.ScopeTenantID, normTenant) {
			delete(s.prefs, k)
			deleted++
		}
	}
	return deleted, nil
}

func (s *MemStore) DeleteScopePreferences(_ context.Context, _ db.GlobalExec, userID uuid.UUID, scopeTenantID *uuid.UUID) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	var deleted int64
	for k, entry := range s.prefs {
		if entry.UserID == userID && uuidPtrEqual(entry.ScopeTenantID, normTenant) {
			delete(s.prefs, k)
			deleted++
		}
	}
	return deleted, nil
}

// --- ports.EventsStore ---

func (s *MemStore) EraseUserNotifications(_ context.Context, _ db.GlobalTx, userID uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return s.writeErr
	}
	s.erasedUserIDs = append(s.erasedUserIDs, userID)
	s.inboxItems = slices.DeleteFunc(s.inboxItems, func(row ports.StoredInboxItem) bool { return row.Item.RecipientUserID == userID })
	prefix := userID.String() + "|"
	for k := range s.inboxByDedup {
		if strings.HasPrefix(k, prefix) {
			delete(s.inboxByDedup, k)
		}
	}
	for k, entry := range s.prefs {
		if entry.UserID == userID {
			delete(s.prefs, k)
		}
	}
	return nil
}

func (s *MemStore) PurgeAgedInboxItems(_ context.Context, _ db.GlobalTx, before time.Time, batchLimit int32) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	if batchLimit <= 0 {
		return 0, nil
	}
	cutoff := before.UTC()
	type candidate struct {
		id        public.InboxItemID
		createdAt time.Time
	}
	var doomed []candidate
	for _, row := range s.inboxItems {
		if row.Item.CreatedAt.Before(cutoff) {
			doomed = append(doomed, candidate{id: row.Item.ID, createdAt: row.Item.CreatedAt})
		}
	}
	slices.SortFunc(doomed, func(a, b candidate) int {
		if c := a.createdAt.Compare(b.createdAt); c != 0 {
			return c
		}
		return cmp.Compare(a.id.UUID().String(), b.id.UUID().String())
	})
	if len(doomed) > int(batchLimit) {
		doomed = doomed[:batchLimit]
	}
	if len(doomed) == 0 {
		return 0, nil
	}
	doomedSet := make(map[public.InboxItemID]struct{}, len(doomed))
	for _, c := range doomed {
		doomedSet[c.id] = struct{}{}
	}
	s.inboxItems = slices.DeleteFunc(s.inboxItems, func(row ports.StoredInboxItem) bool {
		_, ok := doomedSet[row.Item.ID]
		return ok
	})
	for k, existing := range s.inboxByDedup {
		if _, ok := doomedSet[existing.Item.ID]; ok {
			delete(s.inboxByDedup, k)
		}
	}
	return int64(len(doomed)), nil
}

func (s *MemStore) DeleteTenantInboxItems(_ context.Context, _ db.GlobalTx, tenantID uuid.UUID, batchLimit int32) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	if batchLimit <= 0 {
		return 0, nil
	}
	doomedSet := make(map[public.InboxItemID]struct{})
	for _, row := range s.inboxItems {
		if row.Item.ScopeTenantID != nil && *row.Item.ScopeTenantID == tenantID {
			doomedSet[row.Item.ID] = struct{}{}
			if len(doomedSet) >= int(batchLimit) {
				break
			}
		}
	}
	if len(doomedSet) == 0 {
		return 0, nil
	}
	s.inboxItems = slices.DeleteFunc(s.inboxItems, func(row ports.StoredInboxItem) bool {
		_, ok := doomedSet[row.Item.ID]
		return ok
	})
	for k, existing := range s.inboxByDedup {
		if _, ok := doomedSet[existing.Item.ID]; ok {
			delete(s.inboxByDedup, k)
		}
	}
	return int64(len(doomedSet)), nil
}

func (s *MemStore) DeleteTenantPreferences(_ context.Context, _ db.GlobalTx, tenantID uuid.UUID, batchLimit int32) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	if batchLimit <= 0 {
		return 0, nil
	}
	var deleted int64
	for k, entry := range s.prefs {
		if entry.ScopeTenantID != nil && *entry.ScopeTenantID == tenantID {
			delete(s.prefs, k)
			deleted++
			if deleted >= int64(batchLimit) {
				break
			}
		}
	}
	return deleted, nil
}

func matchesInboxQuery(it public.InboxItem, q ports.InboxListQuery) bool {
	if it.RecipientUserID != q.RecipientUserID || !matchesInboxReadState(it, q.ReadState) {
		return false
	}
	if q.ScopeTenantID != nil && !uuidPtrEqual(it.ScopeTenantID, q.ScopeTenantID) {
		return false
	}
	if len(q.Categories) > 0 && !slices.Contains(q.Categories, string(it.Category)) {
		return false
	}
	if len(q.Severities) > 0 && !slices.Contains(q.Severities, string(it.Severity)) {
		return false
	}
	return matchesInboxCursor(it, q.CursorTS, q.CursorID, q.Backward)
}

func matchesInboxReadState(it public.InboxItem, filter public.ReadStateFilter) bool {
	switch filter {
	case public.ReadStateUnread:
		return it.ReadAt == nil
	case public.ReadStateRead:
		return it.ReadAt != nil
	case public.ReadStateAll, "":
		return true
	default:
		return false
	}
}

func matchesInboxCursor(it public.InboxItem, cursorTS *time.Time, cursorID *uuid.UUID, backward bool) bool {
	if cursorTS == nil || cursorID == nil {
		return true
	}
	itemTS := it.CreatedAt.Truncate(time.Microsecond)
	curTS := cursorTS.Truncate(time.Microsecond)
	if backward {
		if itemTS.Before(curTS) {
			return false
		}
		if itemTS.Equal(curTS) && it.ID.UUID().String() <= cursorID.String() {
			return false
		}
		return true
	}
	if itemTS.After(curTS) {
		return false
	}
	if itemTS.Equal(curTS) && it.ID.UUID().String() >= cursorID.String() {
		return false
	}
	return true
}

func makePrefKey(userID uuid.UUID, scopeTenantID *uuid.UUID, category public.Category, channel public.Channel) prefCellKey {
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	k := prefCellKey{
		userID:   userID,
		category: category,
		channel:  channel,
	}
	if normTenant != nil {
		k.hasTenant = true
		k.scopeTenantID = *normTenant
	}
	return k
}

func comparePrefEntry(a, b public.ChannelPreferenceEntry) int {
	if c := cmp.Compare(a.Category, b.Category); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Channel, b.Channel); c != 0 {
		return c
	}
	aHas := a.ScopeTenantID != nil
	bHas := b.ScopeTenantID != nil
	if aHas != bHas {
		if aHas {
			return -1
		}
		return 1
	}
	return 0
}

func uuidPtrEqual(a, b *uuid.UUID) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func cloneInboxItem(it public.InboxItem) public.InboxItem {
	cp := it
	if it.ScopeTenantID != nil {
		u := *it.ScopeTenantID
		cp.ScopeTenantID = &u
	}
	if it.ReadAt != nil {
		t := *it.ReadAt
		cp.ReadAt = &t
	}
	return cp
}

func cloneStoredInboxItem(row ports.StoredInboxItem) ports.StoredInboxItem {
	return ports.StoredInboxItem{
		Item:           cloneInboxItem(row.Item),
		TemplateID:     row.TemplateID,
		TemplateParams: slices.Clone(row.TemplateParams),
	}
}

func cloneStoredInboxItems(items []ports.StoredInboxItem) []ports.StoredInboxItem {
	out := make([]ports.StoredInboxItem, len(items))
	for i, it := range items {
		out[i] = cloneStoredInboxItem(it)
	}
	return out
}

func cloneStoredInboxMap(src map[string]ports.StoredInboxItem) map[string]ports.StoredInboxItem {
	out := make(map[string]ports.StoredInboxItem, len(src))
	for k, v := range src {
		out[k] = cloneStoredInboxItem(v)
	}
	return out
}

func clonePrefEntry(entry public.ChannelPreferenceEntry) public.ChannelPreferenceEntry {
	cp := entry
	if entry.ScopeTenantID != nil {
		u := *entry.ScopeTenantID
		cp.ScopeTenantID = &u
	}
	return cp
}

func clonePrefMap(src map[prefCellKey]public.ChannelPreferenceEntry) map[prefCellKey]public.ChannelPreferenceEntry {
	out := make(map[prefCellKey]public.ChannelPreferenceEntry, len(src))
	for k, v := range src {
		out[k] = clonePrefEntry(v)
	}
	return out
}
