package credential

import (
	"context"
	"crypto/sha256"
	"slices"
	"strings"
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
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const (
	credKindTenantKey            = "tk"
	credKindPAT                  = "pat"
	structuredTokenAppPrefix     = "mc_"
	credStatusActive             = "ACTIVE"
	credStatusRevoked            = "REVOKED"
	credStatusExpired            = "EXPIRED"
	procListTenantAPIKeys        = "/memoh.iam.v1.CredentialService/ListTenantAPIKeys"        //nolint:gosec // G101: ConnectRPC procedure path constant, not a credential.
	procListPersonalAccessTokens = "/memoh.iam.v1.CredentialService/ListPersonalAccessTokens" //nolint:gosec // G101: ConnectRPC procedure path constant, not a credential.
)

// GetGrantableScopes returns the deterministically sorted set of permissions the caller
// is authorized to grant to a new credential of the requested kind.
func (s *Service) GetGrantableScopes(ctx context.Context, in public.GetGrantableScopesInput) ([]string, error) {
	switch in.Kind {
	case public.CredentialKindTenantAPIKey:
		return s.tenantKeyGrantableScopes(ctx, public.TenantActor{TenantID: in.TenantID, ActorID: in.UserID})
	case public.CredentialKindPersonalAccessToken:
		return s.patGrantableScopes(ctx, in.UserID, in.ScopedTenantID)
	default:
		if strings.TrimSpace(string(in.Kind)) == "" {
			return nil, domain.FieldError("kind", apperr.ViolationRequired, "kind is required")
		}
		return nil, domain.FieldError("kind", apperr.ViolationInvalidEnum, "unsupported credential kind")
	}
}

// CreateTenantAPIKey issues a tenant-owned key with no permissions beyond the issuing member's,
// authoritatively stamped with the deployment's active credential environment.
func (s *Service) CreateTenantAPIKey(ctx context.Context, in public.CreateTenantAPIKeyInput) (public.IssuedTenantAPIKey, error) {
	if s.store == nil {
		return public.IssuedTenantAPIKey{}, shared.NotConfigured("tenant API key store")
	}
	now := s.clock.Now()
	if _, err := domain.ValidateCredentialMetadata(in.CreateCredentialInput, now); err != nil {
		return public.IssuedTenantAPIKey{}, err
	}
	env := s.policy.ActiveCredentialEnvironment()
	token, prefix, digest, err := mintCredential(credKindTenantKey, env)
	if err != nil {
		return public.IssuedTenantAPIKey{}, err
	}
	var key public.TenantAPIKey
	err = s.withLockedTenantForMutation(ctx, in.TenantActor, in.SessionID, func(txCtx context.Context, tx db.Tx, tenant public.Tenant) error {
		if tenant.Status != public.TenantActive || tenant.IsSuspended() {
			return domain.TenantForbidden()
		}
		grantable, grantErr := s.authorizedTenantKeyGrantable(txCtx, tx, in.TenantActor)
		if grantErr != nil {
			return grantErr
		}
		keyAgg, aggErr := domain.NewTenantAPIKey(uuid.NewV7(), in.TenantID, in.ActorID, prefix, env, in, grantable, now)
		if aggErr != nil {
			return aggErr
		}
		var createErr error
		key, createErr = s.store.CreateTenantAPIKey(txCtx, tx, keyAgg.Record, digest[:])
		if createErr != nil {
			return createErr
		}
		return s.security.RecordTenantAudit(txCtx, tx, in.TenantID, in.ActorID, shared.AuditTenantKeyCreate, shared.AuditTargetTenantAPIKey, public.FormatTenantAPIKeyID(key.ID), nil)
	})
	if err != nil {
		return public.IssuedTenantAPIKey{}, err
	}
	return public.IssuedTenantAPIKey{Key: key, Token: token}, nil
}

// ListTenantAPIKeys returns filtered, keyset-paginated key metadata in the selected tenant.
func (s *Service) ListTenantAPIKeys(ctx context.Context, in public.ListTenantAPIKeysInput) (public.ListTenantAPIKeysResult, error) {
	if s.store == nil {
		return public.ListTenantAPIKeysResult{}, shared.NotConfigured("tenant API key store")
	}
	pageSize, err := pagination.ValidatePageSize(in.PageSize, defaultCredListPageSize, maxCredListPageSize)
	if err != nil {
		return public.ListTenantAPIKeysResult{}, err
	}
	baseFilter, digest, err := s.buildTenantAPIKeyListFilter(in, pageSize)
	if err != nil {
		return public.ListTenantAPIKeysResult{}, err
	}

	var page pagination.PageResult[public.TenantAPIKey]
	err = s.withTenantReadPermission(ctx, in.TenantActor, public.PermTenantRead, func(txCtx context.Context, tx db.Reader, _ public.Tenant) error {
		plan, planErr := pagination.PrepareList(s.cursorSealer, pagination.ListRequest{
			Procedure:       procListTenantAPIKeys,
			PrincipalScope:  pagination.PrincipalTenant(in.TenantID.UUID()),
			SortField:       "created_at",
			SortDirection:   pagination.SortDesc,
			FilterDigest:    digest,
			PageSize:        pageSize,
			DefaultPageSize: defaultCredListPageSize,
			MaxPageSize:     maxCredListPageSize,
			PageToken:       in.PageToken,
		})
		if planErr != nil {
			return planErr
		}
		var fetchErr error
		page, fetchErr = pagination.FetchPage(txCtx, s.cursorSealer, plan,
			func(qCtx context.Context, cur *pagination.Cursor) ([]public.TenantAPIKey, error) {
				f := baseFilter
				f.CursorTs, f.CursorID, f.Backward = cur.TimeParam(), cur.UUIDParam(), cur.IsBackward()
				return s.store.ListTenantAPIKeys(qCtx, tx, f)
			},
			func(k public.TenantAPIKey) pagination.Cursor { return pagination.TimeUUIDCursor(k.CreatedAt, k.ID) },
		)
		return fetchErr
	})
	if err != nil {
		return public.ListTenantAPIKeysResult{}, err
	}
	return public.ListTenantAPIKeysResult{
		Items:         page.Items,
		NextPageToken: page.NextPageToken,
		PrevPageToken: page.PrevPageToken,
	}, nil
}

// RotateTenantAPIKey issues the single successor and optionally leaves a bounded predecessor overlap.
func (s *Service) RotateTenantAPIKey(ctx context.Context, actor public.TenantActor, in public.RotateCredentialInput) (public.IssuedTenantAPIKey, error) {
	if s.store == nil {
		return public.IssuedTenantAPIKey{}, shared.NotConfigured("tenant API key store")
	}
	if in.ID == uuid.Nil() {
		return public.IssuedTenantAPIKey{}, domain.FieldError("key_id", apperr.ViolationRequired, "key_id is required")
	}
	now := s.clock.Now()
	graceEnd, err := domain.ComputeRotationGrace(in.Grace, s.settings.PATRotationGraceOrDefault(), s.settings.PATMaxRotationGraceOrDefault(), now)
	if err != nil {
		return public.IssuedTenantAPIKey{}, err
	}
	var key public.TenantAPIKey
	var oldDigest []byte
	var token string
	err = s.withLockedTenantForMutation(ctx, actor, in.SessionID, func(txCtx context.Context, tx db.Tx, tenant public.Tenant) error {
		if tenant.Status != public.TenantActive || tenant.IsSuspended() {
			return domain.TenantForbidden()
		}
		grantable, grantErr := s.authorizedTenantKeyGrantable(txCtx, tx, actor)
		if grantErr != nil {
			return grantErr
		}
		old, getErr := s.store.GetTenantAPIKeyForUpdate(txCtx, tx, actor.TenantID, in.ID)
		if getErr != nil {
			return getErr
		}
		if envErr := domain.ValidateAllowedEnvironment(old.Environment, s.policy.ActiveCredentialEnvironment()); envErr != nil {
			return envErr
		}
		if _, scopeErr := domain.ValidateScopes(old.Scopes, grantable); scopeErr != nil {
			return scopeErr
		}
		raw, prefix, digest, mintErr := mintCredential(credKindTenantKey, old.Environment)
		if mintErr != nil {
			return mintErr
		}
		oldAgg := domain.RehydrateTenantAPIKey(old)
		succ, rotErr := oldAgg.Rotate(uuid.NewV7(), prefix, graceEnd, now)
		if rotErr != nil {
			return rotErr
		}
		key, oldDigest, rotErr = s.store.RotateTenantAPIKey(txCtx, tx, actor.TenantID, in.ID, actor.ActorID, store.CredentialRotation{
			NewID: succ.Record.ID, Prefix: prefix, TokenSHA256: digest[:], At: now, GraceEndsAt: graceEnd,
		})
		if rotErr != nil {
			return rotErr
		}
		token = raw
		return s.security.RecordTenantAudit(txCtx, tx, actor.TenantID, actor.ActorID, shared.AuditTenantKeyRotate, shared.AuditTargetTenantAPIKey, public.FormatTenantAPIKeyID(key.ID), nil)
	})
	if err != nil {
		return public.IssuedTenantAPIKey{}, err
	}
	s.lastUsed.forget(oldDigest)
	return public.IssuedTenantAPIKey{Key: key, Token: token}, nil
}

// RevokeTenantAPIKey immediately disables a selected tenant's key.
func (s *Service) RevokeTenantAPIKey(ctx context.Context, actor public.TenantActor, id uuid.UUID) error {
	if s.store == nil {
		return shared.NotConfigured("tenant API key store")
	}
	if id == uuid.Nil() {
		return domain.FieldError("key_id", apperr.ViolationRequired, "key_id is required")
	}
	var digest []byte
	err := s.withLockedTenantForMutation(ctx, actor, uuid.Nil(), func(txCtx context.Context, tx db.Tx, _ public.Tenant) error {
		if err := s.requireMemberPermission(txCtx, tx, actor, public.PermTenantKeyManage); err != nil {
			return err
		}
		var err error
		digest, err = s.store.RevokeTenantAPIKey(txCtx, tx, actor.TenantID, id, s.clock.Now())
		if err != nil {
			return err
		}
		return s.security.RecordTenantAudit(txCtx, tx, actor.TenantID, actor.ActorID, shared.AuditTenantKeyRevoke, shared.AuditTargetTenantAPIKey, public.FormatTenantAPIKeyID(id), nil)
	})
	if err == nil {
		s.lastUsed.forget(digest)
	}
	return err
}

func (s *Service) authorizedTenantKeyGrantable(ctx context.Context, r db.Reader, actor public.TenantActor) ([]authctx.Permission, error) {
	if err := s.policy.CheckMachinePermUpperBound(ctx, public.PermTenantKeyManage); err != nil {
		return nil, err
	}
	member, err := s.store.GetTenantMember(ctx, r, actor.TenantID, actor.ActorID)
	if shared.HasCode(err, public.CodeMemberNotFound) {
		return nil, domain.TenantForbidden()
	}
	if err != nil {
		return nil, err
	}
	rolePerms := s.policy.RolePermissions(member.Role)
	if !slices.Contains(rolePerms, public.PermTenantKeyManage) {
		return nil, domain.TenantForbidden()
	}
	if ac, ok := authctx.FromContext(ctx); ok && ac.CredentialKind == authctx.CredentialPAT {
		return domain.IntersectPermissions(rolePerms, permissionStrings(ac.Permissions)), nil
	}
	return rolePerms, nil
}

func (s *Service) tenantKeyGrantableScopes(ctx context.Context, actor public.TenantActor) ([]string, error) {
	if err := s.checkTenantActor(actor); err != nil {
		return nil, err
	}
	var grantable []authctx.Permission
	err := s.tx.WithinTenantRead(ctx, actor.TenantID.UUID(), func(txCtx context.Context, tx db.Reader) error {
		tenant, getErr := s.store.GetTenantByID(txCtx, tx, actor.TenantID)
		if getErr != nil {
			return getErr
		}
		if !domain.RehydrateTenant(tenant, nil).IsVisible() {
			if tenant.Status == public.TenantDeleted {
				return domain.TenantNotFound()
			}
			return domain.TenantForbidden()
		}
		var grantErr error
		grantable, grantErr = s.authorizedTenantKeyGrantable(txCtx, tx, actor)
		return grantErr
	})
	if err != nil {
		return nil, err
	}
	return sortedUniqueScopeStrings(grantable), nil
}

func (s *Service) patGrantableScopes(ctx context.Context, userID public.UserID, scopedTenantID *public.TenantID) ([]string, error) {
	if userID.IsZero() {
		return nil, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if err := s.sessions.WithinGlobalRead(ctx, func(txCtx context.Context, r db.GlobalReader) error {
		_, userErr := s.sessions.ActiveUser(txCtx, r, userID)
		return userErr
	}); err != nil {
		return nil, err
	}
	grantable, err := s.patGrantable(ctx, userID, scopedTenantID)
	if err != nil {
		return nil, err
	}
	return sortedUniqueScopeStrings(grantable), nil
}

func sortedUniqueScopeStrings(perms []authctx.Permission) []string {
	out := make([]string, 0, len(perms))
	for _, p := range perms {
		if scope := string(p); scope != "" && !slices.Contains(out, scope) {
			out = append(out, scope)
		}
	}
	slices.Sort(out)
	return out
}

// CreatePersonalAccessToken issues an expiring user-owned token stamped with the deployment's
// active credential environment. Scoped tokens require current membership.
func (s *Service) CreatePersonalAccessToken(ctx context.Context, in public.CreatePersonalAccessTokenInput) (public.IssuedPersonalAccessToken, error) {
	if s.store == nil {
		return public.IssuedPersonalAccessToken{}, shared.NotConfigured("personal access token store")
	}
	if in.UserID.IsZero() {
		return public.IssuedPersonalAccessToken{}, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if err := s.policy.CheckMachinePermUpperBound(ctx, public.PermPATManage); err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	now := s.clock.Now()
	if _, err := domain.ValidateCredentialMetadata(in.CreateCredentialInput, now); err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	grantable, err := s.patGrantable(ctx, in.UserID, in.ScopedTenantID)
	if err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	grantable, err = s.restrictPATGrantableForCaller(ctx, in.UserID, in.ScopedTenantID, grantable)
	if err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	env := s.policy.ActiveCredentialEnvironment()
	patAgg, err := domain.NewPersonalAccessToken(uuid.NewV7(), in.UserID, "", env, in, grantable, s.settings.PATDefaultTTL, s.settings.PATMaxTTL, now)
	if err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	sessionID, hasSession, err := shared.ResolveCallerSession(ctx, in.UserID, in.SessionID)
	if err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	var issued public.IssuedPersonalAccessToken
	err = s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		if _, activeErr := s.sessions.ActiveUserForWrite(txCtx, tx, in.UserID); activeErr != nil {
			return activeErr
		}
		if sessErr := s.sessions.VerifyCallerSessionTx(txCtx, tx, in.UserID, sessionID, hasSession); sessErr != nil {
			return sessErr
		}
		var createErr error
		issued, createErr = s.CreatePATTx(txCtx, tx, patAgg.Record)
		return createErr
	})
	if err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	return issued, nil
}

// CreatePATTx mints and persists a Personal Access Token inside an active GlobalTx (reused by device flow).
func (s *Service) CreatePATTx(ctx context.Context, tx db.GlobalTx, pat public.PersonalAccessToken) (public.IssuedPersonalAccessToken, error) {
	if s.store == nil {
		return public.IssuedPersonalAccessToken{}, shared.NotConfigured("personal access token store")
	}
	if pat.Environment == "" {
		pat.Environment = s.policy.ActiveCredentialEnvironment()
	}
	if err := domain.ValidateAllowedEnvironment(pat.Environment, s.policy.ActiveCredentialEnvironment()); err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	token, prefix, digest, err := mintCredential(credKindPAT, pat.Environment)
	if err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	pat.ID, pat.TokenPrefix = uuid.NewV7(), prefix
	pat, err = s.store.CreatePAT(ctx, tx, pat, digest[:])
	if err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	if err := s.recordPAT(ctx, tx, pat.UserID, pat.ID, shared.AuditPATCreate, pat.CreatedAt); err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	return public.IssuedPersonalAccessToken{PAT: pat, Token: token}, nil
}

func (s *Service) patGrantable(ctx context.Context, userID public.UserID, scopedTenantID *public.TenantID) ([]authctx.Permission, error) {
	role := public.RoleOwner
	if scopedTenantID != nil {
		if scopedTenantID.IsZero() {
			return nil, domain.FieldError("scoped_tenant_id", apperr.ViolationInvalidFormat, "valid scoped_tenant_id is required")
		}
		var err error
		role, err = s.currentTenantRole(ctx, userID, *scopedTenantID)
		if err != nil {
			return nil, err
		}
		if !s.policy.ValidTenantRole(role) {
			return nil, domain.TenantForbidden()
		}
		// Tenant-scoped PATs are confined to one tenant and may only hold that tenant's role permissions
		// plus read-only self-inspection (never cross-tenant or account-wide AccountPerms).
		perms := slices.Clone(s.policy.RolePermissions(role))
		if !slices.Contains(perms, authctx.SelfRead) {
			perms = append(perms, authctx.SelfRead)
		}
		return perms, nil
	}
	perms := slices.Clone(s.policy.RolePermissions(role))
	for _, p := range s.policy.AccountPerms() {
		if !slices.Contains(perms, p) {
			perms = append(perms, p)
		}
	}
	return perms, nil
}

// ListPersonalAccessTokens returns filtered, keyset-paginated PAT metadata for the authenticated user.
func (s *Service) ListPersonalAccessTokens(ctx context.Context, in public.ListPersonalAccessTokensInput) (public.ListPersonalAccessTokensResult, error) {
	if s.store == nil {
		return public.ListPersonalAccessTokensResult{}, shared.NotConfigured("personal access token store")
	}
	if in.UserID.IsZero() {
		return public.ListPersonalAccessTokensResult{}, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	pageSize, err := pagination.ValidatePageSize(in.PageSize, defaultCredListPageSize, maxCredListPageSize)
	if err != nil {
		return public.ListPersonalAccessTokensResult{}, err
	}
	baseFilter, digest, err := s.buildPATListFilter(in, pageSize)
	if err != nil {
		return public.ListPersonalAccessTokensResult{}, err
	}

	var page pagination.PageResult[public.PersonalAccessToken]
	err = s.sessions.WithinGlobalRead(ctx, func(txCtx context.Context, r db.GlobalReader) error {
		if _, userErr := s.sessions.ActiveUser(txCtx, r, in.UserID); userErr != nil {
			return userErr
		}
		plan, planErr := pagination.PrepareList(s.cursorSealer, pagination.ListRequest{
			Procedure:       procListPersonalAccessTokens,
			PrincipalScope:  pagination.PrincipalUser(in.UserID.UUID()),
			SortField:       "created_at",
			SortDirection:   pagination.SortDesc,
			FilterDigest:    digest,
			PageSize:        pageSize,
			DefaultPageSize: defaultCredListPageSize,
			MaxPageSize:     maxCredListPageSize,
			PageToken:       in.PageToken,
		})
		if planErr != nil {
			return planErr
		}
		var fetchErr error
		page, fetchErr = pagination.FetchPage(txCtx, s.cursorSealer, plan,
			func(qCtx context.Context, cur *pagination.Cursor) ([]public.PersonalAccessToken, error) {
				f := baseFilter
				f.CursorTs, f.CursorID, f.Backward = cur.TimeParam(), cur.UUIDParam(), cur.IsBackward()
				return s.store.ListPATs(qCtx, r, f)
			},
			func(p public.PersonalAccessToken) pagination.Cursor {
				return pagination.TimeUUIDCursor(p.CreatedAt, p.ID)
			},
		)
		return fetchErr
	})
	if err != nil {
		return public.ListPersonalAccessTokensResult{}, err
	}
	return public.ListPersonalAccessTokensResult{
		Items:         page.Items,
		NextPageToken: page.NextPageToken,
		PrevPageToken: page.PrevPageToken,
	}, nil
}

// RotatePersonalAccessToken issues one successor without changing scope or extending expiry.
func (s *Service) RotatePersonalAccessToken(ctx context.Context, user public.UserID, in public.RotateCredentialInput) (public.IssuedPersonalAccessToken, error) {
	if s.store == nil {
		return public.IssuedPersonalAccessToken{}, shared.NotConfigured("personal access token store")
	}
	if in.ID == uuid.Nil() {
		return public.IssuedPersonalAccessToken{}, domain.FieldError("token_id", apperr.ViolationRequired, "token_id is required")
	}
	if err := s.policy.CheckMachinePermUpperBound(ctx, public.PermPATManage); err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	now := s.clock.Now()
	graceEnd, err := domain.ComputeRotationGrace(in.Grace, s.settings.PATRotationGraceOrDefault(), s.settings.PATMaxRotationGraceOrDefault(), now)
	if err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	sessionID, hasSession, err := shared.ResolveCallerSession(ctx, user, in.SessionID)
	if err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	var pat public.PersonalAccessToken
	var oldDigest []byte
	var token string
	err = s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var rotErr error
		pat, token, oldDigest, rotErr = s.rotatePATInTx(txCtx, tx, user, in.ID, sessionID, hasSession, graceEnd, now)
		return rotErr
	})
	if err != nil {
		return public.IssuedPersonalAccessToken{}, err
	}
	s.lastUsed.forget(oldDigest)
	return public.IssuedPersonalAccessToken{PAT: pat, Token: token}, nil
}

