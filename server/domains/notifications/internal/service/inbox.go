package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/store"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	diagKeySkipReason      = "skip_reason"
	skipReasonInAppPrefOff = "in_app_preference_disabled"
	procListInboxItems     = "/memoh.notifications.v1.NotificationService/ListInboxItems"
)

// CreateInboxItem validates, enforces effective in_app preference per CategoryRegistry OptOutPolicy,
// and inserts a personal inbox item using actor-scoped FORCE RLS and optional idempotent DedupKey.
func (s *Service) CreateInboxItem(ctx context.Context, in public.CreateInboxItemInput) (public.CreateInboxItemResult, error) {
	item, spec, err := s.prepareInboxItem(in)
	if err != nil {
		return public.CreateInboxItemResult{}, err
	}
	dedupKey := strings.TrimSpace(in.DedupKey)

	var out public.CreateInboxItemResult
	err = s.withActorTx(ctx, item.RecipientUserID, func(txCtx context.Context, tx db.GlobalTx) error {
		var insertErr error
		out, insertErr = s.insertIfInAppAllowed(txCtx, tx, store.StoredInboxItem{Item: item}, spec, dedupKey)
		return insertErr
	})
	return out, err
}

// CreateTemplatedInboxItem renders a registered inbox template payload and inserts it
// using actor-scoped FORCE RLS while enforcing effective in_app preference per CategoryRegistry OptOutPolicy.
// When in.Locale is omitted, the recipient's persisted user locale is resolved outside the write transaction.
func (s *Service) CreateTemplatedInboxItem(ctx context.Context, in public.CreateTemplatedInboxItemInput) (public.CreateInboxItemResult, error) {
	if in.RecipientUserID == uuid.Nil() {
		return public.CreateInboxItemResult{}, apperr.FieldError(
			public.CodeInvalidInput,
			"recipient_user_id is required",
			"recipient_user_id",
			apperr.ViolationRequired,
			"recipient_user_id is required",
		)
	}
	if strings.TrimSpace(in.Locale) == "" {
		in.Locale = s.resolveUserLocaleOrDefault(ctx, in.RecipientUserID, "write")
	}
	var out public.CreateInboxItemResult
	err := s.withActorTx(ctx, in.RecipientUserID, func(txCtx context.Context, tx db.GlobalTx) error {
		var createErr error
		out, createErr = s.CreateTemplatedInboxItemInTx(txCtx, tx, in)
		return createErr
	})
	return out, err
}

// CreateTemplatedInboxItemInTx renders and inserts a templated inbox item inside the caller's global transaction,
// establishing and restoring actor RLS scope around the write for in.RecipientUserID.
func (s *Service) CreateTemplatedInboxItemInTx(
	ctx context.Context,
	tx db.GlobalTx,
	in public.CreateTemplatedInboxItemInput,
) (public.CreateInboxItemResult, error) {
	if s.store == nil {
		return public.CreateInboxItemResult{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "notification persistence is not configured")
	}
	stored, spec, err := s.prepareTemplatedInboxItem(ctx, in)
	if err != nil {
		return public.CreateInboxItemResult{}, err
	}
	var out public.CreateInboxItemResult
	if err := db.WithActorScope(ctx, tx, in.RecipientUserID, func(aCtx context.Context) error {
		var insertErr error
		out, insertErr = s.insertIfInAppAllowed(aCtx, tx, stored, spec, strings.TrimSpace(in.DedupKey))
		return insertErr
	}); err != nil {
		return public.CreateInboxItemResult{}, err
	}
	return out, nil
}

// GetUnreadCount returns the unread personal inbox badge count for userID.
func (s *Service) GetUnreadCount(ctx context.Context, userID uuid.UUID, scopeTenantID *uuid.UUID) (int64, error) {
	if userID == uuid.Nil() {
		return 0, apperr.FieldError(public.CodeInvalidInput, "user_id is required", "user_id", apperr.ViolationRequired, "user_id is required")
	}
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	var count int64
	err := s.withSingleActorRead(ctx, userID, func(txCtx context.Context, r db.GlobalReader) error {
		var countErr error
		count, countErr = s.store.CountUnreadInboxItems(txCtx, r, userID, normTenant)
		return countErr
	})
	return count, err
}

