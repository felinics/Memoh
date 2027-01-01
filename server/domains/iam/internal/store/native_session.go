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
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const constraintNativeAuthUserCode = "iam_native_authorizations_user_code_normalized_key"

// CreateNativeAuthorization inserts a pending PKCE-bound native login ceremony.
func (s *Store) CreateNativeAuthorization(ctx context.Context, tx db.GlobalTx, rec domain.NativeAuthorizationRecord) error {
	err := s.q.CreateNativeAuthorization(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.CreateNativeAuthorizationParams{
		ID:                      rec.ID,
		DeviceCodeSha256:        rec.DeviceCodeSHA256,
		UserCodeNormalized:      rec.UserCode,
		ClientName:              rec.ClientName,
		VerifierChallengeSha256: rec.VerifierChallengeSHA256,
		PollIntervalSeconds:     rec.PollIntervalSeconds,
		ExpiresAt:               rec.ExpiresAt,
		ClientIpMasked:          rec.ClientIPMasked,
		UserAgentSummary:        rec.UserAgentSummary,
		CreatedAt:               rec.CreatedAt,
	})
	if isPgCode(err, pgerrcode.UniqueViolation) && constraintName(err) == constraintNativeAuthUserCode {
		return apperr.New(apperr.KindConflict, public.CodeDeviceCodeConflict, "native user code already exists")
	}
	return storeError(err, "failed to create native login authorization")
}

// GetPendingNativeAuthorization looks up an unexpired pending native login ceremony, optionally locking it FOR UPDATE.
func (s *Store) GetPendingNativeAuthorization(ctx context.Context, tx db.GlobalTx, normalizedUserCode string, lock bool, now time.Time) (domain.NativeAuthorizationRecord, error) {
	conn := raw.UnwrapGlobalTx(tx)
	var (
		row sqlcgen.IamNativeAuthorization
		err error
	)
	if lock {
		row, err = s.q.LockPendingNativeAuthorization(ctx, conn, sqlcgen.LockPendingNativeAuthorizationParams{
			UserCodeNormalized: normalizedUserCode,
			Now:                now,
		})
	} else {
		row, err = s.q.GetPendingNativeAuthorization(ctx, conn, sqlcgen.GetPendingNativeAuthorizationParams{
			UserCodeNormalized: normalizedUserCode,
			Now:                now,
		})
	}
	return toNativeAuthorization(row), notFoundOrStoreError(err, public.CodeNativeLoginNotPending, "native login authorization is not pending or has expired", "failed to load pending native login authorization")
}

// GetNativeAuthorizationByHash reads a native login ceremony by device_code SHA-256 without locking.
func (s *Store) GetNativeAuthorizationByHash(ctx context.Context, tx db.GlobalTx, hash []byte) (domain.NativeAuthorizationRecord, error) {
	row, err := s.q.GetNativeAuthorizationByHash(ctx, raw.UnwrapGlobalTx(tx), hash)
	return toNativeAuthorization(row), notFoundOrStoreError(err, public.CodeDeviceExpiredToken, "invalid or expired device code", "failed to load native login authorization")
}

// LockNativeAuthorizationByHash locks a native login ceremony by device_code SHA-256 FOR UPDATE.
func (s *Store) LockNativeAuthorizationByHash(ctx context.Context, tx db.GlobalTx, hash []byte) (domain.NativeAuthorizationRecord, error) {
	row, err := s.q.LockNativeAuthorizationByHash(ctx, raw.UnwrapGlobalTx(tx), hash)
	return toNativeAuthorization(row), notFoundOrStoreError(err, public.CodeDeviceExpiredToken, "invalid or expired device code", "failed to lock native login authorization")
}

// ApproveNativeAuthorization transitions a locked pending ceremony to APPROVED.
func (s *Store) ApproveNativeAuthorization(ctx context.Context, tx db.GlobalTx, id uuid.UUID, approver public.UserID, tenant *public.TenantID, now time.Time) (bool, error) {
	n, err := s.q.ApproveNativeAuthorization(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.ApproveNativeAuthorizationParams{
		ApprovedUserID:   approver.UUID(),
		ApprovedTenantID: optionalTenantUUID(tenant),
		Now:              now,
		ID:               id,
	})
	return n != 0, storeError(err, "failed to approve native login authorization")
}

