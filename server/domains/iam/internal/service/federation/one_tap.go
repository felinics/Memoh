package federation

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	providerGoogle                 = "google"
	rateLimitOneTapBegin           = "oauth.one_tap.begin"
	rateLimitOneTapComplete        = "oauth.one_tap.complete"
	oneTapBeginRateLimitMultiplier = 4
	oneTapSecretBytes              = 32
)

// BeginGoogleOneTap prepares a browser-bound nonce for Google One Tap (FedCM) sign-in.
// When a valid 32-byte raw-base64url existingSecret is already present on the browser,
// it is reused so concurrent login tabs do not clobber each other's in-flight nonce.
func (s *Service) BeginGoogleOneTap(ctx context.Context, existingSecret, clientIP string) (public.GoogleOneTapConfig, error) {
	if err := s.rates.LimitPublicIPScaled(ctx, rateLimitOneTapBegin, clientIP, oneTapBeginRateLimitMultiplier); err != nil {
		return public.GoogleOneTapConfig{}, err
	}
	_, verifier, ok := s.googleOneTapProvider()
	if !ok {
		return public.GoogleOneTapConfig{Enabled: false}, nil
	}
	secret := strings.TrimSpace(existingSecret)
	if !isValidOneTapSecret(secret) {
		var err error
		secret, err = generateOneTapSecret()
		if err != nil {
			return public.GoogleOneTapConfig{}, err
		}
	}
	return public.GoogleOneTapConfig{
		Enabled:        true,
		ClientID:       strings.TrimSpace(verifier.ClientID()),
		Nonce:          oneTapNonceFromSecret(secret),
		BrowserBinding: secret,
	}, nil
}

// CompleteGoogleOneTap verifies a Google Identity Services ID token against the SHA-256 hash of
// the browser-bound ceremony secret and reuses the standard customer OAuth login pipeline.
func (s *Service) CompleteGoogleOneTap(ctx context.Context, in public.CompleteGoogleOneTapInput, acceptLang string) (public.LoginResult, error) {
	out, linkRequired, err := s.completeGoogleOneTap(ctx, in, acceptLang)
	method := metrics.AuthnMethodOAuthPrefix + providerGoogle
	if linkRequired {
		s.metrics.RecordAuthnAttempt(ctx, method, metrics.OutcomeLinkRequired)
	} else {
		s.metrics.RecordAuthnResult(ctx, method, out.Outcome, err)
	}
	return out, err
}

func (s *Service) completeGoogleOneTap(ctx context.Context, in public.CompleteGoogleOneTapInput, acceptLang string) (public.LoginResult, bool, error) {
	if err := s.rates.LimitPublicRequest(ctx, rateLimitOneTapComplete, in.ClientIP, ""); err != nil {
		return public.LoginResult{}, false, err
	}
	provider, verifier, ok := s.googleOneTapProvider()
	if !ok {
		return public.LoginResult{}, false, domain.AuthMethodDisabled("Google One Tap is not enabled")
	}
	secret := strings.TrimSpace(in.BrowserBinding)
	if !isValidOneTapSecret(secret) {
		return public.LoginResult{}, false, oauthInvalidState()
	}
	credential := strings.TrimSpace(in.Credential)
	if credential == "" {
		return public.LoginResult{}, false, domain.FieldError("credential", apperr.ViolationRequired, "credential is required")
	}
	expectedNonce := oneTapNonceFromSecret(secret)
	ext, err := verifier.VerifyIDToken(ctx, credential, expectedNonce)
	if err != nil {
		return public.LoginResult{}, false, wrapOAuthExchangeError(err)
	}
	ext, err = normalizeExternalIdentity(ext, "")
	if err != nil {
		return public.LoginResult{}, false, err
	}
	stateRow := ports.OAuthState{
		Plane:            oauthPlaneCustomer,
		Provider:         provider.Name(),
		Intent:           oauthIntentLogin,
		InviteToken:      strings.TrimSpace(in.TenantInvitationToken),
		SignupInviteCode: strings.TrimSpace(in.SignupInviteCode),
		ReturnTo:         "/",
		Locale:           s.locale.ResolveForAnonymousRequest(ctx, in.Locale, acceptLang),
	}
	res, err := s.completeCustomerOAuthLogin(ctx, provider, stateRow, ext, in.LoginClient)
	if err != nil {
		return public.LoginResult{}, false, err
	}
	if res.LinkRequired {
		return public.LoginResult{}, true, apperr.New(apperr.KindPermissionDenied, public.CodeOAuthLinkRequired, "sign in with your existing method first to link this provider")
	}
	return res.LoginResult, false, nil
}

func (s *Service) googleOneTapProvider() (iamspi.IdentityProvider, iamspi.IDTokenVerifier, bool) {
	if s == nil || !s.settings.GoogleOneTapEnabled || s.providers == nil {
		return nil, nil, false
	}
	provider, ok := s.providers.Lookup(iamspi.IdentityPlaneCustomer, providerGoogle)
	if !ok || provider == nil {
		return nil, nil, false
	}
	verifier, ok := provider.(iamspi.IDTokenVerifier)
	if !ok || verifier == nil || strings.TrimSpace(verifier.ClientID()) == "" {
		return nil, nil, false
	}
	return provider, verifier, true
}

func generateOneTapSecret() (string, error) {
	var buf [oneTapSecretBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate one tap nonce")
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

func isValidOneTapSecret(secret string) bool {
	if len(secret) != base64.RawURLEncoding.EncodedLen(oneTapSecretBytes) {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(secret)
	if err != nil || len(raw) != oneTapSecretBytes {
		return false
	}
	return base64.RawURLEncoding.EncodeToString(raw) == secret
}

func oneTapNonceFromSecret(secret string) string {
	sum := crypto.SHA256Sum(secret)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
