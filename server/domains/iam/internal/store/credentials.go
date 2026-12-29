package store

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

type (
	// MemberCredential contains only the authorization state for an active member.
	MemberCredential struct {
		Role        public.Role
		Scopes      []string
		ExpiresAt   *time.Time
		GraceEndsAt *time.Time
		RevokedAt   *time.Time
	}

	apiKeyHashBatchDBTX struct {
		bs       raw.BatchDBTX
		setSQL   string
		setArgs  []any
		setupErr error
		cleared  bool
	}

	apiKeyHashBatchRow struct {
		b         *apiKeyHashBatchDBTX
		ctx       context.Context
		querySQL  string
		queryArgs []any
	}
)

// SetAPIKeySHA256 enables digest-scoped key discovery on this transaction only.
func (s *Store) SetAPIKeySHA256(ctx context.Context, tx db.GlobalTx, digest []byte) error {
	return storeError(s.q.SetAPIKeySHA256(ctx, raw.UnwrapGlobalTx(tx), digest), "failed to set API key scope")
}

// CreateTenantAPIKey inserts a digest-backed key in the selected tenant and returns only metadata.
func (s *Store) CreateTenantAPIKey(ctx context.Context, tx db.Tx, key public.TenantAPIKey, digest []byte) (public.TenantAPIKey, error) {
	row, err := s.q.CreateTenantAPIKey(ctx, raw.UnwrapTx(tx), sqlcgen.CreateTenantAPIKeyParams{
		ID: key.ID, TenantID: key.TenantID.UUID(), Name: key.Name, KeyPrefix: key.KeyPrefix, TokenSha256: digest,
		Scopes: key.Scopes, Environment: key.Environment, CreatedByUserID: key.CreatedByUserID.UUID(),
		ExpiresAt: key.ExpiresAt, CreatedAt: key.CreatedAt,
	})
	return toDomainTenantAPIKey(row), storeError(err, "failed to create tenant API key")
}

// ListTenantAPIKeys returns filtered, keyset-paginated key metadata in the selected tenant.
func (s *Store) ListTenantAPIKeys(ctx context.Context, r db.Reader, filter ListTenantAPIKeysFilter) ([]public.TenantAPIKey, error) {
	conn := raw.UnwrapReader(r)
	out, err := pagination.DispatchFixedByFlag(
		pagination.SortDesc,
		filter.CursorTs != nil && filter.CursorID != nil,
		filter.Backward,
		pagination.FixedFlagQueries[public.TenantAPIKey]{
			First:    bindQuery(ctx, conn, filter, s.q.ListTenantAPIKeysFirst, apiKeyFirstParams, mapAPIKeyFirstRow),
			AscSeek:  bindQuery(ctx, conn, filter, s.q.ListTenantAPIKeysAscSeek, apiKeyAscParams, mapAPIKeyAscRow),
			DescSeek: bindQuery(ctx, conn, filter, s.q.ListTenantAPIKeysDescSeek, apiKeyDescParams, mapAPIKeyDescRow),
		},
	)
	return out, storeError(err, "failed to list tenant API keys")
}

func apiKeyFirstParams(filter ListTenantAPIKeysFilter) sqlcgen.ListTenantAPIKeysFirstParams {
	return sqlcgen.ListTenantAPIKeysFirstParams{
		TenantID: filter.TenantID.UUID(), Statuses: filter.Statuses, Now: filter.Now,
		QueryLike: filter.QueryLike, PageLimit: filter.Limit,
	}
}

func apiKeyAscParams(filter ListTenantAPIKeysFilter) sqlcgen.ListTenantAPIKeysAscSeekParams {
	return sqlcgen.ListTenantAPIKeysAscSeekParams{
		TenantID: filter.TenantID.UUID(), Statuses: filter.Statuses, Now: filter.Now,
		QueryLike: filter.QueryLike, CursorTs: filter.CursorTs.UTC(),
		CursorID: *filter.CursorID, PageLimit: filter.Limit,
	}
}

func apiKeyDescParams(filter ListTenantAPIKeysFilter) sqlcgen.ListTenantAPIKeysDescSeekParams {
	return sqlcgen.ListTenantAPIKeysDescSeekParams(apiKeyAscParams(filter))
}