// ListInboxItems returns a keyset-paginated, server-filtered page of personal inbox items for params.RecipientUserID.
// Templated rows are re-rendered at read time in the caller's active locale with transparent fallback to stored snapshots.
func (s *Service) ListInboxItems(ctx context.Context, params public.ListInboxItemsParams) (public.InboxItemPage, error) {
	query, scope, cursor, pageSize, err := s.buildInboxListQuery(params)
	if err != nil {
		return public.InboxItemPage{}, err
	}

	var rows []store.StoredInboxItem
	if readErr := s.withSingleActorRead(ctx, params.RecipientUserID, func(txCtx context.Context, r db.GlobalReader) error {
		var listErr error
		rows, listErr = s.store.ListInboxItems(txCtx, r, query)
		return listErr
	}); readErr != nil {
		return public.InboxItemPage{}, readErr
	}

	page, err := pagination.FinalizePageWithFallback(
		ctx,
		s.cursorSealer,
		scope,
		cursor,
		rows,
		pageSize,
		func(row store.StoredInboxItem) pagination.Cursor {
			return pagination.TimeUUIDCursor(row.Item.CreatedAt, row.Item.ID.UUID())
		},
		func(fbCtx context.Context) ([]store.StoredInboxItem, error) {
			firstQuery := query
			firstQuery.CursorTS = nil
			firstQuery.CursorID = nil
			firstQuery.Backward = false
			var firstRows []store.StoredInboxItem
			if fbErr := s.withSingleActorRead(fbCtx, params.RecipientUserID, func(txCtx context.Context, r db.GlobalReader) error {
				var listErr error
				firstRows, listErr = s.store.ListInboxItems(txCtx, r, firstQuery)
				return listErr
			}); fbErr != nil {
				return nil, fbErr
			}
			return firstRows, nil
		},
	)
	if err != nil {
		return public.InboxItemPage{}, err
	}

	items := s.projectInboxItemsForRead(ctx, params.RecipientUserID, page.Items)
	return public.InboxItemPage{
		Items:         items,
		NextPageToken: page.NextPageToken,
		PrevPageToken: page.PrevPageToken,
	}, nil
}

// MarkInboxItemRead transitions one personal inbox item to read for userID.
func (s *Service) MarkInboxItemRead(ctx context.Context, userID uuid.UUID, itemID public.InboxItemID) (public.InboxItem, error) {
	if err := validateUserAndItemID(userID, itemID); err != nil {
		return public.InboxItem{}, err
	}
	var stored store.StoredInboxItem
	err := s.withActorTx(ctx, userID, func(txCtx context.Context, tx db.GlobalTx) error {
		var markErr error
		stored, markErr = s.store.MarkInboxItemRead(txCtx, tx, userID, itemID, s.now())
		return markErr
	})
	if err != nil {
		return public.InboxItem{}, err
	}
	item := s.projectInboxItemForRead(ctx, userID, stored)
	s.logger.InfoContext(ctx, "notifications_inbox_item_marked_read",
		slog.String("user_id", userID.String()),
		slog.String("inbox_item_id", item.ID.String()),
	)
	return item, nil
}

// MarkAllInboxRead transitions all unread personal inbox items for userID to read.
func (s *Service) MarkAllInboxRead(ctx context.Context, userID uuid.UUID, scopeTenantID *uuid.UUID) (int64, error) {
	if userID == uuid.Nil() {
		return 0, apperr.FieldError(public.CodeInvalidInput, "user_id is required", "user_id", apperr.ViolationRequired, "user_id is required")
	}
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	var n int64
	err := s.withActorTx(ctx, userID, func(txCtx context.Context, tx db.GlobalTx) error {
		var markErr error
		n, markErr = s.store.MarkAllInboxRead(txCtx, tx, userID, normTenant, s.now())
		return markErr
	})
	if err != nil {
		return 0, err
	}
	s.logger.InfoContext(ctx, "notifications_inbox_marked_all_read",
		slog.String("user_id", userID.String()),
		slog.Int64("marked_count", n),
	)
	return n, nil
}

// DeleteInboxItem deletes one personal inbox item owned by userID using actor-scoped FORCE RLS.
func (s *Service) DeleteInboxItem(ctx context.Context, userID uuid.UUID, itemID public.InboxItemID) error {
	if err := validateUserAndItemID(userID, itemID); err != nil {
		return err
	}
	if err := s.withActorTx(ctx, userID, func(txCtx context.Context, tx db.GlobalTx) error {
		deleted, err := s.store.DeleteInboxItem(txCtx, tx, userID, itemID)
		if err != nil {
			return err
		}
		if !deleted {
			return apperr.New(apperr.KindNotFound, public.CodeInboxItemNotFound, "inbox item not found")
		}
		return nil
	}); err != nil {
		return err
	}
	s.logger.InfoContext(ctx, "notifications_inbox_item_deleted",
		slog.String("user_id", userID.String()),
		slog.String("inbox_item_id", itemID.String()),
	)
	return nil
}

