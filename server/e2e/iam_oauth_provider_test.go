package e2e_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam"
	"github.com/felinics/memoh/v2/server/kernel/config"
)

const (
	testOAuthClientID     = "test-iam"
	testOAuthClientSecret = "test-iam-provider-secret"
	testAppleTeam         = "test-apple-team"
	testAppleKID          = "test-apple-key"
)

type testOAuthClaims struct {
	Subject, Email, Name string
	Verified             any
	Groups               []string
	WrongNonce           bool
}

type oauthFixtureIDToken struct {
	Audience      string   `json:"aud"`
	Email         string   `json:"email"`
	EmailVerified any      `json:"email_verified"` // Apple supplies a string; other providers supply a boolean.
	ExpiresAt     int64    `json:"exp"`
	Groups        []string `json:"groups"`
	IssuedAt      int64    `json:"iat"`
	Issuer        string   `json:"iss"`
	Name          string   `json:"name"`
	Nonce         string   `json:"nonce"`
	Subject       string   `json:"sub"`
}

type oauthFixtureTokenResponse struct {
	AccessToken string `json:"access_token"`
	IDToken     string `json:"id_token,omitempty"`
	TokenType   string `json:"token_type"`
}

type oauthFixtureJWK struct {
	Algorithm string `json:"alg"`
	Exponent  string `json:"e"`
	KeyID     string `json:"kid"`
	KeyType   string `json:"kty"`
	Modulus   string `json:"n"`
	Use       string `json:"use"`
}

type testOAuthGrant struct {
	provider, challenge, nonce, redirect string
	claims                               testOAuthClaims
}

type testOAuthProvider struct {
	url      string
	rsaKey   *rsa.PrivateKey
	appleKey *ecdsa.PrivateKey
	grants   sync.Map
	calls    atomic.Int32
}

func newTestOAuthProvider(t *testing.T, cfg *iam.Config) *testOAuthProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	apple, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(apple)
	if err != nil {
		t.Fatal(err)
	}
	p := &testOAuthProvider{rsaKey: key, appleKey: apple}
	server := httptest.NewTestServer(t, http.HandlerFunc(p.serve))
	server.Start()
	// No request is sent until the assembling test receives the completed fixture.
	p.url = server.URL
	cfg.OAuth.Google = iam.OIDCProviderConfig{Enabled: true, IssuerURL: p.url + "/google", ClientID: testOAuthClientID, ClientSecret: config.NewSecret(testOAuthClientSecret)}
	cfg.OAuth.Apple = iam.AppleOAuthConfig{
		Enabled: true, IssuerURL: p.url + "/apple", ClientID: testOAuthClientID, TeamID: testAppleTeam,
		KeyID: testAppleKID, PrivateKeyPEM: config.NewSecret(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))),
	}
	cfg.OAuth.GitHub = iam.GitHubOAuthConfig{
		Enabled: true, AuthURL: p.url + "/github/authorize", TokenURL: p.url + "/github/token", APIBaseURL: p.url + "/github",
		ClientID: testOAuthClientID, ClientSecret: config.NewSecret(testOAuthClientSecret),
	}
	return p
}

func (p *testOAuthProvider) grant(t *testing.T, provider string, loc *url.URL, redirect string, claims testOAuthClaims) (string, string) {
	t.Helper()
	q := loc.Query()
	if want := p.url + "/" + provider + "/authorize"; loc.Scheme+"://"+loc.Host+loc.Path != want {
		t.Fatalf("authorization endpoint = %s, want %s", loc.Path, want)
	}
	if q.Get("redirect_uri") != redirect || q.Get("client_id") != testOAuthClientID || q.Get("response_type") != "code" ||
		q.Get("code_challenge_method") != "S256" || len(q.Get("code_challenge")) != 43 || len(q.Get("state")) != 32 ||
		(provider != "github" && len(q.Get("nonce")) != 32) {
		t.Fatal("authorization URL was missing expected OAuth protections")
	}
	if provider == "apple" && (q.Get("response_mode") != "form_post" || q.Get("scope") != "openid email name") {
		t.Fatal("incorrect Apple authorization parameters")
	}
	code := uuid.NewV4().String()
	p.grants.Store(code, testOAuthGrant{provider: provider, challenge: q.Get("code_challenge"), nonce: q.Get("nonce"), redirect: redirect, claims: claims})
	return q.Get("state"), code
}

func (p *testOAuthProvider) serve(w http.ResponseWriter, r *http.Request) {
	provider, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	// Derive from the loopback listener URL used in discovery and in the token issuer.
	issuer := "http://" + r.Host + "/" + provider
	switch path {
	case ".well-known/openid-configuration":
		writeOAuthFixtureJSON(w, struct {
			AuthorizationEndpoint string   `json:"authorization_endpoint"`
			SigningAlgorithms     []string `json:"id_token_signing_alg_values_supported"`
			Issuer                string   `json:"issuer"`
			JWKSURI               string   `json:"jwks_uri"`
			TokenEndpoint         string   `json:"token_endpoint"`
		}{issuer + "/authorize", []string{"RS256"}, issuer, issuer + "/jwks", issuer + "/token"})
	case "jwks":
		key := p.rsaKey.PublicKey
		enc := base64.RawURLEncoding.EncodeToString
		writeOAuthFixtureJSON(w, struct {
			Keys []oauthFixtureJWK `json:"keys"`
		}{[]oauthFixtureJWK{{KeyType: "RSA", KeyID: "test-rsa", Algorithm: "RS256", Use: "sig", Modulus: enc(key.N.Bytes()), Exponent: enc(big.NewInt(int64(key.E)).Bytes())}}})
	case "token":
		p.exchange(w, r, provider, issuer)
	case "user", "user/emails":
		p.githubAPI(w, r, path)
	default:
		http.NotFound(w, r)
	}
}

