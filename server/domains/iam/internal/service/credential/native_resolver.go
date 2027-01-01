package credential

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func (s *Service) resolveNativeRootGrant(ctx context.Context, in public.CredentialRequest) (authctx.AuthContext, bool, error) {
	if err := s.validateNativeRootGrantRequest(in); err != nil {
		return authctx.AuthContext{}, false, err
	}
	digest := crypto.SHA256Sum(in.Token)
	cacheKey := shared.NativeRootGrantCacheKey(digest[:])
	if s.negCache != nil && s.negCache.IsMissing(ctx, cacheKey) {
		return authctx.AuthContext{}, true, invalidCredential()
	}

	var rec domain.NativeSessionRecord
	err := s.readGlobal(ctx, func(txCtx context.Context, r db.GlobalReader) error {
		var readErr error
		rec, readErr = s.store.ResolveNativeRootGrant(txCtx, r, digest[:])
		return readErr
	})
	if err != nil {
		if s.cleanupExpiredConfirmation(ctx, err) {
			return authctx.AuthContext{}, false, invalidCredential()
		}
		s.markMissingIfNotFound(ctx, cacheKey, err)
		return authctx.AuthContext{}, false, normalizeCredentialResolveError(err)
	}
	if !s.validateNativeRootGrantRecord(ctx, cacheKey, rec) {
		return authctx.AuthContext{}, false, invalidCredential()
	}
	sessionWireID := public.FormatSessionID(rec.ID)
	return authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialMachine,
		CredentialID:   sessionWireID,
		SessionID:      sessionWireID,
		ActorID:        rec.UserID.UUID(),
		Permissions:    []authctx.Permission{public.PermNativeSessionManage},
	}, false, nil
}

func (s *Service) validateNativeRootGrantRequest(in public.CredentialRequest) error {
	if in.Kind != authctx.CredentialMachine {
		return invalidCredential()
	}
	env := public.NativeRootGrantEnvironment(in.Token)
	if env == "" {
		return invalidCredential()
	}
	if allowedEnv := s.policy.ActiveCredentialEnvironment(); allowedEnv != "" && env != allowedEnv {
		return invalidCredential()
	}
	if s.store == nil || (s.globalRead == nil && (s.sessions == nil || !s.sessions.HasGlobalTx())) {
		return shared.NotConfigured("credential database ports")
	}
	return nil
}

func (s *Service) validateNativeRootGrantRecord(ctx context.Context, cacheKey string, rec domain.NativeSessionRecord) bool {
	now := s.clock.Now()
	if rec.RevokedAt != nil || !rec.ExpiresAt.After(now) || !rec.AbsoluteExpiresAt.After(now) {
		s.markNegativeMissing(ctx, cacheKey)
		return false
	}
	// User suspension is reversible; never negative-cache so unsuspension takes effect immediately.
	return rec.UserStatus == public.UserActive
}

func (s *Service) resolveNativeUserTicket(ctx context.Context, in public.CredentialRequest) (authctx.AuthContext, bool, error) {
	if err := s.validateNativeUserTicketRequest(in); err != nil {
		return authctx.AuthContext{}, false, err
	}
	digest := crypto.SHA256Sum(in.Token)
	cacheKey := shared.NativeTicketCacheKey(in.NativeTicketAudience, digest[:])
	if s.negCache != nil && s.negCache.IsMissing(ctx, cacheKey) {
		return authctx.AuthContext{}, true, invalidCredential()
	}

	row, err := s.lookupNativeTicket(ctx, digest[:])
	if err != nil {
		s.markMissingIfNotFound(ctx, cacheKey, err)
		return authctx.AuthContext{}, false, normalizeCredentialResolveError(err)
	}
	if !s.validateNativeUserTicketRow(ctx, cacheKey, in.NativeTicketAudience, row) {
		return authctx.AuthContext{}, false, invalidCredential()
	}

	bindTenantID, tenantErr := resolveNativeTicketTenantBinding(in, row)
	if tenantErr != nil {
		return authctx.AuthContext{}, false, tenantErr
	}

	sessionWireID := public.FormatSessionID(row.SessionID)
	ac := authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		CredentialID:   sessionWireID,
		SessionID:      sessionWireID,
		ActorID:        row.UserID.UUID(),
		Permissions:    s.policy.AccountPerms(),
	}
	if bindTenantID != uuid.Nil() {
		if err := s.applyLiveTenantMembership(ctx, &ac, in, row.UserID, bindTenantID); err != nil {
			return authctx.AuthContext{}, false, normalizeCredentialResolveError(err)
		}
	}
	return ac, false, nil
}

