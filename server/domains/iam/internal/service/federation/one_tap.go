package federation

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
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
	defaultOneTapTokenReplayTTL    = time.Hour
	maxOneTapTokenReplayTTL        = 24 * time.Hour
	oneTapTokenReplaySkewBuffer    = time.Minute
)

// BeginGoogleOneTap prepares a server-backed, browser-bound nonce for Google One Tap (FedCM) sign-in.
// When a valid 32-byte raw-base64url existingSecret still retains sufficient lifetime in CeremonyStore,
// it is reused via a read-only check so concurrent login tabs do not clobber each other or resurrect a consumed nonce.
func (s *Service) BeginGoogleOneTap(ctx context.Context, existingSecret, clientIP string) (public.GoogleOneTapConfig, error) {
	if err := s.rates.LimitPublicIPScaled(ctx, rateLimitOneTapBegin, clientIP, oneTapBeginRateLimitMultiplier); err != nil {
		return public.GoogleOneTapConfig{}, err
	}
	_, verifier, ok := s.googleOneTapProvider()
	if !ok {
		return public.GoogleOneTapConfig{Enabled: false}, nil
	}
	if s.ceremonies == nil {
		return public.GoogleOneTapConfig{}, shared.NotConfigured("ceremony store")
	}
	ttl := s.settings.StateTTLOrDefault()
	secret := strings.TrimSpace(existingSecret)
	reused := false
	if isValidOneTapSecret(secret) {
		digest := crypto.SHA256Sum(secret)
		refreshed, err := s.ceremonies.RefreshOneTapNonce(ctx, digest[:], ttl)
		if err != nil {
			return public.GoogleOneTapConfig{}, err
		}
		reused = refreshed
	}
	if !reused {
		var err error
		secret, err = generateOneTapSecret()
		if err != nil {
			return public.GoogleOneTapConfig{}, err
		}
		digest := crypto.SHA256Sum(secret)
		if saveErr := s.ceremonies.SaveOneTapNonce(ctx, digest[:], ttl); saveErr != nil {
			return public.GoogleOneTapConfig{}, saveErr
		}
	}
	return public.GoogleOneTapConfig{
		Enabled:        true,
		ClientID:       strings.TrimSpace(verifier.ClientID()),
		Nonce:          oneTapNonceFromSecret(secret),
		BrowserBinding: secret,
	}, nil
}

// CompleteGoogleOneTap atomically consumes the browser-bound One Tap nonce, verifies the Google
// Identity Services ID token, claims the token against replay through expiry, and issues an AAL1
// customer session (without initial step-up) via the standard OAuth login pipeline.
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
	if s.ceremonies == nil {
		return public.LoginResult{}, false, shared.NotConfigured("ceremony store")
	}
	ext, err := s.verifyAndClaimOneTapCredential(ctx, verifier, in.BrowserBinding, in.Credential)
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
	// One Tap relies on an existing browser Google session rather than interactive re-authentication,
	// so it strictly issues AAL1 without an initial step-up window.
	res, err := s.completeCustomerOAuthLogin(ctx, provider, stateRow, ext, in.LoginClient, shared.AssuranceAAL1)
	if err != nil {
		return public.LoginResult{}, false, err
	}
	if res.LinkRequired {
		return public.LoginResult{}, true, apperr.New(apperr.KindPermissionDenied, public.CodeOAuthLinkRequired, "sign in with your existing method first to link this provider")
	}
	return res.LoginResult, false, nil
}

func (s *Service) verifyAndClaimOneTapCredential(
	ctx context.Context,
	verifier iamspi.IDTokenVerifier,
	rawBinding, rawCredential string,
) (iamspi.ExternalAuthIdentity, error) {
	secret := strings.TrimSpace(rawBinding)
	if !isValidOneTapSecret(secret) {
		return iamspi.ExternalAuthIdentity{}, oauthInvalidState()
	}
	credential := strings.TrimSpace(rawCredential)
	if credential == "" {
		return iamspi.ExternalAuthIdentity{}, domain.FieldError("credential", apperr.ViolationRequired, "credential is required")
	}
	secretDigest := crypto.SHA256Sum(secret)
	consumed, err := s.ceremonies.ConsumeOneTapNonce(ctx, secretDigest[:])
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	if !consumed {
		return iamspi.ExternalAuthIdentity{}, oauthInvalidState()
	}
	ext, err := verifier.VerifyIDToken(ctx, credential, oneTapNonceFromSecret(secret))
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, wrapOAuthExchangeError(err)
	}
	ext, err = normalizeExternalIdentity(ext, "")
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	tokenDigest := oneTapTokenReplayDigest(ext, credential)
	claimed, err := s.ceremonies.ClaimOneTapToken(ctx, tokenDigest[:], s.oneTapTokenReplayTTL(ext.TokenExpiry))
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	if !claimed {
		return iamspi.ExternalAuthIdentity{}, oauthInvalidState()
	}
	return ext, nil
}

func oneTapTokenReplayDigest(ext iamspi.ExternalAuthIdentity, rawCredential string) [32]byte {
	if jti := strings.TrimSpace(ext.TokenID); jti != "" {
		return crypto.SHA256Sum("jti\x00" + strings.TrimSpace(ext.Issuer) + "\x00" + jti)
	}
	return crypto.SHA256Sum("raw\x00" + rawCredential)
}

func (s *Service) oneTapTokenReplayTTL(tokenExpiry time.Time) time.Duration {
	minTTL := s.settings.StateTTLOrDefault()
	if tokenExpiry.IsZero() {
		return max(defaultOneTapTokenReplayTTL, minTTL)
	}
	remaining := tokenExpiry.Sub(s.clock.Now()) + oneTapTokenReplaySkewBuffer
	if remaining < minTTL {
		return minTTL
	}
	if remaining > maxOneTapTokenReplayTTL {
		return maxOneTapTokenReplayTTL
	}
	return remaining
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
