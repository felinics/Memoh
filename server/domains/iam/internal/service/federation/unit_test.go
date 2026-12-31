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
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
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
		ProviderName: "google",
		AuthEmail:    true,
		AutoLink:     true,
		clientID:     "google-web-client.apps.googleusercontent.com",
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

func TestResolveLinkedOAuthLoginSession(t *testing.T) {
	t.Parallel()

	strongLoginMFA := factor.MFAGate{
		Methods:         []string{shared.MethodPasskey, shared.MethodRecovery},
		RequireLoginMFA: true,
	}
	strongLoginMFADisabled := factor.MFAGate{
		Methods:         []string{shared.MethodPasskey, shared.MethodRecovery},
		RequireLoginMFA: false,
	}

	for _, tc := range []struct {
		name             string
		delegate         string
		provider         string
		defaultAssurance shared.SessionAssurance
		gate             factor.MFAGate
		wantChallenge    bool
		wantOpts         shared.SessionIssueOptions
	}{
		{
			name:             "no_strong_factor_interactive_oauth_preserves_initial_step_up",
			delegate:         "oidc",
			provider:         "oidc",
			defaultAssurance: shared.AssuranceAAL1WithStepUp,
			gate:             factor.MFAGate{RequireLoginMFA: true},
			wantChallenge:    false,
			wantOpts:         shared.SessionIssueOptions{Assurance: shared.AssuranceAAL1WithStepUp},
		},
		{
			name:             "no_strong_factor_one_tap_preserves_aal1_without_step_up",
			delegate:         "oidc",
			provider:         "google",
			defaultAssurance: shared.AssuranceAAL1,
			gate:             factor.MFAGate{},
			wantChallenge:    false,
			wantOpts:         shared.SessionIssueOptions{Assurance: shared.AssuranceAAL1},
		},
		{
			name:             "strong_factor_login_mfa_disabled_regular_oauth_issues_aal1_without_step_up_or_delegation",
			delegate:         "",
			provider:         "google",
			defaultAssurance: shared.AssuranceAAL1WithStepUp,
			gate:             strongLoginMFADisabled,
			wantChallenge:    false,
			wantOpts:         shared.SessionIssueOptions{Assurance: shared.AssuranceAAL1},
		},
		{
			name:             "strong_factor_login_mfa_disabled_delegated_oidc_issues_aal1_without_step_up_or_delegation_audit",
			delegate:         "oidc",
			provider:         "oidc",
			defaultAssurance: shared.AssuranceAAL1WithStepUp,
			gate:             strongLoginMFADisabled,
			wantChallenge:    false,
			wantOpts:         shared.SessionIssueOptions{Assurance: shared.AssuranceAAL1},
		},
		{
			name:             "mfa_required_delegation_disabled_challenges",
			delegate:         "",
			provider:         "oidc",
			defaultAssurance: shared.AssuranceAAL1WithStepUp,
			gate:             strongLoginMFA,
			wantChallenge:    true,
		},
		{
			name:             "mfa_required_matching_oidc_delegates_aal1_with_audit",
			delegate:         "oidc",
			provider:         "oidc",
			defaultAssurance: shared.AssuranceAAL1WithStepUp,
			gate:             strongLoginMFA,
			wantChallenge:    false,
			wantOpts: shared.SessionIssueOptions{
				Assurance:                 shared.AssuranceAAL1,
				DelegatedLoginMFAProvider: "oidc",
			},
		},
		{
			name:             "mfa_required_google_does_not_inherit_oidc_delegation",
			delegate:         "oidc",
			provider:         "google",
			defaultAssurance: shared.AssuranceAAL1WithStepUp,
			gate:             strongLoginMFA,
			wantChallenge:    true,
		},
		{
			name:             "mfa_required_github_does_not_inherit_oidc_delegation",
			delegate:         "oidc",
			provider:         "github",
			defaultAssurance: shared.AssuranceAAL1WithStepUp,
			gate:             strongLoginMFA,
			wantChallenge:    true,
		},
		{
			name:             "mfa_required_extension_provider_does_not_inherit_oidc_delegation",
			delegate:         "oidc",
			provider:         "corp_sso",
			defaultAssurance: shared.AssuranceAAL1WithStepUp,
			gate:             strongLoginMFA,
			wantChallenge:    true,
		},
		{
			name:             "mfa_required_empty_provider_never_delegates",
			delegate:         "oidc",
			provider:         "",
			defaultAssurance: shared.AssuranceAAL1WithStepUp,
			gate:             strongLoginMFA,
			wantChallenge:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc := New(Deps{Settings: shared.FederationSettings{LoginMFADelegate: tc.delegate}})
			gotChallenge, gotOpts := svc.resolveLinkedOAuthLoginSession(tc.provider, tc.defaultAssurance, tc.gate)
			if gotChallenge != tc.wantChallenge || gotOpts != tc.wantOpts {
				t.Fatalf("resolveLinkedOAuthLoginSession(%q, %v, %+v) = (%v, %+v), want (%v, %+v)",
					tc.provider, tc.defaultAssurance, tc.gate,
					gotChallenge, gotOpts, tc.wantChallenge, tc.wantOpts)
			}
		})
	}
}
