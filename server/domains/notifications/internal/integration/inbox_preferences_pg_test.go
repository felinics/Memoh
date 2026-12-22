package integration_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"go.opentelemetry.io/otel/attribute"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	notificationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/notiftest"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/store"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestInboxCreationDedupPreferenceEnforcementAndPaginationOnPostgres(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	userID := uuid.NewV7()
	otherUserID := uuid.NewV7()
	tenantID := uuid.NewV7()
	tenants := notiftest.NewFakeTenantReader(iampub.TenantSummary{
		Tenant:       iampub.Tenant{ID: iampub.TenantIDFromUUID(tenantID), Status: iampub.TenantActive},
		PrimaryOwner: iampub.UserIDFromUUID(userID),
	})
	tenants.SetMember(iampub.TenantIDFromUUID(tenantID), iampub.UserIDFromUUID(userID), true)

	baseTime := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	var tick atomic.Int64
	h := newPGHarness(t, pgHarnessOptions{
		tenants: tenants,
		now: func() time.Time {
			return baseTime.Add(time.Duration(tick.Add(1)) * time.Second)
		},
	})

	// 1. Create and deduplicate by DedupKey.
	res1, err := h.svc.CreateInboxItem(ctx, public.CreateInboxItemInput{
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

	res2, err := h.svc.CreateInboxItem(ctx, public.CreateInboxItemInput{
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
	if setErr := h.svc.SetChannelEnabled(ctx, userID, nil, public.CategoryAccount, public.ChannelInApp, false); setErr != nil {
		t.Fatalf("SetChannelEnabled(ACCOUNT, in_app, false): %v", setErr)
	}
	skipped, err := h.svc.CreateInboxItem(ctx, public.CreateInboxItemInput{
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
	if got := h.prov.CounterInt64(t, "notifications.inbox.items",
		attribute.String("category", "ACCOUNT"),
		attribute.String("outcome", "skipped_by_preference"),
	); got != 1 {
		t.Fatalf("skipped metric count = %d, want 1", got)
	}

	// 3. Tenant override re-enables ACCOUNT/in_app for tenantID -> tenant-scoped item is created.
	if setErr := h.svc.SetChannelEnabled(ctx, userID, &tenantID, public.CategoryAccount, public.ChannelInApp, true); setErr != nil {
		t.Fatalf("SetChannelEnabled(tenant, ACCOUNT, in_app, true): %v", setErr)
	}
	tenantRes, err := h.svc.CreateTemplatedInboxItem(ctx, public.CreateTemplatedInboxItemInput{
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
	secRes, err := h.svc.CreateTemplatedInboxItem(ctx, public.CreateTemplatedInboxItemInput{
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

	// 5. Unread count (all & tenant-scoped), forward/backward keyset pagination, AAD drift, mark read, delete.
	unread, err := h.svc.GetUnreadCount(ctx, userID, nil)
	if err != nil || unread != 3 {
		t.Fatalf("GetUnreadCount(all) = (%d, %v), want (3, nil)", unread, err)
	}
	tenantUnread, err := h.svc.GetUnreadCount(ctx, userID, &tenantID)
	if err != nil || tenantUnread != 2 {
		t.Fatalf("GetUnreadCount(tenant) = (%d, %v), want (2, nil)", tenantUnread, err)
	}

	page1, err := h.svc.ListInboxItems(ctx, public.ListInboxItemsParams{
		RecipientUserID: userID,
		ReadState:       public.ReadStateUnread,
		PageSize:        2,
	})
	if err != nil || len(page1.Items) != 2 || page1.NextPageToken == "" || page1.PrevPageToken != "" {
		t.Fatalf("page1 = (%d items, next=%q, prev=%q, err=%v)", len(page1.Items), page1.NextPageToken, page1.PrevPageToken, err)
	}
	page2, err := h.svc.ListInboxItems(ctx, public.ListInboxItemsParams{
		RecipientUserID: userID,
		ReadState:       public.ReadStateUnread,
		PageSize:        2,
		PageToken:       page1.NextPageToken,
	})
	if err != nil || len(page2.Items) != 1 || page2.NextPageToken != "" || page2.PrevPageToken == "" {
		t.Fatalf("page2 = (%d items, next=%q, prev=%q, err=%v)", len(page2.Items), page2.NextPageToken, page2.PrevPageToken, err)
	}

	// Walk backward via PrevPageToken -> restores exact page1 order with empty PrevPageToken.
	backTo1, err := h.svc.ListInboxItems(ctx, public.ListInboxItemsParams{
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
	_, filterDriftErr := h.svc.ListInboxItems(ctx, public.ListInboxItemsParams{
		RecipientUserID: userID,
		ReadState:       public.ReadStateAll,
		PageSize:        2,
		PageToken:       page1.NextPageToken,
	})
	_ = apperrtest.RequireError(t, filterDriftErr, apperr.KindInvalidInput, pagination.CodeInvalidPageToken)
	_ = apperrtest.RequireViolation(t, filterDriftErr, "page_token", apperr.ViolationInvalidFormat)

	_, otherUserErr := h.svc.ListInboxItems(ctx, public.ListInboxItemsParams{
		RecipientUserID: otherUserID,
		ReadState:       public.ReadStateUnread,
		PageSize:        2,
		PageToken:       page1.NextPageToken,
	})
	_ = apperrtest.RequireError(t, otherUserErr, apperr.KindInvalidInput, pagination.CodeInvalidPageToken)

	// Other user cannot mark or delete userID's item under FORCE RLS.
	_, crossMarkErr := h.svc.MarkInboxItemRead(ctx, otherUserID, res1.Item.ID)
	_ = apperrtest.RequireError(t, crossMarkErr, apperr.KindNotFound, public.CodeInboxItemNotFound)
	crossDelErr := h.svc.DeleteInboxItem(ctx, otherUserID, res1.Item.ID)
	_ = apperrtest.RequireError(t, crossDelErr, apperr.KindNotFound, public.CodeInboxItemNotFound)

	markedItem, err := h.svc.MarkInboxItemRead(ctx, userID, res1.Item.ID)
	if err != nil || markedItem.ReadAt == nil {
		t.Fatalf("MarkInboxItemRead: item=%+v err=%v", markedItem, err)
	}
	markedCount, err := h.svc.MarkAllInboxRead(ctx, userID, nil)
	if err != nil || markedCount != 2 {
		t.Fatalf("MarkAllInboxRead = (%d, %v), want (2, nil)", markedCount, err)
	}
	if err := h.svc.DeleteInboxItem(ctx, userID, res1.Item.ID); err != nil {
		t.Fatalf("DeleteInboxItem: %v", err)
	}
	delErr := h.svc.DeleteInboxItem(ctx, userID, res1.Item.ID)
	_ = apperrtest.RequireError(t, delErr, apperr.KindNotFound, public.CodeInboxItemNotFound)
}

func TestPreferencesFailClosedTenantMembershipAnd4NFIsolationOnPostgres(t *testing.T) {
	t.Parallel()

	const chPush public.Channel = "push"
	ctx := t.Context()
	userID := uuid.NewV7()
	otherUserID := uuid.NewV7()
	tenantID := uuid.NewV7()

	// Nil tenant reader allows global scope while failing closed on tenant scope.
	nilTenantHarness := newPGHarness(t, pgHarnessOptions{})
	if views, err := nilTenantHarness.svc.GetPreferences(ctx, userID, nil); err != nil || len(views) == 0 {
		t.Fatalf("GetPreferences(global with nil Tenants) failed: views=%d err=%v", len(views), err)
	}

	tenants := notiftest.NewFakeTenantReader(iampub.TenantSummary{
		Tenant:       iampub.Tenant{ID: iampub.TenantIDFromUUID(tenantID), Status: iampub.TenantActive},
		PrimaryOwner: iampub.UserIDFromUUID(otherUserID),
	})
	tenants.SetMember(iampub.TenantIDFromUUID(tenantID), iampub.UserIDFromUUID(userID), true)

	h := newPGHarness(t, pgHarnessOptions{
		tenants: tenants,
		extraChannels: []notifspi.PreferenceChannel{{
			Channel:        chPush,
			DefaultEnabled: true,
		}},
	})

	// Non-owner active member succeeds at tenant scope without ambient X-Tenant-Id context.
	if _, err := h.svc.GetPreferences(ctx, userID, &tenantID); err != nil {
		t.Fatalf("GetPreferences(non-owner active member): %v", err)
	}

	// 1. Update ONLY ACCOUNT/in_app = false -> push channel remains untouched.
	views, err := h.svc.UpdatePreferences(ctx, userID, nil, []public.ChannelPreferencePatch{{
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
	views, err = h.svc.UpdatePreferences(ctx, userID, nil, []public.ChannelPreferencePatch{{
		Category: public.CategoryAccount,
		Channel:  chPush,
		Enabled:  new(false),
	}})
	if err != nil {
		t.Fatalf("UpdatePreferences(push=false): %v", err)
	}
	assertChannelState(t, views, public.CategoryAccount, public.ChannelInApp, false, false)
	assertChannelState(t, views, public.CategoryAccount, chPush, false, false)

	// 3. ResetPreferences for ACCOUNT only -> removes both ACCOUNT cells and records real OTel reset metrics.
	catAccount := public.CategoryAccount
	views, err = h.svc.ResetPreferences(ctx, userID, nil, &catAccount)
	if err != nil {
		t.Fatalf("ResetPreferences(ACCOUNT): %v", err)
	}
	assertChannelState(t, views, public.CategoryAccount, public.ChannelInApp, true, true)
	assertChannelState(t, views, public.CategoryAccount, chPush, true, true)

	if gotSet := h.prov.CounterInt64(t, "notifications.preferences.mutations",
		attribute.String("action", "set"),
		attribute.String("channel", string(chPush)),
	); gotSet != 1 {
		t.Fatalf("notifications.preferences.mutations set/push = %d, want 1", gotSet)
	}
	if gotReset := h.prov.CounterInt64(t, "notifications.preferences.mutations",
		attribute.String("action", "reset"),
		attribute.String("channel", string(chPush)),
	); gotReset != 1 {
		t.Fatalf("notifications.preferences.mutations reset/push = %d, want 1", gotReset)
	}

	// 4. SetChannelEnabled persists single-channel override cleanly without touching sibling channel.
	if err := h.svc.SetChannelEnabled(ctx, userID, nil, public.CategoryAccount, chPush, false); err != nil {
		t.Fatalf("SetChannelEnabled(push=false): %v", err)
	}
	enabled, readErr := h.svc.IsChannelEnabled(ctx, userID, nil, public.CategoryAccount, chPush)
	if readErr != nil || enabled {
		t.Fatalf("IsChannelEnabled(push) = (%v, %v), want (false, nil)", enabled, readErr)
	}
	inAppEnabled, inAppErr := h.svc.IsChannelEnabled(ctx, userID, nil, public.CategoryAccount, public.ChannelInApp)
	if inAppErr != nil || !inAppEnabled {
		t.Fatalf("IsChannelEnabled(in_app) = (%v, %v), want (true, nil)", inAppEnabled, inAppErr)
	}
}

func TestInboxHybridRenderAtReadSnapshotFallbackAndLocaleResolutionOnPostgres(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	userID := uuid.NewV7()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	users := notiftest.NewFakeDirectoryReader(iampub.User{
		ID:     iampub.UserIDFromUUID(userID),
		Locale: public.LocaleZhCN,
	})

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	h := newPGHarness(t, pgHarnessOptions{
		users:  users,
		logger: logger,
		now:    func() time.Time { return now },
	})
	users.WithSystemReader(h.pools.Worker)

	// 1. Free-text item persists NULL template metadata and skips DirectoryReader lookups on read.
	freeRes, err := h.svc.CreateInboxItem(ctx, public.CreateInboxItemInput{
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
	freePage, err := h.svc.ListInboxItems(ctx, public.ListInboxItemsParams{RecipientUserID: userID, PageSize: 10})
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
	tplRes, err := h.svc.CreateTemplatedInboxItem(ctx, public.CreateTemplatedInboxItemInput{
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
		t.Fatalf("store.ListInboxItems: %v", readErr)
	}
	var persistedTpl, persistedFree *store.StoredInboxItem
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
	jaPage, err := h.svc.ListInboxItems(jaCtx, public.ListInboxItemsParams{RecipientUserID: userID, PageSize: 10})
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
	zhPage, err := h.svc.ListInboxItems(ctx, public.ListInboxItemsParams{RecipientUserID: userID, PageSize: 10})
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
	hkItem, err := h.svc.MarkInboxItemRead(i18n.WithLocale(ctx, public.LocaleZhHK), userID, tplRes.Item.ID)
	if err != nil {
		t.Fatalf("MarkInboxItemRead(zh-HK): %v", err)
	}
	if hkItem.Locale != public.LocaleZhHK || hkItem.ReadAt == nil || hkItem.Title == enTitle {
		t.Fatalf("expected zh-HK re-rendered read item, got %+v", hkItem)
	}

	// 6. Retired template_id and corrupt template_params fall back to DB snapshot with structured warn logs.
	retiredID := public.NewInboxItemID()
	corruptID := public.NewInboxItemID()
	seedUserInboxAndPrefs(ctx, t, h.pools, h.store, userID, []store.StoredInboxItem{
		{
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
		{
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
	}, nil)

	logBuf.Reset()
	fallbackPage, err := h.svc.ListInboxItems(i18n.WithLocale(ctx, public.LocaleJaJP), public.ListInboxItemsParams{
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

	// 7. CreateTemplatedInboxItem with omitted locale resolves recipient profile locale (zh-CN) outside write tx;
	// explicit locale skips lookup; CreateTemplatedInboxItemInTx stays tx-safe with en-US default.
	omittedRes, err := h.svc.CreateTemplatedInboxItem(ctx, public.CreateTemplatedInboxItemInput{
		RecipientUserID: userID,
		Category:        public.CategorySecurity,
		Severity:        public.SeverityWarning,
		Payload: public.SecurityAlertInboxPayload{
			AlertKind:     public.SecurityAlertPasskeyAdded,
			OccurredAtUTC: "2026-12-08T12:00:00Z",
		},
	})
	if err != nil || omittedRes.Item == nil || omittedRes.Item.Locale != public.LocaleZhCN {
		t.Fatalf("CreateTemplatedInboxItem(omitted locale): res=%+v err=%v", omittedRes, err)
	}
	if users.LookupCount() != 2 {
		t.Fatalf("expected 2 total DirectoryReader lookups after omitted write locale, got %d", users.LookupCount())
	}

	explicitRes, err := h.svc.CreateTemplatedInboxItem(ctx, public.CreateTemplatedInboxItemInput{
		RecipientUserID: userID,
		Category:        public.CategorySecurity,
		Severity:        public.SeverityWarning,
		Locale:          public.LocaleJaJP,
		Payload: public.SecurityAlertInboxPayload{
			AlertKind:     public.SecurityAlertPasskeyAdded,
			OccurredAtUTC: "2026-12-08T12:00:00Z",
		},
	})
	if err != nil || explicitRes.Item == nil || explicitRes.Item.Locale != public.LocaleJaJP || explicitRes.Item.Title == omittedRes.Item.Title {
		t.Fatalf("CreateTemplatedInboxItem(explicit locale): res=%+v err=%v", explicitRes, err)
	}
	if users.LookupCount() != 2 {
		t.Fatalf("expected explicit write locale to skip DirectoryReader lookup, got %d", users.LookupCount())
	}

	var inTxRes public.CreateInboxItemResult
	if txErr := h.pools.App.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var createErr error
		inTxRes, createErr = h.svc.CreateTemplatedInboxItemInTx(txCtx, tx, public.CreateTemplatedInboxItemInput{
			RecipientUserID: userID,
			Category:        public.CategorySecurity,
			Severity:        public.SeverityWarning,
			Payload: public.SecurityAlertInboxPayload{
				AlertKind:     public.SecurityAlertPasskeyAdded,
				OccurredAtUTC: "2026-12-08T12:00:00Z",
			},
		})
		return createErr
	}); txErr != nil || inTxRes.Item == nil || inTxRes.Item.Locale != public.LocaleEnUS {
		t.Fatalf("CreateTemplatedInboxItemInTx(omitted locale): res=%+v err=%v", inTxRes, txErr)
	}
	if users.LookupCount() != 2 {
		t.Fatalf("expected 0 DirectoryReader lookups inside CreateTemplatedInboxItemInTx, got %d", users.LookupCount())
	}
}

func TestTransportAcceptLanguageRenderAtReadEndToEndOnPostgres(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	userID := uuid.NewV7()
	tenantID := uuid.NewV7()
	h := newPGHarness(t, pgHarnessOptions{})

	created, err := h.svc.CreateTemplatedInboxItem(ctx, public.CreateTemplatedInboxItemInput{
		RecipientUserID: userID,
		Category:        public.CategorySecurity,
		Severity:        public.SeverityWarning,
		Locale:          public.LocaleEnUS,
		Payload: public.SecurityAlertInboxPayload{
			AlertKind:     public.SecurityAlertPasskeyAdded,
			OccurredAtUTC: "2026-12-07T12:00:00Z",
		},
	})
	if err != nil || created.Item == nil {
		t.Fatalf("CreateTemplatedInboxItem: res=%+v err=%v", created, err)
	}

	handler := transport.NewHandler(h.svc, nil)
	srv := rpckittest.NewEdgeServer(
		t,
		handler.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithStaticAuth(authctxtest.Customer(userID, tenantID, public.PermInboxRead, public.PermInboxWrite)),
	)
	cli := notificationsv1connect.NewNotificationServiceClient(srv.ConnectClient())

	ctxZh, infoZh := connect.NewClientContext(ctx)
	infoZh.RequestHeader().Set(httpkit.HeaderAcceptLanguage, "zh-CN,zh;q=0.9")
	respZh, err := cli.ListInboxItems(ctxZh, &notificationsv1.ListInboxItemsRequest{PageSize: 10})
	if err != nil || len(respZh.GetItems()) != 1 {
		t.Fatalf("ListInboxItems(zh-CN): resp=%+v err=%v", respZh, err)
	}
	itemZh := respZh.GetItems()[0]
	if itemZh.GetLocale() != public.LocaleZhCN || itemZh.GetTitle() == created.Item.Title {
		t.Fatalf("expected zh-CN re-render distinct from en-US (%q), got %+v", created.Item.Title, itemZh)
	}

	ctxJa, infoJa := connect.NewClientContext(ctx)
	infoJa.RequestHeader().Set(httpkit.HeaderAcceptLanguage, "ja-JP,ja;q=0.9")
	markRespJa, err := cli.MarkInboxItemRead(ctxJa, &notificationsv1.MarkInboxItemReadRequest{ItemId: created.Item.ID.String()})
	if err != nil {
		t.Fatalf("MarkInboxItemRead(ja-JP): %v", err)
	}
	itemJa := markRespJa.GetItem()
	if itemJa.GetLocale() != public.LocaleJaJP || itemJa.GetTitle() == itemZh.GetTitle() || itemJa.GetTitle() == created.Item.Title {
		t.Fatalf("expected ja-JP re-render distinct from en-US/zh-CN, got %+v", itemJa)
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
