package store

import (
	"bytes"
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	emptyJSONObject = "{}"
	emptyJSONArray  = "[]"
)

type providerViewRow interface {
	sqlcgen.CreateProviderRow |
		sqlcgen.GetProviderRow |
		sqlcgen.UpdateProviderRow |
		sqlcgen.TransferProviderScopeRow |
		sqlcgen.ListProvidersFirstRow |
		sqlcgen.ListProvidersDescSeekRow |
		sqlcgen.ListProvidersAscSeekRow
}

type providerRecordRow interface {
	sqlcgen.GetProviderForResolutionRow |
		sqlcgen.GetProviderForUpdateRow
}

// CreateProvider inserts a new tenant-scoped provider row and returns its safe projection.
func (s *Store) CreateProvider(ctx context.Context, tx db.Tx, rec ProviderRecord) (ProviderView, error) {
	scope := rec.OwnerScope
	if scope == "" {
		scope = llm.OwnerScopeTenant
	}
	modelRef, extraIDs, overrides := normalizeProviderCatalogLayers(
		rec.Protocol,
		rec.ModelReferenceJSON,
		rec.ExtraModelIDsJSON,
		rec.ModelOverridesJSON,
	)
	row, err := s.q.CreateProvider(ctx, raw.UnwrapTx(tx), sqlcgen.CreateProviderParams{
		ID:                 rec.ID.UUID(),
		TenantID:           rec.TenantID,
		OwnerScope:         string(scope),
		OwnerUserID:        rec.OwnerUserID,
		DisplayName:        rec.DisplayName,
		Protocol:           string(rec.Protocol),
		ConfigJson:         rec.ConfigJSON,
		ModelsJson:         rec.ModelsJSON,
		ModelReferenceJson: modelRef,
		ExtraModelIdsJson:  extraIDs,
		ModelOverridesJson: overrides,
		AuthMode:           string(rec.AuthMode),
		SecretCiphertext:   rec.SecretCiphertext,
		SecretHint:         rec.SecretHint,
		Enabled:            rec.Enabled,
		CreatedAt:          rec.CreatedAt,
		UpdatedAt:          rec.UpdatedAt,
	})
	if err != nil {
		return ProviderView{}, mapStoreErr(ctx, err, "failed to create LLM provider")
	}
	return toProviderView(row), nil
}

// GetProvider loads one tenant-scoped safe provider view omitting secret_ciphertext.
func (s *Store) GetProvider(ctx context.Context, r db.Reader, tenantID uuid.UUID, providerID llm.ProviderID) (ProviderView, error) {
	row, err := s.q.GetProvider(ctx, raw.UnwrapReader(r), sqlcgen.GetProviderParams{
		TenantID: tenantID,
		ID:       providerID.UUID(),
	})
	if err != nil {
		return ProviderView{}, mapStoreErr(ctx, err, "failed to load LLM provider")
	}
	return toProviderView(row), nil
}

// LockProviderVersion checks the saved connection without loading credentials or the catalog.
func (s *Store) LockProviderVersion(ctx context.Context, tx db.Tx, tenantID uuid.UUID, providerID llm.ProviderID) (bool, time.Time, error) {
	row, err := s.q.LockProviderVersion(ctx, raw.UnwrapTx(tx), sqlcgen.LockProviderVersionParams{
		TenantID: tenantID,
		ID:       providerID.UUID(),
	})
	if err != nil {
		return false, time.Time{}, mapStoreErr(ctx, err, "failed to lock LLM provider")
	}
	return row.Enabled, row.UpdatedAt.UTC(), nil
}

// GetProviderForResolution loads one tenant-scoped provider row including encrypted secret material for execution.
func (s *Store) GetProviderForResolution(ctx context.Context, r db.Reader, tenantID uuid.UUID, providerID llm.ProviderID) (ProviderRecord, error) {
	row, err := s.q.GetProviderForResolution(ctx, raw.UnwrapReader(r), sqlcgen.GetProviderForResolutionParams{
		TenantID: tenantID,
		ID:       providerID.UUID(),
	})
	if err != nil {
		return ProviderRecord{}, mapStoreErr(ctx, err, "failed to load LLM provider")
	}
	return toProviderRecord(row), nil
}

