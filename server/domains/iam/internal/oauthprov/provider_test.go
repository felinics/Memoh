package oauthprov

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

func TestAppleClientSecretCanonicalJSONAndHints(t *testing.T) {
	t.Parallel()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := NewApple(AppleConfig{
		ClientID:   "client",
		TeamID:     "team",
		KeyID:      "key",
		PrivateKey: key,
	})
	if p.CallbackMethod() != http.MethodPost || !p.AllowsCrossSitePost() || !p.AllowsAutoLink() {
		t.Fatalf("unexpected Apple capabilities: method=%s crossSite=%v autoLink=%v", p.CallbackMethod(), p.AllowsCrossSitePost(), p.AllowsAutoLink())
	}
	hints := p.ExtractCallbackHints(map[string]string{
		"user": `{"name":{"firstName":"Ada","lastName":"Lovelace"}}`,
	})
	if hints[iamspi.CallbackHintDisplayName] != "Ada Lovelace" {
		t.Fatalf("ExtractCallbackHints = %v, want Ada Lovelace", hints)
	}

	secret, err := p.clientSecret(time.Unix(1234, 0))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(secret, ".")
	if len(parts) != 3 {
		t.Fatal("expected three JWT segments")
	}
	for i, want := range []string{
		`{"alg":"ES256","kid":"key"}`,
		`{"aud":"https://appleid.apple.com","exp":1534,"iat":1234,"iss":"team","sub":"client"}`,
	} {
		got, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil || string(got) != want {
			t.Fatalf("JWT segment %d changed: got %q, err=%v", i, got, err)
		}
	}
}

func TestOIDCAllowsDecoupledAuthorizeOriginForCognitoEntra(t *testing.T) {
	t.Parallel()

	var srv *httptest.Server
	srv = httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/.well-known/openid-configuration" {
			writeTestJSON(t, w, map[string]any{
				"issuer":                 srv.URL,
				"authorization_endpoint": "https://login.hosted-domain.example/oauth2/authorize",
				"token_endpoint":         srv.URL + "/token",
				"jwks_uri":               srv.URL + "/jwks",
			})
			return
		}
		http.NotFound(w, r)
	}))
	srv.Start()

	// Without explicit AllowedAuthorizeOrigins, cross-origin authorize endpoint is rejected.
	strict := NewOIDC(OIDCConfig{
		Name:        "oidc",
		Plane:       iamspi.IdentityPlaneCustomer,
		Issuer:      srv.URL,
		ClientID:    "cid",
		RedirectURL: "https://app.example.com/callback",
	})
	if _, err := strict.AuthURL(t.Context(), "s", "v", "n"); err == nil {
		t.Fatal("expected unconfigured cross-origin authorize endpoint to be rejected")
	}

	// With explicit AllowedAuthorizeOrigins (e.g. Cognito/Entra), cross-origin authorize endpoint succeeds.
	configured := NewOIDC(OIDCConfig{
		Name:                    "oidc",
		Plane:                   iamspi.IdentityPlaneCustomer,
		Issuer:                  srv.URL,
		ClientID:                "cid",
		RedirectURL:             "https://app.example.com/callback",
		GroupsClaim:             "cognito:groups",
		AllowedAuthorizeOrigins: []string{"https://login.hosted-domain.example"},
	})
	authURL, err := configured.AuthURL(t.Context(), "s", "v", "n")
	if err != nil {
		t.Fatalf("AuthURL with AllowedAuthorizeOrigins failed: %v", err)
	}
	if !strings.HasPrefix(authURL, "https://login.hosted-domain.example/oauth2/authorize?") {
		t.Fatalf("unexpected authURL: %q", authURL)
	}
}

