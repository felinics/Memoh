package cliapp

import (
	"context"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
	"uuid"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/portalenrollment"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

type enrollmentCode struct {
	raw, environment string
	portal           bool
}

func newAttemptID() string {
	return uuid.NewV4().String()
}

func validAttemptID(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed != raw {
		return false
	}
	id, err := uuid.Parse(trimmed)
	return err == nil && id != uuid.Nil()
}

func parseEnrollmentCode(raw string) (enrollmentCode, error) {
	if len(raw) > maxCredentialBytes {
		return enrollmentCode{}, vault.ErrInvalid
	}
	if strings.HasPrefix(raw, portalenrollment.TokenPrefix) {
		env, ok := portalenrollment.ParseToken(raw)
		if !ok {
			return enrollmentCode{}, vault.ErrInvalid
		}
		return enrollmentCode{raw: raw, environment: env, portal: true}, nil
	}
	prefix, valid := crypto.VerifyStructuredTokenCRC32(raw)
	env, ok := strings.CutPrefix(prefix, "mc_enr_")
	if !valid || !ok || !iampub.ValidEnvironment(env) {
		return enrollmentCode{}, vault.ErrInvalid
	}
	return enrollmentCode{raw: raw, environment: env}, nil
}

func (code enrollmentCode) redeem(
	ctx context.Context,
	client workspacev1connect.WorkspacePairingServiceClient,
	workspaceName string,
	scope workspacev1.WorkspaceOwnerScope,
	attemptID, expectedTenant string,
) (*workspacev1.RedeemWorkspaceEnrollmentResponse, error) {
	if code.portal || expectedTenant == "" || !validAttemptID(attemptID) {
		return nil, pairingResponseError(errors.New("invalid enrollment attempt ID"))
	}
	redeemCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	resp, err := client.RedeemWorkspaceEnrollment(redeemCtx, &workspacev1.RedeemWorkspaceEnrollmentRequest{
		Token:            code.raw,
		Name:             workspaceName,
		OwnerScope:       scope,
		AttemptId:        attemptID,
		ExpectedTenantId: expectedTenant,
	})
	if err != nil {
		return nil, formatPairingRPCError("connect workspace", err)
	}
	if resp == nil {
		return nil, pairingResponseError(errors.New("server returned an empty connect response"))
	}
	wsID, err := wspub.ParseWorkspaceID(resp.GetWorkspaceId())
	if err != nil || wsID.String() != resp.GetWorkspaceId() {
		return nil, pairingResponseError(errors.New("server returned an invalid workspace ID"))
	}
	tenantID := strings.TrimSpace(resp.GetTenantId())
	if tenantID == "" || displayValue(tenantID) != tenantID || containsConfirmationSecret(tenantID) {
		return nil, pairingResponseError(errors.New("server returned an invalid tenant ID"))
	}
	if resp.GetAttemptId() != attemptID {
		return nil, pairingResponseError(errors.New("server returned a mismatched enrollment attempt ID"))
	}
	return resp, nil
}

// Validate before spending a one-time token. An explicit empty --name is
// rejected by the flag parser, not treated as permission to publish the hostname.
func machineName(name string, hostname func() (string, error)) (string, error) {
	if name == "" {
		host, err := hostname()
		if err != nil {
			return "", vault.ErrInvalid
		}
		name = host
	}
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 120 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", vault.ErrInvalid
	}
	if containsConfirmationSecret(name) {
		return "", vault.ErrInvalid
	}
	return name, nil
}