func (s *Service) buildInboxListQuery(params public.ListInboxItemsParams) (store.InboxListQuery, pagination.Scope, *pagination.Cursor, int32, error) {
	if params.RecipientUserID == uuid.Nil() {
		return store.InboxListQuery{}, pagination.Scope{}, nil, 0, apperr.FieldError(
			public.CodeInvalidInput,
			"recipient_user_id is required",
			"recipient_user_id",
			apperr.ViolationRequired,
			"recipient_user_id is required",
		)
	}
	readState, err := domain.NormalizeReadStateFilter(params.ReadState)
	if err != nil {
		return store.InboxListQuery{}, pagination.Scope{}, nil, 0, err
	}
	categories, err := domain.NormalizeCategoryFilter(params.Categories)
	if err != nil {
		return store.InboxListQuery{}, pagination.Scope{}, nil, 0, err
	}
	severities, err := domain.NormalizeSeverityFilter(params.Severities)
	if err != nil {
		return store.InboxListQuery{}, pagination.Scope{}, nil, 0, err
	}
	pageSize, err := pagination.ValidatePageSize(params.PageSize, s.opts.DefaultPageSize, s.opts.MaxPageSize)
	if err != nil {
		return store.InboxListQuery{}, pagination.Scope{}, nil, 0, err
	}

	normTenant := domain.NormalizeOptionalUUID(params.ScopeTenantID)
	filterDigest := pagination.NewFilterHasher().
		String("read_state", string(readState)).
		UUID("scope_tenant_id", normTenant).
		StringSet("categories", categories).
		StringSet("severities", severities).
		Hex()
	scope, err := pagination.BindScope(procListInboxItems, pagination.PrincipalUser(params.RecipientUserID), "created_at", pagination.SortDesc, filterDigest)
	if err != nil {
		return store.InboxListQuery{}, pagination.Scope{}, nil, 0, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to bind inbox pagination scope")
	}
	cursor, err := s.openInboxCursor(params.PageToken, scope)
	if err != nil {
		return store.InboxListQuery{}, pagination.Scope{}, nil, 0, err
	}

	query := store.InboxListQuery{
		RecipientUserID: params.RecipientUserID,
		ReadState:       readState,
		ScopeTenantID:   normTenant,
		Categories:      categories,
		Severities:      severities,
		PageLimit:       pageSize + 1,
	}
	if cursor != nil {
		query.CursorTS = cursor.TimeParam()
		query.CursorID = cursor.UUIDParam()
		query.Backward = cursor.IsBackward()
	}
	return query, scope, cursor, pageSize, nil
}

func (s *Service) openInboxCursor(token string, scope pagination.Scope) (*pagination.Cursor, error) {
	cursor, err := s.cursorSealer.Open(token, scope)
	if err != nil || cursor == nil {
		return nil, err
	}
	if err := cursor.RequireTime(false); err != nil {
		return nil, err
	}
	if err := cursor.RequireUUID(); err != nil {
		return nil, err
	}
	return cursor, nil
}

func (s *Service) prepareInboxItem(in public.CreateInboxItemInput) (public.InboxItem, notifspi.CategorySpec, error) {
	item, err := domain.NewInboxItem(in, s.localeMatcher.Normalize(in.Locale), s.now())
	if err != nil {
		return public.InboxItem{}, notifspi.CategorySpec{}, err
	}
	spec, ok := s.categories.Lookup(item.Category)
	if !ok {
		return public.InboxItem{}, notifspi.CategorySpec{}, apperr.FieldError(
			public.CodeInvalidInput,
			"unregistered inbox category",
			"category",
			apperr.ViolationNotAllowed,
			"must be a registered inbox category",
		)
	}
	return item, spec, nil
}