func (s *Service) validateNativeUserTicketRequest(in public.CredentialRequest) error {
	if in.Kind != authctx.CredentialSession || !in.NativeTicketAudience.IsUserBusinessAudience() {
		return invalidCredential()
	}
	aud, env, ok := public.NativeTicketAudienceFromToken(in.Token)
	if !ok || aud != in.NativeTicketAudience {
		return invalidCredential()
	}
	if allowedEnv := s.policy.ActiveCredentialEnvironment(); allowedEnv != "" && env != allowedEnv {
		return invalidCredential()
	}
	if s.store == nil || s.tx == nil || s.sessions == nil || !s.sessions.HasGlobalTx() {
		return shared.NotConfigured("credential database ports")
	}
	return nil
}

func (s *Service) validateNativeUserTicketRow(ctx context.Context, cacheKey string, expected public.NativeTicketAudience, row store.ResolvedNativeTicket) bool {
	now := s.clock.Now()
	if isNativeTicketIrreversiblyDead(row, expected, now) ||
		row.ContextGeneration != row.SessionContextGeneration ||
		(row.Audience == public.NativeTicketAudienceConnector && row.TenantID == nil) {
		s.markNegativeMissing(ctx, cacheKey)
		return false
	}
	return row.UserStatus == public.UserActive
}

func isNativeTicketIrreversiblyDead(row store.ResolvedNativeTicket, expected public.NativeTicketAudience, now time.Time) bool {
	return row.Audience != expected ||
		row.SessionSource != domain.SessionSourceNative ||
		!row.ExpiresAt.After(now) ||
		row.SessionRevokedAt != nil ||
		!row.SessionExpiresAt.After(now) ||
		!row.SessionAbsoluteExpiresAt.After(now)
}

func resolveNativeTicketTenantBinding(in public.CredentialRequest, row store.ResolvedNativeTicket) (uuid.UUID, error) {
	if !in.TenantSupplied || in.TenantID == uuid.Nil() {
		return uuid.Nil(), nil
	}
	if row.TenantID == nil {
		if in.TenantHeaderExplicit {
			return uuid.Nil(), apperr.New(apperr.KindPermissionDenied, public.CodeTenantForbidden, "native ticket is not bound to the requested tenant")
		}
		return uuid.Nil(), nil
	}
	if row.TenantID.UUID() != in.TenantID {
		return uuid.Nil(), apperr.New(apperr.KindPermissionDenied, public.CodeTenantForbidden, "native ticket tenant does not match requested tenant")
	}
	return in.TenantID, nil
}

func (s *Service) applyLiveTenantMembership(
	ctx context.Context,
	ac *authctx.AuthContext,
	in public.CredentialRequest,
	userID public.UserID,
	tenantUUID uuid.UUID,
) error {
	tenantID := public.TenantIDFromUUID(tenantUUID)
	var (
		tenant public.Tenant
		role   public.Role
	)
	err := db.SingleTenantRead(ctx, s.tx, tenantUUID, func(txCtx context.Context, r db.Reader) error {
		var readErr error
		tenant, role, readErr = s.store.GetTenantWithMemberRole(txCtx, r, tenantID, userID)
		return readErr
	})
	if err != nil {
		if shared.HasCode(err, public.CodeTenantNotFound) {
			return nil
		}
		return err
	}
	in.TenantID = tenantUUID
	in.TenantSupplied = true
	s.applyTenantScopeToAuthContext(ac, in, store.ResolvedUserCredential{
		TenantStatus:    tenant.Status,
		TenantSuspended: tenant.IsSuspended(),
		TenantRole:      role,
	})
	return nil
}

func (s *Service) lookupNativeTicket(ctx context.Context, digest []byte) (store.ResolvedNativeTicket, error) {
	var row store.ResolvedNativeTicket
	err := s.sessions.WithinGlobalRead(ctx, func(txCtx context.Context, r db.GlobalReader) error {
		var readErr error
		row, readErr = s.store.ResolveNativeTicketByHash(txCtx, r, digest)
		return readErr
	})
	if s.cleanupExpiredConfirmation(ctx, err) {
		return store.ResolvedNativeTicket{}, invalidCredential()
	}
	return row, err
}

// Release the read connection before taking write locks. Failure to clean up
// cannot authorize a request; the periodic reaper retries the same parent.
func (s *Service) cleanupExpiredConfirmation(ctx context.Context, err error) bool {
	expired, ok := errors.AsType[*store.ExpiredConfirmationError](err)
	if ok && s.revokeUnconfirmed != nil {
		if cleanupErr := s.revokeUnconfirmed(ctx, expired.UserID, expired.SessionID); cleanupErr != nil && s.logger != nil {
			s.logger.WarnContext(ctx, "native confirmation cleanup failed")
		}
	}
	return ok
}

