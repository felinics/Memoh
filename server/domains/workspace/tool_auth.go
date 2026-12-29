package workspace

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	wsspi "github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

const errCodeInvalidToolToken = "auth.invalid_token" //nolint:gosec // G101: public error code string, not a credential

type toolAuthenticator struct {
	processes *process.Service
	tenants   wsspi.TenantReader
}

func (a toolAuthenticator) Matches(token string) bool {
	return strings.HasPrefix(token, toolipc.CredentialPrefix)
}

func (a toolAuthenticator) AllowedRoute() (string, string) {
	return http.MethodPost, transport.ToolRunProcedure
}

func (a toolAuthenticator) Authenticate(ctx context.Context, token string) (authctx.AuthContext, error) {
	if a.processes == nil || !toolipc.ValidEncodedCredential(token) {
		return authctx.AuthContext{}, invalidToolToken()
	}
	encoded := strings.TrimPrefix(token, toolipc.CredentialPrefix)
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return authctx.AuthContext{}, invalidToolToken()
	}
	defer clear(raw)

	caller, err := a.processes.ResolveToolCredential(ctx, raw)
	if err != nil {
		return authctx.AuthContext{}, mapAuthenticatorErr(err)
	}
	if a.tenants != nil {
		tenant, getErr := a.tenants.GetTenantByIDGlobal(ctx, iampub.TenantIDFromUUID(caller.TenantID))
		if getErr != nil {
			return authctx.AuthContext{}, mapAuthenticatorErr(getErr)
		}
		if tenant.Status != iampub.TenantActive || tenant.SuspendedAt != nil {
			return authctx.AuthContext{}, invalidToolToken()
		}
	}
	execID := public.ExecutionIDFromUUID(caller.ExecutionID)
	if execID.IsZero() {
		return authctx.AuthContext{}, invalidToolToken()
	}
	return authctx.AuthContext{
		Plane:           authctx.PlaneMachine,
		CredentialKind:  authctx.CredentialMachine,
		CredentialID:    transport.ToolCredentialIDPrefix + execID.String(),
		ActorID:         execID.UUID(),
		TenantID:        caller.TenantID,
		TenantStatus:    string(iampub.TenantActive),
		TenantSuspended: false,
		Permissions:     []authctx.Permission{public.PermTool},
	}, nil
}

func invalidToolToken() error {
	return apperr.New(apperr.KindUnauthenticated, errCodeInvalidToolToken, "invalid or expired credential")
}

func mapAuthenticatorErr(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if ae, ok := errors.AsType[*apperr.Error](err); ok && (ae.Kind == apperr.KindDependency || ae.Kind == apperr.KindInternal) {
		return err
	}
	return invalidToolToken()
}
