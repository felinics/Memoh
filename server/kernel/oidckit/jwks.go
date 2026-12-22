// Package oidckit provides hardened OpenID Connect discovery, bounded JWKS signature verification,
// authorization origin validation, and PKCE S256 code exchange primitives.
package oidckit

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/sync/singleflight"

	"github.com/felinics/memoh/v2/server/kernel/httpclient"
)

const (
	jwksMinCacheTTL     = 5 * time.Minute
	jwksMaxCacheTTL     = time.Hour
	jwksDefaultCacheTTL = 15 * time.Minute
	jwksRefreshCooldown = 30 * time.Second
	maxJWKSBodyBytes    = 1 << 20
	minRSAKeyBits       = 2048
	maxRSAExponent      = 1<<31 - 1
)

var _ oidc.KeySet = (*CachingKeySet)(nil)

type cachedJWK struct {
	kid string
	alg string
	pub crypto.PublicKey
}

type jwksHeader struct {
	KeyID     string `json:"kid"`
	Algorithm string `json:"alg"`
}

type rawJWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// CachingKeySet wraps remote JWKS verification with bounded HTTP Cache-Control TTLs,
// singleflight deduplication, unknown-kid refresh cooldown, and zero upstream refetches
// when a signature fails against a key ID already present in the fresh cache.
type CachingKeySet struct {
	jwksURL    string
	httpClient *http.Client
	timeout    time.Duration
	nowFn      func() time.Time

	minTTL   time.Duration
	maxTTL   time.Duration
	defTTL   time.Duration
	cooldown time.Duration

	mu          sync.RWMutex
	keys        []cachedJWK
	hasLoaded   bool
	expiresAt   time.Time
	lastFetchAt time.Time

	sf singleflight.Group
}

// NewCachingKeySet constructs a bounded remote JWKS KeySet for jwksURL.
// When httpClient is nil, a timeout-bounded external HTTP client with redirects disabled is used.
func NewCachingKeySet(jwksURL string, httpClient *http.Client, timeout time.Duration, nowFn func() time.Time) *CachingKeySet {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	if httpClient == nil {
		httpClient = newBoundedJWKSClient(timeout)
	}
	return &CachingKeySet{
		jwksURL:    strings.TrimSpace(jwksURL),
		httpClient: httpClient,
		timeout:    timeout,
		nowFn:      nowFn,
		minTTL:     jwksMinCacheTTL,
		maxTTL:     jwksMaxCacheTTL,
		defTTL:     jwksDefaultCacheTTL,
		cooldown:   jwksRefreshCooldown,
	}
}

// VerifySignature verifies the compact JWS signature against bounded cached JWKS keys.
func (k *CachingKeySet) VerifySignature(ctx context.Context, rawJWT string) ([]byte, error) {
	hdr, err := parseCompactJWSHeader(rawJWT)
	if err != nil {
		return nil, err
	}
	now := k.now()
	keys, fresh, withinCooldown := k.snapshot(now)

	if fresh {
		if payload, decided, verifyErr := verifyWithCachedKeys(ctx, rawJWT, hdr, keys); decided {
			return payload, verifyErr
		}
		if withinCooldown {
			return nil, errors.New("oidc: unknown signing key during JWKS refresh cooldown")
		}
	}

	refreshed, err := k.refresh(ctx)
	if err != nil {
		return nil, err
	}
	candidates := matchCachedKeys(refreshed, hdr.KeyID, hdr.Algorithm)
	if len(candidates) == 0 {
		return nil, errors.New("oidc: no matching public key in JWKS")
	}
	return (&oidc.StaticKeySet{PublicKeys: candidates}).VerifySignature(ctx, rawJWT)
}

func (k *CachingKeySet) snapshot(now time.Time) ([]cachedJWK, bool, bool) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	fresh := k.hasLoaded && now.Before(k.expiresAt)
	withinCooldown := !k.lastFetchAt.IsZero() && now.Sub(k.lastFetchAt) < k.cooldown
	return k.keys, fresh, withinCooldown
}

func (k *CachingKeySet) refresh(ctx context.Context) ([]cachedJWK, error) {
	ch := k.sf.DoChan("jwks", func() (any, error) {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), k.effectiveTimeout())
		defer cancel()
		return k.fetchAndStore(fetchCtx)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		keys, _ := res.Val.([]cachedJWK)
		return keys, nil
	}
}