// DenyNativeAuthorization transitions a locked pending ceremony to DENIED.
func (s *Store) DenyNativeAuthorization(ctx context.Context, tx db.GlobalTx, id uuid.UUID, now time.Time) (bool, error) {
	n, err := s.q.DenyNativeAuthorization(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.DenyNativeAuthorizationParams{
		Now: now,
		ID:  id,
	})
	return n != 0, storeError(err, "failed to deny native login authorization")
}

// CancelApprovedNativeAuthorizationsByApprover marks all unconsumed APPROVED native login requests for userID as DENIED.
func (s *Store) CancelApprovedNativeAuthorizationsByApprover(ctx context.Context, tx db.GlobalTx, userID public.UserID, at time.Time) (int64, error) {
	n, err := s.q.CancelApprovedNativeAuthorizationsByApprover(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.CancelApprovedNativeAuthorizationsByApproverParams{
		At:             at.UTC(),
		ApprovedUserID: new(userID.UUID()),
	})
	return n, storeError(err, "failed to cancel approved native login authorizations")
}

// RecordNativeAuthorizationPoll updates last_polled_at and optional slow-down interval penalty.
func (s *Store) RecordNativeAuthorizationPoll(ctx context.Context, tx db.GlobalTx, id uuid.UUID, now time.Time, intervalDelta int32) error {
	return storeError(s.q.RecordNativeAuthorizationPoll(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.RecordNativeAuthorizationPollParams{
		LastPolledAt:  &now,
		IntervalDelta: intervalDelta,
		ID:            id,
	}), "failed to record native authorization poll")
}

// ConsumeNativeAuthorization atomically transitions an APPROVED, unconsumed native login ceremony to CONSUMED.
func (s *Store) ConsumeNativeAuthorization(ctx context.Context, tx db.GlobalTx, id uuid.UUID, now time.Time) (bool, error) {
	n, err := s.q.ConsumeNativeAuthorization(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.ConsumeNativeAuthorizationParams{
		ConsumedAt: now.UTC(),
		ID:         id,
	})
	return n != 0, storeError(err, "failed to consume native login authorization")
}

// CreateNativeSession inserts a new session_source='native' parent session row.
func (s *Store) CreateNativeSession(
	ctx context.Context,
	tx db.GlobalTx,
	id uuid.UUID,
	userID public.UserID,
	tokenSHA256 []byte,
	userAgentSummary, ipMasked string,
	activeTenantID *public.TenantID,
	createdAt, expiresAt, absoluteExpiresAt time.Time,
) (domain.NativeSessionRecord, error) {
	row, err := s.q.CreateNativeSession(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.CreateNativeSessionParams{
		ID:                id,
		UserID:            userID.UUID(),
		TokenSha256:       tokenSHA256,
		UserAgentSummary:  userAgentSummary,
		IpMasked:          ipMasked,
		CreatedAt:         createdAt.UTC(),
		ExpiresAt:         expiresAt.UTC(),
		AbsoluteExpiresAt: absoluteExpiresAt.UTC(),
		ActiveTenantID:    optionalTenantUUID(activeTenantID),
	})
	if err != nil {
		return domain.NativeSessionRecord{}, storeError(err, "failed to create native session")
	}
	return domain.NativeSessionRecord{
		ID:                row.ID,
		UserID:            public.UserIDFromUUID(row.UserID),
		UserStatus:        public.UserActive,
		ActiveTenantID:    optionalTenantFromUUID(row.ActiveTenantID),
		LinkTenantID:      optionalTenantFromUUID(row.LinkTenantID),
		ContextGeneration: row.ContextGeneration,
		ExpiresAt:         row.ExpiresAt,
		AbsoluteExpiresAt: row.AbsoluteExpiresAt,
		RevokedAt:         row.RevokedAt,
	}, nil
}