func TestExternalHTTPClientSuppressesTraceparentAndRecordsDuration(t *testing.T) {
	t.Parallel()

	var (
		gotTraceparent string
		gotTracestate  string
	)
	var srv *httptest.Server
	srv = httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gotTraceparent == "" {
			gotTraceparent = r.Header.Get("Traceparent")
		}
		if gotTracestate == "" {
			gotTracestate = r.Header.Get("Tracestate")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			writeTestJSON(t, w, map[string]any{
				"issuer":                 srv.URL,
				"authorization_endpoint": srv.URL + "/auth",
				"token_endpoint":         srv.URL + "/token",
				"jwks_uri":               srv.URL + "/jwks",
			})
		case "/token":
			writeTestJSON(t, w, map[string]any{
				"access_token": "gho_test_token",
				"token_type":   "bearer",
			})
		case "/user":
			writeTestJSON(t, w, map[string]any{
				"id":    12345,
				"login": "octocat",
				"name":  "Octo Cat",
			})
		case "/user/emails":
			writeTestJSON(t, w, []map[string]any{
				{"email": "octo@example.com", "primary": true, "verified": true},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	srv.Start()

	prov := telemetrytest.NewProviders(t)

	ctx, parentSpan := prov.TracerProvider.Tracer("test").Start(t.Context(), "parent")
	defer parentSpan.End()

	oidcClient := NewOIDC(OIDCConfig{
		Name:               "google",
		Plane:              iamspi.IdentityPlaneCustomer,
		Issuer:             srv.URL,
		ClientID:           "cid",
		RedirectURL:        "https://app.example.com/callback",
		AuthoritativeEmail: true,
		AllowsAutoLink:     true,
		MeterProvider:      prov.MeterProvider,
		TracerProvider:     prov.TracerProvider,
	})
	if _, err := oidcClient.AuthURL(ctx, "state1", "verifier1", "nonce1"); err != nil {
		t.Fatalf("AuthURL failed: %v", err)
	}
	if gotTraceparent != "" || gotTracestate != "" {
		t.Fatalf("SECURITY LEAK: outbound OAuth request leaked trace headers traceparent=%q tracestate=%q", gotTraceparent, gotTracestate)
	}

	ghClient := NewGitHub(GitHubConfig{
		ClientID:       "cid",
		RedirectURL:    "https://app.example.com/callback",
		Endpoint:       oauth2.Endpoint{AuthURL: srv.URL + "/auth", TokenURL: srv.URL + "/token"},
		APIBaseURL:     srv.URL,
		MeterProvider:  prov.MeterProvider,
		TracerProvider: prov.TracerProvider,
	})
	if ghClient.AllowsAutoLink() || ghClient.AuthoritativeEmail() {
		t.Fatal("GitHub must never allow authoritative email auto-link")
	}
	id, err := ghClient.Exchange(ctx, "code1", "verifier1", "nonce1")
	if err != nil {
		t.Fatalf("GitHub Exchange failed: %v", err)
	}
	if id.Subject != "12345" || id.Email != "octo@example.com" || !id.EmailVerified || id.AuthoritativeEmail {
		t.Fatalf("unexpected GitHub identity: %+v", id)
	}

	if !prov.HasMetric(t, metricOAuthProviderLatency) {
		t.Fatalf("expected %s histogram to be recorded", metricOAuthProviderLatency)
	}
}

func TestOIDCSigningAlgorithmHardening(t *testing.T) {
	t.Parallel()

	defaults := DefaultAllowedSigningAlgs()
	if slices.Contains(defaults, oidc.ES256) || slices.Contains(defaults, oidc.EdDSA) {
		t.Fatalf("DefaultAllowedSigningAlgs must exclude ES256 and EdDSA, got %v", defaults)
	}
	for _, want := range []string{oidc.RS384, oidc.RS512, oidc.PS384, oidc.PS512, oidc.ES384, oidc.ES512, oidc.RS256} {
		if !slices.Contains(defaults, want) {
			t.Fatalf("DefaultAllowedSigningAlgs missing %s: %v", want, defaults)
		}
	}

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p384Key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p256Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	jwksPayload := map[string]any{
		"keys": []map[string]any{
			rsaJWK("k-rsa", &rsaKey.PublicKey),
			ecJWK(t, "k-p384", "P-384", &p384Key.PublicKey),
			ecJWK(t, "k-p256", "P-256", &p256Key.PublicKey),
			edJWK("k-ed", edPub),
		},
	}

	var srv *httptest.Server
	srv = httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			writeTestJSON(t, w, map[string]any{
				"issuer":                                srv.URL,
				"authorization_endpoint":                srv.URL + "/auth",
				"token_endpoint":                        srv.URL + "/token",
				"jwks_uri":                              srv.URL + "/jwks",
				"id_token_signing_alg_values_supported": []string{oidc.RS384, oidc.ES384, oidc.RS256, oidc.ES256, oidc.EdDSA},
			})
		case "/jwks":
			writeTestJSON(t, w, jwksPayload)
		case "/token":
			if parseErr := r.ParseForm(); parseErr != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			alg := r.FormValue("code")
			idToken := signTestIDToken(t, srv.URL, "cid", "nonce-1", alg, rsaKey, p384Key, p256Key, edPriv)
			writeTestJSON(t, w, map[string]any{
				"access_token": "at_1",
				"token_type":   "bearer",
				"id_token":     idToken,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	srv.Start()

	defaultOIDC := NewOIDC(OIDCConfig{
		Name:               "customer_oidc",
		Plane:              iamspi.IdentityPlaneCustomer,
		Issuer:             srv.URL,
		ClientID:           "cid",
		RedirectURL:        "https://app.example.com/callback",
		AuthoritativeEmail: true,
	})

	for _, allowed := range []string{oidc.RS384, oidc.ES384, oidc.RS256} {
		id, exchErr := defaultOIDC.Exchange(t.Context(), allowed, "verifier", "nonce-1")
		if exchErr != nil {
			t.Fatalf("default OIDC Exchange(%s) unexpectedly failed: %v", allowed, exchErr)
		}
		if id.Subject != "sub-1" || id.Email != "alice@example.com" || !id.EmailVerified || !id.AuthoritativeEmail {
			t.Fatalf("unexpected identity for %s: %+v", allowed, id)
		}
	}

	for _, disallowed := range []string{oidc.ES256, oidc.EdDSA} {
		if _, exchErr := defaultOIDC.Exchange(t.Context(), disallowed, "verifier", "nonce-1"); exchErr == nil {
			t.Fatalf("expected default OIDC Exchange(%s) to be rejected", disallowed)
		}
	}

	// Explicit operator override permits ES256 when explicitly opted in.
	overrideOIDC := NewOIDC(OIDCConfig{
		Name:               "legacy_oidc",
		Plane:              iamspi.IdentityPlaneCustomer,
		Issuer:             srv.URL,
		ClientID:           "cid",
		RedirectURL:        "https://app.example.com/callback",
		AllowedSigningAlgs: []string{oidc.ES256},
	})
	if _, exchErr := overrideOIDC.Exchange(t.Context(), oidc.ES256, "verifier", "nonce-1"); exchErr != nil {
		t.Fatalf("override OIDC Exchange(ES256) failed: %v", exchErr)
	}
	if _, exchErr := overrideOIDC.Exchange(t.Context(), oidc.EdDSA, "verifier", "nonce-1"); exchErr == nil {
		t.Fatal("expected override OIDC Exchange(EdDSA) to be rejected")
	}

	// Apple OIDC verifier also enforces DefaultAllowedSigningAlgs (accepts RS256, rejects ES256/EdDSA).
	appleKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	appleClient := NewApple(AppleConfig{
		Issuer:      srv.URL,
		ClientID:    "cid",
		RedirectURL: "https://app.example.com/callback",
		TeamID:      "TEAM123",
		KeyID:       "KEY123",
		PrivateKey:  appleKey,
	})
	if _, exchErr := appleClient.Exchange(t.Context(), oidc.RS256, "verifier", "nonce-1"); exchErr != nil {
		t.Fatalf("Apple Exchange(RS256) failed: %v", exchErr)
	}
	for _, disallowed := range []string{oidc.ES256, oidc.EdDSA} {
		if _, exchErr := appleClient.Exchange(t.Context(), disallowed, "verifier", "nonce-1"); exchErr == nil {
			t.Fatalf("expected Apple Exchange(%s) to be rejected under defaults", disallowed)
		}
	}
}

func TestOIDCVerifyIDToken(t *testing.T) {
	t.Parallel()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p384Key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p256Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwksPayload := map[string]any{
		"keys": []map[string]any{
			rsaJWK("k-rsa", &rsaKey.PublicKey),
			ecJWK(t, "k-p384", "P-384", &p384Key.PublicKey),
			ecJWK(t, "k-p256", "P-256", &p256Key.PublicKey),
			edJWK("k-ed", edPub),
		},
	}

	var srv *httptest.Server
	srv = httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			writeTestJSON(t, w, map[string]any{
				"issuer":                                srv.URL,
				"authorization_endpoint":                srv.URL + "/auth",
				"token_endpoint":                        srv.URL + "/token",
				"jwks_uri":                              srv.URL + "/jwks",
				"id_token_signing_alg_values_supported": []string{oidc.RS256, oidc.ES384, oidc.ES256, oidc.EdDSA},
			})
		case "/jwks":
			writeTestJSON(t, w, jwksPayload)
		default:
			http.NotFound(w, r)
		}
	}))
	srv.Start()

	now := time.Now().UTC()
	p := NewOIDC(OIDCConfig{
		Name:               "google",
		Plane:              iamspi.IdentityPlaneCustomer,
		Issuer:             srv.URL,
		ClientID:           "google-cid",
		RedirectURL:        "https://app.example.com/callback",
		AuthoritativeEmail: true,
		AllowsAutoLink:     true,
		Now:                func() time.Time { return now },
	})
	if p.ClientID() != "google-cid" {
		t.Fatalf("ClientID() = %q, want google-cid", p.ClientID())
	}

	// Valid RS256 ID token with matching nonce succeeds.
	validToken := signTestIDToken(t, srv.URL, "google-cid", "expected-nonce", oidc.RS256, rsaKey, p384Key, p256Key, edPriv)
	ident, err := p.VerifyIDToken(t.Context(), validToken, "expected-nonce")
	if err != nil {
		t.Fatalf("VerifyIDToken(valid) failed: %v", err)
	}
	if ident.Issuer != srv.URL || ident.Subject != "sub-1" || ident.Email != "alice@example.com" ||
		ident.DisplayName != "Alice" || !ident.EmailVerified || !ident.AuthoritativeEmail {
		t.Fatalf("unexpected VerifyIDToken identity: %+v", ident)
	}

	// Mismatched nonce is rejected.
	if _, err := p.VerifyIDToken(t.Context(), validToken, "wrong-nonce"); err == nil {
		t.Fatal("expected VerifyIDToken to reject mismatched nonce")
	}
	// Empty nonce or empty token is rejected.
	if _, err := p.VerifyIDToken(t.Context(), validToken, ""); err == nil {
		t.Fatal("expected VerifyIDToken to reject empty nonce")
	}
	if _, err := p.VerifyIDToken(t.Context(), "", "expected-nonce"); err == nil {
		t.Fatal("expected VerifyIDToken to reject empty token")
	}
	// Wrong audience is rejected.
	wrongAud := signTestIDToken(t, srv.URL, "other-client", "expected-nonce", oidc.RS256, rsaKey, p384Key, p256Key, edPriv)
	if _, err := p.VerifyIDToken(t.Context(), wrongAud, "expected-nonce"); err == nil {
		t.Fatal("expected VerifyIDToken to reject wrong audience")
	}
	// Disallowed algorithm (ES256) is rejected.
	es256Token := signTestIDToken(t, srv.URL, "google-cid", "expected-nonce", oidc.ES256, rsaKey, p384Key, p256Key, edPriv)
	if _, err := p.VerifyIDToken(t.Context(), es256Token, "expected-nonce"); err == nil {
		t.Fatal("expected VerifyIDToken to reject ES256 under default allowed algs")
	}
	// Expired token is rejected when clock advances past exp.
	now = now.Add(20 * time.Minute)
	if _, err := p.VerifyIDToken(t.Context(), validToken, "expected-nonce"); err == nil {
		t.Fatal("expected VerifyIDToken to reject expired token")
	}
}

func rsaJWK(kid string, pub *rsa.PublicKey) map[string]any {
	var eBuf [4]byte
	binary.BigEndian.PutUint32(eBuf[:], uint32(pub.E)) // #nosec G115 -- standard small RSA public exponent.
	eTrimmed := eBuf[:]
	for len(eTrimmed) > 1 && eTrimmed[0] == 0 {
		eTrimmed = eTrimmed[1:]
	}
	return map[string]any{
		"kty": "RSA",
		"kid": kid,
		"use": "sig",
		"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(eTrimmed),
	}
}

func ecJWK(t *testing.T, kid, crv string, pub *ecdsa.PublicKey) map[string]any {
	t.Helper()
	uncompressed, err := pub.Bytes()
	if err != nil {
		t.Fatalf("ecdsa.PublicKey.Bytes: %v", err)
	}
	coordLen := (len(uncompressed) - 1) / 2
	x := uncompressed[1 : 1+coordLen]
	y := uncompressed[1+coordLen:]
	return map[string]any{
		"kty": "EC",
		"kid": kid,
		"use": "sig",
		"crv": crv,
		"x":   base64.RawURLEncoding.EncodeToString(x),
		"y":   base64.RawURLEncoding.EncodeToString(y),
	}
}

func edJWK(kid string, pub ed25519.PublicKey) map[string]any {
	return map[string]any{
		"kty": "OKP",
		"kid": kid,
		"use": "sig",
		"crv": "Ed25519",
		"x":   base64.RawURLEncoding.EncodeToString(pub),
	}
}

func signTestIDToken(
	t *testing.T,
	issuer, aud, nonce, alg string,
	rsaKey *rsa.PrivateKey,
	p384Key, p256Key *ecdsa.PrivateKey,
	edKey ed25519.PrivateKey,
) string {
	t.Helper()

	var kid string
	switch alg {
	case oidc.RS256, oidc.RS384:
		kid = "k-rsa"
	case oidc.ES384:
		kid = "k-p384"
	case oidc.ES256:
		kid = "k-p256"
	case oidc.EdDSA:
		kid = "k-ed"
	default:
		t.Fatalf("unsupported test alg %q", alg)
	}

	now := time.Now().UTC()
	hdrBytes, err := json.Marshal(map[string]any{"alg": alg, "kid": kid, "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	claimsBytes, err := json.Marshal(map[string]any{
		"iss":            issuer,
		"sub":            "sub-1",
		"aud":            aud,
		"nonce":          nonce,
		"email":          "alice@example.com",
		"email_verified": true,
		"name":           "Alice",
		"iat":            now.Unix(),
		"exp":            now.Add(10 * time.Minute).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}

	b64 := base64.RawURLEncoding.EncodeToString
	signingInput := b64(hdrBytes) + "." + b64(claimsBytes)

	var sig []byte
	switch alg {
	case oidc.RS256:
		sum := sha256.Sum256([]byte(signingInput))
		sig, err = rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, sum[:])
	case oidc.RS384:
		sum := sha512.Sum384([]byte(signingInput))
		sig, err = rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA384, sum[:])
	case oidc.ES384:
		sum := sha512.Sum384([]byte(signingInput))
		r, s, signErr := ecdsa.Sign(rand.Reader, p384Key, sum[:])
		err = signErr
		if err == nil {
			sig = make([]byte, 96)
			r.FillBytes(sig[:48])
			s.FillBytes(sig[48:])
		}
	case oidc.ES256:
		sum := sha256.Sum256([]byte(signingInput))
		r, s, signErr := ecdsa.Sign(rand.Reader, p256Key, sum[:])
		err = signErr
		if err == nil {
			sig = make([]byte, 64)
			r.FillBytes(sig[:32])
			s.FillBytes(sig[32:])
		}
	case oidc.EdDSA:
		sig = ed25519.Sign(edKey, []byte(signingInput))
	}
	if err != nil {
		t.Fatalf("sign %s JWT: %v", alg, err)
	}
	return signingInput + "." + b64(sig)
}

func writeTestJSON(t *testing.T, w http.ResponseWriter, payload any) {
	t.Helper()
	if err := json.MarshalWrite(w, payload); err != nil {
		t.Errorf("marshal test json: %v", err)
	}
}
