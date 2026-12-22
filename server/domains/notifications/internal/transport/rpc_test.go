package transport_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	notificationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type stubInboxService struct {
	unreadCount int64
	listPage    public.InboxItemPage
	markItem    public.InboxItem
	markAllCnt  int64
	prefs       []public.CategoryPreferenceView

	lastUserID        uuid.UUID
	lastScopeTenantID *uuid.UUID
	lastListParams    public.ListInboxItemsParams
	lastItemID        public.InboxItemID
	lastPatches       []public.ChannelPreferencePatch
	lastResetCategory *public.Category
	lastLocale        string
}

func (s *stubInboxService) GetUnreadCount(_ context.Context, userID uuid.UUID, scopeTenantID *uuid.UUID) (int64, error) {
	s.lastUserID = userID
	s.lastScopeTenantID = scopeTenantID
	return s.unreadCount, nil
}

func (s *stubInboxService) ListInboxItems(ctx context.Context, params public.ListInboxItemsParams) (public.InboxItemPage, error) {
	s.lastListParams = params
	s.lastLocale, _ = i18n.LocaleFromContext(ctx)
	return s.listPage, nil
}

func (s *stubInboxService) MarkInboxItemRead(ctx context.Context, userID uuid.UUID, itemID public.InboxItemID) (public.InboxItem, error) {
	s.lastUserID = userID
	s.lastItemID = itemID
	s.lastLocale, _ = i18n.LocaleFromContext(ctx)
	return s.markItem, nil
}

func (s *stubInboxService) MarkAllInboxRead(_ context.Context, userID uuid.UUID, scopeTenantID *uuid.UUID) (int64, error) {
	s.lastUserID = userID
	s.lastScopeTenantID = scopeTenantID
	return s.markAllCnt, nil
}

func (s *stubInboxService) DeleteInboxItem(_ context.Context, userID uuid.UUID, itemID public.InboxItemID) error {
	s.lastUserID = userID
	s.lastItemID = itemID
	return nil
}

func (s *stubInboxService) GetPreferences(_ context.Context, userID uuid.UUID, scopeTenantID *uuid.UUID) ([]public.CategoryPreferenceView, error) {
	s.lastUserID = userID
	s.lastScopeTenantID = scopeTenantID
	return s.prefs, nil
}

func (s *stubInboxService) UpdatePreferences(
	_ context.Context,
	userID uuid.UUID,
	scopeTenantID *uuid.UUID,
	patches []public.ChannelPreferencePatch,
) ([]public.CategoryPreferenceView, error) {
	s.lastUserID = userID
	s.lastScopeTenantID = scopeTenantID
	s.lastPatches = patches
	return s.prefs, nil
}

func (s *stubInboxService) ResetPreferences(
	_ context.Context,
	userID uuid.UUID,
	scopeTenantID *uuid.UUID,
	category *public.Category,
) ([]public.CategoryPreferenceView, error) {
	s.lastUserID = userID
	s.lastScopeTenantID = scopeTenantID
	s.lastResetCategory = category
	return s.prefs, nil
}

func customerCtx(ctx context.Context, userID uuid.UUID) context.Context {
	return authctx.WithContext(ctx, authctx.AuthContext{
		Plane:   authctx.PlaneCustomer,
		ActorID: userID,
	})
}

