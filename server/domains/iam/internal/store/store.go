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
	_ ports.TeamCoreRepository        = (*Store)(nil)
	_ ports.TeamMemberRepository      = (*Store)(nil)
	_ ports.TeamPurgeRepository       = (*Store)(nil)
	_ ports.InvitationRepository      = (*Store)(nil)
	_ ports.SessionRepository         = (*Store)(nil)
	_ ports.TeamAPIKeyRepository      = (*Store)(nil)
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
		Teams:            s,
		TeamMembers:      s,
		TeamPurge:        s,
		Invitations:      s,
		Sessions:         s,
		TeamAPIKeys:      s,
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

// InsertUserGlobal persists a customer user inside a global or team transaction.
func (s *Store) InsertUserGlobal(ctx context.Context, exec db.GlobalExec, user public.User) (public.User, error) {
	row, err := s.q.InsertUser(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.InsertUserParams{
		ID:          user.ID.UUID(),
		Email:       user.Email,
		DisplayName: user.DisplayName,
		Status:      string(user.Status),
		Locale:      user.Locale,
		CreatedAt:   user.CreatedAt,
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

// UpdateUserLastTeamID persists the active user's preferred landing team without modifying updated_at.
func (s *Store) UpdateUserLastTeamID(ctx context.Context, exec db.GlobalExec, id public.UserID, teamID *public.TeamID) error {
	var rawTeamID *uuid.UUID
	if teamID != nil && !teamID.IsZero() {
		rawTeamID = new(teamID.UUID())
	}
	return storeError(s.q.UpdateUserLastTeamID(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.UpdateUserLastTeamIDParams{
		LastTeamID: rawTeamID,
		ID:         id.UUID(),
	}), "failed to update user last team")
}

// ClearUserLastTeamIfNotMember clears last_team_id when it matches teamID and userID no longer belongs to that team.
func (s *Store) ClearUserLastTeamIfNotMember(ctx context.Context, exec db.GlobalExec, userID public.UserID, teamID public.TeamID) error {
	return storeError(s.q.ClearUserLastTeamIfNotMember(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.ClearUserLastTeamIfNotMemberParams{
		UserID: userID.UUID(),
		TeamID: teamID.UUID(),
	}), "failed to clear user last team")
}

// InsertTeam persists a new tenant team in iam_teams inside a team-scoped RLS transaction.
func (s *Store) InsertTeam(ctx context.Context, tx db.Tx, team public.Team) (public.Team, error) {
	pgxTx := raw.UnwrapTx(tx)
	row, err := s.q.InsertTeam(ctx, pgxTx, sqlcgen.InsertTeamParams{
		ID:          team.ID.UUID(),
		Slug:        team.Slug,
		DisplayName: team.DisplayName,
		CreatedBy:   team.CreatedBy.UUID(),
		CreatedAt:   team.CreatedAt,
	})
	if err != nil {
		if isPgCode(err, pgerrcode.UniqueViolation) {
			return public.Team{}, apperr.Wrap(err, apperr.KindConflict, public.CodeTeamSlugTaken, "team slug is already taken")
		}
		if isPgCode(err, pgerrcode.ForeignKeyViolation) {
			return public.Team{}, apperr.Wrap(err, apperr.KindNotFound, public.CodeUserNotFound, "creator user not found")
		}
		return public.Team{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to create team")
	}
	return toDomainTeam(row), nil
}

// GetTeamByID fetches a team inside a team-scoped FORCE RLS read transaction.
func (s *Store) GetTeamByID(ctx context.Context, r db.Reader, id public.TeamID) (public.Team, error) {
	return s.getTeamByID(ctx, raw.UnwrapReader(r), id)
}

// GetTeamWithMemberRole fetches a team and the caller's membership role (empty when not a member)
// in a single team-scoped FORCE RLS read query without joining iam_users.
func (s *Store) GetTeamWithMemberRole(
	ctx context.Context,
	r db.Reader,
	teamID public.TeamID,
	userID public.UserID,
) (public.Team, public.Role, error) {
	row, err := s.q.GetTeamWithMemberRole(ctx, raw.UnwrapReader(r), sqlcgen.GetTeamWithMemberRoleParams{
		UserID: userID.UUID(),
		TeamID: teamID.UUID(),
	})
	if err != nil {
		return public.Team{}, "", notFoundOrStoreError(err, public.CodeTeamNotFound, "team not found", "failed to query team")
	}
	team := toDomainTeam(sqlcgen.IamTeam{
		ID:          row.ID,
		Slug:        row.Slug,
		DisplayName: row.DisplayName,
		Status:      row.Status,
		SuspendedAt: row.SuspendedAt,
		DeleteAfter: row.DeleteAfter,
		CreatedBy:   row.CreatedBy,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	})
	return team, public.Role(row.MemberRole), nil
}

// GetTeamByIDGlobal fetches a team across teams using an isolated global/system read handle.
func (s *Store) GetTeamByIDGlobal(ctx context.Context, r db.GlobalReader, id public.TeamID) (public.Team, error) {
	return s.getTeamByID(ctx, raw.UnwrapGlobalReader(r), id)
}

// ListTeamsByIDs batch-fetches teams by ID on a global/system read handle without N+1 queries.
func (s *Store) ListTeamsByIDs(ctx context.Context, r db.GlobalReader, ids []public.TeamID) ([]public.Team, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rawIDs := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		rawIDs = append(rawIDs, id.UUID())
	}
	const q = `
SELECT id, slug, display_name, status, suspended_at, delete_after, created_by, created_at, updated_at
FROM public.iam_teams
WHERE id = ANY($1::uuid[])`
	rows, err := raw.UnwrapGlobalReader(r).Query(ctx, q, rawIDs)
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to list teams by id")
	}
	defer rows.Close()

	out := make([]public.Team, 0, len(rawIDs))
	for rows.Next() {
		var row sqlcgen.IamTeam
		if scanErr := rows.Scan(
			&row.ID,
			&row.Slug,
			&row.DisplayName,
			&row.Status,
			&row.SuspendedAt,
			&row.DeleteAfter,
			&row.CreatedBy,
			&row.CreatedAt,
			&row.UpdatedAt,
		); scanErr != nil {
			return nil, apperr.Wrap(scanErr, apperr.KindInternal, public.CodeStoreFailed, "failed to scan team row")
		}
		out = append(out, toDomainTeam(row))
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to iterate team rows")
	}
	return out, nil
}

// ListTeamsBySlugs fetches non-deleted teams matching lowercased slugs using a cross-tenant read handle.
func (s *Store) ListTeamsBySlugs(ctx context.Context, r db.GlobalReader, slugs []string) ([]public.Team, error) {
	if len(slugs) == 0 {
		return nil, nil
	}
	rows, err := s.q.ListTeamsBySlugs(ctx, raw.UnwrapGlobalReader(r), slugs)
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to list teams by slugs")
	}
	out := make([]public.Team, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainTeam(row))
	}
	return out, nil
}

