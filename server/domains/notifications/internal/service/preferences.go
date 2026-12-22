package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// GetPreferences returns effective 4NF preferences across all registered categories and channels.
// Nil scopeTenantID targets the user's account-global defaults.
func (s *Service) GetPreferences(ctx context.Context, userID uuid.UUID, scopeTenantID *uuid.UUID) ([]public.CategoryPreferenceView, error) {
	if userID == uuid.Nil() {
		return nil, apperr.FieldError(public.CodeInvalidInput, "user_id is required", "user_id", apperr.ViolationRequired, "user_id is required")
	}
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	if err := s.verifyScopeTenantMembership(ctx, userID, normTenant); err != nil {
		return nil, err
	}

	var rows []public.ChannelPreferenceEntry
	if err := s.withActorRead(ctx, userID, func(txCtx context.Context, r db.GlobalReader) error {
		var listErr error
		rows, listErr = s.store.ListUserPreferencesForScopes(txCtx, r, userID, normTenant)
		return listErr
	}); err != nil {
		return nil, err
	}

	agg, err := domain.NewUserPreferences(userID, normTenant, s.categories, s.channels, rows)
	if err != nil {
		return nil, err
	}
	return agg.Views(), nil
}

// UpdatePreferences applies atomic 4NF per-(category, channel) patches without affecting sibling channels,
// enforcing registered categories, OptOutPolicy, registered channels, and fail-closed tenant membership.
func (s *Service) UpdatePreferences(
	ctx context.Context,
	userID uuid.UUID,
	scopeTenantID *uuid.UUID,
	patches []public.ChannelPreferencePatch,
) ([]public.CategoryPreferenceView, error) {
	if userID == uuid.Nil() {
		return nil, apperr.FieldError(public.CodeInvalidInput, "user_id is required", "user_id", apperr.ViolationRequired, "user_id is required")
	}
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	if err := s.verifyScopeTenantMembership(ctx, userID, normTenant); err != nil {
		return nil, err
	}

	now := s.now()
	validatorAgg, err := domain.NewUserPreferences(userID, normTenant, s.categories, s.channels, nil)
	if err != nil {
		return nil, err
	}
	if _, valErr := validatorAgg.ApplyPatches(patches, now); valErr != nil {
		return nil, valErr
	}

	var (
		plan  domain.PreferencePatchPlan
		views []public.CategoryPreferenceView
	)
	if txErr := s.withActorTx(ctx, userID, func(txCtx context.Context, tx db.GlobalTx) error {
		var applyErr error
		plan, views, applyErr = s.applyPatchesTx(txCtx, tx, userID, normTenant, patches, now)
		return applyErr
	}); txErr != nil {
		return nil, txErr
	}

	s.recordPatchMutations(ctx, userID, normTenant, plan)
	return views, nil
}

// ResetPreferences removes persisted 4NF preference overrides at the requested scope
// (all configurable categories when category is nil, or one configurable category when non-nil).
func (s *Service) ResetPreferences(
	ctx context.Context,
	userID uuid.UUID,
	scopeTenantID *uuid.UUID,
	category *public.Category,
) ([]public.CategoryPreferenceView, error) {
	if userID == uuid.Nil() {
		return nil, apperr.FieldError(public.CodeInvalidInput, "user_id is required", "user_id", apperr.ViolationRequired, "user_id is required")
	}
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	if err := s.verifyScopeTenantMembership(ctx, userID, normTenant); err != nil {
		return nil, err
	}
	var normCat *public.Category
	if category != nil {
		resolved, err := s.validateResetCategory(*category)
		if err != nil {
			return nil, err
		}
		normCat = &resolved
	}

	var (
		resetCells []domain.PreferenceCell
		views      []public.CategoryPreferenceView
	)
	if txErr := s.withActorTx(ctx, userID, func(txCtx context.Context, tx db.GlobalTx) error {
		var resetErr error
		resetCells, views, resetErr = s.resetPreferencesTx(txCtx, tx, userID, normTenant, normCat)
		return resetErr
	}); txErr != nil {
		return nil, txErr
	}

	for _, cell := range resetCells {
		s.metrics.RecordPreferenceMutation(ctx, metrics.PreferenceActionReset, cell.Channel)
	}
	s.logger.InfoContext(ctx, "notifications_preferences_reset",
		slog.String("user_id", userID.String()),
		slog.String("scope_tenant_id", optionalUUIDString(normTenant)),
		slog.String("category", optionalCategoryString(normCat)),
		slog.Int("reset_cell_count", len(resetCells)),
	)
	return views, nil
}