// ResolveNativeRootGrant resolves a native root grant digest joined with owning user status.
func (s *Store) ResolveNativeRootGrant(ctx context.Context, r db.GlobalReader, digest []byte) (domain.NativeSessionRecord, error) {
	row, err := s.q.ResolveNativeRootGrant(ctx, raw.UnwrapGlobalReader(r), digest)
	if err != nil {
		return domain.NativeSessionRecord{}, sessionError(err, "failed to resolve native root grant")
	}
	if row.ConfirmationExpired {
		return domain.NativeSessionRecord{}, &ExpiredConfirmationError{UserID: public.UserIDFromUUID(row.UserID), SessionID: public.SessionIDFromUUID(row.ID)}
	}
	return domain.NativeSessionRecord{
		ID:                row.ID,
		UserID:            public.UserIDFromUUID(row.UserID),
		UserStatus:        public.UserStatus(row.UserStatus),
		ActiveTenantID:    optionalTenantFromUUID(row.ActiveTenantID),
		LinkTenantID:      optionalTenantFromUUID(row.LinkTenantID),
		ContextGeneration: row.ContextGeneration,
		ExpiresAt:         row.ExpiresAt,
		AbsoluteExpiresAt: row.AbsoluteExpiresAt,
		RevokedAt:         row.RevokedAt,
	}, nil
}

// GetNativeSessionSnapshot reads authoritative parent native session state joined with user status.
// Returns (zero, false, nil) when sessionID does not exist or is not a native session.
func (s *Store) GetNativeSessionSnapshot(ctx context.Context, r db.GlobalReader, sessionID public.SessionID) (domain.NativeSessionRecord, bool, error) {
	row, err := s.q.GetNativeSessionSnapshot(ctx, raw.UnwrapGlobalReader(r), sessionID.UUID())
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NativeSessionRecord{}, false, nil
	}
	if err != nil {
		return domain.NativeSessionRecord{}, false, storeError(err, "failed to query native session")
	}
	return domain.NativeSessionRecord{
		ID:                row.ID,
		UserID:            public.UserIDFromUUID(row.UserID),
		UserStatus:        public.UserStatus(row.UserStatus),
		ActiveTenantID:    optionalTenantFromUUID(row.ActiveTenantID),
		LinkTenantID:      optionalTenantFromUUID(row.LinkTenantID),
		ContextGeneration: row.ContextGeneration,
		ExpiresAt:         row.ExpiresAt,
		AbsoluteExpiresAt: row.AbsoluteExpiresAt,
		RevokedAt:         row.RevokedAt,
	}, true, nil
}

// ListNativeSessionAuthSnapshots reads only session, user and membership facts.
// The service resolves permissions from the live IAM role registry.
func (s *Store) ListNativeSessionAuthSnapshots(
	ctx context.Context, r db.Reader, tenantID public.TenantID, sessionIDs []public.SessionID,
) ([]iamspi.NativeSessionAuthSnapshot, error) {
	ids := make([]uuid.UUID, len(sessionIDs))
	for i, id := range sessionIDs {
		ids[i] = id.UUID()
	}
	rows, err := s.q.ListNativeSessionAuthSnapshots(ctx, raw.UnwrapReader(r), sqlcgen.ListNativeSessionAuthSnapshotsParams{
		TenantID: tenantID.UUID(), SessionIds: ids,
	})
	if err != nil {
		return nil, storeError(err, "failed to list native session authorization snapshots")
	}
	out := make([]iamspi.NativeSessionAuthSnapshot, len(rows))
	for i, row := range rows {
		out[i] = iamspi.NativeSessionAuthSnapshot{
			SessionID:     public.SessionIDFromUUID(row.ID),
			UserID:        public.UserIDFromUUID(row.UserID),
			SessionSource: row.SessionSource,
			RevokedAt:     row.RevokedAt,
			ExpiresAt:     row.ExpiresAt.UTC(),
			UserStatus:    public.UserStatus(row.UserStatus),
			Role:          public.Role(row.Role),
		}
		if row.LinkTenantID != nil {
			out[i].LinkTenantID = public.TenantIDFromUUID(*row.LinkTenantID)
		}
	}
	return out, nil
}

