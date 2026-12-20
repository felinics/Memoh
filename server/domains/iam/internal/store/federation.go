package store

import (
	"context"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	constraintOAuthProviderSubject = "iam_oauth_identities_provider_provider_subject_key"
	constraintDeviceUserCode       = "iam_device_authorizations_user_code_normalized_key"
)

// LockOAuthSubject serializes first use and explicit linking of a provider subject.
func (s *Store) LockOAuthSubject(ctx context.Context, tx db.WriteTx, provider, subject string) error {
	return storeError(s.q.LockOAuthSubject(ctx, raw.UnwrapWriteTx(tx), provider+":"+subject), "failed to lock federated subject")
}

// FindOAuthIdentity looks up the owner of a particular provider subject.
func (s *Store) FindOAuthIdentity(ctx context.Context, tx db.GlobalReader, provider, subject string) (ports.OAuthIdentity, error) {
	v, err := s.q.FindOAuthIdentity(ctx, raw.UnwrapGlobalReader(tx), sqlcgen.FindOAuthIdentityParams{Provider: provider, ProviderSubject: subject})
	return ports.OAuthIdentity{OAuthIdentity: oauthMetadata(v), UserID: public.UserIDFromUUID(v.UserID), Subject: v.ProviderSubject, EmailVerified: v.EmailVerified}, oauthIdentityError(err)
}

func oauthMetadata(v sqlcgen.IamOauthIdentity) public.OAuthIdentity {
	return public.OAuthIdentity{ID: v.ID, Provider: v.Provider, ProviderEmail: v.ProviderEmail, CreatedAt: v.CreatedAt, LastUsedAt: v.LastUsedAt}
}

func oauthIdentityError(err error) error {
	return notFoundOrStoreError(err, public.CodeOAuthIdentityNotFound, "linked identity not found", "failed to read or change linked identity")
}

// CreateOAuthIdentity inserts a globally unique provider link.
func (s *Store) CreateOAuthIdentity(ctx context.Context, tx db.GlobalExec, v ports.OAuthIdentity) error {
	err := s.q.CreateOAuthIdentity(ctx, raw.UnwrapGlobalExec(tx), sqlcgen.CreateOAuthIdentityParams{
		ID: v.ID, UserID: v.UserID.UUID(), Provider: v.Provider, ProviderSubject: v.Subject, ProviderEmail: v.ProviderEmail, EmailVerified: v.EmailVerified,
	})
	if isPgCode(err, pgerrcode.UniqueViolation) && constraintName(err) == constraintOAuthProviderSubject {
		return apperr.New(apperr.KindConflict, public.CodeOAuthAlreadyLinked, "identity is already linked")
	}
	return storeError(err, "failed to insert linked identity")
}

// ListOAuthIdentities returns display metadata for the customer's linked identities.
func (s *Store) ListOAuthIdentities(ctx context.Context, tx db.GlobalTx, user public.UserID) ([]public.OAuthIdentity, error) {
	rows, err := s.q.ListOAuthIdentities(ctx, raw.UnwrapGlobalTx(tx), user.UUID())
	if err != nil {
		return nil, storeError(err, "failed to list linked identities")
	}
	out := make([]public.OAuthIdentity, 0, len(rows))
	for _, row := range rows {
		out = append(out, oauthMetadata(row))
	}
	return out, nil
}

// RecordOAuthUse updates last use and fails if the link was removed.
func (s *Store) RecordOAuthUse(ctx context.Context, tx db.GlobalExec, id uuid.UUID, user public.UserID, now time.Time) error {
	n, err := s.q.RecordOAuthUse(ctx, raw.UnwrapGlobalExec(tx), sqlcgen.RecordOAuthUseParams{
		Now:    now,
		ID:     id,
		UserID: user.UUID(),
	})
	if err == nil && n == 0 {
		err = pgx.ErrNoRows
	}
	return oauthIdentityError(err)
}

// DeleteOAuthIdentities removes the customer's links for the selected provider.
func (s *Store) DeleteOAuthIdentities(ctx context.Context, tx db.GlobalTx, user public.UserID, provider string) ([]uuid.UUID, error) {
	ids, err := s.q.DeleteOAuthIdentities(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.DeleteOAuthIdentitiesParams{UserID: user.UUID(), Provider: provider})
	if err == nil && len(ids) == 0 {
		err = pgx.ErrNoRows
	}
	return ids, oauthIdentityError(err)
}

// CreateDeviceAuthorization stores a pending grant without the device code in plaintext.
func (s *Store) CreateDeviceAuthorization(ctx context.Context, tx db.GlobalTx, v domain.DeviceAuthorizationRecord) error {
	err := s.q.CreateDeviceAuthorization(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.CreateDeviceAuthorizationParams{
		ID: v.ID, DeviceCodeSha256: v.DeviceCodeSHA256, UserCodeNormalized: v.UserCode, ClientName: v.ClientName, RequestedScopes: v.Scopes,
		ScopedTenantID: optionalTenantUUID(v.ScopedTenantID), PollIntervalSeconds: v.Interval, ExpiresAt: v.ExpiresAt,
	})
	if isPgCode(err, pgerrcode.UniqueViolation) && constraintName(err) == constraintDeviceUserCode {
		return apperr.New(apperr.KindConflict, public.CodeDeviceCodeConflict, "device user code already exists")
	}
	return storeError(err, "failed to start device authorization")
}

