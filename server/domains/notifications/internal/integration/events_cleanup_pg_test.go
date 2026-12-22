package integration_test

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/notiftest"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/store"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kernelevents "github.com/felinics/memoh/v2/server/kernel/events"
)

func TestHandleUserDeletedTxErasesInboxAndPreferencesOnPostgres(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	userID := uuid.NewV7()
	otherUserID := uuid.NewV7()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	h := newPGHarness(t, pgHarnessOptions{now: func() time.Time { return now }})
	seedUserInboxAndPrefs(ctx, t, h.pools, h.store, userID, []store.StoredInboxItem{
		{Item: public.InboxItem{ID: public.NewInboxItemID(), RecipientUserID: userID, Category: public.CategoryAccount, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "A", Body: "B", CreatedAt: now}},
	}, []public.ChannelPreferenceEntry{
		{ID: uuid.NewV7(), UserID: userID, Category: public.CategoryAccount, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now},
	})
	seedUserInboxAndPrefs(ctx, t, h.pools, h.store, otherUserID, []store.StoredInboxItem{
		{Item: public.InboxItem{ID: public.NewInboxItemID(), RecipientUserID: otherUserID, Category: public.CategoryAccount, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "C", Body: "D", CreatedAt: now}},
	}, []public.ChannelPreferenceEntry{
		{ID: uuid.NewV7(), UserID: otherUserID, Category: public.CategoryAccount, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now},
	})

	rawPayload, err := json.Marshal(iampub.UserDeletedV1{UserID: userID})
	if err != nil {
		t.Fatalf("marshal UserDeletedV1: %v", err)
	}
	if txErr := h.pools.Worker.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return h.svc.HandleUserDeletedTx(txCtx, tx, kernelevents.StoredEvent{
			ID:      uuid.NewV7(),
			Type:    iampub.EventUserDeletedV1,
			Payload: rawPayload,
		})
	}); txErr != nil {
		t.Fatalf("HandleUserDeletedTx: %v", txErr)
	}

	var userInbox, otherInbox, userPrefs, otherPrefs int
	if err := h.pools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_inbox_items WHERE recipient_user_id = $1`, userID).Scan(&userInbox); err != nil {
		t.Fatalf("count user inbox: %v", err)
	}
	if err := h.pools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_inbox_items WHERE recipient_user_id = $1`, otherUserID).Scan(&otherInbox); err != nil {
		t.Fatalf("count other user inbox: %v", err)
	}
	if err := h.pools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_preferences WHERE user_id = $1`, userID).Scan(&userPrefs); err != nil {
		t.Fatalf("count user prefs: %v", err)
	}
	if err := h.pools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_preferences WHERE user_id = $1`, otherUserID).Scan(&otherPrefs); err != nil {
		t.Fatalf("count other user prefs: %v", err)
	}
	if userInbox != 0 || otherInbox != 1 || userPrefs != 0 || otherPrefs != 1 {
		t.Fatalf("post-erasure counts = user(inbox=%d,prefs=%d) other(inbox=%d,prefs=%d), want (0,0) (1,1)",
			userInbox, userPrefs, otherInbox, otherPrefs)
	}
}

