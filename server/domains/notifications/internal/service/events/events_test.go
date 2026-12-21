package events_test

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/notiftest"
	notifevents "github.com/felinics/memoh/v2/server/domains/notifications/internal/service/events"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/service/inbox"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/templates"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	kernelevents "github.com/felinics/memoh/v2/server/kernel/events"
)

func TestHandleUserDeletedTxErasesInboxAndPreferences(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	st := notiftest.NewMemStore()
	userID := uuid.NewV7()
	otherUserID := uuid.NewV7()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	st.SeedInboxItems(
		public.InboxItem{ID: public.NewInboxItemID(), RecipientUserID: userID, Category: public.CategoryAccount, Severity: public.SeverityInfo, Title: "A", Body: "B", CreatedAt: now},
		public.InboxItem{ID: public.NewInboxItemID(), RecipientUserID: otherUserID, Category: public.CategoryAccount, Severity: public.SeverityInfo, Title: "C", Body: "D", CreatedAt: now},
	)
	st.SeedPreference(public.ChannelPreferenceEntry{ID: uuid.NewV7(), UserID: userID, Category: public.CategoryAccount, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now})
	st.SeedPreference(public.ChannelPreferenceEntry{ID: uuid.NewV7(), UserID: otherUserID, Category: public.CategoryAccount, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now})

	svc := notifevents.New(notifevents.Dependencies{Store: st})
	rawPayload, err := json.Marshal(iampub.UserDeletedV1{UserID: userID})
	if err != nil {
		t.Fatalf("marshal UserDeletedV1: %v", err)
	}
	if err := svc.HandleUserDeletedTx(ctx, dbtest.FakeGlobalTx(), kernelevents.StoredEvent{
		ID:      uuid.NewV7(),
		Type:    iampub.EventUserDeletedV1,
		Payload: rawPayload,
	}); err != nil {
		t.Fatalf("HandleUserDeletedTx: %v", err)
	}

	if items := st.InboxItems(); len(items) != 1 || items[0].RecipientUserID != otherUserID {
		t.Fatalf("expected only otherUserID inbox item remaining, got %+v", items)
	}
	if prefs := st.Preferences(); len(prefs) != 1 || prefs[0].UserID != otherUserID {
		t.Fatalf("expected only otherUserID preference remaining, got %+v", prefs)
	}
}

