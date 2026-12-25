package credential

import (
	"strings"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	credentialTokenPrefix    = "mc_wk_" // #nosec G101 -- public token prefix, not secret material.
	maxCredentialTokenLength = 256
)

// tokenPrefix returns the structured token prefix for an environment.
func tokenPrefix(environment string) string { return credentialTokenPrefix + environment }

// TokenEnvironment returns the environment named by a well-formed Workspace credential token.
func TokenEnvironment(token string) (string, bool) {
	if len(token) > maxCredentialTokenLength {
		return "", false
	}
	prefix, ok := crypto.VerifyStructuredTokenCRC32(token)
	if !ok {
		return "", false
	}
	environment, ok := strings.CutPrefix(prefix, credentialTokenPrefix)
	return environment, ok && iampub.ValidEnvironment(environment)
}
