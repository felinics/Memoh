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
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/notiftest"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/service/inbox"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/templates"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func customerCtx(ctx context.Context, userID uuid.UUID) context.Context {
	return authctx.WithContext(ctx, authctx.AuthContext{
		Plane:   authctx.PlaneCustomer,
		ActorID: userID,
	})
}

func newTestHandler(t *testing.T, userID, tenantID uuid.UUID) (*transport.Handler, *inbox.Service) {
	t.Helper()
	st := notiftest.NewMemStore()
	eng, err := templates.NewEngine(templates.Options{AppName: "Memoh"})
	if err != nil {
		t.Fatalf("templates.NewEngine: %v", err)
	}
	channels, err := domain.NewChannelRegistry(notifspi.PreferenceChannel{
		Channel:        "push",
		DefaultEnabled: true,
	})
	if err != nil {
		t.Fatalf("NewChannelRegistry: %v", err)
	}
	tenants := notiftest.NewFakeTenantReader(iampub.TenantSummary{
		Tenant:       iampub.Tenant{ID: iampub.TenantIDFromUUID(tenantID), Status: iampub.TenantActive},
		PrimaryOwner: iampub.UserIDFromUUID(userID),
	})
	tenants.SetMember(iampub.TenantIDFromUUID(tenantID), iampub.UserIDFromUUID(userID), true)

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	svc := inbox.New(inbox.Options{DefaultPageSize: 10, MaxPageSize: 50}, inbox.Dependencies{
		GlobalTx:     st.NewRollbackTransactor(),
		Store:        st,
		Templates:    eng,
		Categories:   domain.MustDefaultCategoryRegistry(),
		Channels:     channels,
		Tenants:      tenants,
		CursorSealer: notiftest.NewTestCursorSealer(),
		Now:          func() time.Time { return now },
	})
	return transport.NewHandler(svc, nil), svc
}

