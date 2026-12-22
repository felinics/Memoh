package oidckit_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/oidckit"
)

func TestCachingKeySetNilHTTPClientUsesBoundedTimeout(t *testing.T) {
	t.Parallel()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(block)
		srv.Close()
	})

	// Passing nil httpClient MUST NOT fall back to timeout-less http.DefaultClient;
	// the short timeout must abort the stalled JWKS fetch promptly.
	ks := oidckit.NewCachingKeySet(srv.URL+"/jwks", nil, 50*time.Millisecond, nil)
	tok := signRSAJWT(t, rsaKey, "k-1", map[string]any{
		"iss": "https://issuer.example",
		"sub": "user-1",
	})

	start := time.Now()
	_, verifyErr := ks.VerifySignature(t.Context(), tok)
	if verifyErr == nil {
		t.Fatal("expected stalled JWKS fetch to time out")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("bounded JWKS client took %v, want fast timeout near 50ms", elapsed)
	}
}

func TestProviderDiscoverSingleflightAndCancelIsolation(t *testing.T) {
	t.Parallel()

	var (
		discoverHits atomic.Int32
		started      = make(chan struct{})
		release      = make(chan struct{})
		startOnce    sync.Once
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		discoverHits.Add(1)
		startOnce.Do(func() { close(started) })
		<-release
		w.Header().Set("Content-Type", "application/json")
		if err := json.MarshalWrite(w, map[string]any{
			"issuer":                 srv.URL,
			"authorization_endpoint": srv.URL + "/authorize",
			"token_endpoint":         srv.URL + "/token",
			"jwks_uri":               srv.URL + "/jwks",
		}); err != nil {
			t.Errorf("marshal discovery: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	prov := oidckit.NewProvider(oidckit.Config{
		Issuer:      srv.URL,
		ClientID:    "cid",
		RedirectURL: "https://app.example.com/callback",
		HTTPClient:  srv.Client(),
	})

	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()

	err1Ch := make(chan error, 1)
	go func() {
		_, _, err := prov.Discover(ctx1)
		err1Ch <- err
	}()

	<-started

	const peers = 4
	peerErrs := make([]error, peers)
	var wg sync.WaitGroup
	for i := range peers {
		wg.Go(func() {
			_, ks, err := prov.Discover(t.Context())
			if err == nil && ks == nil {
				err = errors.New("expected non-nil CachingKeySet")
			}
			peerErrs[i] = err
		})
	}

	cancel1()
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller err = %v, want context.Canceled", err)
	}

	close(release)
	wg.Wait()

	for i, err := range peerErrs {
		if err != nil {
			t.Fatalf("peer[%d] Discover failed after sibling cancel: %v", i, err)
		}
	}
	if hits := discoverHits.Load(); hits != 1 {
		t.Fatalf("discovery HTTP hits = %d, want 1", hits)
	}
}

