package credential

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	credentialNegativeTTL = 15 * time.Second
	//nolint:gosec // G101: Redis key prefix, not a credential.
	credentialCacheKeyPrefix = "iam:credential:v1:"
	bearerPrefixLower        = "bearer "
)

// ResolveAccessInput configures an internal :19090 bearer verification check.
type ResolveAccessInput struct {
	BearerToken         string
	CredentialKind      string
	TenantID            public.TenantID
	TenantSupplied      bool
	RequiredPermissions []string
}

// ResolveAccessResult carries the verified principal and tenant authorization decision for an internal gateway.
type ResolveAccessResult struct {
	Valid           bool
	Allowed         bool
	Plane           authctx.Plane
	CredentialKind  authctx.CredentialKind
	CredentialID    string
	ActorID         string
	TenantID        string
	UserStatus      string
	TenantStatus    string
	Permissions     []string
	CacheTTLSeconds int32
}

func credentialCacheKey(kind authctx.CredentialKind, digest []byte) string {
	return credentialCacheKeyPrefix + string(kind) + ":" + hex.EncodeToString(digest)
}

// ResolveCredential authenticates credentials and resolves current tenant authorization in a single read path,
// using only a short-lived NegativeCache to shed repeated invalid-token traffic.
func (s *Service) ResolveCredential(ctx context.Context, in public.CredentialRequest) (authctx.AuthContext, error) {
	ac, _, err := s.resolveCredentialWithCache(ctx, in)
	return ac, err
}

func (s *Service) resolveCredentialWithCache(ctx context.Context, in public.CredentialRequest) (authctx.AuthContext, bool, error) {
	if err := s.validateCredentialRequestShape(in); err != nil {
		return authctx.AuthContext{}, false, err
	}
	if s.tx == nil || (s.globalTx == nil && s.globalRead == nil) || !s.hasCredentialPort(in.Kind) {
		return authctx.AuthContext{}, false, shared.NotConfigured("credential database ports")
	}
	digest := crypto.SHA256Sum(in.Token)
	cacheKey := credentialCacheKey(in.Kind, digest[:])
	if s.negCache != nil && s.negCache.IsMissing(ctx, cacheKey) {
		return authctx.AuthContext{}, true, invalidCredential()
	}
	var (
		ac           authctx.AuthContext
		cacheMissing bool
		err          error
	)
	if in.Kind == authctx.CredentialTenantAPIKey {
		ac, cacheMissing, err = s.resolveTenantKey(ctx, in, digest)
	} else {
		ac, cacheMissing, err = s.resolveUserCredential(ctx, in, digest)
	}
	if cacheMissing && s.negCache != nil {
		s.negCache.MarkMissing(ctx, cacheKey, credentialNegativeTTL)
	}
	if mapped := normalizeCredentialResolveError(err); mapped != nil {
		return authctx.AuthContext{}, false, mapped
	}
	return ac, false, nil
}

func (s *Service) validateCredentialRequestShape(in public.CredentialRequest) error {
	switch in.Kind {
	case authctx.CredentialSession:
		if !public.IsSessionTokenShape(in.Token) {
			return invalidCredential()
		}
	case authctx.CredentialPAT, authctx.CredentialTenantAPIKey:
		if public.MachineCredentialKind(in.Token) != in.Kind {
			return invalidCredential()
		}
		// Enforce environment isolation so test credentials can never impersonate live production keys.
		allowedEnv := s.policy.ActiveCredentialEnvironment()
		if env := domain.MachineCredentialEnvironment(in.Token); allowedEnv != "" && env != allowedEnv {
			return invalidCredential()
		}
	default:
		return invalidCredential()
	}
	return nil
}

func normalizeCredentialResolveError(err error) error {
	if err == nil {
		return nil
	}
	if shared.HasCode(err, public.CodeSessionNotFound) || shared.HasCode(err, public.CodeKeyNotFound) ||
		shared.HasCode(err, public.CodeUserNotFound) || shared.HasCode(err, public.CodeUserInactive) || shared.HasCode(err, public.CodeTenantNotFound) {
		return invalidCredential()
	}
	if !shared.HasCode(err, authctx.CodeInvalidToken) {
		return apperr.Wrap(err, apperr.KindDependency, public.CodeStoreFailed, "credential store unavailable").WithRetryable(true)
	}
	return err
}