func (s *Service) rotatePATInTx(
	ctx context.Context,
	tx db.GlobalTx,
	user public.UserID,
	targetID uuid.UUID,
	sessionID uuid.UUID,
	hasSession bool,
	graceEnd time.Time,
	now time.Time,
) (public.PersonalAccessToken, string, []byte, error) {
	if _, err := s.sessions.ActiveUserForWrite(ctx, tx, user); err != nil {
		return public.PersonalAccessToken{}, "", nil, err
	}
	if err := s.sessions.VerifyCallerSessionTx(ctx, tx, user, sessionID, hasSession); err != nil {
		return public.PersonalAccessToken{}, "", nil, err
	}
	old, err := s.store.GetPATForUpdate(ctx, tx, user, targetID)
	if err != nil {
		return public.PersonalAccessToken{}, "", nil, err
	}
	if rotCheckErr := s.checkCallerPATCanRotateTx(ctx, tx, user, old); rotCheckErr != nil {
		return public.PersonalAccessToken{}, "", nil, rotCheckErr
	}
	if envErr := domain.ValidateAllowedEnvironment(old.Environment, s.policy.ActiveCredentialEnvironment()); envErr != nil {
		return public.PersonalAccessToken{}, "", nil, envErr
	}
	raw, prefix, digest, err := mintCredential(credKindPAT, old.Environment)
	if err != nil {
		return public.PersonalAccessToken{}, "", nil, err
	}
	succ, err := domain.RehydratePersonalAccessToken(old).Rotate(uuid.NewV7(), prefix, graceEnd, now)
	if err != nil {
		return public.PersonalAccessToken{}, "", nil, err
	}
	pat, oldDigest, err := s.store.RotatePAT(ctx, tx, user, targetID, store.CredentialRotation{
		NewID: succ.Record.ID, Prefix: prefix, TokenSHA256: digest[:], At: now, GraceEndsAt: graceEnd,
	})
	if err != nil {
		return public.PersonalAccessToken{}, "", nil, err
	}
	if err := s.recordPAT(ctx, tx, user, pat.ID, shared.AuditPATRotate, now); err != nil {
		return public.PersonalAccessToken{}, "", nil, err
	}
	return pat, raw, oldDigest, nil
}

