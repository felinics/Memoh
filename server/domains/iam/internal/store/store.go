// Package store implements PostgreSQL persistence and Redis cache adapters for IAM.
package store

import (
	"context"
	"errors"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const gucCleanupTimeout = 5 * time.Second

var (
	_ ports.UserCoreRepository        = (*Store)(nil)
	_ ports.SecurityEventRepository   = (*Store)(nil)
	_ ports.LegalAcceptanceRepository = (*Store)(nil)
	_ ports.PasskeyRepository         = (*Store)(nil)
	_ ports.MFARepository             = (*Store)(nil)
	_ ports.PasswordRepository        = (*Store)(nil)
	_ ports.InstanceStateRepository   = (*Store)(nil)
	_ ports.TenantCoreRepository      = (*Store)(nil)
	_ ports.TenantMemberRepository    = (*Store)(nil)
	_ ports.TenantPurgeRepository     = (*Store)(nil)
	_ ports.InvitationRepository      = (*Store)(nil)
	_ ports.SessionRepository         = (*Store)(nil)
	_ ports.TenantAPIKeyRepository    = (*Store)(nil)
	_ ports.PATRepository             = (*Store)(nil)
	_ ports.OTPRepository             = (*Store)(nil)
	_ ports.EmailChangeRepository     = (*Store)(nil)
	_ ports.OAuthRepository           = (*Store)(nil)
	_ ports.DeviceAuthRepository      = (*Store)(nil)
	_ ports.MaintenanceRepository     = (*Store)(nil)
)

// Store adapts sqlcgen.Queries to pure IAM domain models and safe apperr values.
type Store struct {
	q *sqlcgen.Queries
}

// New constructs an IAM Store.
func New() *Store {
	return &Store{q: sqlcgen.New()}
}

// Repositories returns the narrow persistence ports backed by this Store.
func (s *Store) Repositories() ports.Repositories {
	return ports.Repositories{
		Users:            s,
		SecurityEvents:   s,
		LegalAcceptances: s,
		Passkeys:         s,
		MFA:              s,
		Passwords:        s,
		InstanceState:    s,
		Tenants:          s,
		TenantMembers:    s,
		TenantPurge:      s,
		Invitations:      s,
		Sessions:         s,
		TenantAPIKeys:    s,
		PATs:             s,
		OTP:              s,
		EmailChanges:     s,
		OAuth:            s,
		DeviceAuth:       s,
		Maintenance:      s,
	}
}

// InsertUser persists a new global customer user in iam_users.
func (s *Store) InsertUser(ctx context.Context, tx db.Tx, user public.User) (public.User, error) {
	return s.InsertUserGlobal(ctx, tx, user)
}

// InsertUserGlobal persists a customer user inside a global or tenant transaction.
func (s *Store) InsertUserGlobal(ctx context.Context, exec db.GlobalExec, user public.User) (public.User, error) {
	row, err := s.q.InsertUser(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.InsertUserParams{
		ID:              user.ID.UUID(),
		Email:           user.Email,
		DisplayName:     user.DisplayName,
		AvatarObjectKey: user.AvatarObjectKey,
		Status:          string(user.Status),
		Locale:          user.Locale,
		CreatedAt:       user.CreatedAt,
	})
	if err != nil {
		if isPgCode(err, pgerrcode.UniqueViolation) && strings.Contains(constraintName(err), "email") {
			return public.User{}, apperr.Wrap(err, apperr.KindConflict, public.CodeEmailTaken, "email address is already registered")
		}
		return public.User{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to create user")
	}
	return toDomainUser(row), nil
}

// HasActiveUserByNormalizedEmail reports whether an ACTIVE user exists with normalizedEmail.
func (s *Store) HasActiveUserByNormalizedEmail(ctx context.Context, r db.GlobalReader, normalizedEmail string) (bool, error) {
	exists, err := s.q.HasActiveUserByNormalizedEmail(ctx, raw.UnwrapGlobalReader(r), normalizedEmail)
	return exists, storeError(err, "failed to check active user by email")
}

// BumpUserCredentialsRevokedAt monotonically advances userID's MFA revocation watermark to at least at.
func (s *Store) BumpUserCredentialsRevokedAt(ctx context.Context, tx db.WriteTx, userID public.UserID, at time.Time) error {
	return storeError(s.q.BumpUserCredentialsRevokedAt(ctx, raw.UnwrapWriteTx(tx), sqlcgen.BumpUserCredentialsRevokedAtParams{
		At: at,
		ID: userID.UUID(),
	}), "failed to bump user credentials revocation watermark")
}

// GetUserByID fetches a user by UserID from iam_users.
func (s *Store) GetUserByID(ctx context.Context, r db.GlobalReader, id public.UserID) (public.User, error) {
	dbtx := raw.UnwrapGlobalReader(r)
	row, err := s.q.GetUserByID(ctx, dbtx, id.UUID())
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return public.User{}, apperr.Wrap(err, apperr.KindNotFound, public.CodeUserNotFound, "user not found")
		}
		return public.User{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to query user")
	}
	return toDomainUser(row), nil
}

// ListUsersByIDs batch-fetches global users by UserID from iam_users.
func (s *Store) ListUsersByIDs(ctx context.Context, r db.GlobalReader, ids []public.UserID) ([]public.User, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rawIDs := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		rawIDs = append(rawIDs, id.UUID())
	}
	rows, err := s.q.ListUsersByIDs(ctx, raw.UnwrapGlobalReader(r), rawIDs)
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to list users by id")
	}
	out := make([]public.User, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainUser(row))
	}
	return out, nil
}

