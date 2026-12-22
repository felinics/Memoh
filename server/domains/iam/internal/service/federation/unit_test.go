package federation

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type stubOneTapUnitProvider struct {
	iamtest.StubIdentityProvider
	mu             sync.Mutex
	clientID       string
	verifyIdentity iamspi.ExternalAuthIdentity
	verifyErr      error
}

func (p *stubOneTapUnitProvider) ClientID() string { return p.clientID }

func (p *stubOneTapUnitProvider) VerifyIDToken(_ context.Context, _, _ string) (iamspi.ExternalAuthIdentity, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.verifyErr != nil {
		return iamspi.ExternalAuthIdentity{}, p.verifyErr
	}
	return p.verifyIdentity, nil
}

func TestBeginGoogleOneTapDisabledReuseMintAndRateLimit(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	clock := shared.NewClock(func() time.Time { return now })
	provider := &stubOneTapUnitProvider{
		ProviderName:  "google",
		IdentityPlane: iamspi.IdentityPlaneCustomer,
		AuthEmail:     true,
		AutoLink:      true,
		clientID:      "google-web-client.apps.googleusercontent.com",
	}

	newSvc := func(enabled bool) (*Service, *redistest.FakeRateLimiter) {
		t.Helper()
		reg, err := iamspi.NewIdentityProviderRegistry(provider)
		if err != nil {
			t.Fatal(err)
		}
		limiter := redistest.NewFakeRateLimiter(true)
		ceremonies := store.NewCeremonyStore(redis.NewEphemeralStore(nil, redis.WithEphemeralClock(clock.Now)), clock.Now)
		rates := shared.NewRateGuard(limiter, nil, shared.RateLimitSettings{PublicPerIP: 20})
		svc := New(Deps{
			Ceremonies:            ceremonies,
			Providers:             reg,
			GoogleIDTokenVerifier: provider,
			Rates:                 rates,
			Clock:                 clock,
			Settings: shared.FederationSettings{
				StateTTL:            10 * time.Minute,
				GoogleOneTapEnabled: enabled,
			},
		})
		return svc, limiter
	}

	// Disabled flag returns Enabled=false without error.
	disabledSvc, _ := newSvc(false)
	disabledCfg, err := disabledSvc.BeginGoogleOneTap(t.Context(), "", "198.51.100.1")
	if err != nil || disabledCfg.Enabled || disabledCfg.ClientID != "" || disabledCfg.Nonce != "" {
		t.Fatalf("disabled BeginGoogleOneTap = (%+v, %v), want Enabled=false", disabledCfg, err)
	}
	_, err = disabledSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
		Credential:     "jwt",
		BrowserBinding: "binding",
		ClientIP:       "198.51.100.1",
	}, "en-US")
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeAuthMethodDisabled)

	// Enabled mints fresh 32-byte raw-base64url secret and SHA-256 nonce.
	svc, limiter := newSvc(true)
	first, err := svc.BeginGoogleOneTap(t.Context(), "", "198.51.100.2")
	if err != nil || !first.Enabled || first.ClientID != provider.clientID {
		t.Fatalf("first BeginGoogleOneTap = (%+v, %v)", first, err)
	}
	wantHash := sha256.Sum256([]byte(first.BrowserBinding))
	wantNonce := base64.RawURLEncoding.EncodeToString(wantHash[:])
	if first.Nonce != wantNonce {
		t.Fatalf("first.Nonce = %q, want sha256(secret) %q", first.Nonce, wantNonce)
	}

	// Valid existing secret is reused across concurrent tabs without clobbering while still active in CeremonyStore.
	reused, err := svc.BeginGoogleOneTap(t.Context(), first.BrowserBinding, "198.51.100.2")
	if err != nil || reused.BrowserBinding != first.BrowserBinding || reused.Nonce != first.Nonce {
		t.Fatalf("reused BeginGoogleOneTap = %+v (err=%v), want identical binding/nonce", reused, err)
	}

	// Forged 32-byte secret not issued by server is NOT reused; server mints a fresh tracked secret.
	forgedRaw := make([]byte, 32)
	for i := range forgedRaw {
		forgedRaw[i] = byte(i + 1)
	}
	forgedSecret := base64.RawURLEncoding.EncodeToString(forgedRaw)
	mintedInstead, err := svc.BeginGoogleOneTap(t.Context(), forgedSecret, "198.51.100.2")
	if err != nil || !mintedInstead.Enabled || mintedInstead.BrowserBinding == forgedSecret {
		t.Fatalf("forged BeginGoogleOneTap = (%+v, %v), want fresh server-issued secret", mintedInstead, err)
	}

	// Malformed existing secret is ignored and replaced with a fresh 32-byte secret.
	replaced, err := svc.BeginGoogleOneTap(t.Context(), "too-short", "198.51.100.2")
	if err != nil || !replaced.Enabled || replaced.BrowserBinding == "too-short" || len(replaced.BrowserBinding) != 43 {
		t.Fatalf("replaced BeginGoogleOneTap = (%+v, %v)", replaced, err)
	}

	// Rate limit enforced.
	limiter.SetAllow(false)
	_, err = svc.BeginGoogleOneTap(t.Context(), "", "198.51.100.2")
	_ = apperrtest.RequireKind(t, err, apperr.KindRateLimited)
}

func TestSanitizeExternalAvatarURLAndNormalizeExternalIdentity(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{
		"",
		"   ",
		"data:image/png;base64,AAAA",
		"http://insecure.example/avatar.png",
		"https://user:pass@cdn.example/avatar.png",
		"https://cdn.example/" + strings.Repeat("a", 2100),
		"javascript:alert(1)",
	} {
		if got := sanitizeExternalAvatarURL(bad); got != "" {
			t.Errorf("sanitizeExternalAvatarURL(%q) = %q, want empty", bad, got)
		}
	}

	const goodURL = "https://lh3.googleusercontent.com/a/alice-photo"
	if got := sanitizeExternalAvatarURL("  " + goodURL + "  "); got != goodURL {
		t.Errorf("sanitizeExternalAvatarURL(valid) = %q, want %q", got, goodURL)
	}

	// Missing subject fails with CodeOAuthInvalidIdentity.
	_, err := normalizeExternalIdentity(iamspi.ExternalAuthIdentity{Email: "alice@example.com"}, "Alice")
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeOAuthInvalidIdentity)

	// Invalid email fails with CodeOAuthInvalidIdentity.
	_, err = normalizeExternalIdentity(iamspi.ExternalAuthIdentity{Subject: "sub-1", Email: "not-an-email"}, "")
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeOAuthInvalidIdentity)

	// Valid identity normalizes email, falls back display name, and clears invalid avatar URL.
	norm, err := normalizeExternalIdentity(iamspi.ExternalAuthIdentity{
		Subject:   "  sub-1  ",
		Email:     "  Alice@Example.COM ",
		AvatarURL: "http://insecure.example/a.png",
	}, "  Fallback Name ")
	if err != nil {
		t.Fatalf("normalizeExternalIdentity failed: %v", err)
	}
	if norm.Subject != "sub-1" || norm.Email != "alice@example.com" || norm.DisplayName != "Fallback Name" || norm.AvatarURL != "" {
		t.Fatalf("normalizeExternalIdentity = %+v", norm)
	}
}