// RevokePersonalAccessToken immediately disables a token owned by the authenticated user.
func (s *Service) RevokePersonalAccessToken(ctx context.Context, user public.UserID, id uuid.UUID) error {
	if s.store == nil {
		return shared.NotConfigured("personal access token store")
	}
	if user.IsZero() {
		return domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if id == uuid.Nil() {
		return domain.FieldError("token_id", apperr.ViolationRequired, "token_id is required")
	}
	if err := checkCallerCanRevokePAT(ctx, id); err != nil {
		return err
	}
	sessionID, hasSession, err := shared.ResolveCallerSession(ctx, user, uuid.Nil())
	if err != nil {
		return err
	}
	var digest []byte
	err = s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		if _, activeErr := s.sessions.ActiveUserForWrite(txCtx, tx, user); activeErr != nil {
			return activeErr
		}
		if sessErr := s.sessions.VerifyCallerSessionTx(txCtx, tx, user, sessionID, hasSession); sessErr != nil {
			return sessErr
		}
		now := s.clock.Now()
		var revErr error
		digest, revErr = s.store.RevokePAT(txCtx, tx, user, id, now)
		if revErr != nil {
			return revErr
		}
		return s.recordPAT(txCtx, tx, user, id, shared.AuditPATRevoke, now)
	})
	if err == nil {
		s.lastUsed.forget(digest)
	}
	return err
}

