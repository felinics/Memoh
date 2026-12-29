// Package shared contains access checks shared by the model services.
package shared

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type providerActorCtxKey struct{}

// WithProviderActor binds a verified human member UUID to ctx for machine-authenticated
// managed CLI provider operations that act on behalf of a session owner.
func WithProviderActor(ctx context.Context, actorID uuid.UUID) context.Context {
	if actorID == uuid.Nil() {
		return ctx
	}
	return context.WithValue(ctx, providerActorCtxKey{}, actorID)
}

// ProviderActorFromContext returns the effective human member UUID for user-scoped provider
// visibility and mutations, or uuid.Nil() for non-user principals such as tenant API keys.
func ProviderActorFromContext(ctx context.Context) uuid.UUID {
	if override, ok := ctx.Value(providerActorCtxKey{}).(uuid.UUID); ok && override != uuid.Nil() {
		return override
	}
	ac, ok := authctx.FromContext(ctx)
	if ok && ac.IsCustomerActor() {
		return ac.ActorID
	}
	return uuid.Nil()
}

// AuthorizeProvider applies the provider RPC policy to management and direct model calls.
// A tenant API key identifies its own actor, not an interactive customer.
func AuthorizeProvider(ctx context.Context, tenantID uuid.UUID, permission authctx.Permission) error {
	if err := authctx.AuthorizeTenant(ctx, true, permission); err != nil {
		return err
	}
	ac, _ := authctx.FromContext(ctx)
	if ac.ActorID == uuid.Nil() || ac.TenantID != tenantID {
		return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "provider access requires the current principal and tenant")
	}
	return nil
}