func mapAPIKeyFirstRow(row sqlcgen.ListTenantAPIKeysFirstRow) public.TenantAPIKey {
	return toDomainTenantAPIKey(sqlcgen.CreateTenantAPIKeyRow(row))
}

func mapAPIKeyAscRow(row sqlcgen.ListTenantAPIKeysAscSeekRow) public.TenantAPIKey {
	return toDomainTenantAPIKey(sqlcgen.CreateTenantAPIKeyRow(row))
}

func mapAPIKeyDescRow(row sqlcgen.ListTenantAPIKeysDescSeekRow) public.TenantAPIKey {
	return toDomainTenantAPIKey(sqlcgen.CreateTenantAPIKeyRow(row))
}

// GetTenantAPIKeyByHash sets the digest scope, resolves one candidate key, and clears the private GUC before returning.
// Requires an active transactional GlobalReader (panics on non-tx handles) and pipelines all three statements into
// one DB round trip via BatchDBTX.SendBatch.
func (s *Store) GetTenantAPIKeyByHash(ctx context.Context, r db.GlobalReader, digest []byte) (public.TenantAPIKey, error) {
	conn := raw.UnwrapActiveGlobalTx(r)
	return s.getTenantAPIKeyByHashBatched(ctx, r, conn, digest)
}

func (s *Store) getTenantAPIKeyByHashBatched(
	ctx context.Context,
	r db.GlobalReader,
	conn raw.BatchDBTX,
	digest []byte,
) (public.TenantAPIKey, error) {
	var rec apiKeyHashBatchDBTX
	rec.bs = conn
	if err := s.q.SetAPIKeySHA256(ctx, &rec, digest); err != nil {
		return public.TenantAPIKey{}, storeError(err, "failed to set API key scope")
	}
	row, queryErr := s.q.GetTenantAPIKeyByHash(ctx, &rec, digest)
	if rec.setupErr != nil {
		return public.TenantAPIKey{}, storeError(rec.setupErr, "failed to set API key scope")
	}
	domainKey := toDomainTenantAPIKey(sqlcgen.CreateTenantAPIKeyRow(row))
	fnErr := keyError(queryErr, "failed to query tenant API key")
	if rec.cleared {
		return domainKey, fnErr
	}
	outErr := db.ResetScopedGUC(ctx, r, gucTenantKeyDigest, fnErr)
	return domainKey, wrapScopedGUCError(outErr, fnErr, "failed to clear API key scope")
}

func (b *apiKeyHashBatchDBTX) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	b.setSQL = sql
	b.setArgs = args
	return pgconn.CommandTag{}, nil
}

func (b *apiKeyHashBatchDBTX) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected Query on apiKeyHashBatchDBTX")
}

func (b *apiKeyHashBatchDBTX) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return &apiKeyHashBatchRow{b: b, ctx: ctx, querySQL: sql, queryArgs: args}
}

func (r *apiKeyHashBatchRow) Scan(dest ...any) error {
	var batch pgx.Batch
	batch.Queue(r.b.setSQL, r.b.setArgs...)
	batch.Queue(r.querySQL, r.queryArgs...)
	batch.Queue(r.b.setSQL, []byte{})

	br := r.b.bs.SendBatch(r.ctx, &batch)
	defer func() { _ = br.Close() }()

	if _, err := br.Exec(); err != nil {
		r.b.setupErr = err
		return err
	}
	scanErr := br.QueryRow().Scan(dest...)
	if scanErr == nil || errors.Is(scanErr, pgx.ErrNoRows) {
		_, clearErr := br.Exec()
		closeErr := br.Close()
		if clearErr == nil && closeErr == nil {
			r.b.cleared = true
		}
		return scanErr
	}
	return scanErr
}

// GetTenantAPIKeyForUpdate locks a key in the selected tenant.
func (s *Store) GetTenantAPIKeyForUpdate(ctx context.Context, tx db.Tx, tenantID public.TenantID, id uuid.UUID) (public.TenantAPIKey, error) {
	row, err := s.q.GetTenantAPIKeyForUpdate(ctx, raw.UnwrapTx(tx), sqlcgen.GetTenantAPIKeyForUpdateParams{TenantID: tenantID.UUID(), ID: id})
	return toDomainTenantAPIKey(sqlcgen.CreateTenantAPIKeyRow(row)), keyError(err, "failed to lock tenant API key")
}