// UpdateUserProfile updates the active user's display_name and locale.
func (s *Store) UpdateUserProfile(ctx context.Context, exec db.GlobalExec, id public.UserID, displayName, locale string, updatedAt time.Time) (public.User, error) {
	row, err := s.q.UpdateUserProfile(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.UpdateUserProfileParams{
		ID:          id.UUID(),
		DisplayName: displayName,
		Locale:      locale,
		UpdatedAt:   updatedAt,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return public.User{}, apperr.Wrap(err, apperr.KindNotFound, public.CodeUserNotFound, "user not found")
		}
		return public.User{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to update user profile")
	}
	return toDomainUser(row), nil
}

// UpdateUserAvatar updates the active user's avatar_object_key.
func (s *Store) UpdateUserAvatar(ctx context.Context, exec db.GlobalExec, id public.UserID, avatarObjectKey string, updatedAt time.Time) (public.User, error) {
	row, err := s.q.UpdateUserAvatar(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.UpdateUserAvatarParams{
		ID:              id.UUID(),
		AvatarObjectKey: avatarObjectKey,
		UpdatedAt:       updatedAt,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return public.User{}, apperr.Wrap(err, apperr.KindNotFound, public.CodeUserNotFound, "user not found")
		}
		return public.User{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to update user avatar")
	}
	return toDomainUser(row), nil
}

// InsertTenant persists a new tenant in iam_tenants inside a tenant-scoped RLS transaction.
func (s *Store) InsertTenant(ctx context.Context, tx db.Tx, tenant public.Tenant) (public.Tenant, error) {
	pgxTx := raw.UnwrapTx(tx)
	row, err := s.q.InsertTenant(ctx, pgxTx, sqlcgen.InsertTenantParams{
		ID:              tenant.ID.UUID(),
		Slug:            tenant.Slug,
		DisplayName:     tenant.DisplayName,
		AvatarObjectKey: tenant.AvatarObjectKey,
		CreatedBy:       tenant.CreatedBy.UUID(),
		CreatedAt:       tenant.CreatedAt,
	})
	if err != nil {
		if isPgCode(err, pgerrcode.UniqueViolation) {
			return public.Tenant{}, apperr.Wrap(err, apperr.KindConflict, public.CodeTenantSlugTaken, "tenant slug is already taken")
		}
		if isPgCode(err, pgerrcode.ForeignKeyViolation) {
			return public.Tenant{}, apperr.Wrap(err, apperr.KindNotFound, public.CodeUserNotFound, "creator user not found")
		}
		return public.Tenant{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to create tenant")
	}
	return toDomainTenant(row), nil
}

// GetTenantByID fetches a tenant inside a tenant-scoped FORCE RLS read transaction.
func (s *Store) GetTenantByID(ctx context.Context, r db.Reader, id public.TenantID) (public.Tenant, error) {
	return s.getTenantByID(ctx, raw.UnwrapReader(r), id)
}

// GetTenantWithMemberRole fetches a tenant and the caller's membership role (empty when not a member)
// in a single tenant-scoped FORCE RLS read query without joining iam_users.
func (s *Store) GetTenantWithMemberRole(
	ctx context.Context,
	r db.Reader,
	tenantID public.TenantID,
	userID public.UserID,
) (public.Tenant, public.Role, error) {
	row, err := s.q.GetTenantWithMemberRole(ctx, raw.UnwrapReader(r), sqlcgen.GetTenantWithMemberRoleParams{
		UserID:   userID.UUID(),
		TenantID: tenantID.UUID(),
	})
	if err != nil {
		return public.Tenant{}, "", notFoundOrStoreError(err, public.CodeTenantNotFound, "tenant not found", "failed to query tenant")
	}
	tenant := toDomainTenant(sqlcgen.IamTenant{
		ID:              row.ID,
		Slug:            row.Slug,
		DisplayName:     row.DisplayName,
		AvatarObjectKey: row.AvatarObjectKey,
		Status:          row.Status,
		SuspendedAt:     row.SuspendedAt,
		DeleteAfter:     row.DeleteAfter,
		CreatedBy:       row.CreatedBy,
		CreatedAt:       row.CreatedAt,
		UpdatedAt:       row.UpdatedAt,
	})
	return tenant, public.Role(row.MemberRole), nil
}

// GetTenantByIDGlobal fetches a tenant across tenants using an isolated global/system read handle.
func (s *Store) GetTenantByIDGlobal(ctx context.Context, r db.GlobalReader, id public.TenantID) (public.Tenant, error) {
	return s.getTenantByID(ctx, raw.UnwrapGlobalReader(r), id)
}

// ListTenantsByIDs batch-fetches tenants by ID on a global/system read handle without N+1 queries.
func (s *Store) ListTenantsByIDs(ctx context.Context, r db.GlobalReader, ids []public.TenantID) ([]public.Tenant, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rawIDs := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		rawIDs = append(rawIDs, id.UUID())
	}
	const q = `
SELECT id, slug, display_name, avatar_object_key, status, suspended_at, delete_after, created_by, created_at, updated_at
FROM public.iam_tenants
WHERE id = ANY($1::uuid[])`
	rows, err := raw.UnwrapGlobalReader(r).Query(ctx, q, rawIDs)
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to list tenants by id")
	}
	defer rows.Close()

	out := make([]public.Tenant, 0, len(rawIDs))
	for rows.Next() {
		var row sqlcgen.IamTenant
		if scanErr := rows.Scan(
			&row.ID,
			&row.Slug,
			&row.DisplayName,
			&row.AvatarObjectKey,
			&row.Status,
			&row.SuspendedAt,
			&row.DeleteAfter,
			&row.CreatedBy,
			&row.CreatedAt,
			&row.UpdatedAt,
		); scanErr != nil {
			return nil, apperr.Wrap(scanErr, apperr.KindInternal, public.CodeStoreFailed, "failed to scan tenant row")
		}
		out = append(out, toDomainTenant(row))
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to iterate tenant rows")
	}
	return out, nil
}

// ListTenantsBySlugs fetches non-deleted tenants matching lowercased slugs using a cross-tenant read handle.
func (s *Store) ListTenantsBySlugs(ctx context.Context, r db.GlobalReader, slugs []string) ([]public.Tenant, error) {
	if len(slugs) == 0 {
		return nil, nil
	}
	rows, err := s.q.ListTenantsBySlugs(ctx, raw.UnwrapGlobalReader(r), slugs)
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to list tenants by slugs")
	}
	out := make([]public.Tenant, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainTenant(row))
	}
	return out, nil
}

