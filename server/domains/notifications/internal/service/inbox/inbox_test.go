package inbox_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"log/slog"
	"strings"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/notiftest"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/service/inbox"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/templates"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

func newTestInboxService(
	t *testing.T,
	st *notiftest.MemStore,
	tenants iampub.TenantReader,
	extraChannels ...notifspi.PreferenceChannel,
) (*inbox.Service, *notiftest.RecordingMetrics) {
	t.Helper()
	eng, err := templates.NewEngine(templates.Options{AppName: "Memoh"})
	if err != nil {
		t.Fatalf("templates.NewEngine: %v", err)
	}
	channels, err := domain.NewChannelRegistry(extraChannels...)
	if err != nil {
		t.Fatalf("NewChannelRegistry: %v", err)
	}
	rec := notiftest.NewRecordingMetrics()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	tx := st.NewRollbackTransactor()

	svc := inbox.New(inbox.Options{DefaultPageSize: 10, MaxPageSize: 50}, inbox.Dependencies{
		GlobalTx:     tx,
		Store:        st,
		Templates:    eng,
		Categories:   domain.MustDefaultCategoryRegistry(),
		Channels:     channels,
		Metrics:      rec,
		Tenants:      tenants,
		CursorSealer: notiftest.NewTestCursorSealer(),
		Now:          func() time.Time { return now },
	})
	return svc, rec
}