func TestNotificationServiceRPCContracts(t *testing.T) {
	t.Parallel()

	baseCtx := t.Context()
	userID := uuid.NewV7()
	tenantID := uuid.NewV7()
	tenantIDStr := iampub.FormatTenantID(tenantID)
	ctx := customerCtx(baseCtx, userID)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	itemID := public.NewInboxItemID()

	stub := &stubInboxService{
		unreadCount: 3,
		listPage: public.InboxItemPage{
			Items: []public.InboxItem{{
				ID:              itemID,
				RecipientUserID: userID,
				Category:        public.CategorySecurity,
				Severity:        public.SeverityCritical,
				Locale:          public.LocaleEnUS,
				Title:           "Security alert",
				Body:            "Passkey added",
				ActionPath:      "/settings/security",
				CreatedAt:       now,
			}},
			NextPageToken: "next-tok",
			PrevPageToken: "prev-tok",
		},
		markItem: public.InboxItem{
			ID:              itemID,
			RecipientUserID: userID,
			Category:        public.CategorySecurity,
			Severity:        public.SeverityCritical,
			Locale:          public.LocaleEnUS,
			Title:           "Security alert",
			Body:            "Passkey added",
			CreatedAt:       now,
			ReadAt:          &now,
		},
		markAllCnt: 2,
		prefs: []public.CategoryPreferenceView{{
			Category:      public.CategoryAccount,
			OptOutPolicy:  public.OptOutConfigurable,
			ScopeTenantID: &tenantID,
			Channels: []public.ChannelPreferenceView{
				{Channel: public.ChannelInApp, Enabled: false, DefaultEnabled: true, Inherited: false, UpdatedAt: &now},
				{Channel: "push", Enabled: true, DefaultEnabled: true, Inherited: true},
			},
		}},
	}
	h := transport.NewHandler(stub, nil)

	// Unauthenticated request rejected.
	_, unauthErr := h.GetUnreadCount(baseCtx, &notificationsv1.GetUnreadCountRequest{})
	_ = apperrtest.RequireError(t, unauthErr, apperr.KindUnauthenticated, authctx.CodeUnauthenticated)

	// GetUnreadCount forwards optional scope_tenant_id and validates format.
	cntResp, err := h.GetUnreadCount(ctx, &notificationsv1.GetUnreadCountRequest{})
	if err != nil || cntResp.GetUnreadCount() != 3 || stub.lastUserID != userID || stub.lastScopeTenantID != nil {
		t.Fatalf("GetUnreadCount(all) = (%+v, %v), scope=%v", cntResp, err, stub.lastScopeTenantID)
	}
	tenantCntResp, err := h.GetUnreadCount(ctx, &notificationsv1.GetUnreadCountRequest{
		ScopeTenantId: &tenantIDStr,
	})
	if err != nil || tenantCntResp.GetUnreadCount() != 3 || stub.lastScopeTenantID == nil || *stub.lastScopeTenantID != tenantID {
		t.Fatalf("GetUnreadCount(tenant) = (%+v, %v), scope=%v", tenantCntResp, err, stub.lastScopeTenantID)
	}
	for _, badScope := range []string{"not-a-tenant-id", tenantID.String(), iampub.FormatUserID(tenantID)} {
		_, badScopeErr := h.GetUnreadCount(ctx, &notificationsv1.GetUnreadCountRequest{ScopeTenantId: &badScope})
		_ = apperrtest.RequireViolation(t, badScopeErr, "scope_tenant_id", apperr.ViolationInvalidFormat)
	}

	// ListInboxItems rejects SEVERITY_UNSPECIFIED and forwards parsed filters & proto output.
	_, badSevErr := h.ListInboxItems(ctx, &notificationsv1.ListInboxItemsRequest{
		Severities: []notificationsv1.Severity{notificationsv1.Severity_SEVERITY_UNSPECIFIED},
	})
	_ = apperrtest.RequireError(t, badSevErr, apperr.KindInvalidInput, public.CodeInvalidInput)
	_ = apperrtest.RequireViolation(t, badSevErr, "severities[0]", apperr.ViolationRequired)

	listResp, err := h.ListInboxItems(ctx, &notificationsv1.ListInboxItemsRequest{
		ScopeTenantId: &tenantIDStr,
		ReadState:     notificationsv1.ReadStateFilter_READ_STATE_FILTER_UNREAD,
		Categories:    []string{string(public.CategorySecurity)},
		Severities:    []notificationsv1.Severity{notificationsv1.Severity_SEVERITY_CRITICAL},
		PageSize:      15,
		PageToken:     "tok-1",
	})
	if err != nil || len(listResp.GetItems()) != 1 {
		t.Fatalf("ListInboxItems(CRITICAL) = (%d, %v), want (1, nil)", len(listResp.GetItems()), err)
	}
	if stub.lastListParams.RecipientUserID != userID ||
		stub.lastListParams.ScopeTenantID == nil || *stub.lastListParams.ScopeTenantID != tenantID ||
		stub.lastListParams.ReadState != public.ReadStateUnread ||
		len(stub.lastListParams.Categories) != 1 || stub.lastListParams.Categories[0] != public.CategorySecurity ||
		len(stub.lastListParams.Severities) != 1 || stub.lastListParams.Severities[0] != public.SeverityCritical ||
		stub.lastListParams.PageSize != 15 || stub.lastListParams.PageToken != "tok-1" {
		t.Fatalf("unexpected forwarded ListInboxItemsParams: %+v", stub.lastListParams)
	}
	gotItem := listResp.GetItems()[0]
	if gotItem.GetId() != itemID.String() ||
		gotItem.GetRecipientUserId() != iampub.FormatUserID(userID) ||
		gotItem.GetSeverity() != notificationsv1.Severity_SEVERITY_CRITICAL ||
		gotItem.GetScopeTenantId() != "" ||
		gotItem.GetActionPath() != "/settings/security" ||
		listResp.GetNextPageToken() != "next-tok" ||
		listResp.GetPrevPageToken() != "prev-tok" {
		t.Fatalf("unexpected proto ListInboxItemsResponse: %+v", listResp)
	}

	// MarkInboxItemRead & DeleteInboxItem validate typed InboxItemID.
	_, badItemErr := h.MarkInboxItemRead(ctx, &notificationsv1.MarkInboxItemReadRequest{ItemId: ""})
	_ = apperrtest.RequireViolation(t, badItemErr, "item_id", apperr.ViolationRequired)
	for _, badItem := range []string{"not-an-item-id", itemID.UUID().String(), iampub.FormatTenantID(itemID.UUID()), "ntfi_00000000000000000000000000"} {
		_, badMarkErr := h.MarkInboxItemRead(ctx, &notificationsv1.MarkInboxItemReadRequest{ItemId: badItem})
		_ = apperrtest.RequireViolation(t, badMarkErr, "item_id", apperr.ViolationInvalidFormat)
		_, badDelErr := h.DeleteInboxItem(ctx, &notificationsv1.DeleteInboxItemRequest{ItemId: badItem})
		_ = apperrtest.RequireViolation(t, badDelErr, "item_id", apperr.ViolationInvalidFormat)
	}

	markResp, err := h.MarkInboxItemRead(ctx, &notificationsv1.MarkInboxItemReadRequest{ItemId: itemID.String()})
	if err != nil || markResp.GetItem().GetReadAt() == nil || stub.lastItemID != itemID {
		t.Fatalf("MarkInboxItemRead = (%+v, %v), lastItemID=%s", markResp, err, stub.lastItemID)
	}
	markAllResp, err := h.MarkAllInboxRead(ctx, &notificationsv1.MarkAllInboxReadRequest{ScopeTenantId: &tenantIDStr})
	if err != nil || markAllResp.GetMarkedCount() != 2 || stub.lastScopeTenantID == nil || *stub.lastScopeTenantID != tenantID {
		t.Fatalf("MarkAllInboxRead = (%+v, %v)", markAllResp, err)
	}
	if _, delErr := h.DeleteInboxItem(ctx, &notificationsv1.DeleteInboxItemRequest{ItemId: itemID.String()}); delErr != nil {
		t.Fatalf("DeleteInboxItem: %v", delErr)
	}

	// GetPreferences / UpdatePreferences / ResetPreferences (4NF oneof validation & mapping).
	getPrefResp, err := h.GetPreferences(ctx, &notificationsv1.GetPreferencesRequest{ScopeTenantId: &tenantIDStr})
	if err != nil || len(getPrefResp.GetPreferences()) != 1 {
		t.Fatalf("GetPreferences = (%+v, %v)", getPrefResp, err)
	}
	assertProtoChannelPref(t, getPrefResp.GetPreferences(), string(public.CategoryAccount), string(public.ChannelInApp), false, false)
	assertProtoChannelPref(t, getPrefResp.GetPreferences(), string(public.CategoryAccount), "push", true, true)

	_, nilPatchErr := h.UpdatePreferences(ctx, &notificationsv1.UpdatePreferencesRequest{
		Patches: []*notificationsv1.ChannelPreferencePatch{nil},
	})
	_ = apperrtest.RequireViolation(t, nilPatchErr, "patches[0]", apperr.ViolationRequired)

	_, badPatchErr := h.UpdatePreferences(ctx, &notificationsv1.UpdatePreferencesRequest{
		Patches: []*notificationsv1.ChannelPreferencePatch{{
			Category: string(public.CategoryAccount),
			Channel:  string(public.ChannelInApp),
		}},
	})
	_ = apperrtest.RequireError(t, badPatchErr, apperr.KindInvalidInput, public.CodeInvalidInput)
	_ = apperrtest.RequireViolation(t, badPatchErr, "patches[0].action", apperr.ViolationRequired)

	_, badResetFlagErr := h.UpdatePreferences(ctx, &notificationsv1.UpdatePreferencesRequest{
		Patches: []*notificationsv1.ChannelPreferencePatch{{
			Category: string(public.CategoryAccount),
			Channel:  string(public.ChannelInApp),
			Action:   &notificationsv1.ChannelPreferencePatch_ResetToDefault{ResetToDefault: false},
		}},
	})
	_ = apperrtest.RequireError(t, badResetFlagErr, apperr.KindInvalidInput, public.CodeInvalidInput)
	_ = apperrtest.RequireViolation(t, badResetFlagErr, "patches[0].reset_to_default", apperr.ViolationNotAllowed)

	updResp, err := h.UpdatePreferences(ctx, &notificationsv1.UpdatePreferencesRequest{
		ScopeTenantId: &tenantIDStr,
		Patches: []*notificationsv1.ChannelPreferencePatch{
			{
				Category: "  account ",
				Channel:  " IN_APP ",
				Action:   &notificationsv1.ChannelPreferencePatch_Enabled{Enabled: false},
			},
			{
				Category: string(public.CategoryTenant),
				Channel:  "PUSH",
				Action:   &notificationsv1.ChannelPreferencePatch_ResetToDefault{ResetToDefault: true},
			},
		},
	})
	if err != nil || len(updResp.GetPreferences()) != 1 || len(stub.lastPatches) != 2 {
		t.Fatalf("UpdatePreferences = (%+v, %v), patches=%+v", updResp, err, stub.lastPatches)
	}
	if stub.lastPatches[0].Category != public.CategoryAccount || stub.lastPatches[0].Channel != public.ChannelInApp ||
		stub.lastPatches[0].Enabled == nil || *stub.lastPatches[0].Enabled || stub.lastPatches[0].ResetToDefault {
		t.Fatalf("unexpected patch[0]: %+v", stub.lastPatches[0])
	}
	if stub.lastPatches[1].Category != public.CategoryTenant || stub.lastPatches[1].Channel != "push" ||
		stub.lastPatches[1].Enabled != nil || !stub.lastPatches[1].ResetToDefault {
		t.Fatalf("unexpected patch[1]: %+v", stub.lastPatches[1])
	}

	badCat := "bad-category!"
	_, badResetCatErr := h.ResetPreferences(ctx, &notificationsv1.ResetPreferencesRequest{Category: &badCat})
	_ = apperrtest.RequireViolation(t, badResetCatErr, "category", apperr.ViolationInvalidEnum)

	resetResp, err := h.ResetPreferences(ctx, &notificationsv1.ResetPreferencesRequest{
		ScopeTenantId: &tenantIDStr,
		Category:      new(string(public.CategoryAccount)),
	})
	if err != nil || len(resetResp.GetPreferences()) != 1 || stub.lastResetCategory == nil || *stub.lastResetCategory != public.CategoryAccount {
		t.Fatalf("ResetPreferences = (%+v, %v), cat=%v", resetResp, err, stub.lastResetCategory)
	}
}

