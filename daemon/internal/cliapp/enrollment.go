package cliapp

import (
	"context"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

// Bind the returned credential to the environment named by the token.
type enrollmentCode struct{ raw, environment string }

func parseEnrollmentCode(raw string) (enrollmentCode, error) {
	if len(raw) > maxCredentialBytes {
		return enrollmentCode{}, vault.ErrInvalid
	}
	prefix, valid := crypto.VerifyStructuredTokenCRC32(raw)
	env, ok := strings.CutPrefix(prefix, "mc_enr_")
	if !valid || !ok || !iampub.ValidEnvironment(env) {
		return enrollmentCode{}, vault.ErrInvalid
	}
	return enrollmentCode{raw: raw, environment: env}, nil
}

func (code enrollmentCode) redeem(ctx context.Context, client workspacev1connect.WorkspacePairingServiceClient, workspaceName string, scope workspacev1.WorkspaceOwnerScope) (*workspacev1.RedeemConnectTokenResponse, error) {
	redeemCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	resp, err := client.RedeemConnectToken(redeemCtx, &workspacev1.RedeemConnectTokenRequest{
		Token: code.raw, OwnerScope: scope,
		Name: workspaceName,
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
	cred := resp.GetCredentialToken()
	if prefix, ok := crypto.VerifyStructuredTokenCRC32(cred); !ok || prefix != "mc_wk_"+code.environment || len(cred) > maxCredentialBytes {
		return nil, pairingResponseError(errors.New("server returned an invalid machine credential"))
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
	if strings.Contains(name, "mc_enr_") || strings.Contains(name, "mc_wk_") {
		return "", vault.ErrInvalid
	}
	return name, nil
}