func TestInboxCreationDedupPreferenceEnforcementAndPagination(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	st := notiftest.NewMemStore()
	userID := uuid.NewV7()
	tenantID := uuid.NewV7()
	tenants := notiftest.NewFakeTenantReader(iampub.TenantSummary{
		Tenant:       iampub.Tenant{ID: iampub.TenantIDFromUUID(tenantID), Status: iampub.TenantActive},
		PrimaryOwner: iampub.UserIDFromUUID(userID),
	})
	tenants.SetMember(iampub.TenantIDFromUUID(tenantID), iampub.UserIDFromUUID(userID), true)
	svc, rec := newTestInboxService(t, st, tenants)

	// 1. Create and deduplicate by DedupKey.
	res1, err := svc.CreateInboxItem(ctx, public.CreateInboxItemInput{
		RecipientUserID: userID,
		ScopeTenantID:   &tenantID,
		Category:        public.CategoryAccount,
		Severity:        public.SeverityInfo,
		DedupKey:        "acct:welcome:1",
		Title:           "Welcome",
		Body:            "Your tenant is ready.",
		ActionPath:      "/settings/profile",
	})
	if err != nil {
		t.Fatalf("CreateInboxItem(1): %v", err)
	}
	if res1.Outcome != public.InboxOutcomeCreated || res1.Item == nil {
		t.Fatalf("unexpected res1: %+v", res1)
	}

	res2, err := svc.CreateInboxItem(ctx, public.CreateInboxItemInput{
		RecipientUserID: userID,
		ScopeTenantID:   &tenantID,
		Category:        public.CategoryAccount,
		Severity:        public.SeverityInfo,
		DedupKey:        "acct:welcome:1",
		Title:           "Welcome duplicate",
		Body:            "Should deduplicate",
	})
	if err != nil {
		t.Fatalf("CreateInboxItem(dedup): %v", err)
	}
	if res2.Outcome != public.InboxOutcomeDeduplicated || res2.Item == nil || res2.Item.ID != res1.Item.ID {
		t.Fatalf("expected deduplicated result matching %s, got %+v", res1.Item.ID, res2)
	}

	// 2. Disable ACCOUNT/in_app at global scope -> configurable inbox item is skipped by preference.
	if setErr := svc.SetChannelEnabled(ctx, userID, nil, public.CategoryAccount, public.ChannelInApp, false); setErr != nil {
		t.Fatalf("SetChannelEnabled(ACCOUNT, in_app, false): %v", setErr)
	}
	skipped, err := svc.CreateInboxItem(ctx, public.CreateInboxItemInput{
		RecipientUserID: userID,
		Category:        public.CategoryAccount,
		Severity:        public.SeverityInfo,
		Title:           "Should skip",
		Body:            "Opted out",
	})
	if err != nil {
		t.Fatalf("CreateInboxItem(skipped): %v", err)
	}
	if skipped.Outcome != public.InboxOutcomeSkippedByPreference || skipped.Item != nil {
		t.Fatalf("expected SKIPPED_BY_PREFERENCE with nil Item, got %+v", skipped)
	}
	if got := rec.InboxCount(public.CategoryAccount, public.InboxOutcomeSkippedByPreference); got != 1 {
		t.Fatalf("skipped metric count = %d, want 1", got)
	}

	// 3. Tenant override re-enables ACCOUNT/in_app for tenantID -> tenant-scoped item is created.
	if setErr := svc.SetChannelEnabled(ctx, userID, &tenantID, public.CategoryAccount, public.ChannelInApp, true); setErr != nil {
		t.Fatalf("SetChannelEnabled(tenant, ACCOUNT, in_app, true): %v", setErr)
	}
	tenantRes, err := svc.CreateTemplatedInboxItem(ctx, public.CreateTemplatedInboxItemInput{
		RecipientUserID: userID,
		ScopeTenantID:   &tenantID,
		Category:        public.CategoryAccount,
		Severity:        public.SeverityWarning,
		Locale:          public.LocaleEnUS,
		Payload: public.SystemNoticeInboxPayload{
			Title: "Tenant notice",
			Body:  "Re-enabled at tenant scope.",
		},
	})
	if err != nil || tenantRes.Outcome != public.InboxOutcomeCreated || tenantRes.Item == nil {
		t.Fatalf("CreateTemplatedInboxItem(tenant override): res=%+v err=%v", tenantRes, err)
	}

	// 4. Required SECURITY item always persists regardless of preferences.
	secRes, err := svc.CreateTemplatedInboxItem(ctx, public.CreateTemplatedInboxItemInput{
		RecipientUserID: userID,
		Category:        public.CategorySecurity,
		Severity:        public.SeverityCritical,
		Locale:          public.LocaleEnUS,
		Payload: public.SecurityAlertInboxPayload{
			AlertKind:     public.SecurityAlertPasskeyAdded,
			OccurredAtUTC: "2026-12-07T12:00:00Z",
		},
	})
	if err != nil || secRes.Outcome != public.InboxOutcomeCreated || secRes.Item == nil {
		t.Fatalf("CreateTemplatedInboxItem(security): res=%+v err=%v", secRes, err)
	}

	// 5. Unread count, pagination, mark read, mark all read, delete.
	unread, err := svc.GetUnreadCount(ctx, userID, nil)
	if err != nil || unread != 3 {
		t.Fatalf("GetUnreadCount = (%d, %v), want (3, nil)", unread, err)
	}
	page1, err := svc.ListInboxItems(ctx, public.ListInboxItemsParams{
		RecipientUserID: userID,
		ReadState:       public.ReadStateUnread,
		PageSize:        2,
	})
	if err != nil || len(page1.Items) != 2 || page1.NextPageToken == "" || page1.PrevPageToken != "" {
		t.Fatalf("page1 = (%d items, next=%q, prev=%q, err=%v)", len(page1.Items), page1.NextPageToken, page1.PrevPageToken, err)
	}
	page2, err := svc.ListInboxItems(ctx, public.ListInboxItemsParams{
		RecipientUserID: userID,
		ReadState:       public.ReadStateUnread,
		PageSize:        2,
		PageToken:       page1.NextPageToken,
	})
	if err != nil || len(page2.Items) != 1 || page2.NextPageToken != "" || page2.PrevPageToken == "" {
		t.Fatalf("page2 = (%d items, next=%q, prev=%q, err=%v)", len(page2.Items), page2.NextPageToken, page2.PrevPageToken, err)
	}

	// Walk backward via PrevPageToken -> restores exact page1 order with empty PrevPageToken.
	backTo1, err := svc.ListInboxItems(ctx, public.ListInboxItemsParams{
		RecipientUserID: userID,
		ReadState:       public.ReadStateUnread,
		PageSize:        2,
		PageToken:       page2.PrevPageToken,
	})
	if err != nil || len(backTo1.Items) != 2 || backTo1.PrevPageToken != "" || backTo1.NextPageToken == "" {
		t.Fatalf("backTo1 = (%d items, next=%q, prev=%q, err=%v)", len(backTo1.Items), backTo1.NextPageToken, backTo1.PrevPageToken, err)
	}
	if backTo1.Items[0].ID != page1.Items[0].ID || backTo1.Items[1].ID != page1.Items[1].ID {
		t.Fatalf("backTo1 IDs = [%s, %s], want [%s, %s]", backTo1.Items[0].ID, backTo1.Items[1].ID, page1.Items[0].ID, page1.Items[1].ID)
	}

	// Replaying token across changed filter or different principal must fail AAD check.
	_, filterDriftErr := svc.ListInboxItems(ctx, public.ListInboxItemsParams{
		RecipientUserID: userID,
		ReadState:       public.ReadStateAll,
		PageSize:        2,
		PageToken:       page1.NextPageToken,
	})
	_ = apperrtest.RequireError(t, filterDriftErr, apperr.KindInvalidInput, pagination.CodeInvalidPageToken)
	_ = apperrtest.RequireViolation(t, filterDriftErr, "page_token", apperr.ViolationInvalidFormat)

	_, otherUserErr := svc.ListInboxItems(ctx, public.ListInboxItemsParams{
		RecipientUserID: uuid.NewV7(),
		ReadState:       public.ReadStateUnread,
		PageSize:        2,
		PageToken:       page1.NextPageToken,
	})
	_ = apperrtest.RequireError(t, otherUserErr, apperr.KindInvalidInput, pagination.CodeInvalidPageToken)

	markedItem, err := svc.MarkInboxItemRead(ctx, userID, res1.Item.ID)
	if err != nil || markedItem.ReadAt == nil {
		t.Fatalf("MarkInboxItemRead: item=%+v err=%v", markedItem, err)
	}
	markedCount, err := svc.MarkAllInboxRead(ctx, userID, nil)
	if err != nil || markedCount != 2 {
		t.Fatalf("MarkAllInboxRead = (%d, %v), want (2, nil)", markedCount, err)
	}
	if err := svc.DeleteInboxItem(ctx, userID, res1.Item.ID); err != nil {
		t.Fatalf("DeleteInboxItem: %v", err)
	}
	delErr := svc.DeleteInboxItem(ctx, userID, res1.Item.ID)
	_ = apperrtest.RequireError(t, delErr, apperr.KindNotFound, public.CodeInboxItemNotFound)
}