func (s *Service) prepareTemplatedInboxItem(
	ctx context.Context,
	in public.CreateTemplatedInboxItemInput,
) (store.StoredInboxItem, notifspi.CategorySpec, error) {
	if s.templates == nil {
		return store.StoredInboxItem{}, notifspi.CategorySpec{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "template engine is not configured")
	}
	templateID, rawParams, loc, rendered, err := s.renderTemplatedPayload(ctx, in)
	if err != nil {
		return store.StoredInboxItem{}, notifspi.CategorySpec{}, err
	}
	item, spec, err := s.prepareInboxItem(public.CreateInboxItemInput{
		RecipientUserID: in.RecipientUserID,
		ScopeTenantID:   in.ScopeTenantID,
		Category:        in.Category,
		Severity:        in.Severity,
		Locale:          loc,
		Title:           rendered.Title,
		Body:            rendered.Body,
		ActionPath:      in.ActionPath,
		DedupKey:        in.DedupKey,
	})
	if err != nil {
		return store.StoredInboxItem{}, notifspi.CategorySpec{}, err
	}
	return store.StoredInboxItem{
		Item:           item,
		TemplateID:     templateID,
		TemplateParams: rawParams,
	}, spec, nil
}

func (s *Service) renderTemplatedPayload(
	ctx context.Context,
	in public.CreateTemplatedInboxItemInput,
) (string, []byte, string, notifspi.RenderedInboxItem, error) {
	if in.Payload == nil {
		return "", nil, "", notifspi.RenderedInboxItem{}, apperr.FieldError(
			public.CodeInvalidInput, "inbox template payload is required", "payload", apperr.ViolationRequired, "inbox template payload is required",
		)
	}
	templateID := strings.TrimSpace(in.Payload.InboxTemplateID())
	if !notifspi.ValidTemplateID(templateID) {
		return "", nil, "", notifspi.RenderedInboxItem{}, apperr.FieldError(
			public.CodeInvalidInput, "invalid inbox template id", "template_id", apperr.ViolationInvalidFormat, "must be a valid template identifier",
		)
	}
	rawParams, err := notifspi.MarshalInboxParams(in.Payload)
	if err != nil {
		s.logger.WarnContext(ctx, "notifications_inbox_template_params_marshal_failed",
			slog.String("recipient_user_id", in.RecipientUserID.String()),
			slog.String("template_id", templateID),
			slog.String("error", err.Error()),
		)
		return "", nil, "", notifspi.RenderedInboxItem{}, apperr.WrapFieldError(
			err, public.CodeInvalidInput, "invalid inbox template payload", "payload", apperr.ViolationInvalidSyntax, "must be a serializable inbox template payload",
		)
	}
	loc, rendered, err := s.templates.RenderInbox(in.Locale, in.Payload)
	if err != nil {
		s.logger.WarnContext(ctx, "notifications_inbox_template_render_failed",
			slog.String("recipient_user_id", in.RecipientUserID.String()),
			slog.String("category", string(in.Category)),
			slog.String("template_id", templateID),
			slog.String("error", err.Error()),
		)
		return "", nil, "", notifspi.RenderedInboxItem{}, apperr.WrapFieldError(
			err, public.CodeInvalidInput, "invalid inbox template payload", "payload", apperr.ViolationInvalidFormat, "failed to render inbox template payload",
		)
	}
	return templateID, rawParams, loc, rendered, nil
}

func (s *Service) insertIfInAppAllowed(
	ctx context.Context,
	tx db.GlobalTx,
	stored store.StoredInboxItem,
	spec notifspi.CategorySpec,
	dedupKey string,
) (public.CreateInboxItemResult, error) {
	item := stored.Item
	if spec.OptOutPolicy != public.OptOutRequired {
		enabled, err := s.resolveChannelEnabledReader(ctx, tx, item.RecipientUserID, item.ScopeTenantID, spec, public.ChannelInApp)
		if err != nil {
			return public.CreateInboxItemResult{}, err
		}
		if !enabled {
			telemetry.SetDiagnosticTags(ctx, map[string]string{diagKeySkipReason: skipReasonInAppPrefOff})
			s.metrics.RecordInboxItem(ctx, item.Category, public.InboxOutcomeSkippedByPreference)
			s.logger.InfoContext(ctx, "notifications_inbox_item_skipped",
				slog.String("recipient_user_id", item.RecipientUserID.String()),
				slog.String("category", string(item.Category)),
				slog.String("reason", skipReasonInAppPrefOff),
			)
			return public.CreateInboxItemResult{
				Outcome: public.InboxOutcomeSkippedByPreference,
			}, nil
		}
	}

	inserted, deduplicated, err := s.store.InsertInboxItem(ctx, tx, stored, dedupKey)
	if err != nil {
		s.logger.ErrorContext(ctx, "notifications_inbox_item_insert_failed",
			slog.String("recipient_user_id", item.RecipientUserID.String()),
			slog.String("category", string(item.Category)),
			slog.String("error", err.Error()),
		)
		return public.CreateInboxItemResult{}, err
	}
	outcome := public.InboxOutcomeCreated
	if deduplicated {
		outcome = public.InboxOutcomeDeduplicated
	}
	persisted := inserted.Item
	s.metrics.RecordInboxItem(ctx, persisted.Category, outcome)
	s.logger.InfoContext(ctx, "notifications_inbox_item_persisted",
		slog.String("inbox_item_id", persisted.ID.String()),
		slog.String("recipient_user_id", persisted.RecipientUserID.String()),
		slog.String("category", string(persisted.Category)),
		slog.String("severity", string(persisted.Severity)),
		slog.String("outcome", string(outcome)),
	)
	return public.CreateInboxItemResult{
		Outcome: outcome,
		Item:    &persisted,
	}, nil
}

