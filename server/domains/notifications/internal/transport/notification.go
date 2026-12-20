package transport

import (
	"context"

	"connectrpc.com/connect/v2"

	notificationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

// GetUnreadCount returns the unread badge count for the authenticated customer user.
func (h *Handler) GetUnreadCount(
	ctx context.Context,
	req *notificationsv1.GetUnreadCountRequest,
) (*notificationsv1.GetUnreadCountResponse, error) {
	userID, err := requireCustomerActorID(ctx)
	if err != nil {
		return nil, err
	}
	scopeTenant, hasTenant, err := parseOptionalScopeTenantID(req.GetScopeTenantId())
	if err != nil {
		return nil, err
	}
	count, err := h.inbox.GetUnreadCount(ctx, userID, optionalUUIDPtr(scopeTenant, hasTenant))
	if err != nil {
		return nil, err
	}
	return &notificationsv1.GetUnreadCountResponse{UnreadCount: count}, nil
}

// ListInboxItems returns a keyset-paginated, server-filtered page of personal inbox items for the authenticated user.
func (h *Handler) ListInboxItems(
	ctx context.Context,
	req *notificationsv1.ListInboxItemsRequest,
) (*notificationsv1.ListInboxItemsResponse, error) {
	userID, err := requireCustomerActorID(ctx)
	if err != nil {
		return nil, err
	}
	scopeTenant, hasTenant, err := parseOptionalScopeTenantID(req.GetScopeTenantId())
	if err != nil {
		return nil, err
	}
	readState, err := fromProtoReadStateFilter(req.GetReadState())
	if err != nil {
		return nil, err
	}

	categories := make([]public.Category, 0, len(req.GetCategories()))
	for _, raw := range req.GetCategories() {
		categories = append(categories, public.Category(raw))
	}
	severities := make([]public.Severity, 0, len(req.GetSeverities()))
	for i, raw := range req.GetSeverities() {
		sev, sevErr := fromProtoSeverity(raw, i)
		if sevErr != nil {
			return nil, sevErr
		}
		severities = append(severities, sev)
	}

	var acceptLang string
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		acceptLang = info.RequestHeader().Get(httpkit.HeaderAcceptLanguage)
	}
	readCtx := h.withRequestLocale(ctx, acceptLang)
	page, err := h.inbox.ListInboxItems(readCtx, public.ListInboxItemsParams{
		RecipientUserID: userID,
		ScopeTenantID:   optionalUUIDPtr(scopeTenant, hasTenant),
		ReadState:       readState,
		Categories:      categories,
		Severities:      severities,
		PageSize:        req.GetPageSize(),
		PageToken:       req.GetPageToken(),
	})
	if err != nil {
		return nil, err
	}
	out := make([]*notificationsv1.InboxItem, 0, len(page.Items))
	for _, it := range page.Items {
		out = append(out, toProtoInboxItem(it))
	}
	return &notificationsv1.ListInboxItemsResponse{
		Items:         out,
		NextPageToken: page.NextPageToken,
		PrevPageToken: page.PrevPageToken,
	}, nil
}

// MarkInboxItemRead marks one personal inbox item as read.
func (h *Handler) MarkInboxItemRead(
	ctx context.Context,
	req *notificationsv1.MarkInboxItemReadRequest,
) (*notificationsv1.MarkInboxItemReadResponse, error) {
	userID, err := requireCustomerActorID(ctx)
	if err != nil {
		return nil, err
	}
	itemID, err := parseTypedID(req.GetItemId(), fieldItemID, public.ParseInboxItemID)
	if err != nil {
		return nil, err
	}
	var acceptLang string
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		acceptLang = info.RequestHeader().Get(httpkit.HeaderAcceptLanguage)
	}
	readCtx := h.withRequestLocale(ctx, acceptLang)
	updated, err := h.inbox.MarkInboxItemRead(readCtx, userID, itemID)
	if err != nil {
		return nil, err
	}
	return &notificationsv1.MarkInboxItemReadResponse{Item: toProtoInboxItem(updated)}, nil
}

