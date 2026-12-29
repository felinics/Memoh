package credential

import (
	"context"
	"slices"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// CheckMemberCredential rechecks a previously authenticated principal without recording activity or renewing a session.
func (s *Service) CheckMemberCredential(ctx context.Context, tenant, member, principal uuid.UUID, kind authctx.CredentialKind, credentialID string, required authctx.Permission) error {
	id := memberCredentialID(member, principal, kind, credentialID)
	if tenant == uuid.Nil() || id == uuid.Nil() || required == "" {
		return invalidCredential()
	}
	if s == nil || s.tx == nil || s.store == nil {
		return shared.NotConfigured("member credential reader")
	}
	return db.SingleTenantRead(ctx, s.tx, tenant, func(txCtx context.Context, r db.Reader) error {
		row, err := s.store.ResolveMemberCredential(txCtx, r, tenant, member, id, string(kind), s.policy.ActiveCredentialEnvironment())
		if err != nil {
			return normalizeCredentialResolveError(err)
		}
		if !domain.CredentialLive(s.clock.Now(), row.ExpiresAt, row.GraceEndsAt, row.RevokedAt) || !s.policy.ValidTenantRole(row.Role) {
			return invalidCredential()
		}
		if !slices.Contains(s.policy.RolePermissions(row.Role), required) {
			return invalidCredential()
		}
		// Tenant keys also retain the same upper bound as at authentication.
		if kind == authctx.CredentialTenantAPIKey && !slices.Contains(s.policy.RolePermissions(public.RoleOwner), required) {
			return invalidCredential()
		}
		if kind != authctx.CredentialSession && !slices.Contains(row.Scopes, string(required)) {
			return invalidCredential()
		}
		return nil
	})
}

// A session acts as its user. A machine credential acts as itself, never as its holder.
func memberCredentialID(member, principal uuid.UUID, kind authctx.CredentialKind, credentialID string) uuid.UUID {
	if member == uuid.Nil() || principal == uuid.Nil() {
		return uuid.Nil()
	}
	switch kind {
	case authctx.CredentialSession:
		session, err := public.ParseSessionID(credentialID)
		if err != nil || session.String() != credentialID || principal != member {
			return uuid.Nil()
		}
		return session.UUID()
	case authctx.CredentialPAT:
		if principal == member || public.FormatPersonalAccessTokenID(principal) != credentialID {
			return uuid.Nil()
		}
	case authctx.CredentialTenantAPIKey:
		if principal == member || public.FormatTenantAPIKeyID(principal) != credentialID {
			return uuid.Nil()
		}
	default:
		return uuid.Nil()
	}
	return principal
}