func TestPreferencesFailClosedTenantMembershipChecks(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	userID := uuid.NewV7()
	otherUserID := uuid.NewV7()
	tenantID := uuid.NewV7()

	t.Run("nil tenant reader fails closed instead of allowing access", func(t *testing.T) {
		t.Parallel()
		st := notiftest.NewMemStore()
		svc, _ := newTestInboxService(t, st, nil)

		_, getErr := svc.GetPreferences(ctx, userID, &tenantID)
		_ = apperrtest.RequireError(t, getErr, apperr.KindInternal, public.CodePreconditionFailed)

		_, updErr := svc.UpdatePreferences(ctx, userID, &tenantID, []public.ChannelPreferencePatch{{
			Category: public.CategoryAccount,
			Channel:  public.ChannelInApp,
			Enabled:  new(false),
		}})
		_ = apperrtest.RequireError(t, updErr, apperr.KindInternal, public.CodePreconditionFailed)

		_, resetErr := svc.ResetPreferences(ctx, userID, &tenantID, nil)
		_ = apperrtest.RequireError(t, resetErr, apperr.KindInternal, public.CodePreconditionFailed)

		// Global scope (nil tenant) still works without tenant reader.
		views, err := svc.GetPreferences(ctx, userID, nil)
		if err != nil || len(views) == 0 {
			t.Fatalf("GetPreferences(global) failed: views=%d err=%v", len(views), err)
		}
	})

	t.Run("rejects non-member inactive tenant and allows active non-owner member", func(t *testing.T) {
		t.Parallel()
		st := notiftest.NewMemStore()
		deletedTenantID := uuid.NewV7()
		tenants := notiftest.NewFakeTenantReader(
			iampub.TenantSummary{
				Tenant:       iampub.Tenant{ID: iampub.TenantIDFromUUID(tenantID), Status: iampub.TenantActive},
				PrimaryOwner: iampub.UserIDFromUUID(otherUserID),
			},
			iampub.TenantSummary{
				Tenant:       iampub.Tenant{ID: iampub.TenantIDFromUUID(deletedTenantID), Status: iampub.TenantDeleted},
				PrimaryOwner: iampub.UserIDFromUUID(userID),
			},
		)
		tenants.SetMember(iampub.TenantIDFromUUID(deletedTenantID), iampub.UserIDFromUUID(userID), true)
		svc, _ := newTestInboxService(t, st, tenants)

		// Non-member is denied even if tenant exists and is active.
		_, deniedErr := svc.GetPreferences(ctx, userID, &tenantID)
		_ = apperrtest.RequireError(t, deniedErr, apperr.KindPermissionDenied, authctx.CodeForbidden)

		// Inactive/deleted tenant is denied even for recorded members.
		_, deletedErr := svc.GetPreferences(ctx, userID, &deletedTenantID)
		_ = apperrtest.RequireError(t, deletedErr, apperr.KindPermissionDenied, authctx.CodeForbidden)

		// Unknown tenant is denied.
		unknownTenantID := uuid.NewV7()
		_, unknownErr := svc.GetPreferences(ctx, userID, &unknownTenantID)
		_ = apperrtest.RequireError(t, unknownErr, apperr.KindPermissionDenied, authctx.CodeForbidden)

		// Non-owner active member succeeds without ambient X-Tenant-Id context.
		tenants.SetMember(iampub.TenantIDFromUUID(tenantID), iampub.UserIDFromUUID(userID), true)
		if _, err := svc.GetPreferences(ctx, userID, &tenantID); err != nil {
			t.Fatalf("GetPreferences(non-owner member) failed: %v", err)
		}

		// Underlying membership check error fails closed.
		tenants.SetCheckErr(apperr.New(apperr.KindInternal, public.CodeStoreFailed, "iam store unavailable"))
		_, checkErr := svc.GetPreferences(ctx, userID, &tenantID)
		_ = apperrtest.RequireError(t, checkErr, apperr.KindInternal, public.CodeStoreFailed)
	})
}

