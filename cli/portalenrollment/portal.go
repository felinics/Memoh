// Package portalenrollment shares wire primitives between the issuer and the native client.
package portalenrollment

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"strings"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

// TokenPrefix identifies one-time tokens created for original-page portal approval.
const TokenPrefix = "mc_penr_" //nolint:gosec // Public token prefix identifier, not a credential.

var crockford = base32.NewEncoding("0123456789ABCDEFGHJKMNPQRSTVWXYZ").WithPadding(base32.NoPadding)

// SASInput uses canonical TypeIDs, scope user/tenant and mode new_session/reuse_session.
type SASInput struct {
	Environment         string
	TenantID            string
	EnrollmentID        string
	AttemptID           uuid.UUID
	ReservedWorkspaceID string
	OwnerScope          string
	SessionMode         string
	CodeChallengeSHA256 [sha256.Size]byte
}

// GenerateToken follows GenerateStructuredToken's display-prefix convention but
// returns only the domain-separated digest for persistence.
func GenerateToken(environment string) (string, string, [sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	if !iampub.ValidEnvironment(environment) {
		return "", "", zero, errors.New("invalid portal enrollment environment")
	}
	token, displayPrefix, _, err := crypto.GenerateStructuredToken(TokenPrefix+environment, 0)
	if err != nil {
		return "", "", zero, err
	}
	return token, displayPrefix, TokenDigest(token), nil
}

// ParseToken checks the prefix, environment syntax and checksum, not authority.
func ParseToken(token string) (string, bool) {
	prefix, valid := crypto.VerifyStructuredTokenCRC32(token)
	environment, ok := strings.CutPrefix(prefix, TokenPrefix)
	if !valid || !ok || !iampub.ValidEnvironment(environment) {
		return "", false
	}
	return environment, true
}

// TokenDigest computes the domain-separated SHA-256 digest stored for portal tokens.
func TokenDigest(token string) [sha256.Size]byte {
	return crypto.SHA256Sum("memoh-portal-enrollment-v1:" + token)
}

// Fingerprint is a read-only comparison aid. It never authenticates a device.
func Fingerprint(in SASInput) string {
	sum := crypto.SHA256Sum(strings.Join([]string{
		"memoh-portal-sas-v1", in.Environment, in.TenantID, in.EnrollmentID,
		strings.ToLower(in.AttemptID.String()), in.ReservedWorkspaceID, in.OwnerScope,
		in.SessionMode, hex.EncodeToString(in.CodeChallengeSHA256[:]),
	}, ":"))
	text := crockford.EncodeToString(sum[:5])
	return text[:4] + "-" + text[4:]
}

// VerifyFingerprint checks a received read-only fingerprint in constant time.
func VerifyFingerprint(in SASInput, received string) bool {
	return crypto.ConstantTimeEqual([]byte(Fingerprint(in)), []byte(received))
}