// LockNativeSessionByID locks a session_source='native' row FOR UPDATE.
func (s *Store) LockNativeSessionByID(ctx context.Context, tx db.GlobalTx, id uuid.UUID) (domain.NativeSessionRecord, error) {
	row, err := s.q.LockNativeSessionByID(ctx, raw.UnwrapGlobalTx(tx), id)
	if err != nil {
		return domain.NativeSessionRecord{}, sessionError(err, "failed to lock native session")
	}
	return domain.NativeSessionRecord{
		ID:                row.ID,
		UserID:            public.UserIDFromUUID(row.UserID),
		ActiveTenantID:    optionalTenantFromUUID(row.ActiveTenantID),
		LinkTenantID:      optionalTenantFromUUID(row.LinkTenantID),
		ContextGeneration: row.ContextGeneration,
		ExpiresAt:         row.ExpiresAt,
		AbsoluteExpiresAt: row.AbsoluteExpiresAt,
		RevokedAt:         row.RevokedAt,
		TokenSHA256:       row.TokenSha256,
	}, nil
}

// LockNativeSessionByIDForShare acquires a FOR SHARE lock on a session_source='native' row.
func (s *Store) LockNativeSessionByIDForShare(ctx context.Context, tx db.GlobalTx, id uuid.UUID) (domain.NativeSessionRecord, error) {
	row, err := s.q.LockNativeSessionByIDForShare(ctx, raw.UnwrapGlobalTx(tx), id)
	if err != nil {
		return domain.NativeSessionRecord{}, sessionError(err, "failed to share-lock native session")
	}
	return domain.NativeSessionRecord{
		ID:                row.ID,
		UserID:            public.UserIDFromUUID(row.UserID),
		ActiveTenantID:    optionalTenantFromUUID(row.ActiveTenantID),
		LinkTenantID:      optionalTenantFromUUID(row.LinkTenantID),
		ContextGeneration: row.ContextGeneration,
		ExpiresAt:         row.ExpiresAt,
		AbsoluteExpiresAt: row.AbsoluteExpiresAt,
		RevokedAt:         row.RevokedAt,
		TokenSHA256:       row.TokenSha256,
	}, nil
}

