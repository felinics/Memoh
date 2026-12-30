package oidckit_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/oidckit"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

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

	synctest.Test(t, func(t *testing.T) {
		const (
			issuer = "https://issuer.example"
			peers  = 4
		)
		discoveryBody, err := json.Marshal(map[string]any{
			"issuer":                 issuer,
			"authorization_endpoint": issuer + "/authorize",
			"token_endpoint":         issuer + "/token",
			"jwks_uri":               issuer + "/jwks",
		})
		if err != nil {
			t.Fatal(err)
		}

		var (
			discoverHits atomic.Int32
			discoverOps  atomic.Int32
			reqCanceled  atomic.Bool
			started      = make(chan struct{})
			release      = make(chan struct{})
			startOnce    sync.Once
			releaseOnce  sync.Once
		)
		unlock := func() {
			releaseOnce.Do(func() { close(release) })
		}

		prov := oidckit.NewProvider(oidckit.Config{
			Issuer:      issuer,
			ClientID:    "cid",
			RedirectURL: "https://app.example.com/callback",
			HTTPClient: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path != "/.well-known/openid-configuration" {
						return &http.Response{
							StatusCode: http.StatusNotFound,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader("")),
						}, nil
					}
					discoverHits.Add(1)
					startOnce.Do(func() { close(started) })
					<-release
					if r.Context().Err() != nil {
						reqCanceled.Store(true)
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(bytes.NewReader(discoveryBody)),
					}, nil
				}),
			},
			OnOperation: func(_ context.Context, op string, _ error, _ time.Duration) {
				if op == oidckit.OpDiscover {
					discoverOps.Add(1)
				}
			},
		})

		type discoverResult struct {
			provider *oidc.Provider
			keySet   oidc.KeySet
			err      error
		}

		var wg sync.WaitGroup
		defer wg.Wait()
		defer unlock()

		ctx1, cancel1 := context.WithCancel(t.Context())
		defer cancel1()

		err1Ch := make(chan error, 1)
		wg.Go(func() {
			_, _, dErr := prov.Discover(ctx1)
			err1Ch <- dErr
		})

		synctest.Wait()
		select {
		case <-started:
		default:
			t.Fatal("expected discovery request to start before bubble settled")
		}

		peerResults := make([]discoverResult, peers)
		for i := range peers {
			wg.Go(func() {
				p, ks, dErr := prov.Discover(t.Context())
				peerResults[i] = discoverResult{provider: p, keySet: ks, err: dErr}
			})
		}

		// Deterministically wait until every peer has entered Discover and joined the in-flight singleflight.
		synctest.Wait()

		cancel1()
		synctest.Wait()
		select {
		case dErr := <-err1Ch:
			if !errors.Is(dErr, context.Canceled) {
				t.Fatalf("canceled caller err = %v, want context.Canceled", dErr)
			}
		default:
			t.Fatal("canceled caller did not unblock promptly while discovery remained in flight")
		}

		unlock()
		synctest.Wait()
		wg.Wait()

		var sharedProv *oidc.Provider
		var sharedKS oidc.KeySet
		for i, res := range peerResults {
			if res.err != nil {
				t.Fatalf("peer[%d] Discover failed after sibling cancel: %v", i, res.err)
			}
			if res.provider == nil || res.keySet == nil {
				t.Fatalf("peer[%d] returned nil provider or CachingKeySet", i)
			}
			if i == 0 {
				sharedProv, sharedKS = res.provider, res.keySet
			} else if res.provider != sharedProv || res.keySet != sharedKS {
				t.Fatalf("peer[%d] received distinct discovery cache instance", i)
			}
		}

		warmProv, warmKS, warmErr := prov.Discover(t.Context())
		if warmErr != nil {
			t.Fatalf("warm cache Discover failed: %v", warmErr)
		}
		if warmProv != sharedProv || warmKS != sharedKS {
			t.Fatal("warm cache Discover did not reuse cached provider and keySet")
		}
		if reqCanceled.Load() {
			t.Fatal("detached discovery HTTP request observed caller cancellation")
		}
		if hits := discoverHits.Load(); hits != 1 {
			t.Fatalf("discovery HTTP hits = %d, want 1", hits)
		}
		if ops := discoverOps.Load(); ops != 1 {
			t.Fatalf("discovery operation count = %d, want 1", ops)
		}
	})
}

func TestProviderDiscoverCompletionRaceNoDuplicateFetch(t *testing.T) {
	t.Parallel()

	const (
		issuer = "https://issuer.example"
		rounds = 64
		peers  = 16
	)
	discoveryBody, err := json.Marshal(map[string]any{
		"issuer":                 issuer,
		"authorization_endpoint": issuer + "/authorize",
		"token_endpoint":         issuer + "/token",
		"jwks_uri":               issuer + "/jwks",
	})
	if err != nil {
		t.Fatal(err)
	}

	for round := range rounds {
		var (
			discoverHits atomic.Int32
			discoverOps  atomic.Int32
			releasePeers = make(chan struct{})
			releaseOnce  sync.Once
			peersReady   sync.WaitGroup
			peersDone    sync.WaitGroup
		)
		triggerPeers := func() {
			releaseOnce.Do(func() { close(releasePeers) })
		}

		prov := oidckit.NewProvider(oidckit.Config{
			Issuer:      issuer,
			ClientID:    "cid",
			RedirectURL: "https://app.example.com/callback",
			HTTPClient: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path != "/.well-known/openid-configuration" {
						return &http.Response{
							StatusCode: http.StatusNotFound,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader("")),
						}, nil
					}
					discoverHits.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(bytes.NewReader(discoveryBody)),
					}, nil
				}),
			},
			OnOperation: func(_ context.Context, op string, _ error, _ time.Duration) {
				if op == oidckit.OpDiscover {
					discoverOps.Add(1)
					// Release peer wave right before Discover caches p.discovered and exits singleflight.
					triggerPeers()
				}
			},
		})

		type discoverResult struct {
			provider *oidc.Provider
			keySet   oidc.KeySet
			err      error
		}
		peerResults := make([]discoverResult, peers)
		peersReady.Add(peers)
		for i := range peers {
			peersDone.Go(func() {
				peersReady.Done()
				<-releasePeers
				p, ks, dErr := prov.Discover(t.Context())
				peerResults[i] = discoverResult{provider: p, keySet: ks, err: dErr}
			})
		}

		peersReady.Wait()
		leaderProv, leaderKS, leaderErr := prov.Discover(t.Context())
		triggerPeers()
		peersDone.Wait()

		if leaderErr != nil {
			t.Fatalf("round %d: leader Discover failed: %v", round, leaderErr)
		}
		if leaderProv == nil || leaderKS == nil {
			t.Fatalf("round %d: expected non-nil leader provider and keySet", round)
		}
		for i, res := range peerResults {
			if res.err != nil {
				t.Fatalf("round %d: peer[%d] Discover failed: %v", round, i, res.err)
			}
			if res.provider != leaderProv || res.keySet != leaderKS {
				t.Fatalf("round %d: peer[%d] received distinct discovery cache instance", round, i)
			}
		}
		if hits := discoverHits.Load(); hits != 1 {
			t.Fatalf("round %d: discovery HTTP hits = %d, want 1", round, hits)
		}
		if ops := discoverOps.Load(); ops != 1 {
			t.Fatalf("round %d: discovery operation count = %d, want 1", round, ops)
		}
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
