package store

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// GetUserByNormalizedEmail finds an identity by its normalized email address.
func (s *Store) GetUserByNormalizedEmail(ctx context.Context, r db.GlobalReader, normalizedEmail string) (public.User, error) {
	row, err := s.q.GetUserByNormalizedEmail(ctx, raw.UnwrapGlobalReader(r), normalizedEmail)
	return toDomainUser(row), notFoundOrStoreError(err, public.CodeUserNotFound, "user not found", "failed to query user")
}

// ListUsersByNormalizedEmails batch-fetches customer identities matching normalizedEmails.
func (s *Store) ListUsersByNormalizedEmails(ctx context.Context, r db.GlobalReader, normalizedEmails []string) ([]public.User, error) {
	if len(normalizedEmails) == 0 {
		return nil, nil
	}
	rows, err := s.q.ListUsersByNormalizedEmails(ctx, raw.UnwrapGlobalReader(r), normalizedEmails)
	if err != nil {
		return nil, storeError(err, "failed to batch query users by email")
	}
	out := make([]public.User, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainUser(row))
	}
	return out, nil
}

// LockAdmissionEmail serializes concurrent signup provisioning for the same email.
func (s *Store) LockAdmissionEmail(ctx context.Context, tx db.WriteTx, email string) error {
	return storeError(s.q.LockAdmissionEmail(ctx, raw.UnwrapWriteTx(tx), email), "failed to lock admission email")
}

// CreateOTPChallenge stores a challenge and its verification HMAC.
func (s *Store) CreateOTPChallenge(ctx context.Context, exec db.GlobalExec, challenge domain.OTPChallengeRecord) error {
	err := s.q.CreateOTPChallenge(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.CreateOTPChallengeParams{
		ID: challenge.ID, EmailNormalized: challenge.EmailNormalized, Purpose: challenge.Purpose, CodeHmac: challenge.CodeHMAC,
		MaxAttempts: challenge.MaxAttempts, ExpiresAt: challenge.ExpiresAt,
		Locale: challenge.Locale, CreatedAt: challenge.CreatedAt, MagicTokenSha256: challenge.MagicTokenSHA256,
	})
	return storeError(err, "failed to create OTP challenge")
}

// GetOTPChallengeEmail reads the immutable normalized email of a challenge without locking the row,
// allowing callers to acquire LockAdmissionEmail before locking the challenge row.
func (s *Store) GetOTPChallengeEmail(ctx context.Context, r db.GlobalReader, id uuid.UUID) (string, error) {
	email, err := s.q.GetOTPChallengeEmail(ctx, raw.UnwrapGlobalReader(r), id)
	if err != nil {
		return "", notFoundOrStoreError(err, public.CodeOTPChallengeNotFound, "challenge not found", "failed to read OTP challenge email")
	}
	return email, nil
}

// GetOTPChallengeForUpdate locks a challenge before service-side HMAC verification.
func (s *Store) GetOTPChallengeForUpdate(ctx context.Context, tx db.WriteTx, id uuid.UUID) (domain.OTPChallengeRecord, error) {
	row, err := s.q.GetOTPChallengeForUpdate(ctx, raw.UnwrapWriteTx(tx), id)
	if err != nil {
		return domain.OTPChallengeRecord{}, notFoundOrStoreError(err, public.CodeOTPChallengeNotFound, "challenge not found", "failed to lock OTP challenge")
	}
	return toOTPChallenge(row), nil
}

// GetOTPChallengeEmailByMagicToken reads the normalized email of an email magic link challenge without locking the row,
// allowing callers to acquire LockAdmissionEmail before locking the challenge row.
func (s *Store) GetOTPChallengeEmailByMagicToken(ctx context.Context, r db.GlobalReader, magicTokenSHA256 []byte) (string, error) {
	email, err := s.q.GetOTPChallengeEmailByMagicToken(ctx, raw.UnwrapGlobalReader(r), magicTokenSHA256)
	if err != nil {
		return "", notFoundOrStoreError(err, public.CodeOTPChallengeNotFound, "challenge not found", "failed to read magic link challenge email")
	}
	return email, nil
}

