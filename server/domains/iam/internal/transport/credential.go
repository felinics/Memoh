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
	case iamv1.CredentialKind_CREDENTIAL_KIND_TEAM_API_KEY:
		actor, err := userTeamActor(ctx)
		if err != nil {
			return nil, err
		}
		scopes, err := h.svc.GetGrantableScopes(ctx, public.GetGrantableScopesInput{
			Kind:   public.CredentialKindTeamAPIKey,
			UserID: actor.ActorID,
			TeamID: actor.TeamID,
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
		scopedTeam, err := optionalTeamPtr(req.GetScopedTeamId())
		if err != nil {
			return nil, err
		}
		scopes, err := h.svc.GetGrantableScopes(ctx, public.GetGrantableScopesInput{
			Kind:         public.CredentialKindPersonalAccessToken,
			UserID:       public.UserIDFromUUID(ac.ActorID),
			ScopedTeamID: scopedTeam,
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

// CreateTeamAPIKey issues a scoped key for the selected team.
func (h *CredentialHandler) CreateTeamAPIKey(ctx context.Context, req *iamv1.CreateTeamAPIKeyRequest) (*iamv1.CreateTeamAPIKeyResponse, error) {
	actor, sessionID, err := keyMutationSessionActor(ctx)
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
	out, err := h.svc.CreateTeamAPIKey(ctx, public.CreateTeamAPIKeyInput{
		TeamActor:             actor,
		CreateCredentialInput: metadata,
		SessionID:             sessionID,
	})
	if err != nil {
		return nil, err
	}
	return sensitiveResponse(ctx, &iamv1.CreateTeamAPIKeyResponse{Key: toProtoTeamKey(out.Key), RawKey: out.Token}), nil
}

// ListTeamAPIKeys returns filtered, keyset-paginated team key metadata without raw credentials.
func (h *CredentialHandler) ListTeamAPIKeys(ctx context.Context, req *iamv1.ListTeamAPIKeysRequest) (*iamv1.ListTeamAPIKeysResponse, error) {
	actor, err := teamActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.svc.ListTeamAPIKeys(ctx, public.ListTeamAPIKeysInput{
		TeamActor: actor,
		Statuses:  req.GetStatuses(),
		Query:     req.GetQuery(),
		PageSize:  req.GetPageSize(),
		PageToken: req.GetPageToken(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.ListTeamAPIKeysResponse{
		Items:         mapItems(out.Items, toProtoTeamKey),
		NextPageToken: out.NextPageToken,
		PrevPageToken: out.PrevPageToken,
	}, nil
}

// RotateTeamAPIKey issues a successor credential for a key in the selected team.
func (h *CredentialHandler) RotateTeamAPIKey(ctx context.Context, req *iamv1.RotateTeamAPIKeyRequest) (*iamv1.RotateTeamAPIKeyResponse, error) {
	actor, sessionID, err := keyMutationSessionActor(ctx)
	if err != nil {
		return nil, err
	}
	rotation, err := rotationInput(req.GetKeyId(), public.ParseTeamAPIKeyUUID, req.GraceSeconds != nil, req.GetGraceSeconds())
	if err != nil {
		return nil, err
	}
	rotation.SessionID = sessionID
	out, err := h.svc.RotateTeamAPIKey(ctx, actor, rotation)
	if err != nil {
		return nil, err
	}
	return sensitiveResponse(ctx, &iamv1.RotateTeamAPIKeyResponse{Key: toProtoTeamKey(out.Key), RawKey: out.Token}), nil
}

// RevokeTeamAPIKey disables a key in the selected team.
func (h *CredentialHandler) RevokeTeamAPIKey(ctx context.Context, req *iamv1.RevokeTeamAPIKeyRequest) (*iamv1.RevokeTeamAPIKeyResponse, error) {
	actor, _, err := keyMutationSessionActor(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParseTeamAPIKeyUUID(req.GetKeyId())
	if err != nil {
		return nil, err
	}
	if err := h.svc.RevokeTeamAPIKey(ctx, actor, id); err != nil {
		return nil, err
	}
	return &iamv1.RevokeTeamAPIKeyResponse{}, nil
}

// CreatePersonalAccessToken issues an expiring token for the current user.
func (h *CredentialHandler) CreatePersonalAccessToken(ctx context.Context, req *iamv1.CreatePersonalAccessTokenRequest) (*iamv1.CreatePersonalAccessTokenResponse, error) {
	userID, sessionID, err := sessionActor(ctx)
	if err != nil {
		return nil, err
	}
	var expiry *time.Time
	if exp, ok, expErr := optionalExpiry(req.GetExpiresAt()); expErr != nil {
		return nil, expErr
	} else if ok {
		expiry = &exp
	}
	scopedTeam, err := optionalTeamPtr(req.GetScopedTeamId())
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
		ScopedTeamID:          scopedTeam,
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
	scopedTeam, err := optionalTeamPtr(req.GetScopedTeamId())
	if err != nil {
		return nil, err
	}
	out, err := h.svc.ListPersonalAccessTokens(ctx, public.ListPersonalAccessTokensInput{
		UserID:       userActor(ctx),
		Statuses:     req.GetStatuses(),
		ScopedTeamID: scopedTeam,
		Query:        req.GetQuery(),
		PageSize:     req.GetPageSize(),
		PageToken:    req.GetPageToken(),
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
	userID, sessionID, err := sessionActor(ctx)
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
	userID, _, err := sessionActor(ctx)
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