func TestHandleSecurityAlertWritesLocalizedInboxAndDeduplicatesOnPostgres(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	userID := uuid.NewV7()
	alertID := uuid.NewV7()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	users := notiftest.NewFakeDirectoryReader(iampub.User{
		ID:     iampub.UserIDFromUUID(userID),
		Locale: public.LocaleJaJP,
	})

	h := newPGHarness(t, pgHarnessOptions{
		users: users,
		now:   func() time.Time { return now },
	})
	users.WithSystemReader(h.pools.Worker)

	rawPayload, err := json.Marshal(iampub.SecurityAlertV1{
		AlertID:    alertID,
		UserID:     userID,
		AlertKind:  iampub.SecurityAlertPasskeyAdded,
		OccurredAt: now,
	})
	if err != nil {
		t.Fatalf("marshal SecurityAlertV1: %v", err)
	}
	evt := kernelevents.StoredEvent{
		ID:         uuid.NewV7(),
		Type:       iampub.EventSecurityAlertV1,
		OccurredAt: now,
		Payload:    rawPayload,
	}

	if callErr := h.svc.HandleSecurityAlert(ctx, evt); callErr != nil {
		t.Fatalf("HandleSecurityAlert(1): %v", callErr)
	}
	// Duplicate event delivery is idempotent via AlertID dedup key.
	if callErr := h.svc.HandleSecurityAlert(ctx, evt); callErr != nil {
		t.Fatalf("HandleSecurityAlert(duplicate): %v", callErr)
	}

	var storedRows []store.StoredInboxItem
	if readErr := h.pools.App.WithinActorRead(ctx, userID, func(aCtx context.Context, r db.GlobalReader) error {
		var listErr error
		storedRows, listErr = h.store.ListInboxItems(aCtx, r, store.InboxListQuery{
			RecipientUserID: userID,
			ReadState:       public.ReadStateAll,
			PageLimit:       10,
		})
		return listErr
	}); readErr != nil {
		t.Fatalf("store.ListInboxItems(1): %v", readErr)
	}
	if len(storedRows) != 1 {
		t.Fatalf("expected exactly 1 deduplicated inbox item, got %d", len(storedRows))
	}
	if storedRows[0].Item.RecipientUserID != userID || storedRows[0].Item.Category != public.CategorySecurity || storedRows[0].Item.Locale != public.LocaleJaJP {
		t.Fatalf("unexpected inbox item: %+v", storedRows[0].Item)
	}
	if users.SystemReadCount() != 2 {
		t.Fatalf("expected 2 non-nested system reads (1 per event), got %d", users.SystemReadCount())
	}

	// New-device login alert forwards device summary and masked IP into the persisted inbox item.
	newDevRaw, err := json.Marshal(iampub.SecurityAlertV1{
		AlertID:       uuid.NewV7(),
		UserID:        userID,
		Locale:        public.LocaleEnUS,
		AlertKind:     iampub.SecurityAlertNewDeviceLogin,
		DeviceSummary: "Firefox on Linux",
		IPMasked:      "198.51.100.0/24",
		OccurredAt:    now,
	})
	if err != nil {
		t.Fatalf("marshal SecurityAlertV1(new_device_login): %v", err)
	}
	if callErr := h.svc.HandleSecurityAlert(ctx, kernelevents.StoredEvent{
		ID:         uuid.NewV7(),
		Type:       iampub.EventSecurityAlertV1,
		OccurredAt: now,
		Payload:    newDevRaw,
	}); callErr != nil {
		t.Fatalf("HandleSecurityAlert(new_device_login): %v", callErr)
	}

	if readErr := h.pools.App.WithinActorRead(ctx, userID, func(aCtx context.Context, r db.GlobalReader) error {
		var listErr error
		storedRows, listErr = h.store.ListInboxItems(aCtx, r, store.InboxListQuery{
			RecipientUserID: userID,
			ReadState:       public.ReadStateAll,
			PageLimit:       10,
		})
		return listErr
	}); readErr != nil {
		t.Fatalf("store.ListInboxItems(2): %v", readErr)
	}
	if len(storedRows) != 2 {
		t.Fatalf("expected 2 inbox items after new_device_login alert, got %d", len(storedRows))
	}
	var newDevItem *store.StoredInboxItem
	for i := range storedRows {
		if storedRows[i].Item.Locale == public.LocaleEnUS {
			newDevItem = &storedRows[i]
			break
		}
	}
	if newDevItem == nil {
		t.Fatalf("new_device_login item not found in %+v", storedRows)
	}
	if !strings.Contains(newDevItem.Item.Body, "Firefox on Linux") || !strings.Contains(newDevItem.Item.Body, "198.51.100.0/24") {
		t.Fatalf("expected device and masked IP in rendered inbox body, got %q", newDevItem.Item.Body)
	}
	var storedParams public.SecurityAlertInboxPayload
	if unmarshalErr := json.Unmarshal(newDevItem.TemplateParams, &storedParams); unmarshalErr != nil {
		t.Fatalf("unmarshal TemplateParams: %v", unmarshalErr)
	}
	if storedParams.AlertKind != public.SecurityAlertNewDeviceLogin ||
		storedParams.DeviceSummary != "Firefox on Linux" ||
		storedParams.IPMasked != "198.51.100.0/24" {
		t.Fatalf("unexpected persisted TemplateParams: %+v", storedParams)
	}
}