// ResolveAccess verifies an inbound bearer credential and optional tenant scope / required permissions
// for trusted :9090 data-plane gateways without exposing raw secrets or permitting confused-deputy tenant leaks.
func (s *Service) ResolveAccess(ctx context.Context, in ResolveAccessInput) (ResolveAccessResult, error) {
	start := time.Now()
	token, kind, recognized, err := parseAccessTokenKind(in.BearerToken, in.CredentialKind)
	if err != nil {
		s.metrics.RecordAccessResolve(ctx, metrics.LabelUnknown, metrics.AccessOutcomeInvalidToken, metrics.AccessCacheSkipped, time.Since(start))
		return ResolveAccessResult{}, err
	}
	if !recognized {
		s.metrics.RecordAccessResolve(ctx, metrics.LabelUnknown, metrics.AccessOutcomeUnrecognized, metrics.AccessCacheSkipped, time.Since(start))
		return ResolveAccessResult{Valid: false, Allowed: false}, nil
	}

	ac, negativeHit, err := s.resolveCredentialWithCache(ctx, public.CredentialRequest{
		Token:          token,
		Kind:           kind,
		TenantID:       in.TenantID.UUID(),
		TenantSupplied: in.TenantSupplied,
	})
	cachePath := metrics.AccessCacheDBLookup
	if negativeHit {
		cachePath = metrics.AccessCacheNegativeHit
	}
	if err != nil {
		if shared.HasCode(err, authctx.CodeInvalidToken) {
			s.metrics.RecordAccessResolve(ctx, string(kind), metrics.AccessOutcomeInvalidToken, cachePath, time.Since(start))
			return ResolveAccessResult{Valid: false, Allowed: false}, nil
		}
		s.metrics.RecordAccessResolve(ctx, string(kind), metrics.AccessOutcomeError, cachePath, time.Since(start))
		return ResolveAccessResult{}, err
	}
	res := buildResolveAccessResult(ac, in)
	outcome := classifyResolveAccessOutcome(res, ac, in)
	s.metrics.RecordAccessResolve(ctx, string(kind), outcome, cachePath, time.Since(start))
	return res, nil
}

func classifyResolveAccessOutcome(res ResolveAccessResult, ac authctx.AuthContext, in ResolveAccessInput) string {
	if res.Allowed {
		return metrics.AccessOutcomeAllowed
	}
	if in.TenantSupplied {
		if ac.TenantID != in.TenantID.UUID() {
			return metrics.AccessOutcomeTenantMismatch
		}
		if ac.TenantSuspended || res.TenantStatus != string(public.TenantActive) {
			return metrics.AccessOutcomeTenantSuspended
		}
	}
	return metrics.AccessOutcomePermDenied
}

func parseAccessTokenKind(bearerToken, rawKind string) (string, authctx.CredentialKind, bool, error) {
	token := strings.TrimSpace(bearerToken)
	if len(token) > len(bearerPrefixLower) && strings.EqualFold(token[:len(bearerPrefixLower)], bearerPrefixLower) {
		token = strings.TrimSpace(token[len(bearerPrefixLower):])
	}
	if token == "" {
		return "", "", false, domain.FieldError("bearer_token", apperr.ViolationRequired, "bearer_token is required")
	}
	if trimmed := strings.TrimSpace(rawKind); trimmed != "" {
		switch strings.ToLower(trimmed) {
		case string(authctx.CredentialSession):
			return token, authctx.CredentialSession, true, nil
		case string(authctx.CredentialPAT):
			return token, authctx.CredentialPAT, true, nil
		case string(authctx.CredentialTenantAPIKey):
			return token, authctx.CredentialTenantAPIKey, true, nil
		default:
			return "", "", false, domain.FieldError("credential_kind", apperr.ViolationInvalidEnum, "unsupported credential_kind")
		}
	}
	if k := public.MachineCredentialKind(token); k != "" {
		return token, k, true, nil
	}
	if public.IsSessionTokenShape(token) {
		return token, authctx.CredentialSession, true, nil
	}
	return "", "", false, nil
}

func buildResolveAccessResult(ac authctx.AuthContext, in ResolveAccessInput) ResolveAccessResult {
	perms := make([]string, 0, len(ac.Permissions))
	for _, p := range ac.Permissions {
		perms = append(perms, string(p))
	}
	userStatus, actorID := resolveAccessActorMeta(ac)
	tenantID, tenantStatus := resolveAccessTenantMeta(ac)
	allowed := accessAllowed(ac, in, tenantStatus)

	var ttl int32
	if allowed {
		ttl = int32(credentialNegativeTTL / time.Second)
	}
	return ResolveAccessResult{
		Valid:           true,
		Allowed:         allowed,
		Plane:           ac.Plane,
		CredentialKind:  ac.CredentialKind,
		CredentialID:    ac.CredentialID,
		ActorID:         actorID,
		TenantID:        tenantID,
		UserStatus:      userStatus,
		TenantStatus:    tenantStatus,
		Permissions:     perms,
		CacheTTLSeconds: ttl,
	}
}