func TestHandleSecurityAlertWritesLocalizedInboxOutsideNestedSystemRead(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	st := notiftest.NewMemStore()
	tx := st.NewRollbackTransactor()
	sysReader := &dbtest.FakeSystemReadRunner{}

	userID := uuid.NewV7()
	alertID := uuid.NewV7()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	users := notiftest.NewFakeDirectoryReader(iampub.User{
		ID:     iampub.UserIDFromUUID(userID),
		Locale: public.LocaleJaJP,
	}).WithSystemReader(sysReader)

	eng, err := templates.NewEngine(templates.Options{AppName: "Memoh"})
	if err != nil {
		t.Fatalf("templates.NewEngine: %v", err)
	}
	inboxSvc := inbox.New(inbox.Options{}, inbox.Dependencies{
		GlobalTx:   tx,
		Store:      st,
		Templates:  eng,
		Categories: domain.MustDefaultCategoryRegistry(),
		Channels:   domain.MustDefaultChannelRegistry(),
		Now:        func() time.Time { return now },
	})
	svc := notifevents.New(notifevents.Dependencies{
		GlobalTx: tx,
		Store:    st,
		Inbox:    inboxSvc,
		Users:    users,
		Now:      func() time.Time { return now },
	})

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

	if callErr := svc.HandleSecurityAlert(ctx, evt); callErr != nil {
		t.Fatalf("HandleSecurityAlert(1): %v", callErr)
	}
	// Duplicate event delivery is idempotent via AlertID dedup key.
	if callErr := svc.HandleSecurityAlert(ctx, evt); callErr != nil {
		t.Fatalf("HandleSecurityAlert(duplicate): %v", callErr)
	}

	items := st.InboxItems()
	if len(items) != 1 {
		t.Fatalf("expected exactly 1 deduplicated inbox item, got %d", len(items))
	}
	if items[0].RecipientUserID != userID || items[0].Category != public.CategorySecurity || items[0].Locale != public.LocaleJaJP {
		t.Fatalf("unexpected inbox item: %+v", items[0])
	}
	if sysReader.ReadCalls != 2 {
		t.Fatalf("expected 2 non-nested system reads (1 per delivery), got %d", sysReader.ReadCalls)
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
	if callErr := svc.HandleSecurityAlert(ctx, kernelevents.StoredEvent{
		ID:         uuid.NewV7(),
		Type:       iampub.EventSecurityAlertV1,
		OccurredAt: now,
		Payload:    newDevRaw,
	}); callErr != nil {
		t.Fatalf("HandleSecurityAlert(new_device_login): %v", callErr)
	}
	storedItems := st.StoredInboxItems()
	if len(storedItems) != 2 {
		t.Fatalf("expected 2 inbox items after new_device_login alert, got %d", len(storedItems))
	}
	newDevItem := storedItems[1]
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

func TestHandleTenantDeletedCleansUpOrphanedItemsAndPreferencesInBatches(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	st := notiftest.NewMemStore()
	tx := st.NewRollbackTransactor()
	userA := uuid.NewV7()
	userB := uuid.NewV7()
	deletedTenant := uuid.NewV7()
	survivingTenant := uuid.NewV7()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	// Seed 3 orphaned inbox items across 2 users for deletedTenant (exceeding batch limit 2) + surviving rows.
	st.SeedInboxItems(
		public.InboxItem{ID: public.NewInboxItemID(), RecipientUserID: userA, ScopeTenantID: &deletedTenant, Category: public.CategoryTenant, Severity: public.SeverityInfo, Title: "D1", Body: "B1", CreatedAt: now},
		public.InboxItem{ID: public.NewInboxItemID(), RecipientUserID: userA, ScopeTenantID: &deletedTenant, Category: public.CategoryTenant, Severity: public.SeverityInfo, Title: "D2", Body: "B2", CreatedAt: now.Add(time.Second)},
		public.InboxItem{ID: public.NewInboxItemID(), RecipientUserID: userB, ScopeTenantID: &deletedTenant, Category: public.CategoryTenant, Severity: public.SeverityInfo, Title: "D3", Body: "B3", CreatedAt: now.Add(2 * time.Second)},
		public.InboxItem{ID: public.NewInboxItemID(), RecipientUserID: userA, ScopeTenantID: &survivingTenant, Category: public.CategoryTenant, Severity: public.SeverityInfo, Title: "KeepTenant", Body: "Keep", CreatedAt: now},
		public.InboxItem{ID: public.NewInboxItemID(), RecipientUserID: userA, Category: public.CategoryAccount, Severity: public.SeverityInfo, Title: "KeepGlobal", Body: "Keep", CreatedAt: now},
	)
	// Seed 3 orphaned tenant preferences (exceeding batch limit 2) + surviving tenant and global preferences.
	st.SeedPreference(public.ChannelPreferenceEntry{ID: uuid.NewV7(), UserID: userA, ScopeTenantID: &deletedTenant, Category: public.CategoryTenant, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now})
	st.SeedPreference(public.ChannelPreferenceEntry{ID: uuid.NewV7(), UserID: userA, ScopeTenantID: &deletedTenant, Category: public.CategoryAccount, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now})
	st.SeedPreference(public.ChannelPreferenceEntry{ID: uuid.NewV7(), UserID: userB, ScopeTenantID: &deletedTenant, Category: public.CategoryTenant, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now})
	st.SeedPreference(public.ChannelPreferenceEntry{ID: uuid.NewV7(), UserID: userA, ScopeTenantID: &survivingTenant, Category: public.CategoryTenant, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now})
	st.SeedPreference(public.ChannelPreferenceEntry{ID: uuid.NewV7(), UserID: userA, Category: public.CategoryAccount, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now})

	svc := notifevents.New(notifevents.Dependencies{
		GlobalTx:                tx,
		Store:                   st,
		TenantCleanupBatchLimit: 2,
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

	if err := svc.HandleTenantDeleted(ctx, evt); err != nil {
		t.Fatalf("HandleTenantDeleted: %v", err)
	}
	// Idempotent second execution succeeds with 0 rows.
	if err := svc.HandleTenantDeleted(ctx, evt); err != nil {
		t.Fatalf("HandleTenantDeleted(repeat): %v", err)
	}

	items := st.InboxItems()
	if len(items) != 2 {
		t.Fatalf("expected 2 surviving inbox items, got %d: %+v", len(items), items)
	}
	for _, it := range items {
		if it.ScopeTenantID != nil && *it.ScopeTenantID == deletedTenant {
			t.Fatalf("found undeleted tenant inbox item: %+v", it)
		}
	}
	prefs := st.Preferences()
	if len(prefs) != 2 {
		t.Fatalf("expected 2 surviving preferences, got %d: %+v", len(prefs), prefs)
	}
	for _, pref := range prefs {
		if pref.ScopeTenantID != nil && *pref.ScopeTenantID == deletedTenant {
			t.Fatalf("found undeleted tenant preference: %+v", pref)
		}
	}
}

func TestPurgeAgedInboxBatchDeletesOnlyExpiredOldestFirst(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	st := notiftest.NewMemStore()
	tx := st.NewRollbackTransactor()
	userID := uuid.NewV7()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	old1 := public.NewInboxItemID()
	old2 := public.NewInboxItemID()
	fresh := public.NewInboxItemID()
	st.SeedInboxItems(
		public.InboxItem{ID: old1, RecipientUserID: userID, Category: public.CategorySystem, Severity: public.SeverityInfo, Title: "Old1", Body: "B", CreatedAt: now.Add(-120 * 24 * time.Hour)},
		public.InboxItem{ID: old2, RecipientUserID: userID, Category: public.CategorySystem, Severity: public.SeverityInfo, Title: "Old2", Body: "B", CreatedAt: now.Add(-95 * 24 * time.Hour)},
		public.InboxItem{ID: fresh, RecipientUserID: userID, Category: public.CategorySystem, Severity: public.SeverityInfo, Title: "Fresh", Body: "B", CreatedAt: now.Add(-10 * 24 * time.Hour)},
	)

	svc := notifevents.New(notifevents.Dependencies{
		GlobalTx:       tx,
		Store:          st,
		InboxRetention: 90 * 24 * time.Hour,
	})

	deleted1, err := svc.PurgeAgedInboxBatch(ctx, now, 1)
	if err != nil || deleted1 != 1 {
		t.Fatalf("PurgeAgedInboxBatch(limit=1) = (%d, %v), want (1, nil)", deleted1, err)
	}
	deleted2, err := svc.PurgeAgedInboxBatch(ctx, now, 10)
	if err != nil || deleted2 != 1 {
		t.Fatalf("PurgeAgedInboxBatch(limit=10) = (%d, %v), want (1, nil)", deleted2, err)
	}
	deleted3, err := svc.PurgeAgedInboxBatch(ctx, now, 10)
	if err != nil || deleted3 != 0 {
		t.Fatalf("PurgeAgedInboxBatch(noop) = (%d, %v), want (0, nil)", deleted3, err)
	}

	remaining := st.InboxItems()
	if len(remaining) != 1 || remaining[0].ID != fresh {
		t.Fatalf("expected only fresh inbox item %s remaining, got %+v", fresh, remaining)
	}
}