func TestHandleTenantDeletedCleansUpOrphanedItemsAndPreferencesInBatchesOnPostgres(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	userA := uuid.NewV7()
	userB := uuid.NewV7()
	deletedTenant := uuid.NewV7()
	survivingTenant := uuid.NewV7()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	h := newPGHarness(t, pgHarnessOptions{
		now:                     func() time.Time { return now },
		tenantCleanupBatchLimit: 2,
	})

	// Seed 3 orphaned inbox items across 2 users for deletedTenant (exceeding batch limit 2) + surviving rows.
	seedUserInboxAndPrefs(ctx, t, h.pools, h.store, userA, []store.StoredInboxItem{
		{Item: public.InboxItem{ID: public.NewInboxItemID(), RecipientUserID: userA, ScopeTenantID: &deletedTenant, Category: public.CategoryTenant, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "D1", Body: "B1", CreatedAt: now}},
		{Item: public.InboxItem{ID: public.NewInboxItemID(), RecipientUserID: userA, ScopeTenantID: &deletedTenant, Category: public.CategoryTenant, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "D2", Body: "B2", CreatedAt: now.Add(time.Second)}},
		{Item: public.InboxItem{ID: public.NewInboxItemID(), RecipientUserID: userA, ScopeTenantID: &survivingTenant, Category: public.CategoryTenant, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "KeepTenant", Body: "Keep", CreatedAt: now}},
		{Item: public.InboxItem{ID: public.NewInboxItemID(), RecipientUserID: userA, Category: public.CategoryAccount, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "KeepGlobal", Body: "Keep", CreatedAt: now}},
	}, []public.ChannelPreferenceEntry{
		{ID: uuid.NewV7(), UserID: userA, ScopeTenantID: &deletedTenant, Category: public.CategoryTenant, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now},
		{ID: uuid.NewV7(), UserID: userA, ScopeTenantID: &deletedTenant, Category: public.CategoryAccount, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now},
		{ID: uuid.NewV7(), UserID: userA, ScopeTenantID: &survivingTenant, Category: public.CategoryTenant, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now},
		{ID: uuid.NewV7(), UserID: userA, Category: public.CategoryAccount, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now},
	})
	seedUserInboxAndPrefs(ctx, t, h.pools, h.store, userB, []store.StoredInboxItem{
		{Item: public.InboxItem{ID: public.NewInboxItemID(), RecipientUserID: userB, ScopeTenantID: &deletedTenant, Category: public.CategoryTenant, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "D3", Body: "B3", CreatedAt: now.Add(2 * time.Second)}},
	}, []public.ChannelPreferenceEntry{
		{ID: uuid.NewV7(), UserID: userB, ScopeTenantID: &deletedTenant, Category: public.CategoryTenant, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now},
	})

	rawPayload, err := json.Marshal(iampub.TenantDeletedV1{TenantID: deletedTenant, DeletedAt: now})
	if err != nil {
		t.Fatalf("marshal TenantDeletedV1: %v", err)
	}
	evt := kernelevents.StoredEvent{
		ID:       uuid.NewV7(),
		Type:     iampub.EventTenantDeletedV1,
		TenantID: deletedTenant,
		Subject:  iampub.TenantIDFromUUID(deletedTenant).String(),
		Payload:  rawPayload,
	}

	if err := h.svc.HandleTenantDeleted(ctx, evt); err != nil {
		t.Fatalf("HandleTenantDeleted: %v", err)
	}
	// Idempotent second execution succeeds with 0 rows.
	if err := h.svc.HandleTenantDeleted(ctx, evt); err != nil {
		t.Fatalf("HandleTenantDeleted(repeat): %v", err)
	}

	var totalInbox, deletedTenantInbox, totalPrefs, deletedTenantPrefs int
	if err := h.pools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_inbox_items`).Scan(&totalInbox); err != nil {
		t.Fatalf("count total inbox: %v", err)
	}
	if err := h.pools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_inbox_items WHERE scope_tenant_id = $1`, deletedTenant).Scan(&deletedTenantInbox); err != nil {
		t.Fatalf("count deleted tenant inbox: %v", err)
	}
	if err := h.pools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_preferences`).Scan(&totalPrefs); err != nil {
		t.Fatalf("count total prefs: %v", err)
	}
	if err := h.pools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_preferences WHERE scope_tenant_id = $1`, deletedTenant).Scan(&deletedTenantPrefs); err != nil {
		t.Fatalf("count deleted tenant prefs: %v", err)
	}
	if totalInbox != 2 || deletedTenantInbox != 0 || totalPrefs != 2 || deletedTenantPrefs != 0 {
		t.Fatalf("surviving rows = inbox=%d(deleted=%d) prefs=%d(deleted=%d), want 2(0) / 2(0)",
			totalInbox, deletedTenantInbox, totalPrefs, deletedTenantPrefs)
	}
}

