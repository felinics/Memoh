package credential_test

import (
	"testing"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func rejectionCode(ac authctx.AuthContext) string {
	if ac.Plane == authctx.PlaneMachine {
		return authctx.CodeCustomerOnly
	}
	return authctx.CodeForbidden
}

func TestCredentialManagementRequiresLoginBeforeLookup(t *testing.T) {
	t.Parallel()
	tenant, user, workspace := uuid.NewV7(), uuid.NewV7(), public.NewWorkspaceID()
	base := shared.New(shared.Deps{})
	svc := credential.New(credential.Dependencies{Base: base})
	pat := authctxtest.Machine(user, tenant, authctx.CredentialPAT, public.PermUse)
	pat.CredentialID = iampub.NewPersonalAccessTokenID().String()
	keyID := iampub.NewTenantAPIKeyID()
	key := authctxtest.Machine(keyID.UUID(), tenant, authctx.CredentialTenantAPIKey, public.PermUse)
	key.CredentialID, key.CredentialIssuerID = keyID.String(), user
	for name, ac := range map[string]authctx.AuthContext{
		"personal token": pat, "tenant key": key,
		"other tenant": authctxtest.Customer(user, uuid.NewV7(), public.PermUse),
		"no scope":     authctxtest.Customer(user, tenant),
		"daemon":       authctxtest.Machine(uuid.NewV7(), tenant, authctx.CredentialMachine, public.PermConnect),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := authctx.WithContext(t.Context(), ac)
			_, err := svc.BindNativeSession(ctx, credential.BindNativeSessionInput{TenantID: tenant, WorkspaceID: workspace})
			_ = apperrtest.RequireCode(t, err, rejectionCode(ac))
			_, err = svc.GetNativeBinding(ctx, tenant, workspace)
			_ = apperrtest.RequireCode(t, err, rejectionCode(ac))
			_, err = svc.RevokeNativeBinding(ctx, tenant, workspace, domain.NewCredentialID())
			_ = apperrtest.RequireCode(t, err, rejectionCode(ac))
		})
	}
}