// IsChannelEnabled reports whether channel is effectively enabled for (userID, scopeTenantID, category)
// under tenant -> global -> category-default inheritance.
func (s *Service) IsChannelEnabled(
	ctx context.Context,
	userID uuid.UUID,
	scopeTenantID *uuid.UUID,
	category public.Category,
	channel public.Channel,
) (bool, error) {
	if userID == uuid.Nil() {
		return false, apperr.FieldError(public.CodeInvalidInput, "user_id is required", "user_id", apperr.ViolationRequired, "user_id is required")
	}
	spec, chSpec, err := s.lookupCategoryAndChannel(category, channel)
	if err != nil {
		return false, err
	}
	if spec.OptOutPolicy == public.OptOutRequired {
		return true, nil
	}
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	var enabled bool
	if readErr := s.withActorRead(ctx, userID, func(txCtx context.Context, r db.GlobalReader) error {
		var resolveErr error
		enabled, resolveErr = s.resolveChannelEnabledReader(txCtx, r, userID, normTenant, spec, chSpec.Channel)
		return resolveErr
	}); readErr != nil {
		return false, readErr
	}
	return enabled, nil
}

// SetChannelEnabled atomically persists a single 4NF channel override row without affecting sibling channels.
func (s *Service) SetChannelEnabled(
	ctx context.Context,
	userID uuid.UUID,
	scopeTenantID *uuid.UUID,
	category public.Category,
	channel public.Channel,
	enabled bool,
) error {
	if userID == uuid.Nil() {
		return apperr.FieldError(public.CodeInvalidInput, "user_id is required", "user_id", apperr.ViolationRequired, "user_id is required")
	}
	spec, chSpec, err := s.lookupCategoryAndChannel(category, channel)
	if err != nil {
		return err
	}
	if spec.OptOutPolicy == public.OptOutRequired {
		return apperr.FieldError(
			public.CodeMandatoryCategory,
			"required notification categories cannot be modified",
			"category",
			apperr.ViolationNotAllowed,
			"required notification categories cannot be modified",
		)
	}
	normTenant := domain.NormalizeOptionalUUID(scopeTenantID)
	entry := public.ChannelPreferenceEntry{
		ID:            uuid.NewV7(),
		UserID:        userID,
		ScopeTenantID: normTenant,
		Category:      spec.Category,
		Channel:       chSpec.Channel,
		Enabled:       enabled,
		UpdatedAt:     s.now(),
	}
	if txErr := s.withActorTx(ctx, userID, func(txCtx context.Context, tx db.GlobalTx) error {
		_, upErr := s.store.UpsertChannelPreference(txCtx, tx, entry)
		return upErr
	}); txErr != nil {
		return txErr
	}

	s.metrics.RecordPreferenceMutation(ctx, metrics.PreferenceActionSet, chSpec.Channel)
	s.logger.InfoContext(ctx, "notifications_channel_preference_set",
		slog.String("user_id", userID.String()),
		slog.String("scope_tenant_id", optionalUUIDString(normTenant)),
		slog.String("category", string(spec.Category)),
		slog.String("channel", string(chSpec.Channel)),
		slog.Bool("enabled", enabled),
	)
	return nil
}