// MatchesNativeLinkTicket implements public.NativeLinkTicketResolver.
func (s *Service) MatchesNativeLinkTicket(rawToken string) bool {
	aud, env, ok := public.NativeTicketAudienceFromToken(rawToken)
	if !ok || aud != public.NativeTicketAudienceLink {
		return false
	}
	if s != nil && s.policy != nil {
		if allowedEnv := s.policy.ActiveCredentialEnvironment(); allowedEnv != "" && env != allowedEnv {
			return false
		}
	}
	return true
}

// ResolveNativeLinkTicket implements public.NativeLinkTicketResolver, strictly verifying that rawToken
// is a live LINK-audience ticket whose parent native session, bound link tenant, owning user, live tenant
// membership, and (when expectedCredentialID is non-nil) workspace_credential_id all match.
func (s *Service) ResolveNativeLinkTicket(ctx context.Context, rawToken string, expectedCredentialID uuid.UUID) (public.ResolvedNativeLinkTicket, error) {
	if !s.MatchesNativeLinkTicket(rawToken) {
		return public.ResolvedNativeLinkTicket{}, invalidCredential()
	}
	if s == nil || s.store == nil || s.tx == nil || s.sessions == nil || !s.sessions.HasGlobalTx() {
		return public.ResolvedNativeLinkTicket{}, shared.NotConfigured("credential database ports")
	}
	digest := crypto.SHA256Sum(rawToken)
	cacheKey := shared.NativeTicketCacheKey(public.NativeTicketAudienceLink, digest[:])
	if s.negCache != nil && s.negCache.IsMissing(ctx, cacheKey) {
		return public.ResolvedNativeLinkTicket{}, invalidCredential()
	}
	row, err := s.lookupNativeTicket(ctx, digest[:])
	if err != nil {
		s.markMissingIfNotFound(ctx, cacheKey, err)
		return public.ResolvedNativeLinkTicket{}, normalizeCredentialResolveError(err)
	}
	if !s.validateNativeLinkTicketRow(ctx, cacheKey, row, expectedCredentialID) {
		return public.ResolvedNativeLinkTicket{}, invalidCredential()
	}
	if err := s.verifyActiveLinkTenantMembership(ctx, *row.TenantID, row.UserID); err != nil {
		return public.ResolvedNativeLinkTicket{}, err
	}
	return public.ResolvedNativeLinkTicket{
		TicketID:              public.NativeTicketIDFromUUID(row.ID),
		SessionID:             public.SessionIDFromUUID(row.SessionID),
		UserID:                row.UserID,
		TenantID:              *row.TenantID,
		WorkspaceCredentialID: *row.WorkspaceCredentialID,
		ContextGeneration:     row.ContextGeneration,
		ExpiresAt:             row.ExpiresAt.UTC(),
	}, nil
}

func (s *Service) validateNativeLinkTicketRow(ctx context.Context, cacheKey string, row store.ResolvedNativeTicket, expectedCredentialID uuid.UUID) bool {
	now := s.clock.Now()
	if isNativeTicketIrreversiblyDead(row, public.NativeTicketAudienceLink, now) ||
		row.TenantID == nil ||
		row.WorkspaceCredentialID == nil ||
		*row.WorkspaceCredentialID == uuid.Nil() {
		s.markNegativeMissing(ctx, cacheKey)
		return false
	}
	if row.UserStatus != public.UserActive || row.SessionLinkTenantID == nil || *row.SessionLinkTenantID != *row.TenantID {
		return false
	}
	return expectedCredentialID == uuid.Nil() || *row.WorkspaceCredentialID == expectedCredentialID
}

func (s *Service) markNegativeMissing(ctx context.Context, cacheKey string) {
	if s.negCache != nil {
		s.negCache.MarkMissing(ctx, cacheKey, credentialNegativeTTL)
	}
}

func (s *Service) markMissingIfNotFound(ctx context.Context, cacheKey string, err error) {
	if shared.HasCode(err, public.CodeSessionNotFound) {
		s.markNegativeMissing(ctx, cacheKey)
	}
}

func (s *Service) verifyActiveLinkTenantMembership(ctx context.Context, tenantID public.TenantID, userID public.UserID) error {
	var (
		tenant public.Tenant
		role   public.Role
	)
	err := db.SingleTenantRead(ctx, s.tx, tenantID.UUID(), func(txCtx context.Context, r db.Reader) error {
		var readErr error
		tenant, role, readErr = s.store.GetTenantWithMemberRole(txCtx, r, tenantID, userID)
		return readErr
	})
	if err != nil {
		return normalizeCredentialResolveError(err)
	}
	if tenant.Status != public.TenantActive || tenant.IsSuspended() || !s.policy.ValidTenantRole(role) {
		return invalidCredential()
	}
	return nil
}