func (p *testOAuthProvider) exchange(w http.ResponseWriter, r *http.Request, provider, issuer string) {
	p.calls.Add(1)
	if r.Method != http.MethodPost || r.ParseForm() != nil {
		http.Error(w, "invalid token request", http.StatusBadRequest)
		return
	}
	code := r.PostForm.Get("code")
	raw, ok := p.grants.Load(code)
	verifier := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if !ok {
		http.Error(w, "unknown code", http.StatusBadRequest)
		return
	}
	grant, ok := raw.(testOAuthGrant)
	if !ok || provider != grant.provider || r.PostForm.Get("redirect_uri") != grant.redirect || r.PostForm.Get("grant_type") != "authorization_code" ||
		base64.RawURLEncoding.EncodeToString(verifier[:]) != grant.challenge || !p.validClient(r, provider) {
		http.Error(w, "invalid client or PKCE verifier", http.StatusBadRequest)
		return
	}
	if provider == "github" {
		writeOAuthFixtureJSON(w, oauthFixtureTokenResponse{AccessToken: code, TokenType: "Bearer"})
		return
	}
	p.grants.Delete(code)
	nonce := grant.nonce
	if grant.claims.WrongNonce {
		nonce = "wrong-nonce"
	}
	now := time.Now()
	token := p.signIDToken(oauthFixtureIDToken{
		Issuer: issuer, Audience: testOAuthClientID, Subject: grant.claims.Subject, Nonce: nonce,
		Email: grant.claims.Email, EmailVerified: grant.claims.Verified, Name: grant.claims.Name, Groups: grant.claims.Groups,
		IssuedAt: now.Unix(), ExpiresAt: now.Add(time.Minute).Unix(),
	})
	if token == "" {
		http.Error(w, "could not sign ID token", http.StatusInternalServerError)
		return
	}
	writeOAuthFixtureJSON(w, oauthFixtureTokenResponse{AccessToken: "unused-oidc-access-token", TokenType: "Bearer", IDToken: token})
}

func (p *testOAuthProvider) validClient(r *http.Request, provider string) bool {
	id, secret, hasBasic := r.BasicAuth()
	if !hasBasic {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id != testOAuthClientID {
		return false
	}
	if provider != "apple" {
		return secret == testOAuthClientSecret
	}
	return !hasBasic && p.validAppleSecret(secret)
}

func (p *testOAuthProvider) signIDToken(claims oauthFixtureIDToken) string {
	body, err := json.Marshal(claims)
	if err != nil {
		return ""
	}
	encode := base64.RawURLEncoding.EncodeToString
	input := encode([]byte(`{"alg":"RS256","kid":"test-rsa"}`)) + "." + encode(body)
	digest := sha256.Sum256([]byte(input))
	signed, err := rsa.SignPKCS1v15(rand.Reader, p.rsaKey, crypto.SHA256, digest[:])
	if err != nil {
		return ""
	}
	return input + "." + encode(signed)
}

func (p *testOAuthProvider) validAppleSecret(secret string) bool {
	parts := strings.Split(secret, ".")
	if len(parts) != 3 {
		return false
	}
	decode := base64.RawURLEncoding.DecodeString
	header, err := decode(parts[0])
	if err != nil {
		return false
	}
	payload, err := decode(parts[1])
	if err != nil {
		return false
	}
	sig, err := decode(parts[2])
	if err != nil || len(sig) != 64 {
		return false
	}
	var h struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	var claims struct {
		Iss string `json:"iss"`
		Sub string `json:"sub"`
		Aud string `json:"aud"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
	}
	if json.Unmarshal(header, &h) != nil || json.Unmarshal(payload, &claims) != nil {
		return false
	}
	if h.Alg != "ES256" || h.Kid != testAppleKID || claims.Iss != testAppleTeam || claims.Sub != testOAuthClientID ||
		claims.Aud != "https://appleid.apple.com" || claims.Exp-claims.Iat != 300 || claims.Iat < time.Now().Add(-10*time.Second).Unix() || claims.Iat > time.Now().Unix() {
		return false
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	return ecdsa.Verify(&p.appleKey.PublicKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
}

func (p *testOAuthProvider) githubAPI(w http.ResponseWriter, r *http.Request, path string) {
	raw, ok := p.grants.Load(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if !ok {
		http.Error(w, "missing access token", http.StatusUnauthorized)
		return
	}
	grant, ok := raw.(testOAuthGrant)
	if !ok || grant.provider != "github" || r.Method != http.MethodGet {
		http.Error(w, "invalid access token", http.StatusUnauthorized)
		return
	}
	if path == "user" {
		writeOAuthFixtureJSON(w, struct {
			Email string         `json:"email"`
			ID    jsontext.Value `json:"id"`
			Login string         `json:"login"`
			Name  string         `json:"name"`
		}{"untrusted-profile@example.com", jsontext.Value(grant.claims.Subject), "test-handle", grant.claims.Name})
		return
	}
	writeOAuthFixtureJSON(w, []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified any    `json:"verified"`
	}{
		{Email: "non-primary@example.com", Verified: true},
		{Email: grant.claims.Email, Primary: true, Verified: grant.claims.Verified},
	})
}

func writeOAuthFixtureJSON(w http.ResponseWriter, value any) {
	payload, err := json.Marshal(value)
	if err != nil {
		http.Error(w, "marshal fixture json", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(payload)
}