// SearchTeamsDirectory searches non-deleted teams by slug, display name, or exact UUID using a cross-tenant read handle.
func (s *Store) SearchTeamsDirectory(ctx context.Context, r db.GlobalReader, queryLike string, queryID *uuid.UUID, limit int32) ([]public.Team, error) {
	rows, err := s.q.SearchTeamsDirectory(ctx, raw.UnwrapGlobalReader(r), sqlcgen.SearchTeamsDirectoryParams{
		QueryID:   queryID,
		QueryLike: queryLike,
		PageLimit: limit,
	})
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to search teams")
	}
	out := make([]public.Team, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainTeam(row))
	}
	return out, nil
}

// InsertTeamMember binds a user to a team inside a team-scoped FORCE RLS transaction.
func (s *Store) InsertTeamMember(ctx context.Context, tx db.Tx, member public.TeamMember) (public.TeamMember, error) {
	pgxTx := raw.UnwrapTx(tx)
	row, err := s.q.InsertTeamMember(ctx, pgxTx, sqlcgen.InsertTeamMemberParams{
		TeamID:   member.TeamID.UUID(),
		UserID:   member.UserID.UUID(),
		Role:     string(member.Role),
		JoinedAt: member.JoinedAt,
	})
	if err != nil {
		if isPgCode(err, pgerrcode.UniqueViolation) {
			return public.TeamMember{}, apperr.Wrap(err, apperr.KindConflict, public.CodeMemberAlreadyExists, "user is already a member of this team")
		}
		if isPgCode(err, pgerrcode.ForeignKeyViolation) {
			return public.TeamMember{}, apperr.Wrap(err, apperr.KindNotFound, public.CodeUserNotFound, "referenced user or team does not exist")
		}
		return public.TeamMember{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to add team member")
	}
	return toDomainHydratedMember(row.TeamID, row.UserID, row.Role, row.JoinedAt, row.Email, row.DisplayName, row.UserStatus), nil
}

// ListTeamMembers returns all members of a team inside a FORCE RLS read transaction.
func (s *Store) ListTeamMembers(ctx context.Context, r db.Reader, teamID public.TeamID) ([]public.TeamMember, error) {
	return s.listTeamMembers(ctx, raw.UnwrapReader(r), teamID)
}

// ListTeamMembersGlobal returns all members of a team via a cross-tenant read handle.
func (s *Store) ListTeamMembersGlobal(ctx context.Context, r db.GlobalReader, teamID public.TeamID) ([]public.TeamMember, error) {
	return s.listTeamMembers(ctx, raw.UnwrapGlobalReader(r), teamID)
}

func (s *Store) getTeamByID(ctx context.Context, dbtx sqlcgen.DBTX, id public.TeamID) (public.Team, error) {
	row, err := s.q.GetTeamByID(ctx, dbtx, id.UUID())
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return public.Team{}, apperr.Wrap(err, apperr.KindNotFound, public.CodeTeamNotFound, "team not found")
		}
		return public.Team{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to query team")
	}
	return toDomainTeam(row), nil
}