func TestProviderAuthURLTimeoutAndExchangeHardening(t *testing.T) {
	t.Parallel()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	var jwksHits atomic.Int32
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			if wErr := json.MarshalWrite(w, map[string]any{
				"issuer":                                srv.URL,
				"authorization_endpoint":                srv.URL + "/authorize",
				"token_endpoint":                        srv.URL + "/token",
				"jwks_uri":                              srv.URL + "/jwks",
				"id_token_signing_alg_values_supported": []string{oidc.RS256},
			}); wErr != nil {
				t.Errorf("marshal discovery: %v", wErr)
			}
		case "/jwks":
			jwksHits.Add(1)
			w.Header().Set("Cache-Control", "public, max-age=600")
			if wErr := json.MarshalWrite(w, map[string]any{
				"keys": []map[string]any{rsaTestJWK("k-1", &rsaKey.PublicKey)},
			}); wErr != nil {
				t.Errorf("marshal jwks: %v", wErr)
			}
		case "/token":
			if parseErr := r.ParseForm(); parseErr != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			tok := signRSAJWT(t, rsaKey, "k-1", map[string]any{
				"iss":            srv.URL,
				"sub":            "sub-99",
				"aud":            "client-1",
				"nonce":          "nonce-1",
				"email":          "user@example.com",
				"email_verified": true,
				"name":           "Jane Doe",
				"picture":        " https://img.example.com/u.png ",
				"roles":          []string{"admins", "devs"},
				"jti":            "tok-1",
				"iat":            now.Unix(),
				"exp":            now.Add(10 * time.Minute).Unix(),
			})
			if wErr := json.MarshalWrite(w, map[string]any{
				"access_token": "at",
				"token_type":   "Bearer",
				"id_token":     tok,
			}); wErr != nil {
				t.Errorf("marshal token: %v", wErr)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	var ops []string
	var opsMu sync.Mutex
	prov := oidckit.NewProvider(oidckit.Config{
		Issuer:       srv.URL,
		ClientID:     "client-1",
		ClientSecret: config.NewSecret("secret"),
		RedirectURL:  "https://app.example.com/callback",
		GroupsClaim:  "roles",
		HTTPClient:   srv.Client(),
		Now:          func() time.Time { return now },
		OnOperation: func(_ context.Context, op string, _ error, _ time.Duration) {
			opsMu.Lock()
			ops = append(ops, op)
			opsMu.Unlock()
		},
	})

	authURL, err := prov.AuthURL(t.Context(), "st", "ver", "nonce-1")
	if err != nil {
		t.Fatalf("AuthURL: %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authURL: %v", err)
	}
	if parsed.Query().Get("code_challenge_method") != "S256" || parsed.Query().Get("nonce") != "nonce-1" {
		t.Fatalf("unexpected authURL query: %s", parsed.RawQuery)
	}

	claims, err := prov.Exchange(t.Context(), "code-1", "ver", "nonce-1")
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if claims.Subject != "sub-99" || claims.Email != "user@example.com" || !claims.EmailVerified ||
		claims.AvatarURL != "https://img.example.com/u.png" || claims.TokenID != "tok-1" ||
		!slices.Equal(claims.Groups, []string{"admins", "devs"}) {
		t.Fatalf("unexpected claims: %+v", claims)
	}

	// Forged signature targeting cached kid must not trigger JWKS refetch.
	forged := signRSAJWT(t, otherKey, "k-1", map[string]any{
		"iss":   srv.URL,
		"sub":   "sub-99",
		"aud":   "client-1",
		"nonce": "nonce-1",
		"iat":   now.Unix(),
		"exp":   now.Add(10 * time.Minute).Unix(),
	})
	if _, err := prov.VerifyIDToken(t.Context(), forged, "nonce-1"); err == nil {
		t.Fatal("expected forged signature to be rejected")
	}
	if jwksHits.Load() != 1 {
		t.Fatalf("jwksHits = %d, want 1", jwksHits.Load())
	}

	opsMu.Lock()
	gotOps := slices.Clone(ops)
	opsMu.Unlock()
	for _, want := range []string{oidckit.OpDiscover, oidckit.OpExchange, oidckit.OpVerifyIDToken} {
		if !slices.Contains(gotOps, want) {
			t.Fatalf("missing operation %q in %v", want, gotOps)
		}
	}

	// Verify signing algorithm and endpoint origin helpers.
	if err := oidckit.ValidateAllowedSigningAlgs([]string{"RS256", "ES384"}); err != nil {
		t.Fatalf("ValidateAllowedSigningAlgs valid: %v", err)
	}
	if err := oidckit.ValidateAllowedSigningAlgs([]string{"HS256"}); err == nil {
		t.Fatal("expected HS256 to be rejected")
	}
	if got := oidckit.EndpointOrigin("https://IDP.Example.COM:8443/path?x=1"); got != "https://idp.example.com:8443" {
		t.Fatalf("EndpointOrigin = %q", got)
	}
	if got := oidckit.EndpointOrigin("ftp://idp.example.com"); got != "" {
		t.Fatalf("expected non-http EndpointOrigin empty, got %q", got)
	}
}

func TestNewHTTPClientMergesPartialConfigDefaults(t *testing.T) {
	t.Parallel()

	def := httpclient.DefaultTrustedConfig()

	partial := oidckit.NewHTTPClient(httpclient.Config{AllowTLS12: true}, nil, nil)
	if partial.Timeout != def.Timeout {
		t.Fatalf("partial AllowTLS12 client Timeout = %v, want default %v", partial.Timeout, def.Timeout)
	}

	negative := oidckit.NewHTTPClient(httpclient.Config{Timeout: -1 * time.Second}, nil, nil)
	if negative.Timeout != def.Timeout {
		t.Fatalf("negative timeout client Timeout = %v, want default %v", negative.Timeout, def.Timeout)
	}

	custom := oidckit.NewHTTPClient(httpclient.Config{Timeout: 75 * time.Millisecond}, nil, nil)
	if custom.Timeout != 75*time.Millisecond {
		t.Fatalf("custom timeout client Timeout = %v, want 75ms", custom.Timeout)
	}

	// Verify redirects are still blocked and partial timeout bounds stalled responses.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/other", http.StatusFound)
	}))
	t.Cleanup(redirSrv.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, redirSrv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := partial.Do(req)
	if err != nil {
		t.Fatalf("partial.Do(redirect): %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected redirect to be blocked with 302, got %d", resp.StatusCode)
	}
}

func rsaTestJWK(kid string, pub *rsa.PublicKey) map[string]any {
	var eBuf [4]byte
	binary.BigEndian.PutUint32(eBuf[:], uint32(pub.E))
	eTrimmed := eBuf[:]
	for len(eTrimmed) > 1 && eTrimmed[0] == 0 {
		eTrimmed = eTrimmed[1:]
	}
	return map[string]any{
		"kty": "RSA",
		"alg": oidc.RS256,
		"use": "sig",
		"kid": kid,
		"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(eTrimmed),
	}
}

func signRSAJWT(t *testing.T, priv *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdrBytes, err := json.Marshal(map[string]string{"alg": oidc.RS256, "typ": "JWT", "kid": kid})
	if err != nil {
		t.Fatal(err)
	}
	claimBytes, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	signingInput := b64(hdrBytes) + "." + b64(claimBytes)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join([]string{signingInput, b64(sig)}, ".")
}