// RotateTenantAPIKey atomically starts predecessor grace and inserts the single successor.
func (s *Store) RotateTenantAPIKey(ctx context.Context, tx db.Tx, tenantID public.TenantID, oldID uuid.UUID, createdBy public.UserID, in CredentialRotation) (public.TenantAPIKey, []byte, error) {
	row, err := s.q.RotateTenantAPIKey(ctx, raw.UnwrapTx(tx), sqlcgen.RotateTenantAPIKeyParams{
		TenantID: tenantID.UUID(), OldID: oldID, NewID: in.NewID, KeyPrefix: in.Prefix, TokenSha256: in.TokenSHA256,
		CreatedByUserID: createdBy.UUID(), At: in.At, GraceEndsAt: in.GraceEndsAt,
	})
	return toDomainTenantAPIKey(sqlcgen.CreateTenantAPIKeyRow{
		ID: row.ID, TenantID: row.TenantID, Name: row.Name, KeyPrefix: row.KeyPrefix, Scopes: row.Scopes,
		Environment: row.Environment, CreatedByUserID: row.CreatedByUserID, ExpiresAt: row.ExpiresAt,
		GraceEndsAt: row.GraceEndsAt, RotatedFromID: row.RotatedFromID, LastUsedAt: row.LastUsedAt,
		RevokedAt: row.RevokedAt, CreatedAt: row.CreatedAt,
	}), row.OldSha256, rotationError(err, "failed to rotate tenant API key")
}

// RevokeTenantAPIKey revokes a key in the selected tenant and returns its digest for cache invalidation only.
func (s *Store) RevokeTenantAPIKey(ctx context.Context, tx db.Tx, tenantID public.TenantID, id uuid.UUID, at time.Time) ([]byte, error) {
	digest, err := s.q.RevokeTenantAPIKey(ctx, raw.UnwrapTx(tx), sqlcgen.RevokeTenantAPIKeyParams{TenantID: tenantID.UUID(), ID: id, At: at})
	return digest, keyError(err, "failed to revoke tenant API key")
}

// RevokeAllTenantAPIKeys revokes every active key in tenantID and returns their digests for cache invalidation.
func (s *Store) RevokeAllTenantAPIKeys(ctx context.Context, tx db.Tx, tenantID public.TenantID, at time.Time) ([][]byte, error) {
	digests, err := s.q.RevokeAllTenantAPIKeys(ctx, raw.UnwrapTx(tx), sqlcgen.RevokeAllTenantAPIKeysParams{
		RevokedAt: at,
		TenantID:  tenantID.UUID(),
	})
	return digests, storeError(err, "failed to revoke tenant API keys")
}

// TouchTenantAPIKey advances last_used_at for a live key in the selected tenant, subject to cutoff.
func (s *Store) TouchTenantAPIKey(ctx context.Context, tx db.Tx, tenantID public.TenantID, id uuid.UUID, at, cutoff time.Time) (bool, error) {
	n, err := s.q.TouchTenantAPIKey(ctx, raw.UnwrapTx(tx), sqlcgen.TouchTenantAPIKeyParams{
		TenantID: tenantID.UUID(), ID: id, At: at, Cutoff: cutoff,
	})
	return n != 0, storeError(err, "failed to touch tenant API key")
}

// CreatePAT inserts a digest-backed personal token and returns only metadata.
func (s *Store) CreatePAT(ctx context.Context, exec db.GlobalExec, pat public.PersonalAccessToken, digest []byte) (public.PersonalAccessToken, error) {
	var scopedTenant *uuid.UUID
	if pat.ScopedTenantID != nil {
		id := pat.ScopedTenantID.UUID()
		scopedTenant = &id
	}
	row, err := s.q.CreatePAT(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.CreatePATParams{
		ID: pat.ID, UserID: pat.UserID.UUID(), Name: pat.Name, TokenPrefix: pat.TokenPrefix, TokenSha256: digest,
		Scopes: pat.Scopes, ScopedTenantID: scopedTenant, Environment: pat.Environment, ExpiresAt: pat.ExpiresAt, CreatedAt: pat.CreatedAt,
	})
	return toDomainPAT(row), storeError(err, "failed to create personal access token")
}