func permissionStrings(perms []authctx.Permission) []string {
	out := make([]string, 0, len(perms))
	for _, p := range perms {
		if p != "" {
			out = append(out, string(p))
		}
	}
	return out
}

func callerPATID(ctx context.Context) (uuid.UUID, bool) {
	ac, ok := authctx.FromContext(ctx)
	if !ok || ac.CredentialKind != authctx.CredentialPAT {
		return uuid.Nil(), false
	}
	id, err := public.ParsePersonalAccessTokenUUID(ac.CredentialID)
	if err != nil {
		return uuid.Nil(), true
	}
	return id, true
}

func (s *Service) callerPATForMutation(ctx context.Context, userID public.UserID) (public.PersonalAccessToken, bool, error) {
	id, isPAT := callerPATID(ctx)
	if !isPAT {
		return public.PersonalAccessToken{}, false, nil
	}
	if id == uuid.Nil() {
		return public.PersonalAccessToken{}, true, invalidCredential()
	}
	var pat public.PersonalAccessToken
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var getErr error
		pat, getErr = s.store.GetPATForUpdate(txCtx, tx, userID, id)
		return getErr
	})
	if err != nil {
		if shared.HasCode(err, public.CodeKeyNotFound) {
			return public.PersonalAccessToken{}, true, invalidCredential()
		}
		return public.PersonalAccessToken{}, true, err
	}
	return pat, true, nil
}