// SearchTenantsDirectory searches non-deleted tenants by slug, display name, or exact UUID using a cross-tenant read handle.
func (s *Store) SearchTenantsDirectory(ctx context.Context, r db.GlobalReader, queryLike string, queryID *uuid.UUID, limit int32) ([]public.Tenant, error) {
	rows, err := s.q.SearchTenantsDirectory(ctx, raw.UnwrapGlobalReader(r), sqlcgen.SearchTenantsDirectoryParams{
		QueryID:   queryID,
		QueryLike: queryLike,
		PageLimit: limit,
	})
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to search tenants")
	}
	out := make([]public.Tenant, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainTenant(row))
	}
	return out, nil
}

// InsertTenantMember binds a user to a tenant inside a tenant-scoped FORCE RLS transaction.
func (s *Store) InsertTenantMember(ctx context.Context, tx db.Tx, member public.TenantMember) (public.TenantMember, error) {
	pgxTx := raw.UnwrapTx(tx)
	row, err := s.q.InsertTenantMember(ctx, pgxTx, sqlcgen.InsertTenantMemberParams{
		TenantID: member.TenantID.UUID(),
		UserID:   member.UserID.UUID(),
		Role:     string(member.Role),
		JoinedAt: member.JoinedAt,
	})
	if err != nil {
		if isPgCode(err, pgerrcode.UniqueViolation) {
			return public.TenantMember{}, apperr.Wrap(err, apperr.KindConflict, public.CodeMemberAlreadyExists, "user is already a member of this tenant")
		}
		if isPgCode(err, pgerrcode.ForeignKeyViolation) {
			return public.TenantMember{}, apperr.Wrap(err, apperr.KindNotFound, public.CodeUserNotFound, "referenced user or tenant does not exist")
		}
		return public.TenantMember{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to add tenant member")
	}
	return toDomainHydratedMember(row.TenantID, row.UserID, row.Role, row.JoinedAt, row.Email, row.DisplayName, row.AvatarObjectKey, row.UserStatus), nil
}

// ListTenantMembers returns all members of a tenant inside a FORCE RLS read transaction.
func (s *Store) ListTenantMembers(ctx context.Context, r db.Reader, tenantID public.TenantID) ([]public.TenantMember, error) {
	return s.listTenantMembers(ctx, raw.UnwrapReader(r), tenantID)
}

// ListTenantMembersGlobal returns all members of a tenant via a cross-tenant read handle.
func (s *Store) ListTenantMembersGlobal(ctx context.Context, r db.GlobalReader, tenantID public.TenantID) ([]public.TenantMember, error) {
	return s.listTenantMembers(ctx, raw.UnwrapGlobalReader(r), tenantID)
}

func (s *Store) getTenantByID(ctx context.Context, dbtx sqlcgen.DBTX, id public.TenantID) (public.Tenant, error) {
	row, err := s.q.GetTenantByID(ctx, dbtx, id.UUID())
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return public.Tenant{}, apperr.Wrap(err, apperr.KindNotFound, public.CodeTenantNotFound, "tenant not found")
		}
		return public.Tenant{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to query tenant")
	}
	return toDomainTenant(row), nil
}