// MarkAllInboxRead marks all unread personal inbox items for the authenticated customer user as read.
func (h *Handler) MarkAllInboxRead(
	ctx context.Context,
	req *notificationsv1.MarkAllInboxReadRequest,
) (*notificationsv1.MarkAllInboxReadResponse, error) {
	userID, err := requireCustomerActorID(ctx)
	if err != nil {
		return nil, err
	}
	scopeTenant, hasTenant, err := parseOptionalScopeTenantID(req.GetScopeTenantId())
	if err != nil {
		return nil, err
	}
	n, err := h.inbox.MarkAllInboxRead(ctx, userID, optionalUUIDPtr(scopeTenant, hasTenant))
	if err != nil {
		return nil, err
	}
	return &notificationsv1.MarkAllInboxReadResponse{MarkedCount: n}, nil
}

// DeleteInboxItem deletes one personal inbox item owned by the authenticated customer user.
func (h *Handler) DeleteInboxItem(
	ctx context.Context,
	req *notificationsv1.DeleteInboxItemRequest,
) (*notificationsv1.DeleteInboxItemResponse, error) {
	userID, err := requireCustomerActorID(ctx)
	if err != nil {
		return nil, err
	}
	itemID, err := parseTypedID(req.GetItemId(), fieldItemID, public.ParseInboxItemID)
	if err != nil {
		return nil, err
	}
	if err := h.inbox.DeleteInboxItem(ctx, userID, itemID); err != nil {
		return nil, err
	}
	return &notificationsv1.DeleteInboxItemResponse{}, nil
}

// GetPreferences returns effective 4NF notification preferences across all registered categories and channels.
func (h *Handler) GetPreferences(
	ctx context.Context,
	req *notificationsv1.GetPreferencesRequest,
) (*notificationsv1.GetPreferencesResponse, error) {
	userID, err := requireCustomerActorID(ctx)
	if err != nil {
		return nil, err
	}
	scopeTenant, hasTenant, err := parseOptionalScopeTenantID(req.GetScopeTenantId())
	if err != nil {
		return nil, err
	}
	views, err := h.inbox.GetPreferences(ctx, userID, optionalUUIDPtr(scopeTenant, hasTenant))
	if err != nil {
		return nil, err
	}
	return &notificationsv1.GetPreferencesResponse{
		Preferences: toProtoCategoryPreferences(views),
	}, nil
}

// UpdatePreferences applies atomic per-(category, channel) preference patches for the authenticated customer user.
func (h *Handler) UpdatePreferences(
	ctx context.Context,
	req *notificationsv1.UpdatePreferencesRequest,
) (*notificationsv1.UpdatePreferencesResponse, error) {
	userID, err := requireCustomerActorID(ctx)
	if err != nil {
		return nil, err
	}
	scopeTenant, hasTenant, err := parseOptionalScopeTenantID(req.GetScopeTenantId())
	if err != nil {
		return nil, err
	}
	patches := make([]public.ChannelPreferencePatch, 0, len(req.GetPatches()))
	for i, rawPatch := range req.GetPatches() {
		patch, parseErr := fromProtoPreferencePatch(rawPatch, i)
		if parseErr != nil {
			return nil, parseErr
		}
		patches = append(patches, patch)
	}
	views, err := h.inbox.UpdatePreferences(ctx, userID, optionalUUIDPtr(scopeTenant, hasTenant), patches)
	if err != nil {
		return nil, err
	}
	return &notificationsv1.UpdatePreferencesResponse{
		Preferences: toProtoCategoryPreferences(views),
	}, nil
}

// ResetPreferences removes persisted 4NF preference overrides at the requested scope (all categories or one category).
func (h *Handler) ResetPreferences(
	ctx context.Context,
	req *notificationsv1.ResetPreferencesRequest,
) (*notificationsv1.ResetPreferencesResponse, error) {
	userID, err := requireCustomerActorID(ctx)
	if err != nil {
		return nil, err
	}
	scopeTenant, hasTenant, err := parseOptionalScopeTenantID(req.GetScopeTenantId())
	if err != nil {
		return nil, err
	}
	category, hasCategory, err := parseOptionalCategory(req.GetCategory())
	if err != nil {
		return nil, err
	}
	views, err := h.inbox.ResetPreferences(ctx, userID, optionalUUIDPtr(scopeTenant, hasTenant), optionalCategoryPtr(category, hasCategory))
	if err != nil {
		return nil, err
	}
	return &notificationsv1.ResetPreferencesResponse{
		Preferences: toProtoCategoryPreferences(views),
	}, nil
}