func (s *Service) restrictPATGrantableForCaller(
	ctx context.Context,
	userID public.UserID,
	scopedTenantID *public.TenantID,
	grantable []authctx.Permission,
) ([]authctx.Permission, error) {
	callerPAT, hasCallerPAT, err := s.callerPATForMutation(ctx, userID)
	if err != nil || !hasCallerPAT {
		return grantable, err
	}
	if callerPAT.ScopedTenantID != nil && (scopedTenantID == nil || *scopedTenantID != *callerPAT.ScopedTenantID) {
		return nil, domain.TenantForbidden()
	}
	return domain.IntersectPermissions(grantable, callerPAT.Scopes), nil
}

func (s *Service) checkCallerPATCanRotateTx(ctx context.Context, tx db.GlobalTx, userID public.UserID, target public.PersonalAccessToken) error {
	id, isPAT := callerPATID(ctx)
	if !isPAT {
		return nil
	}
	if id == uuid.Nil() {
		return invalidCredential()
	}
	var caller public.PersonalAccessToken
	if id == target.ID {
		caller = target
	} else {
		var err error
		caller, err = s.store.GetPATForUpdate(ctx, tx, userID, id)
		if err != nil {
			if shared.HasCode(err, public.CodeKeyNotFound) {
				return invalidCredential()
			}
			return err
		}
	}
	if caller.ScopedTenantID != nil {
		if target.ScopedTenantID == nil || *target.ScopedTenantID != *caller.ScopedTenantID {
			return domain.TenantForbidden()
		}
	}
	callerPerms := make([]authctx.Permission, 0, len(caller.Scopes))
	for _, sc := range caller.Scopes {
		callerPerms = append(callerPerms, authctx.Permission(sc))
	}
	if _, err := domain.ValidateScopes(target.Scopes, callerPerms); err != nil {
		return domain.TenantForbidden()
	}
	return nil
}