func (s *Service) applyPatchesTx(
	ctx context.Context,
	tx db.GlobalTx,
	userID uuid.UUID,
	normTenant *uuid.UUID,
	patches []public.ChannelPreferencePatch,
	now time.Time,
) (domain.PreferencePatchPlan, []public.CategoryPreferenceView, error) {
	rows, err := s.store.ListUserPreferencesForScopes(ctx, tx, userID, normTenant)
	if err != nil {
		return domain.PreferencePatchPlan{}, nil, err
	}
	agg, err := domain.NewUserPreferences(userID, normTenant, s.categories, s.channels, rows)
	if err != nil {
		return domain.PreferencePatchPlan{}, nil, err
	}
	plan, err := agg.ApplyPatches(patches, now)
	if err != nil {
		return domain.PreferencePatchPlan{}, nil, err
	}
	for _, cell := range plan.Deletes {
		if _, delErr := s.store.DeleteChannelPreference(ctx, tx, userID, normTenant, cell.Category, cell.Channel); delErr != nil {
			return domain.PreferencePatchPlan{}, nil, delErr
		}
	}
	for _, entry := range plan.Upserts {
		if _, upErr := s.store.UpsertChannelPreference(ctx, tx, entry); upErr != nil {
			return domain.PreferencePatchPlan{}, nil, upErr
		}
	}
	reloaded, err := s.store.ListUserPreferencesForScopes(ctx, tx, userID, normTenant)
	if err != nil {
		return domain.PreferencePatchPlan{}, nil, err
	}
	finalAgg, err := domain.NewUserPreferences(userID, normTenant, s.categories, s.channels, reloaded)
	if err != nil {
		return domain.PreferencePatchPlan{}, nil, err
	}
	return plan, finalAgg.Views(), nil
}

func (s *Service) resetPreferencesTx(
	ctx context.Context,
	tx db.GlobalTx,
	userID uuid.UUID,
	normTenant *uuid.UUID,
	normCat *public.Category,
) ([]domain.PreferenceCell, []public.CategoryPreferenceView, error) {
	beforeRows, err := s.store.ListUserPreferencesForScopes(ctx, tx, userID, normTenant)
	if err != nil {
		return nil, nil, err
	}
	agg, err := domain.NewUserPreferences(userID, normTenant, s.categories, s.channels, beforeRows)
	if err != nil {
		return nil, nil, err
	}
	resetCells := agg.ComputeResetCells(normCat)

	if normCat != nil {
		if _, delErr := s.store.DeleteCategoryScopePreferences(ctx, tx, userID, normTenant, *normCat); delErr != nil {
			return nil, nil, delErr
		}
	} else {
		if _, delErr := s.store.DeleteScopePreferences(ctx, tx, userID, normTenant); delErr != nil {
			return nil, nil, delErr
		}
	}

	reloaded, err := s.store.ListUserPreferencesForScopes(ctx, tx, userID, normTenant)
	if err != nil {
		return nil, nil, err
	}
	finalAgg, err := domain.NewUserPreferences(userID, normTenant, s.categories, s.channels, reloaded)
	if err != nil {
		return nil, nil, err
	}
	return resetCells, finalAgg.Views(), nil
}

func (s *Service) resolveChannelEnabledReader(
	ctx context.Context,
	r db.GlobalReader,
	userID uuid.UUID,
	scopeTenantID *uuid.UUID,
	spec notifspi.CategorySpec,
	channel public.Channel,
) (bool, error) {
	if spec.OptOutPolicy == public.OptOutRequired {
		return true, nil
	}
	chSpec, ok := s.channels.Lookup(channel)
	if !ok {
		return false, apperr.FieldError(
			public.CodeInvalidInput,
			"unsupported notification preference channel",
			"channel",
			apperr.ViolationNotAllowed,
			"must be a supported notification preference channel",
		)
	}
	entry, found, err := s.store.GetEffectiveChannelPreference(ctx, r, userID, scopeTenantID, spec.Category, chSpec.Channel)
	if err != nil {
		return false, err
	}
	if found {
		return entry.Enabled, nil
	}
	return spec.DefaultChannelEnabled(chSpec), nil
}

