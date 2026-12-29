package transport

import (
	"context"
	"time"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

var _ iamv1connect.CredentialServiceHandler = (*CredentialHandler)(nil)

// CredentialHandler serves customer-plane CredentialService RPCs.
type CredentialHandler struct {
	svc CredentialService
}

// GetGrantableScopes returns the deterministically sorted scopes the caller may grant for the requested credential kind.
func (h *CredentialHandler) GetGrantableScopes(ctx context.Context, req *iamv1.GetGrantableScopesRequest) (*iamv1.GetGrantableScopesResponse, error) {
	switch req.GetKind() {
	case iamv1.CredentialKind_CREDENTIAL_KIND_TENANT_API_KEY:
		actor, err := userTenantActor(ctx)
		if err != nil {
			return nil, err
		}
		scopes, err := h.svc.GetGrantableScopes(ctx, public.GetGrantableScopesInput{
			Kind:     public.CredentialKindTenantAPIKey,
			UserID:   actor.ActorID,
			TenantID: actor.TenantID,
		})
		if err != nil {
			return nil, err
		}
		return noStore(ctx, &iamv1.GetGrantableScopesResponse{Scopes: scopes}), nil
	case iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN:
		ac, err := authctx.RequireCustomerActor(ctx)
		if err != nil {
			return nil, err
		}
		scopedTenant, err := optionalTenantPtr(req.GetScopedTenantId())
		if err != nil {
			return nil, err
		}
		scopes, err := h.svc.GetGrantableScopes(ctx, public.GetGrantableScopesInput{
			Kind:           public.CredentialKindPersonalAccessToken,
			UserID:         public.UserIDFromUUID(ac.ActorID),
			ScopedTenantID: scopedTenant,
		})
		if err != nil {
			return nil, err
		}
		return noStore(ctx, &iamv1.GetGrantableScopesResponse{Scopes: scopes}), nil
	case iamv1.CredentialKind_CREDENTIAL_KIND_UNSPECIFIED:
		return nil, apperr.FieldError(public.CodeInvalidInput, "valid credential kind is required", "kind", apperr.ViolationRequired, "kind is required")
	default:
		return nil, apperr.FieldError(public.CodeInvalidInput, "unsupported credential kind", "kind", apperr.ViolationInvalidEnum, "unsupported credential kind")
	}
}

// CreateTenantAPIKey issues a scoped key for the selected tenant.
func (h *CredentialHandler) CreateTenantAPIKey(ctx context.Context, req *iamv1.CreateTenantAPIKeyRequest) (*iamv1.CreateTenantAPIKeyResponse, error) {
	actor, sessionID, err := keyMutationActor(ctx)
	if err != nil {
		return nil, err
	}
	var expiry *time.Time
	if exp, ok, expErr := optionalExpiry(req.GetExpiresAt()); expErr != nil {
		return nil, expErr
	} else if ok {
		expiry = &exp
	}
	metadata := public.CreateCredentialInput{
		Name:      req.GetName(),
		Scopes:    req.GetScopes(),
		ExpiresAt: expiry,
	}
	out, err := h.svc.CreateTenantAPIKey(ctx, public.CreateTenantAPIKeyInput{
		TenantActor:           actor,
		CreateCredentialInput: metadata,
		SessionID:             sessionID,
	})
	if err != nil {
		return nil, err
	}
	return sensitiveResponse(ctx, &iamv1.CreateTenantAPIKeyResponse{Key: toProtoTenantKey(out.Key), RawKey: out.Token}), nil
}

// ListTenantAPIKeys returns filtered, keyset-paginated tenant key metadata without raw credentials.
func (h *CredentialHandler) ListTenantAPIKeys(ctx context.Context, req *iamv1.ListTenantAPIKeysRequest) (*iamv1.ListTenantAPIKeysResponse, error) {
	actor, err := tenantActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.svc.ListTenantAPIKeys(ctx, public.ListTenantAPIKeysInput{
		TenantActor: actor,
		Statuses:    req.GetStatuses(),
		Query:       req.GetQuery(),
		PageSize:    req.GetPageSize(),
		PageToken:   req.GetPageToken(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.ListTenantAPIKeysResponse{
		Items:         mapItems(out.Items, toProtoTenantKey),
		NextPageToken: out.NextPageToken,
		PrevPageToken: out.PrevPageToken,
	}, nil
}

// RotateTenantAPIKey issues a successor credential for a key in the selected tenant.
func (h *CredentialHandler) RotateTenantAPIKey(ctx context.Context, req *iamv1.RotateTenantAPIKeyRequest) (*iamv1.RotateTenantAPIKeyResponse, error) {
	actor, sessionID, err := keyMutationActor(ctx)
	if err != nil {
		return nil, err
	}
	rotation, err := rotationInput(req.GetKeyId(), public.ParseTenantAPIKeyUUID, req.GraceSeconds != nil, req.GetGraceSeconds())
	if err != nil {
		return nil, err
	}
	rotation.SessionID = sessionID
	out, err := h.svc.RotateTenantAPIKey(ctx, actor, rotation)
	if err != nil {
		return nil, err
	}
	return sensitiveResponse(ctx, &iamv1.RotateTenantAPIKeyResponse{Key: toProtoTenantKey(out.Key), RawKey: out.Token}), nil
}

// RevokeTenantAPIKey disables a key in the selected tenant.
func (h *CredentialHandler) RevokeTenantAPIKey(ctx context.Context, req *iamv1.RevokeTenantAPIKeyRequest) (*iamv1.RevokeTenantAPIKeyResponse, error) {
	actor, _, err := keyMutationActor(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParseTenantAPIKeyUUID(req.GetKeyId())
	if err != nil {
		return nil, err
	}
	if err := h.svc.RevokeTenantAPIKey(ctx, actor, id); err != nil {
		return nil, err
	}
	return &iamv1.RevokeTenantAPIKeyResponse{}, nil
}

// CreatePersonalAccessToken issues an expiring token for the current user.
func (h *CredentialHandler) CreatePersonalAccessToken(ctx context.Context, req *iamv1.CreatePersonalAccessTokenRequest) (*iamv1.CreatePersonalAccessTokenResponse, error) {
	userID, sessionID, err := patMutationActor(ctx)
	if err != nil {
		return nil, err
	}
	var expiry *time.Time
	if exp, ok, expErr := optionalExpiry(req.GetExpiresAt()); expErr != nil {
		return nil, expErr
	} else if ok {
		expiry = &exp
	}
	scopedTenant, err := optionalTenantPtr(req.GetScopedTenantId())
	if err != nil {
		return nil, err
	}
	metadata := public.CreateCredentialInput{
		Name:      req.GetName(),
		Scopes:    req.GetScopes(),
		ExpiresAt: expiry,
	}
	out, err := h.svc.CreatePersonalAccessToken(ctx, public.CreatePersonalAccessTokenInput{
		UserID:                userID,
		ScopedTenantID:        scopedTenant,
		CreateCredentialInput: metadata,
		SessionID:             sessionID,
	})
	if err != nil {
		return nil, err
	}
	return sensitiveResponse(ctx, &iamv1.CreatePersonalAccessTokenResponse{Token: toProtoPAT(out.PAT), RawToken: out.Token}), nil
}

// ListPersonalAccessTokens returns filtered, keyset-paginated token metadata for the current user.
func (h *CredentialHandler) ListPersonalAccessTokens(ctx context.Context, req *iamv1.ListPersonalAccessTokensRequest) (*iamv1.ListPersonalAccessTokensResponse, error) {
	ac, err := authctx.RequireCustomerActor(ctx)
	if err != nil {
		return nil, err
	}
	scopedTenant, err := optionalTenantPtr(req.GetScopedTenantId())
	if err != nil {
		return nil, err
	}
	out, err := h.svc.ListPersonalAccessTokens(ctx, public.ListPersonalAccessTokensInput{
		UserID:         public.UserIDFromUUID(ac.ActorID),
		Statuses:       req.GetStatuses(),
		ScopedTenantID: scopedTenant,
		Query:          req.GetQuery(),
		PageSize:       req.GetPageSize(),
		PageToken:      req.GetPageToken(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.ListPersonalAccessTokensResponse{
		Items:         mapItems(out.Items, toProtoPAT),
		NextPageToken: out.NextPageToken,
		PrevPageToken: out.PrevPageToken,
	}, nil
}

// RotatePersonalAccessToken issues a successor for a token owned by the current user.
func (h *CredentialHandler) RotatePersonalAccessToken(ctx context.Context, req *iamv1.RotatePersonalAccessTokenRequest) (*iamv1.RotatePersonalAccessTokenResponse, error) {
	userID, sessionID, err := patMutationActor(ctx)
	if err != nil {
		return nil, err
	}
	rotation, err := rotationInput(req.GetTokenId(), public.ParsePersonalAccessTokenUUID, req.GraceSeconds != nil, req.GetGraceSeconds())
	if err != nil {
		return nil, err
	}
	rotation.SessionID = sessionID
	out, err := h.svc.RotatePersonalAccessToken(ctx, userID, rotation)
	if err != nil {
		return nil, err
	}
	return sensitiveResponse(ctx, &iamv1.RotatePersonalAccessTokenResponse{Token: toProtoPAT(out.PAT), RawToken: out.Token}), nil
}

// RevokePersonalAccessToken disables a token owned by the current user.
func (h *CredentialHandler) RevokePersonalAccessToken(ctx context.Context, req *iamv1.RevokePersonalAccessTokenRequest) (*iamv1.RevokePersonalAccessTokenResponse, error) {
	userID, _, err := patMutationActor(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParsePersonalAccessTokenUUID(req.GetTokenId())
	if err != nil {
		return nil, err
	}
	if err := h.svc.RevokePersonalAccessToken(ctx, userID, id); err != nil {
		return nil, err
	}
	return &iamv1.RevokePersonalAccessTokenResponse{}, nil
}