func (s *Service) projectInboxItemsForRead(ctx context.Context, userID uuid.UUID, rows []store.StoredInboxItem) []public.InboxItem {
	out := make([]public.InboxItem, len(rows))
	hasTemplated := false
	for i, row := range rows {
		out[i] = row.Item
		if strings.TrimSpace(row.TemplateID) != "" {
			hasTemplated = true
		}
	}
	if !hasTemplated {
		return out
	}
	targetLocale := s.resolveReadLocale(ctx, userID)
	for i, row := range rows {
		if strings.TrimSpace(row.TemplateID) == "" {
			continue
		}
		out[i] = s.renderStoredItem(ctx, row, targetLocale)
	}
	return out
}

func (s *Service) projectInboxItemForRead(ctx context.Context, userID uuid.UUID, row store.StoredInboxItem) public.InboxItem {
	if strings.TrimSpace(row.TemplateID) == "" {
		return row.Item
	}
	return s.renderStoredItem(ctx, row, s.resolveReadLocale(ctx, userID))
}

func (s *Service) resolveReadLocale(ctx context.Context, userID uuid.UUID) string {
	if ctxLoc, ok := i18n.LocaleFromContext(ctx); ok {
		if matched, matchedOK := s.localeMatcher.MatchTag(ctxLoc); matchedOK {
			return matched
		}
	}
	return s.resolveUserLocaleOrDefault(ctx, userID, "read")
}

func (s *Service) resolveUserLocaleOrDefault(ctx context.Context, userID uuid.UUID, phase string) string {
	if s.users != nil && userID != uuid.Nil() {
		u, err := s.users.GetUserByIDGlobal(ctx, iampub.UserIDFromUUID(userID))
		if err == nil {
			if matched, matchedOK := s.localeMatcher.MatchTag(u.Locale); matchedOK {
				return matched
			}
		} else if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindNotFound {
			s.logger.WarnContext(ctx, "notifications_inbox_user_locale_lookup_failed",
				slog.String("phase", phase),
				slog.String("user_id", userID.String()),
				slog.String("error", err.Error()),
			)
		}
	}
	return s.localeMatcher.DefaultLocale()
}

func (s *Service) renderStoredItem(ctx context.Context, row store.StoredInboxItem, targetLocale string) public.InboxItem {
	templateID := strings.TrimSpace(row.TemplateID)
	if s.templates == nil {
		s.logger.WarnContext(ctx, "notifications_inbox_render_at_read_fallback",
			slog.String("inbox_item_id", row.Item.ID.String()),
			slog.String("template_id", templateID),
			slog.String("requested_locale", targetLocale),
			slog.String("error", "inbox template engine is not configured"),
		)
		return row.Item
	}
	resolvedLocale, rendered, err := s.templates.RenderInboxFromJSON(targetLocale, templateID, row.TemplateParams)
	if err != nil {
		s.logger.WarnContext(ctx, "notifications_inbox_render_at_read_fallback",
			slog.String("inbox_item_id", row.Item.ID.String()),
			slog.String("template_id", templateID),
			slog.String("requested_locale", targetLocale),
			slog.String("error", err.Error()),
		)
		return row.Item
	}
	projected := row.Item
	projected.Locale = resolvedLocale
	projected.Title = rendered.Title
	projected.Body = rendered.Body
	return projected
}

func validateUserAndItemID(userID uuid.UUID, itemID public.InboxItemID) error {
	v := apperr.NewValidator(public.CodeInvalidInput, "user_id and item_id are required")
	if userID == uuid.Nil() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if itemID.IsZero() {
		v.Add("item_id", apperr.ViolationRequired, "item_id is required")
	}
	return v.Err()
}