func TestPreferences4NFNoCrossChannelContamination(t *testing.T) {
	t.Parallel()

	const chPush public.Channel = "push"
	ctx := t.Context()
	st := notiftest.NewMemStore()
	userID := uuid.NewV7()

	svc, rec := newTestInboxService(t, st, nil, notifspi.PreferenceChannel{
		Channel:        chPush,
		DefaultEnabled: true,
	})

	// 1. Update ONLY ACCOUNT/in_app = false -> push channel remains untouched.
	views, err := svc.UpdatePreferences(ctx, userID, nil, []public.ChannelPreferencePatch{{
		Category: public.CategoryAccount,
		Channel:  public.ChannelInApp,
		Enabled:  new(false),
	}})
	if err != nil {
		t.Fatalf("UpdatePreferences(in_app=false): %v", err)
	}
	assertChannelState(t, views, public.CategoryAccount, public.ChannelInApp, false, false)
	assertChannelState(t, views, public.CategoryAccount, chPush, true, true)
	assertChannelState(t, views, public.CategorySecurity, public.ChannelInApp, true, true)

	// 2. Update ONLY ACCOUNT/push = false -> in_app remains false (not reset/overwritten).
	views, err = svc.UpdatePreferences(ctx, userID, nil, []public.ChannelPreferencePatch{{
		Category: public.CategoryAccount,
		Channel:  chPush,
		Enabled:  new(false),
	}})
	if err != nil {
		t.Fatalf("UpdatePreferences(push=false): %v", err)
	}
	assertChannelState(t, views, public.CategoryAccount, public.ChannelInApp, false, false)
	assertChannelState(t, views, public.CategoryAccount, chPush, false, false)

	// 3. ResetPreferences for ACCOUNT only -> removes both ACCOUNT cells and records reset metrics.
	catAccount := public.CategoryAccount
	views, err = svc.ResetPreferences(ctx, userID, nil, &catAccount)
	if err != nil {
		t.Fatalf("ResetPreferences(ACCOUNT): %v", err)
	}
	assertChannelState(t, views, public.CategoryAccount, public.ChannelInApp, true, true)
	assertChannelState(t, views, public.CategoryAccount, chPush, true, true)
	if rec.PreferenceMutationCount(ports.PreferenceActionSet, chPush) != 1 ||
		rec.PreferenceMutationCount(ports.PreferenceActionReset, chPush) != 1 {
		t.Fatalf("unexpected mutation metrics for push channel")
	}

	// 4. SetChannelEnabled persists single-channel override cleanly and increments set metric.
	if err := svc.SetChannelEnabled(ctx, userID, nil, public.CategoryAccount, chPush, false); err != nil {
		t.Fatalf("SetChannelEnabled(push=false): %v", err)
	}
	enabled, readErr := svc.IsChannelEnabled(ctx, userID, nil, public.CategoryAccount, chPush)
	if readErr != nil || enabled {
		t.Fatalf("IsChannelEnabled after SetChannelEnabled = (%v, %v), want (false, nil)", enabled, readErr)
	}
	inAppEnabled, inAppErr := svc.IsChannelEnabled(ctx, userID, nil, public.CategoryAccount, public.ChannelInApp)
	if inAppErr != nil || !inAppEnabled {
		t.Fatalf("IsChannelEnabled(in_app) = (%v, %v), want (true, nil)", inAppEnabled, inAppErr)
	}
}