// GetOTPChallengeForUpdateByMagicToken locks a magic link OTP challenge row for atomic single-use consumption.
func (s *Store) GetOTPChallengeForUpdateByMagicToken(ctx context.Context, tx db.WriteTx, magicTokenSHA256 []byte) (domain.OTPChallengeRecord, error) {
	row, err := s.q.GetOTPChallengeForUpdateByMagicToken(ctx, raw.UnwrapWriteTx(tx), magicTokenSHA256)
	if err != nil {
		return domain.OTPChallengeRecord{}, notFoundOrStoreError(err, public.CodeOTPChallengeNotFound, "challenge not found", "failed to lock magic link challenge")
	}
	return toOTPChallenge(row), nil
}

func toOTPChallenge(row sqlcgen.IamOtpChallenge) domain.OTPChallengeRecord {
	return domain.OTPChallengeRecord{
		ID: row.ID, EmailNormalized: row.EmailNormalized, Purpose: row.Purpose, CodeHMAC: row.CodeHmac,
		MagicTokenSHA256: row.MagicTokenSha256,
		Attempts:         row.Attempts, MaxAttempts: row.MaxAttempts, ExpiresAt: row.ExpiresAt, ConsumedAt: row.ConsumedAt,
		Locale: row.Locale, CreatedAt: row.CreatedAt,
	}
}

// AttemptOrConsumeOTPChallenge records a failed attempt or consumes a verified challenge in the same transaction as the lock.
func (s *Store) AttemptOrConsumeOTPChallenge(ctx context.Context, tx db.WriteTx, id uuid.UUID, at time.Time, consume bool) (bool, error) {
	n, err := s.q.AttemptOrConsumeOTPChallenge(ctx, raw.UnwrapWriteTx(tx), sqlcgen.AttemptOrConsumeOTPChallengeParams{
		ID: id, At: at, Consume: consume,
	})
	return n != 0, storeError(err, "failed to update OTP challenge")
}

// CreateSession persists a session's digest and returns only its metadata.
func (s *Store) CreateSession(ctx context.Context, exec db.GlobalExec, session public.Session, digest []byte) (public.Session, error) {
	absoluteExpiresAt := session.AbsoluteExpiresAt
	if absoluteExpiresAt.IsZero() {
		absoluteExpiresAt = session.ExpiresAt
	}
	row, err := s.q.CreateSession(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.CreateSessionParams{
		ID: session.ID, UserID: session.UserID.UUID(), TokenSha256: digest, UserAgentSummary: session.UserAgentSummary,
		IpMasked: session.IPMasked, CreatedAt: session.CreatedAt, ExpiresAt: session.ExpiresAt,
		AbsoluteExpiresAt: absoluteExpiresAt, Aal: session.AAL, StepUpVerifiedAt: session.StepUpVerifiedAt,
	})
	return toDomainSession(row), storeError(err, "failed to create session")
}

// ResolveSession resolves a session's digest joined with its owner's status.
func (s *Store) ResolveSession(ctx context.Context, r db.GlobalReader, digest []byte) (ResolvedUserCredential, error) {
	row, err := s.q.ResolveSession(ctx, raw.UnwrapGlobalReader(r), digest)
	if err != nil {
		return ResolvedUserCredential{}, sessionError(err, "failed to query session")
	}
	return ResolvedUserCredential{
		ID:                row.ID,
		UserID:            public.UserIDFromUUID(row.UserID),
		UserStatus:        public.UserStatus(row.UserStatus),
		ExpiresAt:         row.ExpiresAt,
		AbsoluteExpiresAt: row.AbsoluteExpiresAt,
		LastUsedAt:        &row.LastSeenAt,
		RevokedAt:         row.RevokedAt,
	}, nil
}

// ResolveSessionWithTenant resolves a session's digest joined with user status, tenant status, and membership role in a single tenant-scoped read.
func (s *Store) ResolveSessionWithTenant(ctx context.Context, r db.Reader, tenantID public.TenantID, digest []byte) (ResolvedUserCredential, error) {
	row, err := s.q.ResolveSessionWithTenant(ctx, raw.UnwrapReader(r), sqlcgen.ResolveSessionWithTenantParams{
		TenantID:    tenantID.UUID(),
		TokenSha256: digest,
	})
	if err != nil {
		return ResolvedUserCredential{}, sessionError(err, "failed to query session")
	}
	return ResolvedUserCredential{
		ID:                row.ID,
		UserID:            public.UserIDFromUUID(row.UserID),
		UserStatus:        public.UserStatus(row.UserStatus),
		ExpiresAt:         row.ExpiresAt,
		AbsoluteExpiresAt: row.AbsoluteExpiresAt,
		LastUsedAt:        &row.LastSeenAt,
		RevokedAt:         row.RevokedAt,
		TenantStatus:      public.TenantStatus(row.TenantStatus),
		TenantSuspended:   row.TenantSuspendedAt != nil,
		TenantRole:        public.Role(row.TenantRole),
	}, nil
}

