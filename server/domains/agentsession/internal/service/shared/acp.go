package shared

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// ResolveACPProviderConfig verifies that view is accessible to actorID, enabled,
// and decodes to an ACPConfig.
func ResolveACPProviderConfig(view store.ProviderView, actorID uuid.UUID) (llm.ACPConfig, error) {
	if !providerAccessibleToActor(view.OwnerScope, view.OwnerUserID, actorID) {
		return llm.ACPConfig{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "ACP provider is not accessible to the session owner")
	}
	if !view.Enabled {
		return llm.ACPConfig{}, apperr.New(apperr.KindPrecondition, llm.CodeProviderDisabled, "ACP provider is disabled")
	}
	if view.Protocol != llm.ProtocolACP {
		return llm.ACPConfig{}, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "selected provider is not an ACP provider")
	}
	cfg, err := domain.UnmarshalProtocolConfig(view.Protocol, view.ConfigJSON)
	if err != nil {
		return llm.ACPConfig{}, err
	}
	acpCfg, ok := cfg.(llm.ACPConfig)
	if !ok {
		return llm.ACPConfig{}, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "selected provider is not an ACP provider")
	}
	return acpCfg, nil
}

func providerAccessibleToActor(scope llm.OwnerScope, ownerUserID *uuid.UUID, actorID uuid.UUID) bool {
	switch scope {
	case llm.OwnerScopeTenant:
		return ownerUserID == nil
	case llm.OwnerScopeUser:
		return actorID != uuid.Nil() && ownerUserID != nil && *ownerUserID != uuid.Nil() && *ownerUserID == actorID
	default:
		return false
	}
}