func TestNotificationServiceRPCsEndToEnd(t *testing.T) {
	t.Parallel()

	baseCtx := t.Context()
	userID := uuid.NewV7()
	tenantID := uuid.NewV7()
	tenantIDStr := iampub.FormatTenantID(tenantID)
	ctx := customerCtx(baseCtx, userID)

	h, svc := newTestHandler(t, userID, tenantID)

	// Unauthenticated request rejected.
	_, unauthErr := h.GetUnreadCount(baseCtx, &notificationsv1.GetUnreadCountRequest{})
	_ = apperrtest.RequireError(t, unauthErr, apperr.KindUnauthenticated, authctx.CodeUnauthenticated)

	// Seed 2 inbox items (1 global CRITICAL, 1 tenant WARNING).
	r1, err := svc.CreateInboxItem(ctx, public.CreateInboxItemInput{
		RecipientUserID: userID,
		Category:        public.CategorySecurity,
		Severity:        public.SeverityCritical,
		Title:           "Security alert",
		Body:            "Passkey added",
		ActionPath:      "/settings/security",
	})
	if err != nil {
		t.Fatalf("seed item 1: %v", err)
	}
	r2, err := svc.CreateInboxItem(ctx, public.CreateInboxItemInput{
		RecipientUserID: userID,
		ScopeTenantID:   &tenantID,
		Category:        public.CategoryTenant,
		Severity:        public.SeverityWarning,
		Title:           "Tenant notice",
		Body:            "Seat limit near capacity",
	})
	if err != nil {
		t.Fatalf("seed item 2: %v", err)
	}

	// GetUnreadCount (all vs tenant scoped).
	cntResp, err := h.GetUnreadCount(ctx, &notificationsv1.GetUnreadCountRequest{})
	if err != nil || cntResp.GetUnreadCount() != 2 {
		t.Fatalf("GetUnreadCount(all) = (%d, %v), want (2, nil)", cntResp.GetUnreadCount(), err)
	}
	tenantCntResp, err := h.GetUnreadCount(ctx, &notificationsv1.GetUnreadCountRequest{
		ScopeTenantId: &tenantIDStr,
	})
	if err != nil || tenantCntResp.GetUnreadCount() != 1 {
		t.Fatalf("GetUnreadCount(tenant) = (%d, %v), want (1, nil)", tenantCntResp.GetUnreadCount(), err)
	}

	// ListInboxItems with severity filter & unspecified rejection.
	_, badSevErr := h.ListInboxItems(ctx, &notificationsv1.ListInboxItemsRequest{
		Severities: []notificationsv1.Severity{notificationsv1.Severity_SEVERITY_UNSPECIFIED},
	})
	_ = apperrtest.RequireError(t, badSevErr, apperr.KindInvalidInput, public.CodeInvalidInput)
	_ = apperrtest.RequireViolation(t, badSevErr, "severities[0]", apperr.ViolationRequired)

	for _, badScope := range []string{"not-a-tenant-id", tenantID.String(), iampub.FormatUserID(tenantID)} {
		_, badScopeErr := h.GetUnreadCount(ctx, &notificationsv1.GetUnreadCountRequest{ScopeTenantId: &badScope})
		_ = apperrtest.RequireViolation(t, badScopeErr, "scope_tenant_id", apperr.ViolationInvalidFormat)
	}

	_, badItemErr := h.MarkInboxItemRead(ctx, &notificationsv1.MarkInboxItemReadRequest{ItemId: ""})
	_ = apperrtest.RequireViolation(t, badItemErr, "item_id", apperr.ViolationRequired)

	for _, badItem := range []string{"not-an-item-id", r1.Item.ID.UUID().String(), iampub.FormatTenantID(r1.Item.ID.UUID()), "ntfi_00000000000000000000000000"} {
		_, badMarkErr := h.MarkInboxItemRead(ctx, &notificationsv1.MarkInboxItemReadRequest{ItemId: badItem})
		_ = apperrtest.RequireViolation(t, badMarkErr, "item_id", apperr.ViolationInvalidFormat)
		_, badDelErr := h.DeleteInboxItem(ctx, &notificationsv1.DeleteInboxItemRequest{ItemId: badItem})
		_ = apperrtest.RequireViolation(t, badDelErr, "item_id", apperr.ViolationInvalidFormat)
	}

	listResp, err := h.ListInboxItems(ctx, &notificationsv1.ListInboxItemsRequest{
		ReadState:  notificationsv1.ReadStateFilter_READ_STATE_FILTER_UNREAD,
		Severities: []notificationsv1.Severity{notificationsv1.Severity_SEVERITY_CRITICAL},
	})
	if err != nil || len(listResp.GetItems()) != 1 {
		t.Fatalf("ListInboxItems(CRITICAL) = (%d, %v), want (1, nil)", len(listResp.GetItems()), err)
	}
	gotItem := listResp.GetItems()[0]
	if gotItem.GetId() != r1.Item.ID.String() || gotItem.GetSeverity() != notificationsv1.Severity_SEVERITY_CRITICAL {
		t.Fatalf("unexpected proto InboxItem: %+v", gotItem)
	}
	if gotItem.GetScopeTenantId() != "" || gotItem.GetActionPath() != "/settings/security" {
		t.Fatalf("unexpected optional fields on item 1: scope=%q action=%q", gotItem.GetScopeTenantId(), gotItem.GetActionPath())
	}

	// MarkInboxItemRead, MarkAllInboxRead, DeleteInboxItem.
	markResp, err := h.MarkInboxItemRead(ctx, &notificationsv1.MarkInboxItemReadRequest{
		ItemId: r1.Item.ID.String(),
	})
	if err != nil || markResp.GetItem().GetReadAt() == nil {
		t.Fatalf("MarkInboxItemRead failed: resp=%+v err=%v", markResp, err)
	}
	markAllResp, err := h.MarkAllInboxRead(ctx, &notificationsv1.MarkAllInboxReadRequest{
		ScopeTenantId: &tenantIDStr,
	})
	if err != nil || markAllResp.GetMarkedCount() != 1 {
		t.Fatalf("MarkAllInboxRead = (%d, %v), want (1, nil)", markAllResp.GetMarkedCount(), err)
	}
	if _, delErr := h.DeleteInboxItem(ctx, &notificationsv1.DeleteInboxItemRequest{
		ItemId: r2.Item.ID.String(),
	}); delErr != nil {
		t.Fatalf("DeleteInboxItem failed: %v", delErr)
	}

	// GetPreferences / UpdatePreferences / ResetPreferences (4NF oneof action).
	getPrefResp, err := h.GetPreferences(ctx, &notificationsv1.GetPreferencesRequest{
		ScopeTenantId: &tenantIDStr,
	})
	if err != nil || len(getPrefResp.GetPreferences()) == 0 {
		t.Fatalf("GetPreferences failed: resp=%+v err=%v", getPrefResp, err)
	}

	// Missing oneof action or reset_to_default=false rejected.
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

	// Valid single-channel update leaves sibling channel inherited.
	updResp, err := h.UpdatePreferences(ctx, &notificationsv1.UpdatePreferencesRequest{
		ScopeTenantId: &tenantIDStr,
		Patches: []*notificationsv1.ChannelPreferencePatch{{
			Category: string(public.CategoryAccount),
			Channel:  string(public.ChannelInApp),
			Action:   &notificationsv1.ChannelPreferencePatch_Enabled{Enabled: false},
		}},
	})
	if err != nil {
		t.Fatalf("UpdatePreferences failed: %v", err)
	}
	assertProtoChannelPref(t, updResp.GetPreferences(), string(public.CategoryAccount), string(public.ChannelInApp), false, false)
	assertProtoChannelPref(t, updResp.GetPreferences(), string(public.CategoryAccount), "push", true, true)

	// ResetPreferences for single category ACCOUNT restores inheritance.
	resetResp, err := h.ResetPreferences(ctx, &notificationsv1.ResetPreferencesRequest{
		ScopeTenantId: &tenantIDStr,
		Category:      new(string(public.CategoryAccount)),
	})
	if err != nil {
		t.Fatalf("ResetPreferences(ACCOUNT) failed: %v", err)
	}
	assertProtoChannelPref(t, resetResp.GetPreferences(), string(public.CategoryAccount), string(public.ChannelInApp), true, true)
}