func (k *CachingKeySet) fetchAndStore(ctx context.Context) ([]cachedJWK, error) {
	now := k.now()
	k.mu.Lock()
	// Re-check inside singleflight in case another refresh completed just before entering.
	if k.hasLoaded && !k.lastFetchAt.IsZero() && now.Sub(k.lastFetchAt) < k.cooldown && now.Before(k.expiresAt) {
		keys := k.keys
		k.mu.Unlock()
		return keys, nil
	}
	k.lastFetchAt = now
	k.mu.Unlock()

	body, cacheControl, err := k.fetchJWKSBody(ctx)
	if err != nil {
		return nil, err
	}
	keys, err := parseJWKSKeys(body)
	if err != nil {
		return nil, err
	}
	ttl := k.parseCacheTTL(cacheControl)
	completedAt := k.now()

	k.mu.Lock()
	k.keys = keys
	k.hasLoaded = true
	k.lastFetchAt = completedAt
	k.expiresAt = completedAt.Add(ttl)
	k.mu.Unlock()
	return keys, nil
}

func (k *CachingKeySet) fetchJWKSBody(ctx context.Context) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.jwksURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("oidc: build JWKS request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	client := k.httpClient
	if client == nil {
		client = newBoundedJWKSClient(k.effectiveTimeout())
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("oidc: fetch JWKS: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBodyBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("oidc: read JWKS response: %w", err)
	}
	if len(body) > maxJWKSBodyBytes {
		return nil, "", errors.New("oidc: JWKS response exceeds size limit")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("oidc: JWKS endpoint returned status %d", resp.StatusCode)
	}
	return body, resp.Header.Get("Cache-Control"), nil
}

func (k *CachingKeySet) parseCacheTTL(cacheControl string) time.Duration {
	for rawDir := range strings.SplitSeq(cacheControl, ",") {
		dir := strings.TrimSpace(rawDir)
		name, rawVal, ok := strings.Cut(dir, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(name), "max-age") {
			continue
		}
		val := strings.Trim(strings.TrimSpace(rawVal), `"`)
		secs, err := strconv.ParseInt(val, 10, 64)
		if err != nil || secs <= 0 {
			continue
		}
		dur := time.Duration(secs) * time.Second
		if dur < k.minTTL {
			return k.minTTL
		}
		if dur > k.maxTTL {
			return k.maxTTL
		}
		return dur
	}
	return k.defTTL
}

func (k *CachingKeySet) now() time.Time {
	if k.nowFn != nil {
		return k.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (k *CachingKeySet) effectiveTimeout() time.Duration {
	if k.timeout > 0 {
		return k.timeout
	}
	return DefaultTimeout
}

func newBoundedJWKSClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	cfg := httpclient.DefaultTrustedConfig()
	cfg.Timeout = timeout
	cfg.DisableRedirects = true
	return httpclient.NewExternal(cfg)
}

func verifyWithCachedKeys(ctx context.Context, rawJWT string, hdr jwksHeader, keys []cachedJWK) ([]byte, bool, error) {
	candidates := matchCachedKeys(keys, hdr.KeyID, hdr.Algorithm)
	if len(candidates) == 0 {
		// Reject a mismatched algorithm targeting an already-cached kid without refetching upstream JWKS.
		if hdr.KeyID != "" && hasCachedKeyID(keys, hdr.KeyID) {
			return nil, true, errors.New("oidc: signing key algorithm mismatch")
		}
		return nil, false, nil
	}
	payload, err := (&oidc.StaticKeySet{PublicKeys: candidates}).VerifySignature(ctx, rawJWT)
	if err == nil {
		return payload, true, nil
	}
	// When the JWT targets a kid already present in our fresh JWKS cache, a signature failure
	// indicates a forged or mismatched token rather than key rotation; never refetch upstream.
	if hdr.KeyID != "" {
		return nil, true, err
	}
	return nil, false, err
}

func hasCachedKeyID(keys []cachedJWK, kid string) bool {
	for _, entry := range keys {
		if entry.kid == kid {
			return true
		}
	}
	return false
}

func matchCachedKeys(keys []cachedJWK, kid, alg string) []crypto.PublicKey {
	var out []crypto.PublicKey
	for _, entry := range keys {
		if kid != "" && entry.kid != kid {
			continue
		}
		if alg != "" && entry.alg != "" && entry.alg != alg {
			continue
		}
		out = append(out, entry.pub)
	}
	return out
}

func parseCompactJWSHeader(rawJWT string) (jwksHeader, error) {
	firstDot := strings.IndexByte(rawJWT, '.')
	if firstDot <= 0 {
		return jwksHeader{}, errors.New("oidc: malformed compact JWS")
	}
	rawHdr, err := base64.RawURLEncoding.DecodeString(rawJWT[:firstDot])
	if err != nil {
		return jwksHeader{}, fmt.Errorf("oidc: decode JWS header: %w", err)
	}
	var hdr jwksHeader
	if err := json.Unmarshal(rawHdr, &hdr); err != nil {
		return jwksHeader{}, fmt.Errorf("oidc: parse JWS header: %w", err)
	}
	return hdr, nil
}

func parseJWKSKeys(body []byte) ([]cachedJWK, error) {
	var doc struct {
		Keys []rawJWK `json:"keys"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("oidc: decode JWKS JSON: %w", err)
	}
	out := make([]cachedJWK, 0, len(doc.Keys))
	for _, entry := range doc.Keys {
		if entry.Use != "" && entry.Use != "sig" {
			continue
		}
		pub, ok := decodeJWKPublicKey(entry)
		if !ok {
			continue
		}
		out = append(out, cachedJWK{
			kid: entry.Kid,
			alg: entry.Alg,
			pub: pub,
		})
	}
	return out, nil
}

func decodeJWKPublicKey(entry rawJWK) (crypto.PublicKey, bool) {
	switch entry.Kty {
	case "RSA":
		return decodeRSAJWK(entry.N, entry.E)
	case "EC":
		return decodeECJWK(entry.Crv, entry.X, entry.Y)
	case "OKP":
		return decodeOKPJWK(entry.Crv, entry.X)
	default:
		return nil, false
	}
}

func decodeRSAJWK(rawN, rawE string) (crypto.PublicKey, bool) {
	nBytes, err := base64.RawURLEncoding.DecodeString(rawN)
	if err != nil || len(nBytes) == 0 {
		return nil, false
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(rawE)
	if err != nil || len(eBytes) == 0 || len(eBytes) > 4 {
		return nil, false
	}
	n := new(big.Int).SetBytes(nBytes)
	if n.BitLen() < minRSAKeyBits {
		return nil, false
	}
	var e uint64
	for _, b := range eBytes {
		e = (e << 8) | uint64(b)
	}
	if e < 3 || e%2 == 0 || e > maxRSAExponent {
		return nil, false
	}
	return &rsa.PublicKey{N: n, E: int(e)}, true
}

func decodeECJWK(crv, rawX, rawY string) (crypto.PublicKey, bool) {
	var (
		curve    elliptic.Curve
		coordLen int
	)
	switch crv {
	case "P-256":
		curve, coordLen = elliptic.P256(), 32
	case "P-384":
		curve, coordLen = elliptic.P384(), 48
	case "P-521":
		curve, coordLen = elliptic.P521(), 66
	default:
		return nil, false
	}
	xBytes, err := base64.RawURLEncoding.DecodeString(rawX)
	if err != nil || len(xBytes) == 0 || len(xBytes) > coordLen {
		return nil, false
	}
	yBytes, err := base64.RawURLEncoding.DecodeString(rawY)
	if err != nil || len(yBytes) == 0 || len(yBytes) > coordLen {
		return nil, false
	}
	uncompressed := make([]byte, 1+2*coordLen)
	uncompressed[0] = 0x04
	copy(uncompressed[1+coordLen-len(xBytes):1+coordLen], xBytes)
	copy(uncompressed[1+2*coordLen-len(yBytes):], yBytes)
	pub, err := ecdsa.ParseUncompressedPublicKey(curve, uncompressed)
	if err != nil {
		return nil, false
	}
	return pub, true
}

func decodeOKPJWK(crv, rawX string) (crypto.PublicKey, bool) {
	if crv != "Ed25519" {
		return nil, false
	}
	xBytes, err := base64.RawURLEncoding.DecodeString(rawX)
	if err != nil || len(xBytes) != ed25519.PublicKeySize {
		return nil, false
	}
	return ed25519.PublicKey(xBytes), true
}
