package store

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

type (
	batchSender interface {
		SendBatch(context.Context, *pgx.Batch) pgx.BatchResults
	}

	apiKeyHashBatchDBTX struct {
		bs       batchSender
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

// CreateTeamAPIKey inserts a digest-backed key in the selected team and returns only metadata.
func (s *Store) CreateTeamAPIKey(ctx context.Context, tx db.Tx, key public.TeamAPIKey, digest []byte) (public.TeamAPIKey, error) {
	row, err := s.q.CreateTeamAPIKey(ctx, raw.UnwrapTx(tx), sqlcgen.CreateTeamAPIKeyParams{
		ID: key.ID, TeamID: key.TeamID.UUID(), Name: key.Name, KeyPrefix: key.KeyPrefix, TokenSha256: digest,
		Scopes: key.Scopes, Environment: key.Environment, CreatedByUserID: key.CreatedByUserID.UUID(),
		ExpiresAt: key.ExpiresAt, CreatedAt: key.CreatedAt,
	})
	return toDomainTeamAPIKey(row), storeError(err, "failed to create team API key")
}

// ListTeamAPIKeys returns filtered, keyset-paginated key metadata in the selected team.
func (s *Store) ListTeamAPIKeys(ctx context.Context, r db.Reader, filter ports.ListTeamAPIKeysFilter) ([]public.TeamAPIKey, error) {
	conn := raw.UnwrapReader(r)
	switch {
	case filter.CursorTs == nil || filter.CursorID == nil:
		rows, err := s.q.ListTeamAPIKeysFirst(ctx, conn, sqlcgen.ListTeamAPIKeysFirstParams{
			TeamID: filter.TeamID.UUID(), Statuses: filter.Statuses, Now: filter.Now,
			QueryLike: filter.QueryLike, PageLimit: filter.Limit,
		})
		return mapTeamAPIKeyRows(rows, err, func(row sqlcgen.ListTeamAPIKeysFirstRow) sqlcgen.CreateTeamAPIKeyRow {
			return sqlcgen.CreateTeamAPIKeyRow(row)
		})
	case filter.Backward:
		rows, err := s.q.ListTeamAPIKeysAscSeek(ctx, conn, sqlcgen.ListTeamAPIKeysAscSeekParams{
			TeamID: filter.TeamID.UUID(), Statuses: filter.Statuses, Now: filter.Now,
			QueryLike: filter.QueryLike, CursorTs: filter.CursorTs.UTC(),
			CursorID: *filter.CursorID, PageLimit: filter.Limit,
		})
		return mapTeamAPIKeyRows(rows, err, func(row sqlcgen.ListTeamAPIKeysAscSeekRow) sqlcgen.CreateTeamAPIKeyRow {
			return sqlcgen.CreateTeamAPIKeyRow(row)
		})
	default:
		rows, err := s.q.ListTeamAPIKeysDescSeek(ctx, conn, sqlcgen.ListTeamAPIKeysDescSeekParams{
			TeamID: filter.TeamID.UUID(), Statuses: filter.Statuses, Now: filter.Now,
			QueryLike: filter.QueryLike, CursorTs: filter.CursorTs.UTC(),
			CursorID: *filter.CursorID, PageLimit: filter.Limit,
		})
		return mapTeamAPIKeyRows(rows, err, func(row sqlcgen.ListTeamAPIKeysDescSeekRow) sqlcgen.CreateTeamAPIKeyRow {
			return sqlcgen.CreateTeamAPIKeyRow(row)
		})
	}
}

func mapTeamAPIKeyRows[T any](rows []T, err error, convert func(T) sqlcgen.CreateTeamAPIKeyRow) ([]public.TeamAPIKey, error) {
	if err != nil {
		return nil, storeError(err, "failed to list team API keys")
	}
	out := make([]public.TeamAPIKey, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainTeamAPIKey(convert(row)))
	}
	return out, nil
}

// GetTeamAPIKeyByHash sets the digest scope, resolves one candidate key, and clears the private GUC before returning.
// Requires an active transactional GlobalReader (panics on non-tx handles) and pipelines all three statements into
// one DB round trip when backed by a batch-capable transaction.
func (s *Store) GetTeamAPIKeyByHash(ctx context.Context, r db.GlobalReader, digest []byte) (public.TeamAPIKey, error) {
	conn := raw.UnwrapActiveGlobalTx(r)
	if bs, ok := conn.(batchSender); ok {
		return s.getTeamAPIKeyByHashBatched(ctx, conn, bs, digest)
	}
	if err := storeError(s.q.SetAPIKeySHA256(ctx, conn, digest), "failed to set API key scope"); err != nil {
		return public.TeamAPIKey{}, err
	}
	row, err := s.q.GetTeamAPIKeyByHash(ctx, conn, digest)
	outErr := clearPrivateGUC(ctx, keyError(err, "failed to query team API key"), func(clearCtx context.Context) error {
		return s.q.SetAPIKeySHA256(clearCtx, conn, []byte{})
	}, "failed to clear API key scope")
	return toDomainTeamAPIKey(sqlcgen.CreateTeamAPIKeyRow(row)), outErr
}

func (s *Store) getTeamAPIKeyByHashBatched(
	ctx context.Context,
	conn raw.DBTX,
	bs batchSender,
	digest []byte,
) (public.TeamAPIKey, error) {
	var rec apiKeyHashBatchDBTX
	rec.bs = bs
	if err := s.q.SetAPIKeySHA256(ctx, &rec, digest); err != nil {
		return public.TeamAPIKey{}, storeError(err, "failed to set API key scope")
	}
	row, queryErr := s.q.GetTeamAPIKeyByHash(ctx, &rec, digest)
	if rec.setupErr != nil {
		return public.TeamAPIKey{}, storeError(rec.setupErr, "failed to set API key scope")
	}
	domainKey := toDomainTeamAPIKey(sqlcgen.CreateTeamAPIKeyRow(row))
	if rec.cleared {
		return domainKey, keyError(queryErr, "failed to query team API key")
	}
	outErr := clearPrivateGUC(ctx, keyError(queryErr, "failed to query team API key"), func(clearCtx context.Context) error {
		return s.q.SetAPIKeySHA256(clearCtx, conn, []byte{})
	}, "failed to clear API key scope")
	return domainKey, outErr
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

// GetTeamAPIKeyForUpdate locks a key in the selected team.
func (s *Store) GetTeamAPIKeyForUpdate(ctx context.Context, tx db.Tx, teamID public.TeamID, id uuid.UUID) (public.TeamAPIKey, error) {
	row, err := s.q.GetTeamAPIKeyForUpdate(ctx, raw.UnwrapTx(tx), sqlcgen.GetTeamAPIKeyForUpdateParams{TeamID: teamID.UUID(), ID: id})
	return toDomainTeamAPIKey(sqlcgen.CreateTeamAPIKeyRow(row)), keyError(err, "failed to lock team API key")
}

// RotateTeamAPIKey atomically starts predecessor grace and inserts the single successor.
func (s *Store) RotateTeamAPIKey(ctx context.Context, tx db.Tx, teamID public.TeamID, oldID uuid.UUID, createdBy public.UserID, in ports.CredentialRotation) (public.TeamAPIKey, []byte, error) {
	row, err := s.q.RotateTeamAPIKey(ctx, raw.UnwrapTx(tx), sqlcgen.RotateTeamAPIKeyParams{
		TeamID: teamID.UUID(), OldID: oldID, NewID: in.NewID, KeyPrefix: in.Prefix, TokenSha256: in.TokenSHA256,
		CreatedByUserID: createdBy.UUID(), At: in.At, GraceEndsAt: in.GraceEndsAt,
	})
	return toDomainTeamAPIKey(sqlcgen.CreateTeamAPIKeyRow{
		ID: row.ID, TeamID: row.TeamID, Name: row.Name, KeyPrefix: row.KeyPrefix, Scopes: row.Scopes,
		Environment: row.Environment, CreatedByUserID: row.CreatedByUserID, ExpiresAt: row.ExpiresAt,
		GraceEndsAt: row.GraceEndsAt, RotatedFromID: row.RotatedFromID, LastUsedAt: row.LastUsedAt,
		RevokedAt: row.RevokedAt, CreatedAt: row.CreatedAt,
	}), row.OldSha256, rotationError(err, "failed to rotate team API key")
}

// RevokeTeamAPIKey revokes a key in the selected team and returns its digest for cache invalidation only.
func (s *Store) RevokeTeamAPIKey(ctx context.Context, tx db.Tx, teamID public.TeamID, id uuid.UUID, at time.Time) ([]byte, error) {
	digest, err := s.q.RevokeTeamAPIKey(ctx, raw.UnwrapTx(tx), sqlcgen.RevokeTeamAPIKeyParams{TeamID: teamID.UUID(), ID: id, At: at})
	return digest, keyError(err, "failed to revoke team API key")
}

// RevokeAllTeamAPIKeys revokes every active key in teamID and returns their digests for cache invalidation.
func (s *Store) RevokeAllTeamAPIKeys(ctx context.Context, tx db.Tx, teamID public.TeamID, at time.Time) ([][]byte, error) {
	digests, err := s.q.RevokeAllTeamAPIKeys(ctx, raw.UnwrapTx(tx), sqlcgen.RevokeAllTeamAPIKeysParams{
		RevokedAt: at,
		TeamID:    teamID.UUID(),
	})
	return digests, storeError(err, "failed to revoke team API keys")
}

// TouchTeamAPIKey advances last_used_at for a live key in the selected team, subject to cutoff.
func (s *Store) TouchTeamAPIKey(ctx context.Context, tx db.Tx, teamID public.TeamID, id uuid.UUID, at, cutoff time.Time) (bool, error) {
	n, err := s.q.TouchTeamAPIKey(ctx, raw.UnwrapTx(tx), sqlcgen.TouchTeamAPIKeyParams{
		TeamID: teamID.UUID(), ID: id, At: at, Cutoff: cutoff,
	})
	return n != 0, storeError(err, "failed to touch team API key")
}

// CreatePAT inserts a digest-backed personal token and returns only metadata.
func (s *Store) CreatePAT(ctx context.Context, exec db.GlobalExec, pat public.PersonalAccessToken, digest []byte) (public.PersonalAccessToken, error) {
	var scopedTeam *uuid.UUID
	if pat.ScopedTeamID != nil {
		id := pat.ScopedTeamID.UUID()
		scopedTeam = &id
	}
	row, err := s.q.CreatePAT(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.CreatePATParams{
		ID: pat.ID, UserID: pat.UserID.UUID(), Name: pat.Name, TokenPrefix: pat.TokenPrefix, TokenSha256: digest,
		Scopes: pat.Scopes, ScopedTeamID: scopedTeam, Environment: pat.Environment, ExpiresAt: pat.ExpiresAt, CreatedAt: pat.CreatedAt,
	})
	return toDomainPAT(row), storeError(err, "failed to create personal access token")
}

// ListPATs returns filtered, keyset-paginated personal access token metadata for the specified user.
func (s *Store) ListPATs(ctx context.Context, r db.GlobalReader, filter ports.ListPATsFilter) ([]public.PersonalAccessToken, error) {
	conn := raw.UnwrapGlobalReader(r)
	switch {
	case filter.CursorTs == nil || filter.CursorID == nil:
		rows, err := s.q.ListPATsFirst(ctx, conn, sqlcgen.ListPATsFirstParams{
			UserID: filter.UserID.UUID(), Statuses: filter.Statuses, Now: filter.Now,
			ScopedTeamID: filter.ScopedTeamID, QueryLike: filter.QueryLike, PageLimit: filter.Limit,
		})
		return mapPATRows(rows, err, func(row sqlcgen.ListPATsFirstRow) sqlcgen.CreatePATRow { return sqlcgen.CreatePATRow(row) })
	case filter.Backward:
		rows, err := s.q.ListPATsAscSeek(ctx, conn, sqlcgen.ListPATsAscSeekParams{
			UserID: filter.UserID.UUID(), Statuses: filter.Statuses, Now: filter.Now,
			ScopedTeamID: filter.ScopedTeamID, QueryLike: filter.QueryLike,
			CursorTs: filter.CursorTs.UTC(), CursorID: *filter.CursorID, PageLimit: filter.Limit,
		})
		return mapPATRows(rows, err, func(row sqlcgen.ListPATsAscSeekRow) sqlcgen.CreatePATRow { return sqlcgen.CreatePATRow(row) })
	default:
		rows, err := s.q.ListPATsDescSeek(ctx, conn, sqlcgen.ListPATsDescSeekParams{
			UserID: filter.UserID.UUID(), Statuses: filter.Statuses, Now: filter.Now,
			ScopedTeamID: filter.ScopedTeamID, QueryLike: filter.QueryLike,
			CursorTs: filter.CursorTs.UTC(), CursorID: *filter.CursorID, PageLimit: filter.Limit,
		})
		return mapPATRows(rows, err, func(row sqlcgen.ListPATsDescSeekRow) sqlcgen.CreatePATRow { return sqlcgen.CreatePATRow(row) })
	}
}

func mapPATRows[T any](rows []T, err error, convert func(T) sqlcgen.CreatePATRow) ([]public.PersonalAccessToken, error) {
	if err != nil {
		return nil, storeError(err, "failed to list personal access tokens")
	}
	out := make([]public.PersonalAccessToken, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainPAT(convert(row)))
	}
	return out, nil
}

// ResolvePAT resolves a PAT's digest joined with its owner's status.
func (s *Store) ResolvePAT(ctx context.Context, r db.GlobalReader, digest []byte) (ports.ResolvedUserCredential, error) {
	row, err := s.q.ResolvePAT(ctx, raw.UnwrapGlobalReader(r), digest)
	if err != nil {
		return ports.ResolvedUserCredential{}, keyError(err, "failed to query personal access token")
	}
	return toResolvedPAT(row.ID, row.UserID, row.UserStatus, row.Scopes, row.ScopedTeamID, row.ExpiresAt, row.GraceEndsAt, row.LastUsedAt, row.RevokedAt, "", false, ""), nil
}

// ResolvePATWithTeam resolves a PAT's digest joined with user status, team status, suspension, and membership role in a single team-scoped read.
func (s *Store) ResolvePATWithTeam(ctx context.Context, r db.Reader, teamID public.TeamID, digest []byte) (ports.ResolvedUserCredential, error) {
	row, err := s.q.ResolvePATWithTeam(ctx, raw.UnwrapReader(r), sqlcgen.ResolvePATWithTeamParams{
		TeamID:      teamID.UUID(),
		TokenSha256: digest,
	})
	if err != nil {
		return ports.ResolvedUserCredential{}, keyError(err, "failed to query personal access token")
	}
	return toResolvedPAT(row.ID, row.UserID, row.UserStatus, row.Scopes, row.ScopedTeamID, row.ExpiresAt, row.GraceEndsAt, row.LastUsedAt, row.RevokedAt, row.TeamStatus, row.TeamSuspendedAt != nil, row.TeamRole), nil
}

// ResolveTeamAPIKey resolves a Team API key joined with its owning team's status and suspension state in a single team-scoped read.
func (s *Store) ResolveTeamAPIKey(ctx context.Context, r db.Reader, teamID public.TeamID, digest []byte) (ports.ResolvedTeamAPIKey, error) {
	row, err := s.q.ResolveTeamAPIKey(ctx, raw.UnwrapReader(r), sqlcgen.ResolveTeamAPIKeyParams{
		TeamID:      teamID.UUID(),
		TokenSha256: digest,
	})
	if err != nil {
		return ports.ResolvedTeamAPIKey{}, keyError(err, "failed to query team API key")
	}
	return ports.ResolvedTeamAPIKey{
		Key: toDomainTeamAPIKey(sqlcgen.CreateTeamAPIKeyRow{
			ID: row.ID, TeamID: row.TeamID, Name: row.Name, KeyPrefix: row.KeyPrefix, Scopes: row.Scopes,
			Environment: row.Environment, CreatedByUserID: row.CreatedByUserID, ExpiresAt: row.ExpiresAt,
			GraceEndsAt: row.GraceEndsAt, RotatedFromID: row.RotatedFromID, LastUsedAt: row.LastUsedAt,
			RevokedAt: row.RevokedAt, CreatedAt: row.CreatedAt,
		}),
		TeamStatus:    public.TeamStatus(row.TeamStatus),
		TeamSuspended: row.TeamSuspendedAt != nil,
	}, nil
}

func toResolvedPAT(
	id, userID uuid.UUID,
	userStatus string,
	scopes []string,
	scopedTeamID *uuid.UUID,
	expiresAt time.Time,
	graceEndsAt, lastUsedAt, revokedAt *time.Time,
	teamStatus string,
	teamSuspended bool,
	teamRole string,
) ports.ResolvedUserCredential {
	var scopedTeam *public.TeamID
	if scopedTeamID != nil {
		tid := public.TeamIDFromUUID(*scopedTeamID)
		scopedTeam = &tid
	}
	return ports.ResolvedUserCredential{
		ID:            id,
		UserID:        public.UserIDFromUUID(userID),
		UserStatus:    public.UserStatus(userStatus),
		Scopes:        scopes,
		ScopedTeamID:  scopedTeam,
		ExpiresAt:     expiresAt,
		GraceEndsAt:   graceEndsAt,
		LastUsedAt:    lastUsedAt,
		RevokedAt:     revokedAt,
		TeamStatus:    public.TeamStatus(teamStatus),
		TeamSuspended: teamSuspended,
		TeamRole:      public.Role(teamRole),
	}
}

// GetPATForUpdate locks a token belonging to the specified user.
func (s *Store) GetPATForUpdate(ctx context.Context, tx db.GlobalTx, userID public.UserID, id uuid.UUID) (public.PersonalAccessToken, error) {
	row, err := s.q.GetPATForUpdate(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.GetPATForUpdateParams{UserID: userID.UUID(), ID: id})
	return toDomainPAT(sqlcgen.CreatePATRow(row)), keyError(err, "failed to lock personal access token")
}

// RotatePAT atomically starts predecessor grace and inserts the single successor under the same owner and scope.
func (s *Store) RotatePAT(ctx context.Context, tx db.GlobalTx, userID public.UserID, oldID uuid.UUID, in ports.CredentialRotation) (public.PersonalAccessToken, []byte, error) {
	row, err := s.q.RotatePAT(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.RotatePATParams{
		UserID: userID.UUID(), OldID: oldID, NewID: in.NewID, TokenPrefix: in.Prefix, TokenSha256: in.TokenSHA256,
		At: in.At, GraceEndsAt: in.GraceEndsAt,
	})
	return toDomainPAT(sqlcgen.CreatePATRow{
		ID: row.ID, UserID: row.UserID, Name: row.Name, TokenPrefix: row.TokenPrefix, Scopes: row.Scopes,
		ScopedTeamID: row.ScopedTeamID, Environment: row.Environment, ExpiresAt: row.ExpiresAt,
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

func toDomainTeamAPIKey(row sqlcgen.CreateTeamAPIKeyRow) public.TeamAPIKey {
	return public.TeamAPIKey{
		ID: row.ID, TeamID: public.TeamIDFromUUID(row.TeamID), Name: row.Name, KeyPrefix: row.KeyPrefix,
		Scopes: row.Scopes, Environment: row.Environment, CreatedByUserID: public.UserIDFromUUID(row.CreatedByUserID),
		ExpiresAt: row.ExpiresAt, GraceEndsAt: row.GraceEndsAt, RotatedFromID: row.RotatedFromID,
		LastUsedAt: row.LastUsedAt, RevokedAt: row.RevokedAt, CreatedAt: row.CreatedAt,
	}
}

func toDomainPAT(row sqlcgen.CreatePATRow) public.PersonalAccessToken {
	var scopedTeam *public.TeamID
	if row.ScopedTeamID != nil {
		id := public.TeamIDFromUUID(*row.ScopedTeamID)
		scopedTeam = &id
	}
	return public.PersonalAccessToken{
		ID: row.ID, UserID: public.UserIDFromUUID(row.UserID), Name: row.Name, TokenPrefix: row.TokenPrefix,
		Scopes: row.Scopes, ScopedTeamID: scopedTeam, Environment: row.Environment, ExpiresAt: row.ExpiresAt,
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