func (s *Store) listTeamMembers(ctx context.Context, dbtx sqlcgen.DBTX, teamID public.TeamID) ([]public.TeamMember, error) {
	rows, err := s.q.ListTeamMembers(ctx, dbtx, teamID.UUID())
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to list team members")
	}
	out := make([]public.TeamMember, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainHydratedMember(row.TeamID, row.UserID, row.Role, row.JoinedAt, row.Email, row.DisplayName, row.UserStatus))
	}
	return out, nil
}

func toDomainUser(row sqlcgen.IamUser) public.User {
	var lastTeamID *public.TeamID
	if row.LastTeamID != nil && *row.LastTeamID != uuid.Nil() {
		lastTeamID = new(public.TeamIDFromUUID(*row.LastTeamID))
	}
	return public.User{
		ID:                   public.UserIDFromUUID(row.ID),
		Email:                row.Email,
		EmailNormalized:      row.EmailNormalized,
		DisplayName:          row.DisplayName,
		Status:               public.UserStatus(row.Status),
		Locale:               row.Locale,
		LastTeamID:           lastTeamID,
		CredentialsRevokedAt: row.CredentialsRevokedAt,
		CreatedAt:            row.CreatedAt,
		UpdatedAt:            row.UpdatedAt,
	}
}

func toDomainTeam(row sqlcgen.IamTeam) public.Team {
	return public.Team{
		ID:          public.TeamIDFromUUID(row.ID),
		Slug:        row.Slug,
		DisplayName: row.DisplayName,
		CreatedBy:   public.UserIDFromUUID(row.CreatedBy),
		Status:      public.TeamStatus(row.Status),
		SuspendedAt: row.SuspendedAt,
		DeleteAfter: row.DeleteAfter,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}
}

func toDomainMember(row sqlcgen.IamTeamMember) public.TeamMember {
	return public.TeamMember{
		TeamID:   public.TeamIDFromUUID(row.TeamID),
		UserID:   public.UserIDFromUUID(row.UserID),
		Role:     public.Role(row.Role),
		JoinedAt: row.JoinedAt,
	}
}

func toDomainHydratedMember(teamID, userID uuid.UUID, role string, joinedAt time.Time, email, displayName, userStatus string) public.TeamMember {
	return public.TeamMember{
		TeamID:      public.TeamIDFromUUID(teamID),
		UserID:      public.UserIDFromUUID(userID),
		Role:        public.Role(role),
		JoinedAt:    joinedAt,
		Email:       email,
		DisplayName: displayName,
		UserStatus:  public.UserStatus(userStatus),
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