func TestInboxHybridRenderAtReadAndSnapshotFallback(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	st := notiftest.NewMemStore()
	eng, err := templates.NewEngine(templates.Options{AppName: "Memoh"})
	if err != nil {
		t.Fatalf("templates.NewEngine: %v", err)
	}
	userID := uuid.NewV7()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	sysReader := &dbtest.FakeSystemReadRunner{}
	users := notiftest.NewFakeDirectoryReader(iampub.User{
		ID:     iampub.UserIDFromUUID(userID),
		Locale: public.LocaleZhCN,
	}).WithSystemReader(sysReader)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	svc := inbox.New(inbox.Options{DefaultPageSize: 20, MaxPageSize: 50}, inbox.Dependencies{
		GlobalTx:     st.NewRollbackTransactor(),
		Store:        st,
		Templates:    eng,
		Categories:   domain.MustDefaultCategoryRegistry(),
		Channels:     domain.MustDefaultChannelRegistry(),
		Users:        users,
		CursorSealer: notiftest.NewTestCursorSealer(),
		Logger:       logger,
		Now:          func() time.Time { return now },
	})

	// 1. Free-text item persists empty template metadata and skips DirectoryReader lookups on read.
	freeRes, err := svc.CreateInboxItem(ctx, public.CreateInboxItemInput{
		RecipientUserID: userID,
		Category:        public.CategoryAccount,
		Severity:        public.SeverityInfo,
		Locale:          public.LocaleEnUS,
		Title:           "Free-text snapshot",
		Body:            "Exact body preserved.",
	})
	if err != nil || freeRes.Item == nil {
		t.Fatalf("CreateInboxItem(free-text): res=%+v err=%v", freeRes, err)
	}
	freePage, err := svc.ListInboxItems(ctx, public.ListInboxItemsParams{RecipientUserID: userID, PageSize: 10})
	if err != nil || len(freePage.Items) != 1 {
		t.Fatalf("ListInboxItems(free-text only): page=%+v err=%v", freePage, err)
	}
	if freePage.Items[0].Title != "Free-text snapshot" || freePage.Items[0].Locale != public.LocaleEnUS {
		t.Fatalf("free-text snapshot altered: %+v", freePage.Items[0])
	}
	if users.LookupCount() != 0 {
		t.Fatalf("expected 0 DirectoryReader lookups when page has only free-text items, got %d", users.LookupCount())
	}

	// 2. Templated item persists template_id + template_params alongside write-time en-US snapshot.
	tplRes, err := svc.CreateTemplatedInboxItem(ctx, public.CreateTemplatedInboxItemInput{
		RecipientUserID: userID,
		Category:        public.CategorySecurity,
		Severity:        public.SeverityWarning,
		Locale:          public.LocaleEnUS,
		Payload: public.SecurityAlertInboxPayload{
			AlertKind:     public.SecurityAlertPasskeyAdded,
			OccurredAtUTC: "2026-12-07T12:00:00Z",
		},
	})
	if err != nil || tplRes.Item == nil {
		t.Fatalf("CreateTemplatedInboxItem: res=%+v err=%v", tplRes, err)
	}
	storedRows := st.StoredInboxItems()
	var persistedTpl *ports.StoredInboxItem
	var persistedFree *ports.StoredInboxItem
	for i := range storedRows {
		switch storedRows[i].Item.ID {
		case tplRes.Item.ID:
			persistedTpl = &storedRows[i]
		case freeRes.Item.ID:
			persistedFree = &storedRows[i]
		}
	}
	if persistedFree == nil || persistedFree.TemplateID != "" || len(persistedFree.TemplateParams) != 0 {
		t.Fatalf("expected empty template metadata on free-text row, got %+v", persistedFree)
	}
	if persistedTpl == nil || persistedTpl.TemplateID != public.TemplateInboxSecurityAlertV1 || len(persistedTpl.TemplateParams) == 0 {
		t.Fatalf("expected persisted template metadata on templated row, got %+v", persistedTpl)
	}

	// 3. Reading with explicit request locale re-renders templated item on the fly while preserving free-text snapshot.
	enTitle := tplRes.Item.Title
	jaCtx := i18n.WithLocale(ctx, public.LocaleJaJP)
	jaPage, err := svc.ListInboxItems(jaCtx, public.ListInboxItemsParams{RecipientUserID: userID, PageSize: 10})
	if err != nil || len(jaPage.Items) != 2 {
		t.Fatalf("ListInboxItems(ja-JP): page=%+v err=%v", jaPage, err)
	}
	jaTpl := findInboxItemByID(t, jaPage.Items, tplRes.Item.ID)
	jaFree := findInboxItemByID(t, jaPage.Items, freeRes.Item.ID)
	if jaTpl.Locale != public.LocaleJaJP || jaTpl.Title == "" || jaTpl.Title == enTitle {
		t.Fatalf("expected ja-JP re-rendered title distinct from en-US (%q), got %+v", enTitle, jaTpl)
	}
	if jaFree.Locale != public.LocaleEnUS || jaFree.Title != "Free-text snapshot" {
		t.Fatalf("expected free-text snapshot unchanged under ja-JP read, got %+v", jaFree)
	}
	if users.LookupCount() != 0 {
		t.Fatalf("expected 0 DirectoryReader lookups when context locale is set, got %d", users.LookupCount())
	}

	// 4. Reading without context locale falls back to persisted user profile locale (zh-CN) outside open tx.
	zhPage, err := svc.ListInboxItems(ctx, public.ListInboxItemsParams{RecipientUserID: userID, PageSize: 10})
	if err != nil {
		t.Fatalf("ListInboxItems(profile locale fallback): %v", err)
	}
	zhTpl := findInboxItemByID(t, zhPage.Items, tplRes.Item.ID)
	if zhTpl.Locale != public.LocaleZhCN || zhTpl.Title == enTitle || zhTpl.Title == jaTpl.Title {
		t.Fatalf("expected zh-CN profile locale re-render distinct from en/ja, got %+v", zhTpl)
	}
	if users.LookupCount() != 1 {
		t.Fatalf("expected 1 DirectoryReader lookup for profile locale fallback, got %d", users.LookupCount())
	}

	// 5. MarkInboxItemRead also re-renders templated item in caller's active locale.
	hkItem, err := svc.MarkInboxItemRead(i18n.WithLocale(ctx, public.LocaleZhHK), userID, tplRes.Item.ID)
	if err != nil {
		t.Fatalf("MarkInboxItemRead(zh-HK): %v", err)
	}
	if hkItem.Locale != public.LocaleZhHK || hkItem.ReadAt == nil || hkItem.Title == enTitle {
		t.Fatalf("expected zh-HK re-rendered read item, got %+v", hkItem)
	}

	// 6. Retired template_id and corrupt template_params transparently fall back to DB snapshot with structured warn logs.
	retiredID := public.NewInboxItemID()
	corruptID := public.NewInboxItemID()
	st.SeedStoredInboxItems(
		ports.StoredInboxItem{
			Item: public.InboxItem{
				ID:              retiredID,
				RecipientUserID: userID,
				Category:        public.CategoryAccount,
				Severity:        public.SeverityInfo,
				Locale:          public.LocaleEnUS,
				Title:           "Retired Snapshot Title",
				Body:            "Retired Snapshot Body",
				CreatedAt:       now.Add(time.Second),
			},
			TemplateID:     "inbox.retired_legacy.v1",
			TemplateParams: []byte(`{"foo":"bar"}`),
		},
		ports.StoredInboxItem{
			Item: public.InboxItem{
				ID:              corruptID,
				RecipientUserID: userID,
				Category:        public.CategorySecurity,
				Severity:        public.SeverityWarning,
				Locale:          public.LocaleEnUS,
				Title:           "Corrupt Snapshot Title",
				Body:            "Corrupt Snapshot Body",
				CreatedAt:       now.Add(2 * time.Second),
			},
			TemplateID:     public.TemplateInboxSecurityAlertV1,
			TemplateParams: []byte(`{"alert_kind":"removed_variant"}`),
		},
	)

	logBuf.Reset()
	fallbackPage, err := svc.ListInboxItems(i18n.WithLocale(ctx, public.LocaleJaJP), public.ListInboxItemsParams{
		RecipientUserID: userID,
		PageSize:        10,
	})
	if err != nil {
		t.Fatalf("ListInboxItems(fallback) must never fail: %v", err)
	}
	gotRetired := findInboxItemByID(t, fallbackPage.Items, retiredID)
	if gotRetired.Locale != public.LocaleEnUS || gotRetired.Title != "Retired Snapshot Title" || gotRetired.Body != "Retired Snapshot Body" {
		t.Fatalf("retired template did not fall back to snapshot: %+v", gotRetired)
	}
	gotCorrupt := findInboxItemByID(t, fallbackPage.Items, corruptID)
	if gotCorrupt.Locale != public.LocaleEnUS || gotCorrupt.Title != "Corrupt Snapshot Title" || gotCorrupt.Body != "Corrupt Snapshot Body" {
		t.Fatalf("corrupt params did not fall back to snapshot: %+v", gotCorrupt)
	}

	assertFallbackWarnLog(t, logBuf.String(), retiredID.String(), "inbox.retired_legacy.v1", public.LocaleJaJP)
	assertFallbackWarnLog(t, logBuf.String(), corruptID.String(), public.TemplateInboxSecurityAlertV1, public.LocaleJaJP)
}