// ListPATs returns filtered, keyset-paginated personal access token metadata for the specified user.
func (s *Store) ListPATs(ctx context.Context, r db.GlobalReader, filter ListPATsFilter) ([]public.PersonalAccessToken, error) {
	conn := raw.UnwrapGlobalReader(r)
	out, err := pagination.DispatchFixedByFlag(
		pagination.SortDesc,
		filter.CursorTs != nil && filter.CursorID != nil,
		filter.Backward,
		pagination.FixedFlagQueries[public.PersonalAccessToken]{
			First:    bindQuery(ctx, conn, filter, s.q.ListPATsFirst, patFirstParams, mapPATFirstRow),
			AscSeek:  bindQuery(ctx, conn, filter, s.q.ListPATsAscSeek, patAscParams, mapPATAscRow),
			DescSeek: bindQuery(ctx, conn, filter, s.q.ListPATsDescSeek, patDescParams, mapPATDescRow),
		},
	)
	return out, storeError(err, "failed to list personal access tokens")
}

func patFirstParams(filter ListPATsFilter) sqlcgen.ListPATsFirstParams {
	return sqlcgen.ListPATsFirstParams{
		UserID: filter.UserID.UUID(), Statuses: filter.Statuses, Now: filter.Now,
		ScopedTenantID: filter.ScopedTenantID, QueryLike: filter.QueryLike, PageLimit: filter.Limit,
	}
}

func patAscParams(filter ListPATsFilter) sqlcgen.ListPATsAscSeekParams {
	return sqlcgen.ListPATsAscSeekParams{
		UserID: filter.UserID.UUID(), Statuses: filter.Statuses, Now: filter.Now,
		ScopedTenantID: filter.ScopedTenantID, QueryLike: filter.QueryLike,
		CursorTs: filter.CursorTs.UTC(), CursorID: *filter.CursorID, PageLimit: filter.Limit,
	}
}

func patDescParams(filter ListPATsFilter) sqlcgen.ListPATsDescSeekParams {
	return sqlcgen.ListPATsDescSeekParams(patAscParams(filter))
}

func mapPATFirstRow(row sqlcgen.ListPATsFirstRow) public.PersonalAccessToken {
	return toDomainPAT(sqlcgen.CreatePATRow(row))
}

func mapPATAscRow(row sqlcgen.ListPATsAscSeekRow) public.PersonalAccessToken {
	return toDomainPAT(sqlcgen.CreatePATRow(row))
}

func mapPATDescRow(row sqlcgen.ListPATsDescSeekRow) public.PersonalAccessToken {
	return toDomainPAT(sqlcgen.CreatePATRow(row))
}

// ResolvePAT resolves a PAT's digest joined with its owner's status.
func (s *Store) ResolvePAT(ctx context.Context, r db.GlobalReader, digest []byte) (ResolvedUserCredential, error) {
	row, err := s.q.ResolvePAT(ctx, raw.UnwrapGlobalReader(r), digest)
	if err != nil {
		return ResolvedUserCredential{}, keyError(err, "failed to query personal access token")
	}
	return toResolvedPAT(row.ID, row.UserID, row.UserStatus, row.Scopes, row.ScopedTenantID, row.ExpiresAt, row.GraceEndsAt, row.LastUsedAt, row.RevokedAt, "", false, ""), nil
}

// ResolvePATWithTenant resolves a PAT's digest joined with user status, tenant status, suspension, and membership role in a single tenant-scoped read.
func (s *Store) ResolvePATWithTenant(ctx context.Context, r db.Reader, tenantID public.TenantID, digest []byte) (ResolvedUserCredential, error) {
	row, err := s.q.ResolvePATWithTenant(ctx, raw.UnwrapReader(r), sqlcgen.ResolvePATWithTenantParams{
		TenantID:    tenantID.UUID(),
		TokenSha256: digest,
	})
	if err != nil {
		return ResolvedUserCredential{}, keyError(err, "failed to query personal access token")
	}
	return toResolvedPAT(row.ID, row.UserID, row.UserStatus, row.Scopes, row.ScopedTenantID, row.ExpiresAt, row.GraceEndsAt, row.LastUsedAt, row.RevokedAt, row.TenantStatus, row.TenantSuspendedAt != nil, row.TenantRole), nil
}