func TestNotificationServiceAcceptLanguagePropagation(t *testing.T) {
	t.Parallel()

	userID := uuid.NewV7()
	tenantID := uuid.NewV7()
	itemID := public.NewInboxItemID()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	stub := &stubInboxService{
		listPage: public.InboxItemPage{
			Items: []public.InboxItem{{
				ID:              itemID,
				RecipientUserID: userID,
				Category:        public.CategorySecurity,
				Severity:        public.SeverityWarning,
				Locale:          public.LocaleZhCN,
				Title:           "Alert",
				Body:            "Body",
				CreatedAt:       now,
			}},
		},
		markItem: public.InboxItem{
			ID:              itemID,
			RecipientUserID: userID,
			Category:        public.CategorySecurity,
			Severity:        public.SeverityWarning,
			Locale:          public.LocaleJaJP,
			Title:           "Alert",
			Body:            "Body",
			CreatedAt:       now,
			ReadAt:          &now,
		},
	}
	h := transport.NewHandler(stub, nil)

	srv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithStaticAuth(authctxtest.Customer(userID, tenantID, public.PermInboxRead, public.PermInboxWrite)),
	)
	cli := notificationsv1connect.NewNotificationServiceClient(srv.ConnectClient())

	ctxZh, infoZh := connect.NewClientContext(t.Context())
	infoZh.RequestHeader().Set(httpkit.HeaderAcceptLanguage, "zh-CN,zh;q=0.9")
	if _, err := cli.ListInboxItems(ctxZh, &notificationsv1.ListInboxItemsRequest{PageSize: 10}); err != nil {
		t.Fatalf("ListInboxItems(zh-CN): %v", err)
	}
	if stub.lastLocale != public.LocaleZhCN {
		t.Fatalf("ListInboxItems propagated locale = %q, want %q", stub.lastLocale, public.LocaleZhCN)
	}

	ctxJa, infoJa := connect.NewClientContext(t.Context())
	infoJa.RequestHeader().Set(httpkit.HeaderAcceptLanguage, "ja-JP,ja;q=0.9")
	if _, err := cli.MarkInboxItemRead(ctxJa, &notificationsv1.MarkInboxItemReadRequest{ItemId: itemID.String()}); err != nil {
		t.Fatalf("MarkInboxItemRead(ja-JP): %v", err)
	}
	if stub.lastLocale != public.LocaleJaJP {
		t.Fatalf("MarkInboxItemRead propagated locale = %q, want %q", stub.lastLocale, public.LocaleJaJP)
	}
}