func (s *Store) listTenantMembers(ctx context.Context, dbtx sqlcgen.DBTX, tenantID public.TenantID) ([]public.TenantMember, error) {
	rows, err := s.q.ListTenantMembers(ctx, dbtx, tenantID.UUID())
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to list tenant members")
	}
	out := make([]public.TenantMember, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainHydratedMember(row.TenantID, row.UserID, row.Role, row.JoinedAt, row.Email, row.DisplayName, row.AvatarObjectKey, row.UserStatus))
	}
	return out, nil
}

func toDomainUser(row sqlcgen.IamUser) public.User {
	return public.User{
		ID:                   public.UserIDFromUUID(row.ID),
		Email:                row.Email,
		EmailNormalized:      row.EmailNormalized,
		DisplayName:          row.DisplayName,
		AvatarObjectKey:      row.AvatarObjectKey,
		Status:               public.UserStatus(row.Status),
		Locale:               row.Locale,
		CredentialsRevokedAt: row.CredentialsRevokedAt,
		CreatedAt:            row.CreatedAt,
		UpdatedAt:            row.UpdatedAt,
	}
}

func toDomainTenant(row sqlcgen.IamTenant) public.Tenant {
	return public.Tenant{
		ID:              public.TenantIDFromUUID(row.ID),
		Slug:            row.Slug,
		DisplayName:     row.DisplayName,
		AvatarObjectKey: row.AvatarObjectKey,
		CreatedBy:       public.UserIDFromUUID(row.CreatedBy),
		Status:          public.TenantStatus(row.Status),
		SuspendedAt:     row.SuspendedAt,
		DeleteAfter:     row.DeleteAfter,
		CreatedAt:       row.CreatedAt,
		UpdatedAt:       row.UpdatedAt,
	}
}

func toDomainMember(row sqlcgen.IamTenantMember) public.TenantMember {
	return public.TenantMember{
		TenantID: public.TenantIDFromUUID(row.TenantID),
		UserID:   public.UserIDFromUUID(row.UserID),
		Role:     public.Role(row.Role),
		JoinedAt: row.JoinedAt,
	}
}

func toDomainHydratedMember(tenantID, userID uuid.UUID, role string, joinedAt time.Time, email, displayName, avatarObjectKey, userStatus string) public.TenantMember {
	return public.TenantMember{
		TenantID:        public.TenantIDFromUUID(tenantID),
		UserID:          public.UserIDFromUUID(userID),
		Role:            public.Role(role),
		JoinedAt:        joinedAt,
		Email:           email,
		DisplayName:     displayName,
		AvatarObjectKey: avatarObjectKey,
		UserStatus:      public.UserStatus(userStatus),
	}
}

func isPgCode(err error, code string) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == code
}

func constraintName(err error) string {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return ""
	}
	return pgErr.ConstraintName
}

func clearPrivateGUC(ctx context.Context, runErr error, clearFn func(context.Context) error, msg string) error {
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gucCleanupTimeout)
	defer cancel()
	if err := clearFn(clearCtx); err != nil {
		if errors.Is(err, pgx.ErrTxClosed) || (runErr != nil && isPgCode(err, pgerrcode.InFailedSQLTransaction)) {
			return runErr
		}
		wrapped := storeError(err, msg)
		if runErr == nil {
			return wrapped
		}
		return errors.Join(runErr, wrapped)
	}
	return runErr
}