// GetProviderForUpdate locks and loads one tenant-scoped provider row for transactional mutation.
func (s *Store) GetProviderForUpdate(ctx context.Context, tx db.Tx, tenantID uuid.UUID, providerID llm.ProviderID) (ProviderRecord, error) {
	row, err := s.q.GetProviderForUpdate(ctx, raw.UnwrapTx(tx), sqlcgen.GetProviderForUpdateParams{
		TenantID: tenantID,
		ID:       providerID.UUID(),
	})
	if err != nil {
		return ProviderRecord{}, mapStoreErr(ctx, err, "failed to lock LLM provider")
	}
	return toProviderRecord(row), nil
}

// UpdateProvider updates mutable metadata, config, catalog, auth mode, and encrypted secret fields for one provider row.
func (s *Store) UpdateProvider(ctx context.Context, tx db.Tx, rec ProviderRecord) (ProviderView, error) {
	modelRef, extraIDs, overrides := normalizeProviderCatalogLayers(
		rec.Protocol,
		rec.ModelReferenceJSON,
		rec.ExtraModelIDsJSON,
		rec.ModelOverridesJSON,
	)
	row, err := s.q.UpdateProvider(ctx, raw.UnwrapTx(tx), sqlcgen.UpdateProviderParams{
		TenantID:           rec.TenantID,
		ID:                 rec.ID.UUID(),
		DisplayName:        rec.DisplayName,
		ConfigJson:         rec.ConfigJSON,
		ModelsJson:         rec.ModelsJSON,
		ModelReferenceJson: modelRef,
		ExtraModelIdsJson:  extraIDs,
		ModelOverridesJson: overrides,
		AuthMode:           string(rec.AuthMode),
		SecretCiphertext:   rec.SecretCiphertext,
		SecretHint:         rec.SecretHint,
		Enabled:            rec.Enabled,
		UpdatedAt:          rec.UpdatedAt,
	})
	if err != nil {
		return ProviderView{}, mapStoreErr(ctx, err, "failed to update LLM provider")
	}
	return toProviderView(row), nil
}

// TransferProviderScope updates the ownership scope and optional owner_user_id for one provider row.
func (s *Store) TransferProviderScope(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	targetScope llm.OwnerScope,
	ownerUserID *uuid.UUID,
	updatedAt time.Time,
) (ProviderView, error) {
	row, err := s.q.TransferProviderScope(ctx, raw.UnwrapTx(tx), sqlcgen.TransferProviderScopeParams{
		TenantID:    tenantID,
		ID:          providerID.UUID(),
		OwnerScope:  string(targetScope),
		OwnerUserID: ownerUserID,
		UpdatedAt:   updatedAt,
	})
	if err != nil {
		return ProviderView{}, mapStoreErr(ctx, err, "failed to transfer LLM provider scope")
	}
	return toProviderView(row), nil
}

// DeleteProvider deletes one tenant-scoped provider row and reports whether a row was removed.
func (s *Store) DeleteProvider(ctx context.Context, tx db.Tx, tenantID uuid.UUID, providerID llm.ProviderID) (bool, error) {
	n, err := s.q.DeleteProvider(ctx, raw.UnwrapTx(tx), sqlcgen.DeleteProviderParams{
		TenantID: tenantID,
		ID:       providerID.UUID(),
	})
	if err != nil {
		return false, mapStoreErr(ctx, err, "failed to delete LLM provider")
	}
	return n > 0, nil
}

