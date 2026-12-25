package registry_test

import (
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
)

func TestWorkspaceFeatureIsDisabledByDefault(t *testing.T) {
	svc := registry.New(shared.New(shared.Deps{Flags: flags.NewStore(nil, nil)}))
	_, err := svc.CreateWorkspace(t.Context(), domain.CreateWorkspaceInput{TenantID: uuid.NewV7(), Name: "disabled"})
	_ = apperrtest.RequireCode(t, err, public.CodeFeatureBlocked)
}