func TestNotificationServicePATScopesAndTenantKeyRejection(t *testing.T) {
	t.Parallel()

	userID := uuid.NewV7()
	tenantID := uuid.NewV7()
	itemID := public.NewInboxItemID()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	stub := &stubInboxService{
		unreadCount: 1,
		markItem: public.InboxItem{
			ID:              itemID,
			RecipientUserID: userID,
			Category:        public.CategorySecurity,
			Severity:        public.SeverityWarning,
			Locale:          public.LocaleEnUS,
			Title:           "Alert",
			Body:            "Body",
			CreatedAt:       now,
			ReadAt:          &now,
		},
	}
	h := transport.NewHandler(stub, nil)

	patRead := authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialPAT,
		ActorID:        userID,
		Permissions:    []authctx.Permission{public.PermInboxRead},
	}
	patWrite := authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialPAT,
		ActorID:        userID,
		Permissions:    []authctx.Permission{public.PermInboxRead, public.PermInboxWrite},
	}
	tenantKey := authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialTenantAPIKey,
		ActorID:        uuid.NewV7(),
		TenantID:       tenantID,
		Permissions:    []authctx.Permission{public.PermInboxRead, public.PermInboxWrite},
	}

	srv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithHeaderAuth("X-Test-Auth", map[string]authctx.AuthContext{
			"pat-read":   patRead,
			"pat-write":  patWrite,
			"tenant-key": tenantKey,
		}),
	)
	cli := notificationsv1connect.NewNotificationServiceClient(srv.ConnectClient())

	readCtx, readInfo := connect.NewClientContext(t.Context())
	readInfo.RequestHeader().Set("X-Test-Auth", "pat-read")
	uc, err := cli.GetUnreadCount(readCtx, &notificationsv1.GetUnreadCountRequest{})
	if err != nil || uc.GetUnreadCount() != 1 {
		t.Fatalf("PAT read GetUnreadCount = (%+v, %v), want 1", uc, err)
	}

	readMutCtx, readMutInfo := connect.NewClientContext(t.Context())
	readMutInfo.RequestHeader().Set("X-Test-Auth", "pat-read")
	_, err = cli.MarkInboxItemRead(readMutCtx, &notificationsv1.MarkInboxItemReadRequest{ItemId: itemID.String()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)

	writeCtx, writeInfo := connect.NewClientContext(t.Context())
	writeInfo.RequestHeader().Set("X-Test-Auth", "pat-write")
	if _, markErr := cli.MarkInboxItemRead(writeCtx, &notificationsv1.MarkInboxItemReadRequest{ItemId: itemID.String()}); markErr != nil {
		t.Fatalf("PAT write MarkInboxItemRead failed: %v", markErr)
	}

	tkCtx, tkInfo := connect.NewClientContext(t.Context())
	tkInfo.RequestHeader().Set("X-Test-Auth", "tenant-key")
	_, err = cli.GetUnreadCount(tkCtx, &notificationsv1.GetUnreadCountRequest{})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeCustomerOnly)
}

func assertProtoChannelPref(
	t *testing.T,
	prefs []*notificationsv1.CategoryPreference,
	category, channel string,
	wantEnabled, wantInherited bool,
) {
	t.Helper()
	for _, cat := range prefs {
		if cat.GetCategory() != category {
			continue
		}
		for _, ch := range cat.GetChannels() {
			if ch.GetChannel() == channel {
				if ch.GetEnabled() != wantEnabled || ch.GetInherited() != wantInherited {
					t.Fatalf("proto (%s, %s) = (enabled=%v, inherited=%v), want (%v, %v)",
						category, channel, ch.GetEnabled(), ch.GetInherited(), wantEnabled, wantInherited)
				}
				return
			}
		}
	}
	t.Fatalf("proto preference (%s, %s) not found", category, channel)
}