// GetSessionByID reads a single session owned by userID on a global reader.
func (s *Store) GetSessionByID(ctx context.Context, r db.GlobalReader, userID public.UserID, id uuid.UUID) (public.Session, error) {
	row, err := s.q.GetSessionByID(ctx, raw.UnwrapGlobalReader(r), sqlcgen.GetSessionByIDParams{
		ID:     id,
		UserID: userID.UUID(),
	})
	if err != nil {
		return public.Session{}, sessionError(err, "failed to query session")
	}
	return toDomainSession(sqlcgen.CreateSessionRow(row)), nil
}

// ListSessions lists a keyset-paginated slice of the specified user's active sessions.
func (s *Store) ListSessions(ctx context.Context, r db.GlobalReader, f ListSessionsFilter) ([]public.Session, error) {
	conn := raw.UnwrapGlobalReader(r)
	out, err := pagination.DispatchFixedByFlag(
		pagination.SortDesc,
		f.CursorTs != nil && f.CursorID != nil,
		f.Backward,
		pagination.FixedFlagQueries[public.Session]{
			First:    bindQuery(ctx, conn, f, s.q.ListSessionsFirst, sessionFirstParams, mapSessionFirstRow),
			AscSeek:  bindQuery(ctx, conn, f, s.q.ListSessionsAscSeek, sessionAscParams, mapSessionAscRow),
			DescSeek: bindQuery(ctx, conn, f, s.q.ListSessionsDescSeek, sessionDescParams, mapSessionDescRow),
		},
	)
	return out, storeError(err, "failed to list sessions")
}

func sessionFirstParams(f ListSessionsFilter) sqlcgen.ListSessionsFirstParams {
	return sqlcgen.ListSessionsFirstParams{
		UserID: f.UserID.UUID(), At: f.At.UTC(), PageLimit: f.Limit,
	}
}

func sessionAscParams(f ListSessionsFilter) sqlcgen.ListSessionsAscSeekParams {
	return sqlcgen.ListSessionsAscSeekParams{
		UserID: f.UserID.UUID(), At: f.At.UTC(),
		CursorTs: f.CursorTs.UTC(), CursorID: *f.CursorID, PageLimit: f.Limit,
	}
}

func sessionDescParams(f ListSessionsFilter) sqlcgen.ListSessionsDescSeekParams {
	return sqlcgen.ListSessionsDescSeekParams(sessionAscParams(f))
}

func mapSessionFirstRow(row sqlcgen.ListSessionsFirstRow) public.Session {
	return toDomainSession(sqlcgen.CreateSessionRow(row))
}

func mapSessionAscRow(row sqlcgen.ListSessionsAscSeekRow) public.Session {
	return toDomainSession(sqlcgen.CreateSessionRow(row))
}

func mapSessionDescRow(row sqlcgen.ListSessionsDescSeekRow) public.Session {
	return toDomainSession(sqlcgen.CreateSessionRow(row))
}

// ListRecentCustomerSessionsForDeviceCheck returns up to 20 recent session device and masked IP snapshots for userID.
func (s *Store) ListRecentCustomerSessionsForDeviceCheck(ctx context.Context, r db.GlobalReader, userID public.UserID) ([]SessionDeviceSnapshot, error) {
	rows, err := s.q.ListRecentCustomerSessionsForDeviceCheck(ctx, raw.UnwrapGlobalReader(r), userID.UUID())
	if err != nil {
		return nil, storeError(err, "failed to list recent sessions for device check")
	}
	out := make([]SessionDeviceSnapshot, 0, len(rows))
	for _, row := range rows {
		out = append(out, SessionDeviceSnapshot{
			UserAgentSummary: row.UserAgentSummary,
			IPMasked:         row.IpMasked,
		})
	}
	return out, nil
}

// RevokeSession revokes an owned session and returns its digest for cache invalidation only.
func (s *Store) RevokeSession(ctx context.Context, exec db.GlobalExec, userID public.UserID, id uuid.UUID, at time.Time) ([]byte, error) {
	digest, err := s.q.RevokeSession(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.RevokeSessionParams{ID: id, UserID: userID.UUID(), At: at})
	return digest, sessionError(err, "failed to revoke session")
}