// ResolveMemberCredential reads the original record and its member in one tenant snapshot.
func (s *Store) ResolveMemberCredential(ctx context.Context, r db.Reader, tenant, member, id uuid.UUID, kind, environment string) (MemberCredential, error) {
	row, err := s.q.ResolveMemberCredential(ctx, raw.UnwrapReader(r), sqlcgen.ResolveMemberCredentialParams{
		TenantID: tenant, MemberID: member, CredentialID: id, Kind: kind, Environment: environment,
	})
	if err != nil {
		return MemberCredential{}, keyError(err, "failed to check member credential")
	}
	return MemberCredential{
		Role: public.Role(row.Role), Scopes: row.Scopes, ExpiresAt: row.ExpiresAt,
		GraceEndsAt: row.GraceEndsAt, RevokedAt: row.RevokedAt,
	}, nil
}

// ResolveTenantAPIKey resolves a Tenant API key joined with its owning tenant's status and suspension state in a single tenant-scoped read.
func (s *Store) ResolveTenantAPIKey(ctx context.Context, r db.Reader, tenantID public.TenantID, digest []byte) (ResolvedTenantAPIKey, error) {
	row, err := s.q.ResolveTenantAPIKey(ctx, raw.UnwrapReader(r), sqlcgen.ResolveTenantAPIKeyParams{
		TenantID:    tenantID.UUID(),
		TokenSha256: digest,
	})
	if err != nil {
		return ResolvedTenantAPIKey{}, keyError(err, "failed to query tenant API key")
	}
	return ResolvedTenantAPIKey{
		Key: toDomainTenantAPIKey(sqlcgen.CreateTenantAPIKeyRow{
			ID: row.ID, TenantID: row.TenantID, Name: row.Name, KeyPrefix: row.KeyPrefix, Scopes: row.Scopes,
			Environment: row.Environment, CreatedByUserID: row.CreatedByUserID, ExpiresAt: row.ExpiresAt,
			GraceEndsAt: row.GraceEndsAt, RotatedFromID: row.RotatedFromID, LastUsedAt: row.LastUsedAt,
			RevokedAt: row.RevokedAt, CreatedAt: row.CreatedAt,
		}),
		TenantStatus:    public.TenantStatus(row.TenantStatus),
		TenantSuspended: row.TenantSuspendedAt != nil,
	}, nil
}

func toResolvedPAT(
	id, userID uuid.UUID,
	userStatus string,
	scopes []string,
	scopedTenantID *uuid.UUID,
	expiresAt time.Time,
	graceEndsAt, lastUsedAt, revokedAt *time.Time,
	tenantStatus string,
	tenantSuspended bool,
	tenantRole string,
) ResolvedUserCredential {
	var scopedTenant *public.TenantID
	if scopedTenantID != nil {
		tid := public.TenantIDFromUUID(*scopedTenantID)
		scopedTenant = &tid
	}
	return ResolvedUserCredential{
		ID:              id,
		UserID:          public.UserIDFromUUID(userID),
		UserStatus:      public.UserStatus(userStatus),
		Scopes:          scopes,
		ScopedTenantID:  scopedTenant,
		ExpiresAt:       expiresAt,
		GraceEndsAt:     graceEndsAt,
		LastUsedAt:      lastUsedAt,
		RevokedAt:       revokedAt,
		TenantStatus:    public.TenantStatus(tenantStatus),
		TenantSuspended: tenantSuspended,
		TenantRole:      public.Role(tenantRole),
	}
}

// GetPATForUpdate locks a token belonging to the specified user.
func (s *Store) GetPATForUpdate(ctx context.Context, tx db.GlobalTx, userID public.UserID, id uuid.UUID) (public.PersonalAccessToken, error) {
	row, err := s.q.GetPATForUpdate(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.GetPATForUpdateParams{UserID: userID.UUID(), ID: id})
	return toDomainPAT(sqlcgen.CreatePATRow(row)), keyError(err, "failed to lock personal access token")
}