func TestCreateTemplatedInboxItemResolvesRecipientLocaleOutsideTx(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	st := notiftest.NewMemStore()
	eng, err := templates.NewEngine(templates.Options{AppName: "Memoh"})
	if err != nil {
		t.Fatalf("templates.NewEngine: %v", err)
	}
	userID := uuid.NewV7()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	sysReader := &dbtest.FakeSystemReadRunner{}
	users := notiftest.NewFakeDirectoryReader(iampub.User{
		ID:     iampub.UserIDFromUUID(userID),
		Locale: public.LocaleZhCN,
	}).WithSystemReader(sysReader)

	txRunner := st.NewRollbackTransactor()
	svc := inbox.New(inbox.Options{}, inbox.Dependencies{
		GlobalTx:     txRunner,
		Store:        st,
		Templates:    eng,
		Categories:   domain.MustDefaultCategoryRegistry(),
		Channels:     domain.MustDefaultChannelRegistry(),
		Users:        users,
		CursorSealer: notiftest.NewTestCursorSealer(),
		Now:          func() time.Time { return now },
	})

	// 1. Omitted Locale resolves recipient's persisted user locale (zh-CN) outside the write tx.
	res, err := svc.CreateTemplatedInboxItem(ctx, public.CreateTemplatedInboxItemInput{
		RecipientUserID: userID,
		Category:        public.CategorySecurity,
		Severity:        public.SeverityWarning,
		Payload: public.SecurityAlertInboxPayload{
			AlertKind:     public.SecurityAlertPasskeyAdded,
			OccurredAtUTC: "2026-12-08T12:00:00Z",
		},
	})
	if err != nil || res.Item == nil {
		t.Fatalf("CreateTemplatedInboxItem(omitted locale): res=%+v err=%v", res, err)
	}
	if res.Item.Locale != public.LocaleZhCN {
		t.Fatalf("expected persisted snapshot locale zh-CN, got %q (title=%q)", res.Item.Locale, res.Item.Title)
	}
	if users.LookupCount() != 1 {
		t.Fatalf("expected 1 DirectoryReader lookup for omitted write locale, got %d", users.LookupCount())
	}

	// 2. Explicit Locale overrides recipient profile locale without issuing a DirectoryReader lookup.
	explicitRes, err := svc.CreateTemplatedInboxItem(ctx, public.CreateTemplatedInboxItemInput{
		RecipientUserID: userID,
		Category:        public.CategorySecurity,
		Severity:        public.SeverityWarning,
		Locale:          public.LocaleJaJP,
		Payload: public.SecurityAlertInboxPayload{
			AlertKind:     public.SecurityAlertPasskeyAdded,
			OccurredAtUTC: "2026-12-08T12:00:00Z",
		},
	})
	if err != nil || explicitRes.Item == nil {
		t.Fatalf("CreateTemplatedInboxItem(explicit locale): res=%+v err=%v", explicitRes, err)
	}
	if explicitRes.Item.Locale != public.LocaleJaJP || explicitRes.Item.Title == res.Item.Title {
		t.Fatalf("expected explicit ja-JP snapshot distinct from zh-CN, got %+v", explicitRes.Item)
	}
	if users.LookupCount() != 1 {
		t.Fatalf("expected explicit write locale to skip DirectoryReader lookup, got %d", users.LookupCount())
	}

	// 3. CreateTemplatedInboxItemInTx stays transaction-safe: omitted Locale falls back to DefaultLocale without IAM lookup.
	var inTxRes public.CreateInboxItemResult
	if txErr := txRunner.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var createErr error
		inTxRes, createErr = svc.CreateTemplatedInboxItemInTx(txCtx, tx, public.CreateTemplatedInboxItemInput{
			RecipientUserID: userID,
			Category:        public.CategorySecurity,
			Severity:        public.SeverityWarning,
			Payload: public.SecurityAlertInboxPayload{
				AlertKind:     public.SecurityAlertPasskeyAdded,
				OccurredAtUTC: "2026-12-08T12:00:00Z",
			},
		})
		return createErr
	}); txErr != nil || inTxRes.Item == nil {
		t.Fatalf("CreateTemplatedInboxItemInTx(omitted locale): res=%+v err=%v", inTxRes, txErr)
	}
	if inTxRes.Item.Locale != public.LocaleEnUS {
		t.Fatalf("expected InTx omitted locale fallback en-US, got %q", inTxRes.Item.Locale)
	}
	if users.LookupCount() != 1 {
		t.Fatalf("expected 0 DirectoryReader lookups inside CreateTemplatedInboxItemInTx, got %d", users.LookupCount())
	}
}