// HasActiveSessionUsingProvider reports whether any open turn in tenantID currently targets providerID.
func (s *Store) HasActiveSessionUsingProvider(
	ctx context.Context,
	r db.Reader,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	excludeActorID *uuid.UUID,
) (bool, error) {
	inUse, err := s.q.HasActiveSessionUsingProvider(ctx, raw.UnwrapReader(r), sqlcgen.HasActiveSessionUsingProviderParams{
		TenantID:       tenantID,
		ProviderID:     providerID.String(),
		ExcludeActorID: excludeActorID,
	})
	if err != nil {
		return false, mapStoreErr(ctx, err, "failed to check active sessions using provider")
	}
	return inUse, nil
}

// SumProviderUsage aggregates recorded provider request logs for providerID within tenantID.
func (s *Store) SumProviderUsage(
	ctx context.Context,
	r db.Reader,
	tenantID uuid.UUID,
	providerID llm.ProviderID,
	ownerUserID *uuid.UUID,
) (ProviderUsageSummary, error) {
	row, err := s.q.SumProviderUsage(ctx, raw.UnwrapReader(r), sqlcgen.SumProviderUsageParams{
		TenantID:    tenantID,
		ProviderID:  providerID.String(),
		OwnerUserID: ownerUserID,
	})
	if err != nil {
		return ProviderUsageSummary{}, mapStoreErr(ctx, err, "failed to aggregate provider usage")
	}
	out := ProviderUsageSummary{
		RequestCount:        row.RequestCount,
		InputTokens:         row.InputTokens,
		OutputTokens:        row.OutputTokens,
		CachedTokens:        row.CachedTokens,
		CacheCreationTokens: row.CacheCreationTokens,
		ReasoningTokens:     row.ReasoningTokens,
		TotalTokens:         row.TotalTokens,
	}
	if row.RequestCount > 0 && !row.LastUsedAt.IsZero() && row.LastUsedAt.Year() > 1 {
		t := row.LastUsedAt.UTC()
		out.LastUsedAt = &t
	}
	return out, nil
}

// ListProviders returns one keyset-paginated slice of safe provider projections omitting secret_ciphertext.
func (s *Store) ListProviders(ctx context.Context, r db.Reader, q ProviderListQuery) ([]ProviderView, error) {
	dbtx := raw.UnwrapReader(r)
	if q.CursorTS == nil || q.CursorID == nil {
		rows, err := s.q.ListProvidersFirst(ctx, dbtx, sqlcgen.ListProvidersFirstParams{
			TenantID:   q.TenantID,
			Protocol:   string(q.Protocol),
			OwnerScope: string(q.OwnerScope),
			Enabled:    q.Enabled,
			PageLimit:  q.PageLimit,
		})
		return mapProviderViewRows(ctx, rows, err)
	}
	seek := sqlcgen.ListProvidersDescSeekParams{
		TenantID:   q.TenantID,
		Protocol:   string(q.Protocol),
		OwnerScope: string(q.OwnerScope),
		Enabled:    q.Enabled,
		CursorTs:   *q.CursorTS,
		CursorID:   *q.CursorID,
		PageLimit:  q.PageLimit,
	}
	if q.Backward {
		rows, err := s.q.ListProvidersAscSeek(ctx, dbtx, sqlcgen.ListProvidersAscSeekParams(seek))
		return mapProviderViewRows(ctx, rows, err)
	}
	rows, err := s.q.ListProvidersDescSeek(ctx, dbtx, seek)
	return mapProviderViewRows(ctx, rows, err)
}

func normalizeProviderCatalogLayers(protocol llm.Protocol, modelReference, extraModelIDs, modelOverrides []byte) ([]byte, []byte, []byte) {
	if protocol == llm.ProtocolACP {
		return []byte(emptyJSONObject), []byte(emptyJSONArray), []byte(emptyJSONArray)
	}
	if len(bytes.TrimSpace(modelReference)) == 0 {
		modelReference = []byte(emptyJSONObject)
	}
	if len(bytes.TrimSpace(extraModelIDs)) == 0 {
		extraModelIDs = []byte(emptyJSONArray)
	}
	if len(bytes.TrimSpace(modelOverrides)) == 0 {
		modelOverrides = []byte(emptyJSONArray)
	}
	return modelReference, extraModelIDs, modelOverrides
}