func checkCallerCanRevokePAT(ctx context.Context, targetID uuid.UUID) error {
	ac, ok := authctx.FromContext(ctx)
	if !ok || ac.CredentialKind != authctx.CredentialPAT {
		return nil
	}
	if slices.Contains(ac.Permissions, public.PermPATManage) {
		return nil
	}
	if id, err := public.ParsePersonalAccessTokenUUID(ac.CredentialID); err == nil && id == targetID {
		return nil
	}
	return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "insufficient permissions").
		WithField("required_permission", string(public.PermPATManage))
}

func (s *Service) recordPAT(ctx context.Context, tx db.GlobalTx, user public.UserID, id uuid.UUID, action string, now time.Time) error {
	return s.security.RecordEvent(ctx, tx, domain.AuthSecurityEvent{
		ID: uuid.NewV7(), OccurredAt: now, ActorType: shared.SecurityActorCustomer, ActorID: new(user.UUID()),
		Action: action, TargetType: shared.AuditTargetPAT, TargetID: public.FormatPersonalAccessTokenID(id), Outcome: shared.SecurityOutcomeSuccess,
	})
}

func (s *Service) checkTenantActor(in public.TenantActor) error {
	if in.TenantID.IsZero() {
		return domain.FieldError("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if in.ActorID.IsZero() {
		return domain.FieldError("actor_id", apperr.ViolationRequired, "actor_id is required")
	}
	if s.tx == nil || s.store == nil {
		return shared.NotConfigured("tenant database ports")
	}
	return nil
}

func (s *Service) withLockedTenantForMutation(
	ctx context.Context,
	in public.TenantActor,
	explicitSessionID uuid.UUID,
	fn func(context.Context, db.Tx, public.Tenant) error,
) error {
	if err := s.checkTenantActor(in); err != nil {
		return err
	}
	sessionID, hasSession, err := shared.ResolveCallerSession(ctx, in.ActorID, explicitSessionID)
	if err != nil {
		return err
	}
	// Always lock the active customer row (and interactive browser session when present)
	// before tenant scope so foreign-key checks on iam_tenant_api_keys.created_by_user_id and
	// concurrent logout/revocation preserve the canonical iam_users -> iam_sessions -> iam_tenants lock order.
	return s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		if _, activeErr := s.sessions.LockActiveCustomer(txCtx, tx, in.ActorID); activeErr != nil {
			return activeErr
		}
		if sessErr := s.sessions.VerifyCallerSessionTx(txCtx, tx, in.ActorID, sessionID, hasSession); sessErr != nil {
			return sessErr
		}
		return db.WithTenantScope(txCtx, tx, in.TenantID.UUID(), func(tenantCtx context.Context, tenantTx db.Tx) error {
			tenant, lockErr := s.store.GetTenantForUpdate(tenantCtx, tenantTx, in.TenantID)
			if lockErr != nil {
				return lockErr
			}
			if !domain.RehydrateTenant(tenant, nil).IsVisible() {
				return domain.TenantNotFound()
			}
			return fn(tenantCtx, tenantTx, tenant)
		})
	})
}