func resolveAccessActorMeta(ac authctx.AuthContext) (string, string) {
	if ac.ActorID == uuid.Nil() {
		return "", ""
	}
	if ac.CredentialKind == authctx.CredentialSession || ac.CredentialKind == authctx.CredentialPAT {
		return string(public.UserActive), public.FormatUserID(ac.ActorID)
	}
	return "", public.FormatTenantAPIKeyID(ac.ActorID)
}

func resolveAccessTenantMeta(ac authctx.AuthContext) (string, string) {
	if ac.TenantID == uuid.Nil() {
		return "", ""
	}
	tenantStatus := ac.TenantStatus
	if tenantStatus == "" {
		tenantStatus = string(public.TenantActive)
	}
	return public.TenantIDFromUUID(ac.TenantID).String(), tenantStatus
}

func accessAllowed(ac authctx.AuthContext, in ResolveAccessInput, tenantStatus string) bool {
	if in.TenantSupplied && (ac.TenantID != in.TenantID.UUID() || ac.TenantSuspended || tenantStatus != string(public.TenantActive)) {
		return false
	}
	for _, rawPerm := range in.RequiredPermissions {
		p := strings.TrimSpace(rawPerm)
		if p != "" && !slices.Contains(ac.Permissions, authctx.Permission(p)) {
			return false
		}
	}
	return true
}

func (s *Service) resolveTenantKey(ctx context.Context, in public.CredentialRequest, digest [sha256.Size]byte) (authctx.AuthContext, bool, error) {
	now := s.clock.Now()
	resolved, cacheMissing, err := s.lookupTenantAPIKey(ctx, in, digest)
	if err != nil {
		return authctx.AuthContext{}, cacheMissing, err
	}
	allowedEnv := s.policy.ActiveCredentialEnvironment()
	if (allowedEnv != "" && resolved.Key.Environment != allowedEnv) ||
		resolved.TenantStatus != public.TenantActive ||
		resolved.TenantSuspended ||
		!domain.CredentialLive(now, resolved.Key.ExpiresAt, resolved.Key.GraceEndsAt, resolved.Key.RevokedAt) {
		// Irreversibly revoked keys may be shed locally across replicas without risking stale denials on tenant unsuspend.
		return authctx.AuthContext{}, resolved.Key.RevokedAt != nil, invalidCredential()
	}
	keyWireID := public.FormatTenantAPIKeyID(resolved.Key.ID)
	ac := authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: in.Kind,
		CredentialID:   keyWireID,
		ActorID:        resolved.Key.ID,
		TenantID:       resolved.Key.TenantID.UUID(),
		Permissions:    domain.IntersectPermissions(s.policy.RolePermissions(public.RoleOwner), resolved.Key.Scopes),
	}
	if touchDue(resolved.Key.LastUsedAt, now) && s.lastUsed.allow(digest, now) {
		if touchErr := s.tx.WithinTenantTx(ctx, resolved.Key.TenantID.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
			_, touchInnerErr := s.store.TouchTenantAPIKey(txCtx, tx, resolved.Key.TenantID, resolved.Key.ID, now, now.Add(-credentialTouchWindow))
			return touchInnerErr
		}); touchErr != nil && s.logger != nil {
			s.logger.DebugContext(ctx, "credential_touch_tenant_api_key_failed",
				slog.String("credential_id", keyWireID),
				slog.String("tenant_id", resolved.Key.TenantID.String()),
				slog.String("error", touchErr.Error()),
			)
		}
	}
	return ac, false, nil
}