func TestNotificationServiceRenderAtReadAcceptLanguage(t *testing.T) {
	t.Parallel()

	userID := uuid.NewV7()
	tenantID := uuid.NewV7()
	ctx := customerCtx(t.Context(), userID)
	h, svc := newTestHandler(t, userID, tenantID)

	created, err := svc.CreateTemplatedInboxItem(ctx, public.CreateTemplatedInboxItemInput{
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

	srv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithStaticAuth(authctxtest.Customer(userID, tenantID, public.PermInboxRead, public.PermInboxWrite)),
	)
	cli := notificationsv1connect.NewNotificationServiceClient(srv.ConnectClient())

	ctxZh, infoZh := connect.NewClientContext(t.Context())
	infoZh.RequestHeader().Set(httpkit.HeaderAcceptLanguage, "zh-CN,zh;q=0.9")
	respZh, err := cli.ListInboxItems(ctxZh, &notificationsv1.ListInboxItemsRequest{PageSize: 10})
	if err != nil || len(respZh.GetItems()) != 1 {
		t.Fatalf("ListInboxItems(zh-CN): resp=%+v err=%v", respZh, err)
	}
	itemZh := respZh.GetItems()[0]
	if itemZh.GetLocale() != public.LocaleZhCN || itemZh.GetTitle() == created.Item.Title {
		t.Fatalf("expected zh-CN re-render distinct from en-US (%q), got %+v", created.Item.Title, itemZh)
	}

	ctxJa, infoJa := connect.NewClientContext(t.Context())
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

func TestNotificationServicePATScopesAndTenantKeyRejection(t *testing.T) {
	t.Parallel()

	userID := uuid.NewV7()
	tenantID := uuid.NewV7()
	h, svc := newTestHandler(t, userID, tenantID)

	created, err := svc.CreateTemplatedInboxItem(customerCtx(t.Context(), userID), public.CreateTemplatedInboxItemInput{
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
	_, err = cli.MarkInboxItemRead(readMutCtx, &notificationsv1.MarkInboxItemReadRequest{ItemId: created.Item.ID.String()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)

	writeCtx, writeInfo := connect.NewClientContext(t.Context())
	writeInfo.RequestHeader().Set("X-Test-Auth", "pat-write")
	if _, markErr := cli.MarkInboxItemRead(writeCtx, &notificationsv1.MarkInboxItemReadRequest{ItemId: created.Item.ID.String()}); markErr != nil {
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