func (s *Service) withTenantReadPermission(
	ctx context.Context,
	in public.TenantActor,
	perm authctx.Permission,
	fn func(context.Context, db.Reader, public.Tenant) error,
) error {
	if err := s.checkTenantActor(in); err != nil {
		return err
	}
	if err := s.policy.CheckMachinePermUpperBound(ctx, perm); err != nil {
		return err
	}
	ac, hasAuth := authctx.FromContext(ctx)
	isTenantKey := hasAuth && ac.CredentialKind == authctx.CredentialTenantAPIKey
	return s.tx.WithinTenantRead(ctx, in.TenantID.UUID(), func(txCtx context.Context, tx db.Reader) error {
		var (
			tenant public.Tenant
			role   public.Role
			err    error
		)
		if isTenantKey {
			tenant, err = s.store.GetTenantByID(txCtx, tx, in.TenantID)
		} else {
			tenant, role, err = s.store.GetTenantWithMemberRole(txCtx, tx, in.TenantID, in.ActorID)
		}
		if err != nil {
			return err
		}
		if !domain.RehydrateTenant(tenant, nil).IsReadableInLifeline() {
			return domain.TenantNotFound()
		}
		if isTenantKey {
			if ac.Plane != authctx.PlaneMachine || ac.TenantID != in.TenantID.UUID() || !slices.Contains(ac.Permissions, perm) {
				return domain.TenantForbidden()
			}
		} else if role == "" || !slices.Contains(s.policy.RolePermissions(role), perm) {
			return domain.TenantForbidden()
		}
		return fn(txCtx, tx, tenant)
	})
}