func toProviderRecord[R providerRecordRow](rawRow R) ProviderRecord {
	row := sqlcgen.GetProviderForResolutionRow(rawRow)
	return ProviderRecord{
		ID:                 llm.ProviderIDFromUUID(row.ID),
		TenantID:           row.TenantID,
		OwnerScope:         llm.OwnerScope(row.OwnerScope),
		OwnerUserID:        cloneOptionalUUID(row.OwnerUserID),
		DisplayName:        row.DisplayName,
		Protocol:           llm.Protocol(row.Protocol),
		ConfigJSON:         row.ConfigJson,
		ModelsJSON:         row.ModelsJson,
		ModelReferenceJSON: row.ModelReferenceJson,
		ExtraModelIDsJSON:  row.ExtraModelIdsJson,
		ModelOverridesJSON: row.ModelOverridesJson,
		AuthMode:           llm.AuthMode(row.AuthMode),
		SecretCiphertext:   row.SecretCiphertext,
		SecretHint:         row.SecretHint,
		Enabled:            row.Enabled,
		CreatedAt:          row.CreatedAt.UTC(),
		UpdatedAt:          row.UpdatedAt.UTC(),
	}
}

func toProviderView[R providerViewRow](rawRow R) ProviderView {
	row := sqlcgen.GetProviderRow(rawRow)
	return ProviderView{
		ID:                 llm.ProviderIDFromUUID(row.ID),
		TenantID:           row.TenantID,
		OwnerScope:         llm.OwnerScope(row.OwnerScope),
		OwnerUserID:        cloneOptionalUUID(row.OwnerUserID),
		DisplayName:        row.DisplayName,
		Protocol:           llm.Protocol(row.Protocol),
		ConfigJSON:         row.ConfigJson,
		ModelsJSON:         row.ModelsJson,
		ModelReferenceJSON: row.ModelReferenceJson,
		ExtraModelIDsJSON:  row.ExtraModelIdsJson,
		ModelOverridesJSON: row.ModelOverridesJson,
		AuthMode:           llm.AuthMode(row.AuthMode),
		SecretHint:         row.SecretHint,
		Enabled:            row.Enabled,
		CreatedAt:          row.CreatedAt.UTC(),
		UpdatedAt:          row.UpdatedAt.UTC(),
	}
}

func cloneOptionalUUID(in *uuid.UUID) *uuid.UUID {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

func mapProviderViewRows[R providerViewRow](ctx context.Context, rows []R, err error) ([]ProviderView, error) {
	if err != nil {
		return nil, mapStoreErr(ctx, err, "failed to list LLM providers")
	}
	out := make([]ProviderView, len(rows))
	for i, rawRow := range rows {
		out[i] = toProviderView(rawRow)
	}
	return out, nil
}

func mapStoreErr(ctx context.Context, err error, msg string) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if ctx.Err() != nil && isPGCode(err, pgerrcode.QueryCanceled) {
		return ctx.Err()
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.New(apperr.KindNotFound, llm.CodeProviderNotFound, "LLM provider not found")
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgerrcode.UniqueViolation {
		switch pgErr.ConstraintName {
		case "uq_llm_providers_tenant_display_name",
			"uq_llm_providers_tenant_scope_display_name",
			"uq_llm_providers_user_scope_display_name":
			return apperr.Wrap(err, apperr.KindConflict, llm.CodeProviderNameConflict, "LLM provider display_name already exists in scope")
		}
		return apperr.Wrap(err, apperr.KindConflict, llm.CodeProviderStoreFailed, "LLM provider uniqueness conflict")
	}
	return apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, msg)
}
