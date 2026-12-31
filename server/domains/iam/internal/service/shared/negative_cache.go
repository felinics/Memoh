package shared

import (
	"context"
	"encoding/hex"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

const (
	// CredentialNegativeTTL is the short-lived negative cache TTL for invalid or revoked credentials.
	CredentialNegativeTTL = 15 * time.Second
	//nolint:gosec // G101: Redis/local negative-cache key prefix, not a credential.
	credentialCacheKeyPrefix = "iam:credential:v1:"
)

// NegativeCache is a minimal short-lived negative-lookup cache for shedding invalid-credential DB traffic.
type NegativeCache interface {
	IsMissing(ctx context.Context, key string) bool
	MarkMissing(ctx context.Context, key string, ttl time.Duration)
}

// CredentialCacheKey builds the canonical negative-cache key for a browser session, PAT, or Tenant API key digest.
func CredentialCacheKey(kind authctx.CredentialKind, digest []byte) string {
	return credentialCacheKeyPrefix + string(kind) + ":" + hex.EncodeToString(digest)
}

// NativeRootGrantCacheKey builds the canonical negative-cache key for a native root grant digest.
func NativeRootGrantCacheKey(digest []byte) string {
	return credentialCacheKeyPrefix + "native_root_grant:" + hex.EncodeToString(digest)
}

// NativeTicketCacheKey builds the canonical negative-cache key for an audience-scoped native ticket digest.
func NativeTicketCacheKey(audience public.NativeTicketAudience, digest []byte) string {
	return credentialCacheKeyPrefix + "native_ticket:" + string(audience) + ":" + hex.EncodeToString(digest)
}