// RevokeOtherSessions revokes this user's sessions except keepID, returning digests for cache invalidation only.
func (s *Store) RevokeOtherSessions(ctx context.Context, exec db.GlobalExec, userID public.UserID, keepID uuid.UUID, at time.Time) ([][]byte, error) {
	digests, err := s.q.RevokeOtherSessions(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.RevokeOtherSessionsParams{
		UserID: userID.UUID(), KeepID: keepID, At: at,
	})
	return digests, storeError(err, "failed to revoke sessions")
}

// TouchSession advances last_seen_at only for an owned, live session matching tokenSHA256 whose previous timestamp is at or before cutoff.
func (s *Store) TouchSession(ctx context.Context, exec db.GlobalExec, userID public.UserID, id uuid.UUID, tokenSHA256 []byte, at, cutoff time.Time) (bool, error) {
	n, err := s.q.TouchSession(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.TouchSessionParams{
		UserID: userID.UUID(), ID: id, TokenSha256: tokenSHA256, At: at, Cutoff: cutoff,
	})
	return n != 0, storeError(err, "failed to touch session")
}

// RenewSession atomically extends expires_at (clamped to absolute_expires_at) and advances last_seen_at
// for a live, unrevoked session matching tokenSHA256. Returns (zero, false, nil) when no row was updated.
func (s *Store) RenewSession(
	ctx context.Context,
	exec db.GlobalExec,
	userID public.UserID,
	id uuid.UUID,
	tokenSHA256 []byte,
	at, renewalCutoff, targetExpiresAt time.Time,
) (time.Time, bool, error) {
	newExp, err := s.q.RenewSession(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.RenewSessionParams{
		TargetExpiresAt: targetExpiresAt.UTC(),
		At:              at.UTC(),
		ID:              id,
		UserID:          userID.UUID(),
		TokenSha256:     tokenSHA256,
		RenewalCutoff:   renewalCutoff.UTC(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, storeError(err, "failed to renew session")
	}
	return newExp.UTC(), true, nil
}

// UpdateUserStatus updates a customer account status under an administrative lifecycle transition.
func (s *Store) UpdateUserStatus(ctx context.Context, exec db.GlobalExec, id public.UserID, status public.UserStatus, at time.Time) (public.User, error) {
	row, err := s.q.UpdateUserStatus(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.UpdateUserStatusParams{
		ID: id.UUID(), Status: string(status), UpdatedAt: at,
	})
	return toDomainUser(row), notFoundOrStoreError(err, public.CodeUserNotFound, "user not found", "failed to update user status")
}

// InsertAuthSecurityEvent appends an event to the IAM security log.
func (s *Store) InsertAuthSecurityEvent(ctx context.Context, exec db.GlobalExec, event domain.AuthSecurityEvent) error {
	err := s.q.InsertAuthSecurityEvent(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.InsertAuthSecurityEventParams{
		ID: event.ID, OccurredAt: event.OccurredAt, ActorType: event.ActorType, ActorID: event.ActorID,
		ImpersonatorStaffID: event.ImpersonatorStaffID, ContextTenantID: event.ContextTenantID, Action: event.Action,
		TargetType: event.TargetType, TargetID: event.TargetID, Outcome: event.Outcome, IpMasked: event.IPMasked,
		UserAgentSummary: event.UserAgentSummary, Reason: event.Reason,
		RequestID: event.RequestID, TraceID: event.TraceID, Metadata: event.Metadata,
	})
	return storeError(err, "failed to record authentication security event")
}

func toDomainSession(row sqlcgen.CreateSessionRow) public.Session {
	return public.Session{
		ID: row.ID, UserID: public.UserIDFromUUID(row.UserID), UserAgentSummary: row.UserAgentSummary, IPMasked: row.IpMasked,
		CreatedAt: row.CreatedAt, LastSeenAt: row.LastSeenAt, ExpiresAt: row.ExpiresAt, AbsoluteExpiresAt: row.AbsoluteExpiresAt,
		RevokedAt: row.RevokedAt, AAL: row.Aal, StepUpVerifiedAt: row.StepUpVerifiedAt, SessionSource: row.SessionSource,
	}
}

func sessionError(err error, operation string) error {
	return notFoundOrStoreError(err, public.CodeSessionNotFound, "session not found", operation)
}

func notFoundOrStoreError(err error, code, missing, operation string) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.Wrap(err, apperr.KindNotFound, code, missing)
	}
	return storeError(err, operation)
}

func storeError(err error, operation string) error {
	if err == nil {
		return nil
	}
	return apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, operation)
}