func (s *Service) lookupTenantAPIKey(ctx context.Context, in public.CredentialRequest, digest [sha256.Size]byte) (store.ResolvedTenantAPIKey, bool, error) {
	if in.TenantSupplied && in.TenantID != uuid.Nil() {
		var resolved store.ResolvedTenantAPIKey
		tenantID := public.TenantIDFromUUID(in.TenantID)
		err := db.SingleTenantRead(ctx, s.tx, in.TenantID, func(txCtx context.Context, tx db.Reader) error {
			var readErr error
			resolved, readErr = s.store.ResolveTenantAPIKey(txCtx, tx, tenantID, digest[:])
			return readErr
		})
		if err != nil {
			// Do not negative-cache globally when a mismatched tenant header misses a scoped key.
			return store.ResolvedTenantAPIKey{}, false, err
		}
		return resolved, false, nil
	}
	var key public.TenantAPIKey
	if err := s.sessions.WithinGlobalRead(ctx, func(txCtx context.Context, r db.GlobalReader) error {
		var getErr error
		key, getErr = s.store.GetTenantAPIKeyByHash(txCtx, r, digest[:])
		return getErr
	}); err != nil {
		return store.ResolvedTenantAPIKey{}, shared.HasCode(err, public.CodeKeyNotFound), err
	}
	var tenant public.Tenant
	if err := db.SingleTenantRead(ctx, s.tx, key.TenantID.UUID(), func(txCtx context.Context, tx db.Reader) error {
		var readErr error
		tenant, readErr = s.store.GetTenantByID(txCtx, tx, key.TenantID)
		return readErr
	}); err != nil {
		return store.ResolvedTenantAPIKey{}, false, err
	}
	return store.ResolvedTenantAPIKey{Key: key, TenantStatus: tenant.Status, TenantSuspended: tenant.IsSuspended()}, false, nil
}

func (s *Service) resolveUserCredential(ctx context.Context, in public.CredentialRequest, digest [sha256.Size]byte) (authctx.AuthContext, bool, error) {
	now := s.clock.Now()
	tenantSupplied := in.TenantSupplied && in.TenantID != uuid.Nil()
	row, err := s.lookupUserCredential(ctx, in, digest, tenantSupplied)
	if err != nil {
		missing := shared.HasCode(err, public.CodeSessionNotFound) || shared.HasCode(err, public.CodeKeyNotFound)
		return authctx.AuthContext{}, missing, err
	}
	if row.UserStatus != public.UserActive || !domain.CredentialLive(now, &row.ExpiresAt, row.GraceEndsAt, row.RevokedAt) {
		return authctx.AuthContext{}, row.RevokedAt != nil, invalidCredential()
	}

	credID := public.FormatPersonalAccessTokenID(row.ID)
	if in.Kind == authctx.CredentialSession {
		credID = public.FormatSessionID(row.ID)
	}
	ac := authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: in.Kind,
		CredentialID:   credID,
		ActorID:        row.UserID.UUID(),
	}
	if in.Kind == authctx.CredentialSession {
		ac.SessionID = ac.CredentialID
		// Populate account-level permissions (iam:self:read + SPI ExtraAccountPermissions).
		ac.Permissions = s.policy.AccountPerms()
	} else {
		ac.Plane = authctx.PlaneMachine
		accountPerms := s.policy.AccountPerms()
		if row.ScopedTenantID != nil {
			// Tenant-scoped PATs are confined to one tenant and must never acquire cross-tenant
			// or account-wide AccountPerms beyond read-only self-inspection.
			accountPerms = []authctx.Permission{authctx.SelfRead}
		}
		ac.Permissions = domain.IntersectPermissions(accountPerms, row.Scopes)
	}
	if tenantSupplied {
		s.applyTenantScopeToAuthContext(&ac, in, row)
	}
	if touchDue(row.LastUsedAt, now) && s.lastUsed.allow(digest, now) {
		s.touchUserCredential(ctx, in.Kind, row.UserID, row.ID, now)
	}
	return ac, false, nil
}

func (s *Service) lookupUserCredential(ctx context.Context, in public.CredentialRequest, digest [sha256.Size]byte, tenantSupplied bool) (store.ResolvedUserCredential, error) {
	var row store.ResolvedUserCredential
	if tenantSupplied {
		tenantID := public.TenantIDFromUUID(in.TenantID)
		err := db.SingleTenantRead(ctx, s.tx, in.TenantID, func(txCtx context.Context, tx db.Reader) error {
			var readErr error
			if in.Kind == authctx.CredentialSession {
				row, readErr = s.store.ResolveSessionWithTenant(txCtx, tx, tenantID, digest[:])
			} else {
				row, readErr = s.store.ResolvePATWithTenant(txCtx, tx, tenantID, digest[:])
			}
			return readErr
		})
		return row, err
	}
	err := s.readGlobal(ctx, func(txCtx context.Context, r db.GlobalReader) error {
		var readErr error
		if in.Kind == authctx.CredentialSession {
			row, readErr = s.store.ResolveSession(txCtx, r, digest[:])
		} else {
			row, readErr = s.store.ResolvePAT(txCtx, r, digest[:])
		}
		return readErr
	})
	return row, err
}

func (s *Service) readGlobal(ctx context.Context, fn func(context.Context, db.GlobalReader) error) error {
	if s.globalRead != nil {
		return fn(ctx, s.globalRead)
	}
	return s.sessions.WithinGlobalRead(ctx, fn)
}