// UpdateNativeSessionActiveTeam atomically updates active_tenant_id and increments context_generation
// guarded by expectedGeneration.
func (s *Store) UpdateNativeSessionActiveTeam(
	ctx context.Context,
	tx db.GlobalTx,
	sessionID uuid.UUID,
	userID public.UserID,
	targetTenantID public.TenantID,
	expectedGeneration int64,
) (public.TenantID, int64, error) {
	row, err := s.q.UpdateNativeSessionActiveTeam(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.UpdateNativeSessionActiveTeamParams{
		ActiveTenantID:            targetTenantID.UUID(),
		ID:                        sessionID,
		UserID:                    userID.UUID(),
		ExpectedContextGeneration: expectedGeneration,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return public.TenantID{}, 0, apperr.Wrap(err, apperr.KindConflict, public.CodeNativeContextGenerationMismatch, "native session context generation mismatch")
	}
	if err != nil {
		return public.TenantID{}, 0, storeError(err, "failed to update native session active team")
	}
	var updatedTenant public.TenantID
	if row.ActiveTenantID != nil {
		updatedTenant = public.TenantIDFromUUID(*row.ActiveTenantID)
	}
	return updatedTenant, row.ContextGeneration, nil
}

// UpdateNativeSessionLinkTenant updates link_tenant_id on a locked active native session row.
func (s *Store) UpdateNativeSessionLinkTenant(
	ctx context.Context,
	tx db.GlobalTx,
	sessionID uuid.UUID,
	userID public.UserID,
	linkTenantID public.TenantID,
) (domain.NativeSessionRecord, error) {
	var linkUUID *uuid.UUID
	if !linkTenantID.IsZero() {
		u := linkTenantID.UUID()
		linkUUID = &u
	}
	row, err := s.q.UpdateNativeSessionLinkTenant(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.UpdateNativeSessionLinkTenantParams{
		LinkTenantID: linkUUID,
		ID:           sessionID,
		UserID:       userID.UUID(),
	})
	if err != nil {
		return domain.NativeSessionRecord{}, sessionError(err, "failed to update native session link tenant")
	}
	return domain.NativeSessionRecord{
		ID:                row.ID,
		UserID:            public.UserIDFromUUID(row.UserID),
		ActiveTenantID:    optionalTenantFromUUID(row.ActiveTenantID),
		LinkTenantID:      optionalTenantFromUUID(row.LinkTenantID),
		ContextGeneration: row.ContextGeneration,
		ExpiresAt:         row.ExpiresAt,
		AbsoluteExpiresAt: row.AbsoluteExpiresAt,
		RevokedAt:         row.RevokedAt,
	}, nil
}

// RevokeSingleSessionDetailed atomically revokes one owned session (incrementing context_generation
// if and only if session_source = 'native') and returns its metadata for revocation hooks and cache eviction.
func (s *Store) RevokeSingleSessionDetailed(ctx context.Context, tx db.GlobalTx, userID public.UserID, id uuid.UUID, at time.Time) (RevokedSessionInfo, bool, error) {
	row, err := s.q.RevokeSingleSessionDetailed(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.RevokeSingleSessionDetailedParams{
		At:     at.UTC(),
		ID:     id,
		UserID: userID.UUID(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return RevokedSessionInfo{}, false, nil
	}
	if err != nil {
		return RevokedSessionInfo{}, false, storeError(err, "failed to revoke session")
	}
	return RevokedSessionInfo{
		ID:            row.ID,
		UserID:        public.UserIDFromUUID(row.UserID),
		SessionSource: row.SessionSource,
		LinkTenantID:  optionalTenantFromUUID(row.LinkTenantID),
		TokenSHA256:   row.TokenSha256,
	}, true, nil
}

// RevokeOtherSessionsDetailed revokes all active sessions owned by userID except keepID under role_app_tenant,
// incrementing context_generation for native sessions and returning metadata for hook dispatch.
func (s *Store) RevokeOtherSessionsDetailed(ctx context.Context, tx db.GlobalTx, userID public.UserID, keepID uuid.UUID, at time.Time) ([]RevokedSessionInfo, error) {
	rows, err := s.q.RevokeOtherSessionsDetailed(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.RevokeOtherSessionsDetailedParams{
		At:     at.UTC(),
		UserID: userID.UUID(),
		KeepID: keepID,
	})
	if err != nil {
		return nil, storeError(err, "failed to revoke sessions")
	}
	out := make([]RevokedSessionInfo, 0, len(rows))
	for _, row := range rows {
		out = append(out, RevokedSessionInfo{
			ID:            row.ID,
			UserID:        public.UserIDFromUUID(row.UserID),
			SessionSource: row.SessionSource,
			LinkTenantID:  optionalTenantFromUUID(row.LinkTenantID),
			TokenSHA256:   row.TokenSha256,
		})
	}
	return out, nil
}

// RevokeAllUserSessionsAdmin revokes all active sessions for userID updating only revoked_at
// so it succeeds under both role_admin_rw and role_app_tenant.
func (s *Store) RevokeAllUserSessionsAdmin(ctx context.Context, tx db.GlobalTx, userID public.UserID, at time.Time) ([]RevokedSessionInfo, error) {
	rows, err := s.q.RevokeAllUserSessionsAdmin(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.RevokeAllUserSessionsAdminParams{
		At:     at.UTC(),
		UserID: userID.UUID(),
	})
	if err != nil {
		return nil, storeError(err, "failed to revoke customer sessions")
	}
	out := make([]RevokedSessionInfo, 0, len(rows))
	for _, row := range rows {
		out = append(out, RevokedSessionInfo{
			ID:            row.ID,
			UserID:        public.UserIDFromUUID(row.UserID),
			SessionSource: row.SessionSource,
			LinkTenantID:  optionalTenantFromUUID(row.LinkTenantID),
			TokenSHA256:   row.TokenSha256,
		})
	}
	return out, nil
}

// RevokeAllNativeSessionsForUser revokes all active session_source='native' sessions for userID,
// incrementing context_generation and returning metadata for hook dispatch.
func (s *Store) RevokeAllNativeSessionsForUser(ctx context.Context, tx db.GlobalTx, userID public.UserID, at time.Time) ([]RevokedSessionInfo, error) {
	rows, err := s.q.RevokeAllNativeSessionsForUser(ctx, raw.UnwrapGlobalTx(tx), sqlcgen.RevokeAllNativeSessionsForUserParams{
		At:     at.UTC(),
		UserID: userID.UUID(),
	})
	if err != nil {
		return nil, storeError(err, "failed to revoke native sessions")
	}
	out := make([]RevokedSessionInfo, 0, len(rows))
	for _, row := range rows {
		out = append(out, RevokedSessionInfo{
			ID:            row.ID,
			UserID:        public.UserIDFromUUID(row.UserID),
			SessionSource: domain.SessionSourceNative,
			LinkTenantID:  optionalTenantFromUUID(row.LinkTenantID),
			TokenSHA256:   row.TokenSha256,
		})
	}
	return out, nil
}

// InsertNativeTicket persists a short-lived audience-bound native ticket under actor-scoped RLS.
func (s *Store) InsertNativeTicket(ctx context.Context, tx db.GlobalTx, rec domain.NativeTicketRecord) error {
	return db.WithActorScope(ctx, tx, rec.UserID.UUID(), func(actorCtx context.Context) error {
		return storeError(s.q.InsertNativeTicket(actorCtx, raw.UnwrapGlobalTx(tx), sqlcgen.InsertNativeTicketParams{
			ID:                    rec.ID,
			TokenSha256:           rec.TokenSHA256,
			SessionID:             rec.SessionID,
			UserID:                rec.UserID.UUID(),
			TenantID:              optionalTenantUUID(rec.TenantID),
			Audience:              string(rec.Audience),
			ContextGeneration:     rec.ContextGeneration,
			WorkspaceCredentialID: rec.WorkspaceCredentialID,
			ExpiresAt:             rec.ExpiresAt.UTC(),
			CreatedAt:             rec.CreatedAt.UTC(),
		}), "failed to insert native session ticket")
	})
}

// DeleteNativeTicketsBySession deletes all native tickets belonging to sessionID under actor-scoped RLS.
func (s *Store) DeleteNativeTicketsBySession(ctx context.Context, tx db.GlobalTx, userID public.UserID, sessionID uuid.UUID) (int64, error) {
	var deleted int64
	err := db.WithActorScope(ctx, tx, userID.UUID(), func(actorCtx context.Context) error {
		var delErr error
		deleted, delErr = s.q.DeleteNativeTicketsBySession(actorCtx, raw.UnwrapGlobalTx(tx), sessionID)
		return storeError(delErr, "failed to delete native session tickets")
	})
	return deleted, err
}

// DeleteUserFacingNativeTicketsBySession deletes API and CONNECTOR tickets for sessionID under actor-scoped RLS.
func (s *Store) DeleteUserFacingNativeTicketsBySession(ctx context.Context, tx db.GlobalTx, userID public.UserID, sessionID uuid.UUID) (int64, error) {
	var deleted int64
	err := db.WithActorScope(ctx, tx, userID.UUID(), func(actorCtx context.Context) error {
		var delErr error
		deleted, delErr = s.q.DeleteUserFacingNativeTicketsBySession(actorCtx, raw.UnwrapGlobalTx(tx), sessionID)
		return storeError(delErr, "failed to delete user-facing native session tickets")
	})
	return deleted, err
}

// DeleteNativeTicketsByUser deletes all native tickets owned by userID (works under both role_app_tenant via actor scope and role_admin_rw via global_tx).
func (s *Store) DeleteNativeTicketsByUser(ctx context.Context, tx db.GlobalTx, userID public.UserID) (int64, error) {
	var deleted int64
	err := db.WithActorScope(ctx, tx, userID.UUID(), func(actorCtx context.Context) error {
		var delErr error
		deleted, delErr = s.q.DeleteNativeTicketsByUser(actorCtx, raw.UnwrapGlobalTx(tx), userID.UUID())
		return storeError(delErr, "failed to delete user native session tickets")
	})
	return deleted, err
}

// ResolveNativeTicketByHash sets app.native_ticket_sha256, resolves the candidate ticket joined with
// its parent native session and user, and clears the private GUC in a single pipelined DB round trip.
// Requires an active transactional GlobalReader.
func (s *Store) ResolveNativeTicketByHash(ctx context.Context, r db.GlobalReader, digest []byte) (ResolvedNativeTicket, error) {
	conn := raw.UnwrapActiveGlobalTx(r)
	return s.resolveNativeTicketByHashBatched(ctx, r, conn, digest)
}

func (s *Store) resolveNativeTicketByHashBatched(
	ctx context.Context,
	r db.GlobalReader,
	conn raw.BatchDBTX,
	digest []byte,
) (ResolvedNativeTicket, error) {
	var rec apiKeyHashBatchDBTX
	rec.bs = conn
	if err := s.q.SetNativeTicketSHA256(ctx, &rec, digest); err != nil {
		return ResolvedNativeTicket{}, storeError(err, "failed to set native ticket scope")
	}
	row, queryErr := s.q.ResolveNativeTicketByHash(ctx, &rec, digest)
	if rec.setupErr != nil {
		return ResolvedNativeTicket{}, storeError(rec.setupErr, "failed to set native ticket scope")
	}
	var out ResolvedNativeTicket
	fnErr := sessionError(queryErr, "failed to resolve native ticket")
	if queryErr == nil && row.ConfirmationExpired {
		fnErr = &ExpiredConfirmationError{UserID: public.UserIDFromUUID(row.UserID), SessionID: public.SessionIDFromUUID(row.SessionID)}
	} else if queryErr == nil {
		out = toResolvedNativeTicket(row)
	}
	if rec.cleared {
		return out, fnErr
	}
	outErr := db.ResetScopedGUC(ctx, r, gucNativeTicketDigest, fnErr)
	return out, wrapScopedGUCError(outErr, fnErr, "failed to clear native ticket scope")
}

func toNativeAuthorization(row sqlcgen.IamNativeAuthorization) domain.NativeAuthorizationRecord {
	return domain.NativeAuthorizationRecord{
		ID:                      row.ID,
		DeviceCodeSHA256:        row.DeviceCodeSha256,
		UserCode:                row.UserCodeNormalized,
		ClientName:              row.ClientName,
		VerifierChallengeSHA256: row.VerifierChallengeSha256,
		Status:                  row.Status,
		ApprovedUserID:          row.ApprovedUserID,
		ApprovedTenantID:        optionalTenantFromUUID(row.ApprovedTenantID),
		PollIntervalSeconds:     row.PollIntervalSeconds,
		LastPolledAt:            row.LastPolledAt,
		ApprovedAt:              row.ApprovedAt,
		ConsumedAt:              row.ConsumedAt,
		ExpiresAt:               row.ExpiresAt,
		ClientIPMasked:          row.ClientIpMasked,
		UserAgentSummary:        row.UserAgentSummary,
		CreatedAt:               row.CreatedAt,
		UpdatedAt:               row.UpdatedAt,
	}
}

func toResolvedNativeTicket(row sqlcgen.ResolveNativeTicketByHashRow) ResolvedNativeTicket {
	return ResolvedNativeTicket{
		ID:                       row.ID,
		SessionID:                row.SessionID,
		UserID:                   public.UserIDFromUUID(row.UserID),
		TenantID:                 optionalTenantFromUUID(row.TenantID),
		Audience:                 public.NativeTicketAudience(row.Audience),
		ContextGeneration:        row.ContextGeneration,
		WorkspaceCredentialID:    row.WorkspaceCredentialID,
		ExpiresAt:                row.ExpiresAt,
		SessionSource:            row.SessionSource,
		SessionActiveTenantID:    optionalTenantFromUUID(row.ActiveTenantID),
		SessionLinkTenantID:      optionalTenantFromUUID(row.LinkTenantID),
		SessionContextGeneration: row.SessionContextGeneration,
		SessionExpiresAt:         row.SessionExpiresAt,
		SessionAbsoluteExpiresAt: row.SessionAbsoluteExpiresAt,
		SessionRevokedAt:         row.SessionRevokedAt,
		UserStatus:               public.UserStatus(row.UserStatus),
	}
}

func optionalTenantFromUUID(id *uuid.UUID) *public.TenantID {
	if id == nil || *id == uuid.Nil() {
		return nil
	}
	return new(public.TenantIDFromUUID(*id))
}