func findInboxItemByID(t *testing.T, items []public.InboxItem, id public.InboxItemID) public.InboxItem {
	t.Helper()
	for _, it := range items {
		if it.ID == id {
			return it
		}
	}
	t.Fatalf("inbox item %s not found in page of %d items", id, len(items))
	return public.InboxItem{}
}

func assertFallbackWarnLog(t *testing.T, rawLogs, wantItemID, wantTemplateID, wantLocale string) {
	t.Helper()
	for line := range strings.SplitSeq(strings.TrimSpace(rawLogs), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal log line %q: %v", line, err)
		}
		if rec["msg"] == "notifications_inbox_render_at_read_fallback" &&
			rec["level"] == "WARN" &&
			rec["inbox_item_id"] == wantItemID &&
			rec["template_id"] == wantTemplateID &&
			rec["requested_locale"] == wantLocale &&
			rec["error"] != "" {
			return
		}
	}
	t.Fatalf("missing structured fallback warn log for item=%s template=%s locale=%s in:\n%s",
		wantItemID, wantTemplateID, wantLocale, rawLogs)
}

func assertChannelState(
	t *testing.T,
	views []public.CategoryPreferenceView,
	cat public.Category,
	ch public.Channel,
	wantEnabled, wantInherited bool,
) {
	t.Helper()
	for _, v := range views {
		if v.Category != cat {
			continue
		}
		for _, cv := range v.Channels {
			if cv.Channel == ch {
				if cv.Enabled != wantEnabled || cv.Inherited != wantInherited {
					t.Fatalf("(%s, %s) = (enabled=%v, inherited=%v), want (%v, %v)",
						cat, ch, cv.Enabled, cv.Inherited, wantEnabled, wantInherited)
				}
				return
			}
		}
	}
	t.Fatalf("channel view (%s, %s) not found", cat, ch)
}