// RotatePAT atomically starts predecessor grace and inserts the single successor under the same owner and scope.
func (s *Store) RotatePAT(ctx context.Context, tx db.GlobalTx, userID public.UserID, oldID uuid.UUID, in CredentialRotation) (public.PersonalAccessToken, []byte, error) {
	row, err := s.q.RotatePAT(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.RotatePATParams{
		UserID: userID.UUID(), OldID: oldID, NewID: in.NewID, TokenPrefix: in.Prefix, TokenSha256: in.TokenSHA256,
		At: in.At, GraceEndsAt: in.GraceEndsAt,
	})
	return toDomainPAT(sqlcgen.CreatePATRow{
		ID: row.ID, UserID: row.UserID, Name: row.Name, TokenPrefix: row.TokenPrefix, Scopes: row.Scopes,
		ScopedTenantID: row.ScopedTenantID, Environment: row.Environment, ExpiresAt: row.ExpiresAt,
		GraceEndsAt: row.GraceEndsAt, RotatedFromID: row.RotatedFromID, LastUsedAt: row.LastUsedAt,
		RevokedAt: row.RevokedAt, CreatedAt: row.CreatedAt,
	}), row.OldSha256, rotationError(err, "failed to rotate personal access token")
}

// RevokePAT revokes an owned token and returns its digest for cache invalidation only.
func (s *Store) RevokePAT(ctx context.Context, exec db.GlobalExec, userID public.UserID, id uuid.UUID, at time.Time) ([]byte, error) {
	digest, err := s.q.RevokePAT(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.RevokePATParams{UserID: userID.UUID(), ID: id, At: at})
	return digest, keyError(err, "failed to revoke personal access token")
}

// RevokeAllPATs revokes every active personal access token owned by userID and returns their digests.
func (s *Store) RevokeAllPATs(ctx context.Context, exec db.GlobalExec, userID public.UserID, at time.Time) ([][]byte, error) {
	digests, err := s.q.RevokeAllUserPATs(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.RevokeAllUserPATsParams{
		UserID: userID.UUID(),
		At:     at,
	})
	return digests, storeError(err, "failed to revoke user personal access tokens")
}

// TouchPAT advances last_used_at only for an owned, live token, subject to cutoff.
func (s *Store) TouchPAT(ctx context.Context, exec db.GlobalExec, userID public.UserID, id uuid.UUID, at, cutoff time.Time) (bool, error) {
	n, err := s.q.TouchPAT(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.TouchPATParams{
		UserID: userID.UUID(), ID: id, At: at, Cutoff: cutoff,
	})
	return n != 0, storeError(err, "failed to touch personal access token")
}

func toDomainTenantAPIKey(row sqlcgen.CreateTenantAPIKeyRow) public.TenantAPIKey {
	return public.TenantAPIKey{
		ID: row.ID, TenantID: public.TenantIDFromUUID(row.TenantID), Name: row.Name, KeyPrefix: row.KeyPrefix,
		Scopes: row.Scopes, Environment: row.Environment, CreatedByUserID: public.UserIDFromUUID(row.CreatedByUserID),
		ExpiresAt: row.ExpiresAt, GraceEndsAt: row.GraceEndsAt, RotatedFromID: row.RotatedFromID,
		LastUsedAt: row.LastUsedAt, RevokedAt: row.RevokedAt, CreatedAt: row.CreatedAt,
	}
}

func toDomainPAT(row sqlcgen.CreatePATRow) public.PersonalAccessToken {
	var scopedTenant *public.TenantID
	if row.ScopedTenantID != nil {
		id := public.TenantIDFromUUID(*row.ScopedTenantID)
		scopedTenant = &id
	}
	return public.PersonalAccessToken{
		ID: row.ID, UserID: public.UserIDFromUUID(row.UserID), Name: row.Name, TokenPrefix: row.TokenPrefix,
		Scopes: row.Scopes, ScopedTenantID: scopedTenant, Environment: row.Environment, ExpiresAt: row.ExpiresAt,
		GraceEndsAt: row.GraceEndsAt, RotatedFromID: row.RotatedFromID, LastUsedAt: row.LastUsedAt,
		RevokedAt: row.RevokedAt, CreatedAt: row.CreatedAt,
	}
}

func keyError(err error, operation string) error {
	return notFoundOrStoreError(err, public.CodeKeyNotFound, "credential not found", operation)
}

func rotationError(err error, operation string) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.Wrap(err, apperr.KindPrecondition, public.CodeKeyNotRotatable, "credential cannot be rotated")
	}
	return storeError(err, operation)
}