// GetPendingDeviceAuthorization looks up a live pending grant, optionally locking it for a decision.
func (s *Store) GetPendingDeviceAuthorization(ctx context.Context, tx db.GlobalTx, code string, lock bool, now time.Time) (domain.DeviceAuthorizationRecord, error) {
	conn := raw.UnwrapGlobalTx(tx)
	var (
		v   sqlcgen.IamDeviceAuthorization
		err error
	)
	if lock {
		v, err = s.q.LockPendingDeviceAuthorization(ctx, conn, sqlcgen.LockPendingDeviceAuthorizationParams{
			UserCodeNormalized: code,
			Now:                now,
		})
	} else {
		v, err = s.q.GetPendingDeviceAuthorization(ctx, conn, sqlcgen.GetPendingDeviceAuthorizationParams{
			UserCodeNormalized: code,
			Now:                now,
		})
	}
	return toDeviceAuthorization(v), notFoundOrStoreError(err, public.CodeDeviceNotPending, "device authorization is not pending", "failed to read pending device authorization")
}

// GetDeviceAuthorizationByHash reads a device authorization without locking so callers can acquire
// the approver's user row lock before locking the device authorization row.
func (s *Store) GetDeviceAuthorizationByHash(ctx context.Context, tx db.GlobalTx, hash []byte) (domain.DeviceAuthorizationRecord, error) {
	v, err := s.q.GetDeviceAuthorizationByHash(ctx, raw.UnwrapGlobalTx(tx), hash)
	return toDeviceAuthorization(v), notFoundOrStoreError(err, public.CodeDeviceExpiredToken, "invalid or expired device code", "failed to load device authorization")
}

// LockDeviceAuthorization serializes polling and redemption of a device code.
func (s *Store) LockDeviceAuthorization(ctx context.Context, tx db.GlobalTx, hash []byte) (domain.DeviceAuthorizationRecord, error) {
	v, err := s.q.LockDeviceAuthorizationByHash(ctx, raw.UnwrapGlobalTx(tx), hash)
	return toDeviceAuthorization(v), notFoundOrStoreError(err, public.CodeDeviceExpiredToken, "invalid or expired device code", "failed to lock device authorization")
}

func optionalTenantUUID(id *public.TenantID) *uuid.UUID {
	if id == nil {
		return nil
	}
	return new(id.UUID())
}

func toDeviceAuthorization(v sqlcgen.IamDeviceAuthorization) domain.DeviceAuthorizationRecord {
	out := domain.DeviceAuthorizationRecord{
		ID: v.ID, ClientName: v.ClientName, Status: v.Status, Scopes: v.RequestedScopes,
		ApprovedBy: v.ApprovedByUserID, ApprovedAt: v.ApprovedAt, Interval: v.PollIntervalSeconds, LastPolledAt: v.LastPolledAt, ExpiresAt: v.ExpiresAt,
	}
	if v.ScopedTenantID != nil {
		out.ScopedTenantID = new(public.TenantIDFromUUID(*v.ScopedTenantID))
	}
	return out
}

// ApproveDeviceAuthorization requires the grant to be locked in the same transaction.
func (s *Store) ApproveDeviceAuthorization(ctx context.Context, tx db.GlobalTx, id uuid.UUID, user public.UserID, tenant *public.TenantID, now time.Time) error {
	return storeError(s.q.ApproveDeviceAuthorization(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.ApproveDeviceAuthorizationParams{
		ID: id, ApprovedByUserID: new(user.UUID()), ScopedTenantID: optionalTenantUUID(tenant), Now: now,
	}), "failed to approve device authorization")
}

// DenyDeviceAuthorization records a refusal on a locked pending grant.
func (s *Store) DenyDeviceAuthorization(ctx context.Context, tx db.GlobalTx, id uuid.UUID) error {
	return storeError(s.q.DenyDeviceAuthorization(ctx, raw.UnwrapGlobalTx(tx), id), "failed to deny device authorization")
}

// CancelApprovedDeviceAuthorizationsByApprover marks every unexchanged APPROVED grant approved by userID as DENIED.
func (s *Store) CancelApprovedDeviceAuthorizationsByApprover(ctx context.Context, tx db.GlobalTx, userID public.UserID) (int64, error) {
	n, err := s.q.CancelApprovedDeviceAuthorizationsByApprover(ctx, raw.UnwrapGlobalTx(tx), new(userID.UUID()))
	return n, storeError(err, "failed to cancel approved device authorizations")
}

// RecordDevicePoll persists the polling timestamp and optional slow-down interval increment.
func (s *Store) RecordDevicePoll(ctx context.Context, tx db.GlobalTx, id uuid.UUID, now time.Time, intervalDelta int32) error {
	return storeError(s.q.RecordDevicePoll(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.RecordDevicePollParams{
		ID:            id,
		LastPolledAt:  &now,
		IntervalDelta: intervalDelta,
	}), "failed to record device polling")
}

// ConsumeDeviceAuthorization marks the locked grant as redeemed in the PAT transaction.
func (s *Store) ConsumeDeviceAuthorization(ctx context.Context, tx db.GlobalTx, id uuid.UUID, now time.Time) error {
	return storeError(s.q.ConsumeDeviceAuthorization(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.ConsumeDeviceAuthorizationParams{ID: id, ConsumedAt: &now}), "failed to consume device authorization")
}