func (s *Service) applyTenantScopeToAuthContext(ac *authctx.AuthContext, in public.CredentialRequest, row store.ResolvedUserCredential) {
	if !s.canBindTenantScope(in, row) {
		return
	}
	ac.TenantID = in.TenantID
	ac.TenantStatus = string(row.TenantStatus)
	ac.TenantSuspended = row.TenantSuspended
	perms := s.resolveTenantPermissions(in, row)
	for _, p := range perms {
		if !slices.Contains(ac.Permissions, p) {
			ac.Permissions = append(ac.Permissions, p)
		}
	}
}

func (s *Service) canBindTenantScope(in public.CredentialRequest, row store.ResolvedUserCredential) bool {
	if row.ScopedTenantID != nil && in.TenantID != row.ScopedTenantID.UUID() {
		return false
	}
	restore := in.RestoreTenant && in.Kind == authctx.CredentialSession && !row.TenantSuspended
	suspendedLifeline := row.TenantStatus == public.TenantActive && row.TenantSuspended && in.Kind == authctx.CredentialSession
	tenantVisible := (row.TenantStatus == public.TenantActive && !row.TenantSuspended) || suspendedLifeline || (restore && row.TenantStatus == public.TenantPendingDeletion)
	return tenantVisible && s.policy.ValidTenantRole(row.TenantRole) && (!restore || s.policy.IsOwnerRole(row.TenantRole))
}

func (s *Service) resolveTenantPermissions(in public.CredentialRequest, row store.ResolvedUserCredential) []authctx.Permission {
	perms := s.policy.RolePermissions(row.TenantRole)
	switch {
	case in.RestoreTenant && in.Kind == authctx.CredentialSession && row.TenantStatus == public.TenantPendingDeletion && !row.TenantSuspended:
		perms = []authctx.Permission{public.PermTenantDelete}
	case row.TenantSuspended && in.Kind == authctx.CredentialSession:
		perms = s.policy.FilterSuspendedLifeline(perms)
	}
	if in.Kind == authctx.CredentialPAT {
		return domain.IntersectPermissions(perms, row.Scopes)
	}
	return perms
}

func (s *Service) currentTenantRole(ctx context.Context, userID public.UserID, tenantID public.TenantID) (public.Role, error) {
	if s.tx == nil || s.store == nil {
		return "", shared.NotConfigured("tenant membership reader")
	}
	var role public.Role
	err := s.tx.WithinTenantRead(ctx, tenantID.UUID(), func(txCtx context.Context, tx db.Reader) error {
		tenant, err := s.store.GetTenantByID(txCtx, tx, tenantID)
		if shared.HasCode(err, public.CodeTenantNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if tenant.Status != public.TenantActive || tenant.IsSuspended() {
			return nil
		}
		member, err := s.store.GetTenantMember(txCtx, tx, tenantID, userID)
		if shared.HasCode(err, public.CodeMemberNotFound) {
			return nil
		}
		role = member.Role
		return err
	})
	return role, err
}

func (s *Service) touchUserCredential(ctx context.Context, kind authctx.CredentialKind, userID public.UserID, id uuid.UUID, now time.Time) {
	cutoff := now.Add(-credentialTouchWindow)
	touch := func(execCtx context.Context, exec db.GlobalExec) error {
		if kind == authctx.CredentialSession {
			_, err := s.store.TouchSession(execCtx, exec, userID, id, now, cutoff)
			return err
		}
		_, err := s.store.TouchPAT(execCtx, exec, userID, id, now, cutoff)
		return err
	}
	var err error
	if s.globalExec != nil {
		err = touch(ctx, s.globalExec)
	} else {
		err = s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
			return touch(txCtx, tx)
		})
	}
	if err != nil && s.logger != nil {
		credID := public.FormatPersonalAccessTokenID(id)
		if kind == authctx.CredentialSession {
			credID = public.FormatSessionID(id)
		}
		s.logger.DebugContext(ctx, "credential_touch_user_failed",
			slog.String("credential_kind", string(kind)),
			slog.String("credential_id", credID),
			slog.String("error", err.Error()),
		)
	}
}

func touchDue(lastUsed *time.Time, now time.Time) bool {
	return lastUsed == nil || !lastUsed.After(now.Add(-credentialTouchWindow))
}

func (s *Service) hasCredentialPort(kind authctx.CredentialKind) bool {
	if s.store == nil {
		return false
	}
	switch kind {
	case authctx.CredentialSession, authctx.CredentialPAT, authctx.CredentialTenantAPIKey:
		return true
	default:
		return false
	}
}

func invalidCredential() error {
	return apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid or expired credential")
}
