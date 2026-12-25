// Package shared contains access checks shared by the model services.
package shared

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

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