func (s *Service) lookupCategoryAndChannel(category public.Category, channel public.Channel) (notifspi.CategorySpec, notifspi.PreferenceChannel, error) {
	cat := public.Category(strings.ToUpper(strings.TrimSpace(string(category))))
	spec, ok := s.categories.Lookup(cat)
	if !ok {
		code := apperr.ViolationNotAllowed
		if cat == "" {
			code = apperr.ViolationRequired
		}
		return notifspi.CategorySpec{}, notifspi.PreferenceChannel{}, apperr.FieldError(
			public.CodeInvalidInput,
			"unsupported notification preference category",
			"category",
			code,
			"must be a supported notification preference category",
		)
	}
	ch := public.Channel(strings.ToLower(strings.TrimSpace(string(channel))))
	chSpec, ok := s.channels.Lookup(ch)
	if !ok {
		code := apperr.ViolationNotAllowed
		if ch == "" {
			code = apperr.ViolationRequired
		}
		return notifspi.CategorySpec{}, notifspi.PreferenceChannel{}, apperr.FieldError(
			public.CodeInvalidInput,
			"unsupported notification preference channel",
			"channel",
			code,
			"must be a supported notification preference channel",
		)
	}
	return spec, chSpec, nil
}

func (s *Service) validateResetCategory(category public.Category) (public.Category, error) {
	cat := public.Category(strings.ToUpper(strings.TrimSpace(string(category))))
	spec, ok := s.categories.Lookup(cat)
	if !ok {
		code := apperr.ViolationNotAllowed
		if cat == "" {
			code = apperr.ViolationRequired
		}
		return "", apperr.FieldError(
			public.CodeInvalidInput,
			"unsupported notification preference category",
			"category",
			code,
			"must be a supported notification preference category",
		)
	}
	if spec.OptOutPolicy == public.OptOutRequired {
		return "", apperr.FieldError(
			public.CodeMandatoryCategory,
			"required notification categories cannot be modified",
			"category",
			apperr.ViolationNotAllowed,
			"required notification categories cannot be modified",
		)
	}
	return spec.Category, nil
}

func (s *Service) verifyScopeTenantMembership(ctx context.Context, userID uuid.UUID, scopeTenantID *uuid.UUID) error {
	if scopeTenantID == nil {
		return nil
	}
	if s.tenants == nil {
		s.logger.WarnContext(ctx, "notifications_tenant_reader_not_configured",
			slog.String("user_id", userID.String()),
			slog.String("scope_tenant_id", scopeTenantID.String()),
		)
		return apperr.New(apperr.KindInternal, public.CodePreconditionFailed, "tenant membership reader is not configured")
	}

	tenantID := iampub.TenantIDFromUUID(*scopeTenantID)
	member, err := s.tenants.IsTenantMember(ctx, tenantID, iampub.UserIDFromUUID(userID))
	if err != nil {
		if isNotFoundError(err) {
			return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "caller is not a member of scope_tenant_id")
		}
		s.logger.WarnContext(ctx, "notifications_tenant_membership_check_failed",
			slog.String("user_id", userID.String()),
			slog.String("scope_tenant_id", scopeTenantID.String()),
			slog.String("error", err.Error()),
		)
		return err
	}
	if !member {
		return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "caller is not a member of scope_tenant_id")
	}
	return nil
}

func (s *Service) recordPatchMutations(ctx context.Context, userID uuid.UUID, normTenant *uuid.UUID, plan domain.PreferencePatchPlan) {
	for _, entry := range plan.Upserts {
		s.metrics.RecordPreferenceMutation(ctx, metrics.PreferenceActionSet, entry.Channel)
	}
	for _, cell := range plan.Deletes {
		s.metrics.RecordPreferenceMutation(ctx, metrics.PreferenceActionReset, cell.Channel)
	}
	s.logger.InfoContext(ctx, "notifications_preferences_updated",
		slog.String("user_id", userID.String()),
		slog.String("scope_tenant_id", optionalUUIDString(normTenant)),
		slog.Int("upsert_count", len(plan.Upserts)),
		slog.Int("reset_count", len(plan.Deletes)),
	)
}

func optionalUUIDString(id *uuid.UUID) string {
	if id == nil || *id == uuid.Nil() {
		return ""
	}
	return id.String()
}

func optionalCategoryString(cat *public.Category) string {
	if cat == nil {
		return ""
	}
	return string(*cat)
}

func isNotFoundError(err error) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Kind == apperr.KindNotFound
}
