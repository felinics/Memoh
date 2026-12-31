package store

import (
	"context"
	"encoding/base64"
	"errors"
	"math"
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

//nolint:gosec // G101: PostgreSQL unique constraint name, not a secret.
const constraintPasskeyCredentialID = "iam_passkey_credentials_credential_id_key"

// LockCustomer serializes login and factor mutations for this customer.
func (s *Store) LockCustomer(ctx context.Context, tx db.WriteTx, id public.UserID) (public.User, error) {
	row, err := s.q.LockCustomer(ctx, raw.UnwrapWriteTx(tx), id.UUID())
	return toDomainUser(row), notFoundOrStoreError(err, public.CodeUserNotFound, "user not found", "failed to lock user")
}

// LockCustomerForShare acquires a shared row lock on a customer so concurrent status transitions wait until commit.
func (s *Store) LockCustomerForShare(ctx context.Context, tx db.WriteTx, id public.UserID) (public.User, error) {
	row, err := s.q.LockCustomerForShare(ctx, raw.UnwrapWriteTx(tx), id.UUID())
	return toDomainUser(row), notFoundOrStoreError(err, public.CodeUserNotFound, "user not found", "failed to share-lock user")
}

// LockCustomerSession reads assurance and revocation under a session row lock.
func (s *Store) LockCustomerSession(ctx context.Context, tx db.GlobalTx, id uuid.UUID) (public.Session, error) {
	row, err := s.q.LockCustomerSession(ctx, raw.UnwrapGlobalTx(tx), id)
	return toDomainSession(sqlcgen.CreateSessionRow(row)), sessionError(err, "failed to lock session")
}

// VerifySessionStepUp records the assurance of a successful proof.
func (s *Store) VerifySessionStepUp(ctx context.Context, tx db.GlobalTx, id uuid.UUID, aal string, at time.Time) error {
	return storeError(s.q.VerifySessionStepUp(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.VerifySessionStepUpParams{
		ID: id, Aal: aal, StepUpVerifiedAt: &at,
	}), "failed to verify session step-up")
}

// ClearOtherSessionsStepUp clears step_up_verified_at on all other active sessions for userID
// so prior AAL1 step-up timestamps cannot outlive strong MFA enrollment.
func (s *Store) ClearOtherSessionsStepUp(ctx context.Context, tx db.GlobalTx, userID public.UserID, keepID uuid.UUID) error {
	return storeError(s.q.ClearOtherSessionsStepUp(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.ClearOtherSessionsStepUpParams{
		UserID: userID.UUID(),
		KeepID: keepID,
	}), "failed to clear other sessions step-up")
}

// ListPasskeys returns the customer's credential records, newest first.
func (s *Store) ListPasskeys(ctx context.Context, tx db.GlobalTx, user public.UserID) ([]domain.Passkey, error) {
	rows, err := s.q.ListPasskeys(ctx, raw.UnwrapGlobalTx(tx), user.UUID())
	if err != nil {
		return nil, storeError(err, "failed to list passkeys")
	}
	out := make([]domain.Passkey, 0, len(rows))
	for _, row := range rows {
		out = append(out, toPasskey(row))
	}
	return out, nil
}

// InsertPasskey stores a globally unique authenticator credential.
func (s *Store) InsertPasskey(ctx context.Context, tx db.GlobalTx, key domain.Passkey) (public.Passkey, error) {
	aaguid := key.AAGUID
	if aaguid == nil {
		aaguid = []byte{}
	}
	transports := key.Transports
	if transports == nil {
		transports = []string{}
	}
	row, err := s.q.InsertPasskey(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.InsertPasskeyParams{
		ID: key.ID, UserID: key.UserID.UUID(), CredentialID: key.CredentialID, PublicKey: key.PublicKey,
		AttestationType: key.AttestationType, Aaguid: aaguid, SignCount: key.SignCount, Transports: transports,
		BackupEligible: key.BackupEligible, BackupState: key.BackupState, Nickname: key.Nickname, CreatedAt: key.CreatedAt,
	})
	if isPgCode(err, pgerrcode.UniqueViolation) && constraintName(err) == constraintPasskeyCredentialID {
		return public.Passkey{}, apperr.New(apperr.KindConflict, public.CodePasskeyAlreadyRegistered, "passkey already registered")
	}
	return toPasskey(row).Passkey, storeError(err, "failed to register passkey")
}

// FindPasskeyOwner resolves the credential ID in a discoverable assertion.
func (s *Store) FindPasskeyOwner(ctx context.Context, tx db.GlobalTx, credentialID []byte) (public.UserID, error) {
	id, err := s.q.FindPasskeyOwner(ctx, raw.UnwrapGlobalTx(tx), credentialID)
	return public.UserIDFromUUID(id), notFoundOrStoreError(err, public.CodePasskeyNotFound, "passkey not found", "failed to locate passkey")
}

// UsePasskey records authenticator state after a successful assertion.
func (s *Store) UsePasskey(ctx context.Context, tx db.GlobalTx, key domain.Passkey, at time.Time) error {
	return storeError(s.q.UsePasskey(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.UsePasskeyParams{
		ID: key.ID, SignCount: key.SignCount, BackupState: key.BackupState, LastUsedAt: &at,
	}), "failed to record passkey use")
}

// RenamePasskey updates the label of an owned credential.
func (s *Store) RenamePasskey(ctx context.Context, tx db.GlobalTx, user public.UserID, id uuid.UUID, name string) (public.Passkey, error) {
	row, err := s.q.RenamePasskey(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.RenamePasskeyParams{UserID: user.UUID(), ID: id, Nickname: name})
	return toPasskey(row).Passkey, notFoundOrStoreError(err, public.CodePasskeyNotFound, "passkey not found", "failed to rename passkey")
}

// DeletePasskey tentatively removes an owned credential before anti-lockout checks.
func (s *Store) DeletePasskey(ctx context.Context, tx db.GlobalTx, user public.UserID, id uuid.UUID) error {
	n, err := s.q.DeletePasskey(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.DeletePasskeyParams{UserID: user.UUID(), ID: id})
	if err == nil && n == 0 {
		err = pgx.ErrNoRows
	}
	return notFoundOrStoreError(err, public.CodePasskeyNotFound, "passkey not found", "failed to delete passkey")
}

// DeleteAllPasskeys removes every WebAuthn passkey for user in a single query without reading credential verifiers.
func (s *Store) DeleteAllPasskeys(ctx context.Context, tx db.GlobalTx, user public.UserID) (int32, error) {
	n, err := s.q.DeleteAllPasskeys(ctx, raw.UnwrapGlobalTx(tx), user.UUID())
	if err != nil {
		return 0, storeError(err, "failed to delete passkeys")
	}
	if n <= 0 {
		return 0, nil
	}
	if n > math.MaxInt32 {
		return math.MaxInt32, nil
	}
	return int32(n), nil
}

// HasOAuthIdentity reports whether a linked identity remains for the customer.
func (s *Store) HasOAuthIdentity(ctx context.Context, tx db.GlobalTx, user public.UserID) (bool, error) {
	ok, err := s.q.HasOAuthIdentity(ctx, raw.UnwrapGlobalTx(tx), user.UUID())
	return ok, storeError(err, "failed to check linked identities")
}

func toPasskey(row sqlcgen.IamPasskeyCredential) domain.Passkey {
	var credID string
	if len(row.CredentialID) > 0 {
		credID = base64.RawURLEncoding.EncodeToString(row.CredentialID)
	}
	metadata := public.Passkey{
		ID:             row.ID,
		Nickname:       row.Nickname,
		CreatedAt:      row.CreatedAt,
		LastUsedAt:     row.LastUsedAt,
		BackupEligible: row.BackupEligible,
		BackupState:    row.BackupState,
		CredentialID:   credID,
		AAGUID:         formatAAGUID(row.Aaguid),
	}
	return domain.Passkey{
		Passkey: metadata,
		UserID:  public.UserIDFromUUID(row.UserID), CredentialID: row.CredentialID, PublicKey: row.PublicKey,
		AttestationType: row.AttestationType, AAGUID: row.Aaguid, SignCount: row.SignCount, Transports: row.Transports,
	}
}

func formatAAGUID(raw []byte) string {
	if len(raw) != 16 {
		return ""
	}
	var id uuid.UUID
	copy(id[:], raw)
	if id == uuid.Nil() {
		return ""
	}
	return id.String()
}

// GetMFAStatus reads factor counts and login MFA policy without selecting secret verifiers under actor-scoped FORCE RLS.
func (s *Store) GetMFAStatus(ctx context.Context, tx db.GlobalTx, user public.UserID) (MFAStatus, error) {
	var row sqlcgen.GetMFAStatusRow
	err := db.WithActorScope(ctx, tx, user.UUID(), func(actorCtx context.Context) error {
		var qErr error
		row, qErr = s.q.GetMFAStatus(actorCtx, raw.UnwrapGlobalTx(tx), user.UUID())
		return qErr
	})
	return MFAStatus{
		TOTPEnabled:            row.TotpEnabled,
		PasskeyCount:           row.PasskeyCount,
		RecoveryCodesRemaining: row.RecoveryCodesRemaining,
		HasPassword:            row.HasPassword,
		RequireLoginMFA:        row.RequireLoginMfa,
	}, notFoundOrStoreError(err, public.CodeUserNotFound, "user not found", "failed to get MFA status")
}

// SetUserRequireLoginMFA updates the account's persisted login MFA policy flag inside a locked write transaction.
func (s *Store) SetUserRequireLoginMFA(ctx context.Context, tx db.WriteTx, user public.UserID, requireLoginMFA bool, updatedAt time.Time) error {
	return storeError(s.q.SetUserRequireLoginMFA(ctx, raw.UnwrapWriteTx(tx), sqlcgen.SetUserRequireLoginMFAParams{
		RequireLoginMfa: requireLoginMFA,
		UpdatedAt:       updatedAt,
		UserID:          user.UUID(),
	}), "failed to update login MFA policy")
}

// GetUserPasswordHash returns the stored Argon2id PHC hash for user under actor-scoped FORCE RLS,
// or (zero, false, nil) if none is set.
func (s *Store) GetUserPasswordHash(ctx context.Context, tx db.GlobalTx, user public.UserID) (UserPassword, bool, error) {
	var row sqlcgen.IamUserPassword
	err := db.WithActorScope(ctx, tx, user.UUID(), func(actorCtx context.Context) error {
		var qErr error
		row, qErr = s.q.GetUserPasswordHash(actorCtx, raw.UnwrapGlobalTx(tx), user.UUID())
		return qErr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return UserPassword{}, false, nil
	}
	if err != nil {
		return UserPassword{}, false, storeError(err, "failed to query user password")
	}
	return UserPassword{
		UserID:       public.UserIDFromUUID(row.UserID),
		PasswordHash: row.PasswordHash,
		UpdatedAt:    row.UpdatedAt,
	}, true, nil
}

// HasUserPassword reports whether user has a local password hash stored under actor-scoped FORCE RLS
// without returning hash material.
func (s *Store) HasUserPassword(ctx context.Context, tx db.GlobalTx, user public.UserID) (bool, error) {
	var exists bool
	err := db.WithActorScope(ctx, tx, user.UUID(), func(actorCtx context.Context) error {
		var qErr error
		exists, qErr = s.q.HasUserPassword(actorCtx, raw.UnwrapGlobalTx(tx), user.UUID())
		return qErr
	})
	return exists, storeError(err, "failed to check user password")
}

// UpsertUserPassword inserts or rotates the Argon2id PHC hash for user under actor-scoped FORCE RLS.
func (s *Store) UpsertUserPassword(ctx context.Context, tx db.WriteTx, user public.UserID, passwordHash string, updatedAt time.Time) error {
	return db.WithActorScope(ctx, tx, user.UUID(), func(actorCtx context.Context) error {
		return storeError(s.q.UpsertUserPassword(actorCtx, raw.UnwrapWriteTx(tx), sqlcgen.UpsertUserPasswordParams{
			UserID:       user.UUID(),
			PasswordHash: passwordHash,
			UpdatedAt:    updatedAt,
		}), "failed to save user password")
	})
}

// DeleteUserPassword removes any stored local password hash for user under actor-scoped FORCE RLS.
func (s *Store) DeleteUserPassword(ctx context.Context, tx db.WriteTx, user public.UserID) error {
	return db.WithActorScope(ctx, tx, user.UUID(), func(actorCtx context.Context) error {
		return storeError(s.q.DeleteUserPassword(actorCtx, raw.UnwrapWriteTx(tx), user.UUID()), "failed to delete user password")
	})
}

// GetTOTPFactor returns the factor, or a zero value if none was enrolled.
func (s *Store) GetTOTPFactor(ctx context.Context, tx db.GlobalTx, user public.UserID) (TOTPFactor, error) {
	row, err := s.q.GetTOTPFactor(ctx, raw.UnwrapGlobalTx(tx), user.UUID())
	if errors.Is(err, pgx.ErrNoRows) {
		return TOTPFactor{}, nil
	}
	return TOTPFactor{
		UserID: public.UserIDFromUUID(row.UserID), SecretCiphertext: row.SecretCiphertext,
		VerifiedAt: row.VerifiedAt, LastUsedStep: row.LastUsedStep, UpdatedAt: row.UpdatedAt,
	}, storeError(err, "failed to get TOTP factor")
}

// UpsertPendingTOTP replaces an unverified secret without overwriting an active factor.
func (s *Store) UpsertPendingTOTP(ctx context.Context, tx db.GlobalTx, factor TOTPFactor) error {
	n, err := s.q.UpsertPendingTOTP(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.UpsertPendingTOTPParams{
		UserID: factor.UserID.UUID(), SecretCiphertext: factor.SecretCiphertext, CreatedAt: factor.UpdatedAt,
	})
	if err == nil && n == 0 {
		return apperr.New(apperr.KindConflict, public.CodeTOTPAlreadyEnabled, "TOTP is already enabled")
	}
	return storeError(err, "failed to save pending TOTP factor")
}

// RecordTOTPStep advances replay state and verifies the factor on first use.
func (s *Store) RecordTOTPStep(ctx context.Context, tx db.GlobalTx, user public.UserID, step int64, at time.Time) error {
	return storeError(s.q.RecordTOTPStep(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.RecordTOTPStepParams{
		UserID: user.UUID(), Step: step, At: at,
	}), "failed to record TOTP verification")
}

// DeleteTOTP removes the customer's factor, if present.
func (s *Store) DeleteTOTP(ctx context.Context, tx db.GlobalTx, user public.UserID) (bool, error) {
	n, err := s.q.DeleteTOTP(ctx, raw.UnwrapGlobalTx(tx), user.UUID())
	return n != 0, storeError(err, "failed to delete TOTP factor")
}

// ListUnusedRecoveryCodes reads only unused recovery verifiers for the customer.
func (s *Store) ListUnusedRecoveryCodes(ctx context.Context, tx db.GlobalTx, user public.UserID) ([]RecoveryCode, error) {
	rows, err := s.q.ListUnusedRecoveryCodes(ctx, raw.UnwrapGlobalTx(tx), user.UUID())
	if err != nil {
		return nil, storeError(err, "failed to get recovery codes")
	}
	out := make([]RecoveryCode, 0, len(rows))
	for _, row := range rows {
		out = append(out, RecoveryCode{ID: row.ID, HMAC: row.CodeHmac})
	}
	return out, nil
}

// DeleteRecoveryCodes discards unused codes or the entire generation.
func (s *Store) DeleteRecoveryCodes(ctx context.Context, tx db.GlobalTx, user public.UserID, unusedOnly bool) error {
	return storeError(s.q.DeleteRecoveryCodes(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.DeleteRecoveryCodesParams{
		UserID: user.UUID(), UnusedOnly: unusedOnly,
	}), "failed to delete recovery codes")
}

// DeleteAllRecoveryCodes deletes every recovery code row (used and unused) for user and returns the unused count revoked.
func (s *Store) DeleteAllRecoveryCodes(ctx context.Context, tx db.GlobalTx, user public.UserID) (int32, error) {
	n, err := s.q.DeleteAllRecoveryCodes(ctx, raw.UnwrapGlobalTx(tx), user.UUID())
	return n, storeError(err, "failed to delete recovery codes")
}

// InsertRecoveryCode stores only the code verifier, never plaintext.
func (s *Store) InsertRecoveryCode(ctx context.Context, tx db.GlobalTx, user public.UserID, code RecoveryCode, at time.Time) error {
	return storeError(s.q.InsertRecoveryCode(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.InsertRecoveryCodeParams{
		ID: code.ID, UserID: user.UUID(), CodeHmac: code.HMAC, CreatedAt: at,
	}), "failed to save recovery code")
}

// UseRecoveryCode marks a verifier as consumed while holding the customer lock.
func (s *Store) UseRecoveryCode(ctx context.Context, tx db.GlobalTx, id uuid.UUID, at time.Time) error {
	return storeError(s.q.UseRecoveryCode(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.UseRecoveryCodeParams{ID: id, UsedAt: &at}), "failed to use recovery code")
}

// LockStepUpOTP reads only a step-up challenge, never a login OTP.
func (s *Store) LockStepUpOTP(ctx context.Context, tx db.GlobalTx, id uuid.UUID) (domain.OTPChallengeRecord, error) {
	row, err := s.q.LockStepUpOTP(ctx, raw.UnwrapGlobalTx(tx), id)
	return toOTPChallenge(row), notFoundOrStoreError(err, public.CodeOTPChallengeNotFound, "challenge not found", "failed to lock step-up challenge")
}