func (s *Service) requireMemberPermission(ctx context.Context, tx db.Reader, in public.TenantActor, perm authctx.Permission) error {
	if err := s.policy.CheckMachinePermUpperBound(ctx, perm); err != nil {
		return err
	}
	member, err := s.store.GetTenantMember(ctx, tx, in.TenantID, in.ActorID)
	if err != nil && !shared.HasCode(err, public.CodeMemberNotFound) {
		return err
	}
	if err != nil || !slices.Contains(s.policy.RolePermissions(member.Role), perm) {
		return domain.TenantForbidden()
	}
	return nil
}

func mintCredential(kind, environment string) (string, string, [sha256.Size]byte, error) {
	token, prefix, digest, err := crypto.GenerateStructuredToken(structuredTokenAppPrefix+kind+"_"+environment, 0)
	if err != nil {
		return "", "", [sha256.Size]byte{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate credential")
	}
	return token, prefix, digest, nil
}

func normalizeCredentialStatusFilter(statuses []string) ([]string, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(statuses))
	for _, st := range statuses {
		val := strings.ToUpper(strings.TrimSpace(st))
		switch val {
		case credStatusActive, credStatusRevoked, credStatusExpired:
			if !slices.Contains(out, val) {
				out = append(out, val)
			}
		default:
			return nil, domain.FieldError("statuses", apperr.ViolationInvalidEnum, "invalid credential status filter")
		}
	}
	return out, nil
}

func (s *Service) buildTenantAPIKeyListFilter(in public.ListTenantAPIKeysInput, pageSize int32) (store.ListTenantAPIKeysFilter, string, error) {
	statuses, err := normalizeCredentialStatusFilter(in.Statuses)
	if err != nil {
		return store.ListTenantAPIKeysFilter{}, "", err
	}
	trimmedQuery := strings.TrimSpace(in.Query)
	digest := pagination.NewFilterHasher().
		StringSet("statuses", statuses).
		String("query", trimmedQuery).
		Hex()
	return store.ListTenantAPIKeysFilter{
		TenantID:  in.TenantID,
		Statuses:  statuses,
		Now:       s.clock.Now(),
		QueryLike: pagination.EscapeLike(trimmedQuery),
		Limit:     pageSize + 1,
	}, digest, nil
}

func (s *Service) buildPATListFilter(in public.ListPersonalAccessTokensInput, pageSize int32) (store.ListPATsFilter, string, error) {
	statuses, err := normalizeCredentialStatusFilter(in.Statuses)
	if err != nil {
		return store.ListPATsFilter{}, "", err
	}
	var scopedTenant *uuid.UUID
	if in.ScopedTenantID != nil {
		if in.ScopedTenantID.IsZero() {
			return store.ListPATsFilter{}, "", domain.FieldError("scoped_tenant_id", apperr.ViolationInvalidFormat, "valid scoped_tenant_id is required")
		}
		scopedTenant = new(in.ScopedTenantID.UUID())
	}
	trimmedQuery := strings.TrimSpace(in.Query)
	digest := pagination.NewFilterHasher().
		StringSet("statuses", statuses).
		UUID("scoped_tenant_id", scopedTenant).
		String("query", trimmedQuery).
		Hex()
	return store.ListPATsFilter{
		UserID:         in.UserID,
		Statuses:       statuses,
		Now:            s.clock.Now(),
		ScopedTenantID: scopedTenant,
		QueryLike:      pagination.EscapeLike(trimmedQuery),
		Limit:          pageSize + 1,
	}, digest, nil
}