func TestPurgeAgedInboxBatchDeletesOnlyExpiredOldestFirstOnPostgres(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	userID := uuid.NewV7()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	h := newPGHarness(t, pgHarnessOptions{
		now:            func() time.Time { return now },
		inboxRetention: 90 * 24 * time.Hour,
	})

	old1 := public.NewInboxItemID()
	old2 := public.NewInboxItemID()
	fresh := public.NewInboxItemID()
	seedUserInboxAndPrefs(ctx, t, h.pools, h.store, userID, []store.StoredInboxItem{
		{Item: public.InboxItem{ID: old1, RecipientUserID: userID, Category: public.CategorySystem, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "Old1", Body: "B", CreatedAt: now.Add(-120 * 24 * time.Hour)}},
		{Item: public.InboxItem{ID: old2, RecipientUserID: userID, Category: public.CategorySystem, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "Old2", Body: "B", CreatedAt: now.Add(-95 * 24 * time.Hour)}},
		{Item: public.InboxItem{ID: fresh, RecipientUserID: userID, Category: public.CategorySystem, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "Fresh", Body: "B", CreatedAt: now.Add(-10 * 24 * time.Hour)}},
	}, nil)

	deleted1, err := h.svc.PurgeAgedInboxBatch(ctx, now, 1)
	if err != nil || deleted1 != 1 {
		t.Fatalf("PurgeAgedInboxBatch(limit=1) = (%d, %v), want (1, nil)", deleted1, err)
	}
	// Verify oldest item (old1) was deleted first while old2 and fresh still exist.
	var remainingAfter1 int
	if qErr := h.pools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_inbox_items WHERE id = $1`, old1.UUID()).Scan(&remainingAfter1); qErr != nil {
		t.Fatalf("check old1 deleted first: %v", qErr)
	}
	if remainingAfter1 != 0 {
		t.Fatalf("expected oldest item old1 to be purged first")
	}

	deleted2, err := h.svc.PurgeAgedInboxBatch(ctx, now, 10)
	if err != nil || deleted2 != 1 {
		t.Fatalf("PurgeAgedInboxBatch(limit=10) = (%d, %v), want (1, nil)", deleted2, err)
	}
	deleted3, err := h.svc.PurgeAgedInboxBatch(ctx, now, 10)
	if err != nil || deleted3 != 0 {
		t.Fatalf("PurgeAgedInboxBatch(noop) = (%d, %v), want (0, nil)", deleted3, err)
	}

	page, err := h.svc.ListInboxItems(ctx, public.ListInboxItemsParams{RecipientUserID: userID, PageSize: 10})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != fresh {
		t.Fatalf("expected only fresh inbox item %s remaining, got page=%+v err=%v", fresh, page, err)
	}
}
