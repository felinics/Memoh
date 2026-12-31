package store

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const tombstoneEmailPrefix = "deleted+"

// InsertEmailChange cancels prior pending requests before storing the new challenge.
func (s *Store) InsertEmailChange(ctx context.Context, tx db.GlobalTx, change domain.EmailChangeRecord) error {
	conn := raw.UnwrapGlobalTx(tx)
	if err := s.q.CancelPendingEmailChanges(ctx, conn, change.UserID.UUID()); err != nil {
		return storeError(err, "failed to cancel pending email changes")
	}
	return storeError(s.q.InsertEmailChange(ctx, conn, sqlcgen.InsertEmailChangeParams{
		ID: change.RequestID, UserID: change.UserID.UUID(), OldEmailNormalized: change.OldEmail, NewEmailNormalized: change.NewEmail,
		NewEmailCodeHmac: change.NewCodeHMAC, CancelTokenSha256: change.CancelDigest, ExpiresAt: change.ExpiresAt, CreatedAt: change.CreatedAt,
	}), "failed to insert email change")
}

// GetPendingEmailChangeByUser returns the active, unexpired email change request for user and whether one exists.
func (s *Store) GetPendingEmailChangeByUser(ctx context.Context, r db.GlobalReader, user public.UserID, now time.Time) (public.PendingEmailChange, bool, error) {
	row, err := s.q.GetPendingEmailChangeByUser(ctx, raw.UnwrapGlobalReader(r), sqlcgen.GetPendingEmailChangeByUserParams{
		UserID:    user.UUID(),
		ExpiresAt: now,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return public.PendingEmailChange{}, false, nil
	}
	if err != nil {
		return public.PendingEmailChange{}, false, storeError(err, "failed to query pending email change")
	}
	return public.PendingEmailChange{
		RequestID: row.ID,
		NewEmail:  row.NewEmailNormalized,
		ExpiresAt: row.ExpiresAt,
		CreatedAt: row.CreatedAt,
	}, true, nil
}

// LockEmailChange locks an email change belonging to the specified customer.
func (s *Store) LockEmailChange(ctx context.Context, tx db.GlobalTx, user public.UserID, id uuid.UUID) (domain.EmailChangeRecord, error) {
	row, err := s.q.LockEmailChange(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.LockEmailChangeParams{ID: id, UserID: user.UUID()})
	info := public.EmailChange{RequestID: row.ID, ExpiresAt: row.ExpiresAt}
	return domain.EmailChangeRecord{
		EmailChange: info,
		UserID:      user, OldEmail: row.OldEmailNormalized, NewEmail: row.NewEmailNormalized,
		NewCodeHMAC: row.NewEmailCodeHmac,
		Status:      row.Status, Attempts: row.Attempts, MaxAttempts: row.MaxAttempts,
	}, notFoundOrStoreError(err, public.CodeEmailChangeInvalid, "email change not found", "failed to lock email change")
}

// FindEmailChangeByCancelDigest locates the request so the caller can lock the customer first.
func (s *Store) FindEmailChangeByCancelDigest(ctx context.Context, tx db.GlobalTx, digest []byte) (uuid.UUID, public.UserID, error) {
	row, err := s.q.FindEmailChangeByCancelDigest(ctx, raw.UnwrapGlobalTx(tx), digest)
	return row.ID, public.UserIDFromUUID(row.UserID), notFoundOrStoreError(err, public.CodeEmailChangeInvalid, "email change not found", "failed to find email change")
}

// IncrementEmailChangeAttempts persists a failed proof under the request lock.
func (s *Store) IncrementEmailChangeAttempts(ctx context.Context, tx db.GlobalTx, id uuid.UUID) error {
	return storeError(s.q.IncrementEmailChangeAttempts(ctx, raw.UnwrapGlobalTx(tx), id), "failed to record email change attempt")
}

// CompleteEmailChange updates the address, marks the request completed, and expires old challenges.
func (s *Store) CompleteEmailChange(ctx context.Context, tx db.GlobalTx, change domain.EmailChangeRecord, now time.Time) error {
	conn := raw.UnwrapGlobalTx(tx)
	err := s.q.UpdateCustomerEmail(ctx, conn, sqlcgen.UpdateCustomerEmailParams{
		ID: change.UserID.UUID(), Email: change.NewEmail, EmailNormalized: change.NewEmail, UpdatedAt: now,
	})
	if isPgCode(err, pgerrcode.UniqueViolation) {
		return apperr.New(apperr.KindConflict, public.CodeEmailUnavailable, "email address is unavailable")
	}
	if err != nil {
		return storeError(err, "failed to change email address")
	}
	if err := s.q.CompleteEmailChange(ctx, conn, sqlcgen.CompleteEmailChangeParams{ID: change.RequestID, CompletedAt: &now}); err != nil {
		return storeError(err, "failed to complete email change")
	}
	return storeError(s.q.ExpireEmailOTPChallenges(ctx, conn, sqlcgen.ExpireEmailOTPChallengesParams{
		EmailNormalized: change.OldEmail, ExpiredAt: now,
	}), "failed to expire old email challenges")
}

// RotateSessionDigest replaces the current session token without extending its lifetime.
func (s *Store) RotateSessionDigest(ctx context.Context, tx db.GlobalTx, id uuid.UUID, digest []byte) ([]byte, error) {
	conn := raw.UnwrapGlobalTx(tx)
	previous, err := s.q.LockSessionDigest(ctx, conn, id)
	if err != nil {
		return nil, sessionError(err, "failed to read previous session token")
	}
	err = s.q.RotateSessionDigest(ctx, conn, sqlcgen.RotateSessionDigestParams{ID: id, TokenSha256: digest})
	return previous, storeError(err, "failed to rotate session token")
}

// CancelEmailChange cancels a locked request and revokes every session of its customer.
func (s *Store) CancelEmailChange(ctx context.Context, tx db.GlobalTx, change domain.EmailChangeRecord, now time.Time) ([][]byte, error) {
	conn := raw.UnwrapGlobalTx(tx)
	if err := s.q.CancelEmailChange(ctx, conn, change.RequestID); err != nil {
		return nil, storeError(err, "failed to cancel email change")
	}
	digests, err := s.q.RevokeAllCustomerSessions(ctx, conn, sqlcgen.RevokeAllCustomerSessionsParams{UserID: change.UserID.UUID(), RevokedAt: &now})
	return digests, storeError(err, "failed to revoke customer sessions")
}

// AbortPendingEmailChanges marks all PENDING email change requests for userID as CANCELED
// without revoking any active sessions, returning the aborted request IDs.
func (s *Store) AbortPendingEmailChanges(ctx context.Context, tx db.GlobalTx, userID public.UserID) ([]uuid.UUID, error) {
	ids, err := s.q.AbortPendingEmailChanges(ctx, raw.UnwrapGlobalTx(tx), userID.UUID())
	return ids, storeError(err, "failed to abort pending email changes")
}

// UpdateUserEmail replaces the customer's stored email and normalized email inside tx.
func (s *Store) UpdateUserEmail(ctx context.Context, tx db.GlobalTx, userID public.UserID, normalizedEmail string, updatedAt time.Time) error {
	err := s.q.UpdateCustomerEmail(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.UpdateCustomerEmailParams{
		ID:              userID.UUID(),
		Email:           normalizedEmail,
		EmailNormalized: normalizedEmail,
		UpdatedAt:       updatedAt,
	})
	if isPgCode(err, pgerrcode.UniqueViolation) {
		return apperr.New(apperr.KindConflict, public.CodeEmailUnavailable, "email address is unavailable")
	}
	return storeError(err, "failed to update user email")
}

// ExpireEmailOTPChallenges immediately expires unconsumed OTP challenges addressed to normalizedEmail.
func (s *Store) ExpireEmailOTPChallenges(ctx context.Context, tx db.GlobalTx, normalizedEmail string, expiredAt time.Time) error {
	return storeError(s.q.ExpireEmailOTPChallenges(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.ExpireEmailOTPChallengesParams{
		EmailNormalized: normalizedEmail,
		ExpiredAt:       expiredAt,
	}), "failed to expire email OTP challenges")
}

// RevokeTenantCredentialsForDeletion disables keys and pending invites in the deleted tenant.
func (s *Store) RevokeTenantCredentialsForDeletion(ctx context.Context, tx db.Tx, id public.TenantID, now time.Time) ([][]byte, error) {
	conn := raw.UnwrapTx(tx)
	digests, err := s.q.RevokeTenantKeysForDeletion(ctx, conn, sqlcgen.RevokeTenantKeysForDeletionParams{TenantID: id.UUID(), RevokedAt: &now})
	if err != nil {
		return nil, storeError(err, "failed to revoke deleted tenant keys")
	}
	return digests, storeError(s.q.RevokeTenantInvitationsForDeletion(ctx, conn, id.UUID()), "failed to revoke deleted tenant invitations")
}

// EraseCustomerCredentials removes credentials and their dependent rows in foreign-key order.
func (s *Store) EraseCustomerCredentials(ctx context.Context, tx db.GlobalTx, user public.UserID) (ErasedCredentials, error) {
	conn := raw.UnwrapGlobalTx(tx)
	id := user.UUID()
	if err := s.q.EraseCustomerDeviceAuthorizations(ctx, conn, &id); err != nil {
		return ErasedCredentials{}, storeError(err, "failed to erase credential ceremonies")
	}
	if err := s.q.EraseCustomerNativeAuthorizations(ctx, conn, &id); err != nil {
		return ErasedCredentials{}, storeError(err, "failed to erase native login ceremonies")
	}
	for _, erase := range []func(context.Context, sqlcgen.DBTX, uuid.UUID) error{
		s.q.EraseCustomerPasskeys, s.q.EraseCustomerTOTP, s.q.EraseCustomerRecoveryCodes, s.q.EraseCustomerOAuthIdentities,
	} {
		if err := erase(ctx, conn, id); err != nil {
			return ErasedCredentials{}, storeError(err, "failed to erase customer credentials")
		}
	}
	if err := s.DeleteUserPassword(ctx, tx, user); err != nil {
		return ErasedCredentials{}, err
	}
	pats, err := s.q.EraseCustomerPATs(ctx, conn, id)
	if err != nil {
		return ErasedCredentials{}, storeError(err, "failed to erase personal access tokens")
	}
	sessions, err := s.q.EraseCustomerSessions(ctx, conn, id)
	return ErasedCredentials{Sessions: sessions, PATs: pats}, storeError(err, "failed to erase customer sessions")
}

// TombstoneCustomer erases address-keyed records and anonymizes the retained identity row.
func (s *Store) TombstoneCustomer(ctx context.Context, tx db.GlobalTx, user public.User, now time.Time) error {
	conn := raw.UnwrapGlobalTx(tx)
	email := user.EmailNormalized
	var fnErr error
	err := db.WithActorScope(ctx, tx, user.ID.UUID(), func(actorCtx context.Context) error {
		return db.WithScopedGUC(actorCtx, tx, gucIAMErasureEmail, email, func(scopeCtx context.Context) error {
			fnErr = s.eraseAndTombstoneCustomer(scopeCtx, conn, user, email, now)
			return fnErr
		})
	})
	return wrapScopedGUCError(err, fnErr, "failed to manage erasure email scope")
}

func (s *Store) eraseAndTombstoneCustomer(ctx context.Context, conn sqlcgen.DBTX, user public.User, email string, now time.Time) error {
	if err := s.q.EraseCustomerEmailChanges(ctx, conn, sqlcgen.EraseCustomerEmailChangesParams{UserID: user.ID.UUID(), OldEmailNormalized: email}); err != nil {
		return storeError(err, "failed to erase email changes")
	}
	for _, erase := range []func(context.Context, sqlcgen.DBTX, string) error{
		s.q.EraseEmailOTPChallenges, s.q.EraseEmailInvitations,
	} {
		if err := erase(ctx, conn, email); err != nil {
			return storeError(err, "failed to erase records keyed by customer email")
		}
	}
	tombstone := tombstoneEmailPrefix + user.ID.UUID().String() + domain.TombstoneEmailDomain
	return storeError(s.q.TombstoneCustomer(ctx, conn, sqlcgen.TombstoneCustomerParams{
		ID: user.ID.UUID(), Email: tombstone, EmailNormalized: tombstone, UpdatedAt: now,
	}), "failed to tombstone customer")
}

// PurgeExpiredOperationalStateBatch deletes/expires up to batchLimit expired rows per IAM operational table
// in foreign-key-safe order and returns the total rows affected across all 6 steps.
func (s *Store) PurgeExpiredOperationalStateBatch(ctx context.Context, exec db.GlobalExec, before time.Time, batchLimit int32) (int64, error) {
	conn := raw.UnwrapGlobalExec(exec)
	if batchLimit <= 0 {
		batchLimit = 2000
	}
	steps := []struct {
		label string
		fn    func() (int64, error)
	}{
		{"expired OTP challenges", func() (int64, error) {
			return s.q.PurgeExpiredOTPChallenges(ctx, conn, sqlcgen.PurgeExpiredOTPChallengesParams{Before: before, BatchLimit: batchLimit})
		}},
		{"expired device authorizations", func() (int64, error) {
			return s.q.PurgeExpiredDeviceAuthorizations(ctx, conn, sqlcgen.PurgeExpiredDeviceAuthorizationsParams{Before: before, BatchLimit: batchLimit})
		}},
		{"expired native authorizations", func() (int64, error) {
			return s.q.PurgeExpiredNativeAuthorizations(ctx, conn, sqlcgen.PurgeExpiredNativeAuthorizationsParams{Before: before, BatchLimit: batchLimit})
		}},
		{"expired native tickets", func() (int64, error) {
			return s.q.PurgeExpiredNativeTickets(ctx, conn, sqlcgen.PurgeExpiredNativeTicketsParams{Before: before, BatchLimit: batchLimit})
		}},
		{"expired email change requests", func() (int64, error) {
			return s.q.PurgeExpiredEmailChanges(ctx, conn, sqlcgen.PurgeExpiredEmailChangesParams{Before: before, BatchLimit: batchLimit})
		}},
		{"expired customer sessions", func() (int64, error) {
			return s.q.PurgeExpiredCustomerSessions(ctx, conn, sqlcgen.PurgeExpiredCustomerSessionsParams{Before: before, BatchLimit: batchLimit})
		}},
		{"past-due tenant invitations", func() (int64, error) {
			return s.q.ExpirePastDueInvitations(ctx, conn, sqlcgen.ExpirePastDueInvitationsParams{Before: before, BatchLimit: batchLimit})
		}},
	}
	var total int64
	for _, step := range steps {
		n, err := step.fn()
		if err != nil {
			return total, storeError(err, "failed to purge "+step.label)
		}
		total += n
	}
	return total, nil
}
