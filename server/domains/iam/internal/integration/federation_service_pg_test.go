package integration_test

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"image/color"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

type stubOneTapPGProvider struct {
	iamtest.StubIdentityProvider
	mu             sync.Mutex
	clientID       string
	verifyIdentity iamspi.ExternalAuthIdentity
	verifyErr      error
	lastRawToken   string
	lastNonce      string
	verifyCalls    int
}

type recordingRateLimiterPG struct {
	mu      sync.Mutex
	windows map[string]time.Duration
}

func (p *stubOneTapPGProvider) ClientID() string { return p.clientID }

func (p *stubOneTapPGProvider) VerifyIDToken(_ context.Context, rawIDToken, nonce string) (iamspi.ExternalAuthIdentity, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.verifyCalls++
	p.lastRawToken = rawIDToken
	p.lastNonce = nonce
	if p.verifyErr != nil {
		return iamspi.ExternalAuthIdentity{}, p.verifyErr
	}
	return p.verifyIdentity, nil
}

func TestFederationPolymorphicOAuthDeferredMFALinkExchangeErrorsAndDeviceRateLimitPG(t *testing.T) {
	t.Parallel()

	custProvider := &iamtest.StubIdentityProvider{
		ProviderName: "corp_sso",
		AuthEmail:    true,
		AutoLink:     true,
		ExchangeIdentity: iamspi.ExternalAuthIdentity{
			Issuer: "https://idp.example.com", Subject: "corp-sub-1",
			Email: "alice@example.com", EmailVerified: true, AuthoritativeEmail: true,
		},
	}
	h := newIAMServiceHarness(t, withFakeLimiter(), withProviders(custProvider))
	now := h.currentNow()
	user := h.seedUser()
	h.seedTOTP(user.ID, []byte("totp-ct"), &now)
	h.seedPasskey(domain.Passkey{UserID: user.ID})

	// 1. Auto-link on MFA user defers CreateOAuthIdentity until MFA passes.
	start, err := h.fedSvc.StartOAuth(t.Context(), "corp_sso", "/dashboard", "", "", "en-US", "198.51.100.1", "en-US")
	okResult(t, err)
	_, stateToken, _ := strings.Cut(start.AuthorizeURL, "state=")
	out, consumed, err := h.fedSvc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
		Provider: "corp_sso", State: stateToken, Code: "auth-code", BrowserBinding: start.BrowserBinding, ClientIP: "198.51.100.1",
	})
	if err != nil || !consumed || out.Outcome != public.AuthOutcomeMFARequired || out.MFATicket == "" {
		t.Fatalf("expected MFA_REQUIRED on auto-link, got out=%+v consumed=%v err=%v", out, consumed, err)
	}
	if len(h.oauthIdentities()) != 0 {
		t.Fatal("CreateOAuthIdentity must not be called before MFA passes")
	}
	digest := crypto.SHA256Sum(out.MFATicket)
	mfaTicket, err := h.ceremonies.GetMFAChallenge(t.Context(), digest[:])
	if err != nil || mfaTicket.PendingOAuthLink == nil || mfaTicket.PendingOAuthLink.Provider != "corp_sso" || mfaTicket.PendingOAuthLink.Subject != "corp-sub-1" {
		t.Fatalf("expected merged PendingOAuthLink in CeremonyStore MFA ticket, got (%+v, err=%v)", mfaTicket, err)
	}

	// 2. Raw provider.Exchange error maps to CodeOAuthInvalidIdentity (403); existing *apperr.Error is preserved.
	custProvider.ExchangeErr = errors.New("invalid ID token subject or nonce")
	badStart, err := h.fedSvc.StartOAuth(t.Context(), "corp_sso", "/dashboard", "", "", "en-US", "198.51.100.2", "en-US")
	okResult(t, err)
	_, badState, _ := strings.Cut(badStart.AuthorizeURL, "state=")
	_, _, exchErr := h.fedSvc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
		Provider: "corp_sso", State: badState, Code: "bad-code", BrowserBinding: badStart.BrowserBinding, ClientIP: "198.51.100.2",
	})
	_ = apperrtest.RequireError(t, exchErr, apperr.KindPermissionDenied, public.CodeOAuthInvalidIdentity)

	custProvider.ExchangeErr = apperr.New(apperr.KindDependency, public.CodeOAuthUnavailable, "upstream unavailable")
	unavailStart, err := h.fedSvc.StartOAuth(t.Context(), "corp_sso", "/dashboard", "", "", "en-US", "198.51.100.3", "en-US")
	okResult(t, err)
	_, unavailState, _ := strings.Cut(unavailStart.AuthorizeURL, "state=")
	_, _, exchErr = h.fedSvc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
		Provider: "corp_sso", State: unavailState, Code: "unavail-code", BrowserBinding: unavailStart.BrowserBinding, ClientIP: "198.51.100.3",
	})
	_ = apperrtest.RequireError(t, exchErr, apperr.KindDependency, public.CodeOAuthUnavailable)
	custProvider.ExchangeErr = nil

	// 3. Unknown/forged state returns KindPermissionDenied / CodeOAuthInvalidState.
	_, _, stateErr := h.fedSvc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
		Provider: "corp_sso", State: "forged-unknown-state", Code: "auth-code", BrowserBinding: "some-binding", ClientIP: "198.51.100.4",
	})
	_ = apperrtest.RequireError(t, stateErr, apperr.KindPermissionDenied, public.CodeOAuthInvalidState)

	// 4. Rate limits enforced on StartOAuth and PollDeviceToken.
	h.fakeLimiter.SetAllow(false)
	_, err = h.fedSvc.StartOAuth(t.Context(), "corp_sso", "/", "", "", "en-US", "198.51.100.7", "en-US")
	_ = apperrtest.RequireKind(t, err, apperr.KindRateLimited)
	_, err = h.fedSvc.PollDeviceToken(t.Context(), "mc_dev_abc", "198.51.100.7")
	_ = apperrtest.RequireKind(t, err, apperr.KindRateLimited)
}

func TestFederationTenantScopedDeviceAuthWatermarkAndLiveClientMetaPG(t *testing.T) {
	t.Parallel()

	contrib := iamspi.FromRolePermissionSet(app.RolePermissionSet{
		AccountPerms: []authctx.Permission{"notifications:inbox:write", "announcements:dismiss"},
	})
	h := newIAMServiceHarness(t, withPermContributors(contrib))
	now := h.currentNow()
	user := h.seedUser()
	sess, _ := h.seedSession(user.ID)
	tenantRec := h.seedTenant(user.ID)
	h.seedMember(tenantRec.ID, user.ID, public.RoleOwner, now)
	actor := public.SessionActor{UserID: user.ID, SessionID: sess.ID}

	// 1. Tenant-scoped device auth rejects non-SelfRead AccountPerms upfront and on overrideTenant.
	_, err := h.fedSvc.StartDeviceAuthorization(t.Context(), public.DeviceStartInput{
		ClientName: "cli", Scopes: []string{string(authctx.SelfRead), "notifications:inbox:write"},
		ScopedTenantID: new(tenantRec.ID), ClientIP: "198.51.100.10",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	unscopedStart, err := h.fedSvc.StartDeviceAuthorization(t.Context(), public.DeviceStartInput{
		ClientName: "cli", Scopes: []string{string(authctx.SelfRead), "notifications:inbox:write", "announcements:dismiss"}, ClientIP: "198.51.100.11",
	})
	okResult(t, err)
	err = h.fedSvc.ApproveDeviceAuthorization(t.Context(), actor, unscopedStart.UserCode, new(tenantRec.ID), "198.51.100.11")
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	okResult(t, h.fedSvc.ApproveDeviceAuthorization(t.Context(), actor, unscopedStart.UserCode, nil, "198.51.100.11"))

	// 2. Revocation watermark at or after approval blocks redemption; fresh grant after watermark redeems and captures live client meta.
	h.bumpUserCredentialsRevokedAt(user.ID, h.currentNow())
	_, err = h.fedSvc.PollDeviceToken(t.Context(), unscopedStart.DeviceCode, "198.51.100.11")
	_ = apperrtest.RequireCode(t, err, public.CodeDeviceExpiredToken)

	h.advance(time.Second)
	start2, err := h.fedSvc.StartDeviceAuthorization(t.Context(), public.DeviceStartInput{
		ClientName: "memoh-cli", Scopes: []string{string(authctx.SelfRead)}, ClientIP: "198.51.100.77",
	})
	okResult(t, err)
	approveCtx := authctx.WithClientMeta(authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
		ActorID: user.ID.UUID(), SessionID: public.FormatSessionID(sess.ID),
	}), authctx.ClientMeta{ClientIP: "203.0.113.55", UserAgent: "ApproveBrowser/4.0"})
	okResult(t, h.fedSvc.ApproveDeviceAuthorization(approveCtx, actor, start2.UserCode, nil, "203.0.113.55"))

	h.advance(time.Second)
	pollCtx := authctx.WithClientMeta(t.Context(), authctx.ClientMeta{ClientIP: "198.51.100.77", UserAgent: "memoh-cli/1.2.3"})
	issued, err := h.fedSvc.PollDeviceToken(pollCtx, start2.DeviceCode, "198.51.100.77")
	if err != nil || issued.Token == "" {
		t.Fatalf("PollDeviceToken = (%+v, %v)", issued, err)
	}

	evts := h.securityEvents()
	last2 := evts[len(evts)-2:]
	if last2[0].Action != shared.AuditDeviceApprove || last2[0].IPMasked != "203.0.113.0/24" || last2[0].UserAgentSummary != "ApproveBrowser/4.0" {
		t.Errorf("approve event = (%q, %q, %q)", last2[0].Action, last2[0].IPMasked, last2[0].UserAgentSummary)
	}
	if last2[1].Action != shared.AuditPATCreate || last2[1].IPMasked != "198.51.100.0/24" || last2[1].UserAgentSummary != "memoh-cli/1.2.3" {
		t.Errorf("redeem PAT event = (%q, %q, %q)", last2[1].Action, last2[1].IPMasked, last2[1].UserAgentSummary)
	}
}

func TestFederationOAuthPreSignupConfirmationAndAvatarIngestPG(t *testing.T) {
	t.Parallel()

	const idpAvatarURL = "https://lh3.googleusercontent.com/a/alice-photo"
	docs := []public.LegalDocument{
		{Type: "terms_of_service", Version: "2026-12-01", URL: "https://example.com/terms"},
	}
	googleProv := &iamtest.StubIdentityProvider{
		ProviderName: "google",
		AuthEmail:    true,
		AutoLink:     true,
		ExchangeIdentity: iamspi.ExternalAuthIdentity{
			Issuer: "https://accounts.google.com", Subject: "google-new-sub-1",
			Email: "oauth-new@example.com", DisplayName: "OAuth Newcomer",
			EmailVerified: true, AuthoritativeEmail: true, AvatarURL: idpAvatarURL,
		},
	}
	h := newIAMServiceHarness(t,
		withAvatars(),
		withProviders(googleProv),
		withSettings(func(s *shared.CustomerSettings) {
			s.RequireSignupConfirmation = true
			s.RequiredLegalDocuments = docs
		}),
	)
	samplePNG := iamtest.SamplePNG(48, 48, color.RGBA{R: 12, G: 200, B: 100, A: 255})
	sanitized, err := h.avatars.Process(t.Context(), samplePNG, "image/png")
	okResult(t, err)
	h.avatars.SetFetchFunc(func(_ context.Context, rawURL string) ([]byte, error) {
		if rawURL != idpAvatarURL {
			return nil, errors.New("unexpected avatar url: " + rawURL)
		}
		return sanitized, nil
	})

	start, err := h.fedSvc.StartOAuth(t.Context(), "google", "/workspace", "", "", "en-US", "203.0.113.50", "en-US")
	okResult(t, err)
	_, stateTok, _ := strings.Cut(start.AuthorizeURL, "state=")
	stateTok, _, _ = strings.Cut(stateTok, "&")

	out, consumed, err := h.fedSvc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
		Provider: "google", State: stateTok, Code: "auth-code",
		BrowserBinding: start.BrowserBinding, ClientIP: "203.0.113.50", UserAgent: "OAuthBrowser/1.0",
	})
	if err != nil || !consumed || out.Outcome != public.AuthOutcomeSignupRequired || !public.IsSignupTicketShape(out.SignupTicket) {
		t.Fatalf("FinishOAuth = (%+v, consumed=%v, err=%v)", out, consumed, err)
	}
	if len(h.oauthIdentities()) != 0 {
		t.Fatal("OAuth identity must not be persisted before CompleteSignup")
	}

	pending, err := h.identitySvc.GetPendingSignup(t.Context(), out.SignupTicket, "203.0.113.50")
	okResult(t, err)
	if pending.Email != "oauth-new@example.com" || pending.OAuthProvider != "google" || pending.ReturnTo != "/workspace" || pending.SuggestedDisplayName != "OAuth Newcomer" {
		t.Fatalf("unexpected PendingSignup: %+v", pending)
	}

	completed, signupConsumed, err := h.identitySvc.CompleteSignup(t.Context(), public.CompleteSignupInput{
		SignupTicket:       out.SignupTicket,
		AcceptedAgreements: []public.AcceptedLegalDocument{{Type: "terms_of_service", Version: "2026-12-01"}},
		Client:             public.LoginClient{ClientIP: "203.0.113.50", UserAgent: "OAuthBrowser/1.0"},
	})
	if err != nil || !signupConsumed || completed.Outcome != public.AuthOutcomeAuthenticated || completed.ReturnTo != "/workspace" ||
		len(completed.Tenants) != 1 || completed.Tenants[0].Tenant.DisplayName != "OAuth Newcomer's Team" {
		t.Fatalf("CompleteSignup = (%+v, consumed=%v, err=%v)", completed, signupConsumed, err)
	}

	// Verify OAuth identity, legal acceptance, and independent user + personal tenant avatar copies.
	links := h.oauthIdentities()
	if len(links) != 1 || links[0].UserID != completed.User.ID {
		t.Fatalf("expected OAuth identity bound to %s, got %+v", completed.User.ID, links)
	}
	accepts := h.legalAcceptances()
	if len(accepts) != 1 || accepts[0].SignupMethod != "OAUTH" {
		t.Fatalf("expected OAUTH legal acceptance, got %+v", accepts)
	}
	userKey := completed.User.AvatarObjectKey
	allTenants := h.allTenants()
	if len(allTenants) != 1 {
		t.Fatalf("expected 1 personal tenant, got %d", len(allTenants))
	}
	tenantKey := allTenants[0].AvatarObjectKey
	if !strings.HasPrefix(userKey, "users/"+completed.User.ID.String()+"/") || !h.avatars.Has(userKey) ||
		!strings.HasPrefix(tenantKey, "tenants/"+allTenants[0].ID.String()+"/") || tenantKey == userKey || !h.avatars.Has(tenantKey) {
		t.Fatalf("expected independent ingested user=%q and tenant=%q avatars", userKey, tenantKey)
	}
}

func TestFederationGoogleOneTapFlowsAvatarErrorsAndConcurrencyPG(t *testing.T) {
	t.Parallel()

	samplePNG := iamtest.SamplePNG(48, 48, color.RGBA{R: 90, G: 40, B: 200, A: 255})
	const oneTapPic = "https://lh3.googleusercontent.com/a/onetap-photo"

	t.Run("signup_avatar_replay_autolink_mfa_and_errors", func(t *testing.T) {
		t.Parallel()
		now := iamtest.DefaultNow()
		provider := &stubOneTapPGProvider{
			ProviderName: "google",
			AuthEmail:    true,
			AutoLink:     true,
			clientID:     "google-web-client.apps.googleusercontent.com",
			verifyIdentity: iamspi.ExternalAuthIdentity{
				Issuer: "https://accounts.google.com", Subject: "google-sub-1",
				Email: "newuser@example.com", DisplayName: "New User",
				EmailVerified: true, AuthoritativeEmail: true,
				AvatarURL: oneTapPic, TokenID: "jti-signup-1", TokenExpiry: now.Add(time.Hour),
			},
		}
		h := newIAMServiceHarness(t,
			withNow(now),
			withFakeLimiter(),
			withAvatars(),
			withProviders(provider),
			withGoogleIDTokenVerifier(provider),
			withFedSettings(func(s *shared.FederationSettings) { s.GoogleOneTapEnabled = true }),
		)
		sanitized, err := h.avatars.Process(t.Context(), samplePNG, "image/png")
		okResult(t, err)
		h.avatars.SetFetchFunc(func(_ context.Context, rawURL string) ([]byte, error) {
			if rawURL != oneTapPic {
				return nil, errors.New("unexpected url: " + rawURL)
			}
			return sanitized, nil
		})

		// 1. Open signup provisions user, ingests user + personal tenant avatars, issues AAL1 without StepUpVerifiedAt.
		cfg, err := h.fedSvc.BeginGoogleOneTap(t.Context(), "", "198.51.100.1")
		okResult(t, err)
		res, err := h.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential: "valid-google-id-token", BrowserBinding: cfg.BrowserBinding,
			Locale: "en-US", ClientIP: "198.51.100.1", UserAgent: "Chrome/126.0",
		}, "en-US")
		okResult(t, err)
		if res.Outcome != public.AuthOutcomeAuthenticated || res.Session.AAL != shared.AAL1 || res.Session.StepUpVerifiedAt != nil {
			t.Fatalf("One Tap signup = (%+v), want AAL1 without StepUpVerifiedAt", res)
		}
		if provider.lastNonce != cfg.Nonce || provider.lastRawToken != "valid-google-id-token" || len(h.oauthIdentities()) != 1 {
			t.Fatalf("unexpected verifier/link state")
		}
		if !strings.HasPrefix(res.User.AvatarObjectKey, "users/"+res.User.ID.String()+"/") || !h.avatars.Has(res.User.AvatarObjectKey) {
			t.Fatalf("expected One Tap user avatar key, got %q", res.User.AvatarObjectKey)
		}
		if ts := h.allTenants(); len(ts) != 1 || ts[0].AvatarObjectKey == "" || ts[0].AvatarObjectKey == res.User.AvatarObjectKey {
			t.Fatalf("expected independent personal tenant avatar, got %+v", ts)
		}

		// 2. Nonce replay rejected before invoking verifier.
		callsBefore := provider.verifyCalls
		_, err = h.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential: "valid-google-id-token", BrowserBinding: cfg.BrowserBinding, ClientIP: "198.51.100.1",
		}, "en-US")
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeOAuthInvalidState)
		if provider.verifyCalls != callsBefore {
			t.Fatalf("nonce replay invoked verifier %d times, want 0", provider.verifyCalls-callsBefore)
		}

		// 3. Same jti replay under fresh nonce rejected.
		freshCfg, err := h.fedSvc.BeginGoogleOneTap(t.Context(), "", "198.51.100.1")
		okResult(t, err)
		_, err = h.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential: "valid-google-id-token", BrowserBinding: freshCfg.BrowserBinding, ClientIP: "198.51.100.1",
		}, "en-US")
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeOAuthInvalidState)

		// 4. Omitted jti falls back to raw credential SHA-256 replay protection.
		noJTICfg1, err := h.fedSvc.BeginGoogleOneTap(t.Context(), "", "198.51.100.1")
		okResult(t, err)
		provider.verifyIdentity.TokenID = ""
		provider.verifyIdentity.AvatarURL = ""
		noJTIRes, err := h.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential: "raw-id-token-without-jti", BrowserBinding: noJTICfg1.BrowserBinding, ClientIP: "198.51.100.1",
		}, "en-US")
		if err != nil || noJTIRes.Outcome != public.AuthOutcomeAuthenticated || noJTIRes.Session.AAL != shared.AAL1 || noJTIRes.Session.StepUpVerifiedAt != nil {
			t.Fatalf("One Tap no-jti = (%+v, %v)", noJTIRes, err)
		}
		noJTICfg2, err := h.fedSvc.BeginGoogleOneTap(t.Context(), "", "198.51.100.1")
		okResult(t, err)
		_, err = h.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential: "raw-id-token-without-jti", BrowserBinding: noJTICfg2.BrowserBinding, ClientIP: "198.51.100.1",
		}, "en-US")
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeOAuthInvalidState)

		// 5. Auto-link for non-MFA user issues AAL1 without step-up; auto-link for MFA user defers link.
		h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "autolink@example.com", "autolink@example.com" })
		provider.verifyIdentity = iamspi.ExternalAuthIdentity{
			Issuer: "https://accounts.google.com", Subject: "google-sub-autolink", Email: "autolink@example.com",
			EmailVerified: true, AuthoritativeEmail: true, TokenID: "jti-autolink-1", TokenExpiry: now.Add(time.Hour),
		}
		autoCfg, err := h.fedSvc.BeginGoogleOneTap(t.Context(), "", "198.51.100.1")
		okResult(t, err)
		autoRes, err := h.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential: "valid-autolink-token", BrowserBinding: autoCfg.BrowserBinding, ClientIP: "198.51.100.1",
		}, "en-US")
		if err != nil || autoRes.Outcome != public.AuthOutcomeAuthenticated || autoRes.Session.StepUpVerifiedAt != nil {
			t.Fatalf("One Tap autolink = (%+v, %v)", autoRes, err)
		}

		mfaUser := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "mfa@example.com", "mfa@example.com" })
		h.seedTOTP(mfaUser.ID, []byte("totp-ct"), &now)
		provider.verifyIdentity = iamspi.ExternalAuthIdentity{
			Issuer: "https://accounts.google.com", Subject: "google-sub-mfa", Email: "mfa@example.com",
			EmailVerified: true, AuthoritativeEmail: true, TokenID: "jti-mfa-1", TokenExpiry: now.Add(time.Hour),
		}
		mfaCfg, err := h.fedSvc.BeginGoogleOneTap(t.Context(), "", "198.51.100.2")
		okResult(t, err)
		mfaRes, err := h.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential: "valid-mfa-token", BrowserBinding: mfaCfg.BrowserBinding, ClientIP: "198.51.100.2",
		}, "en-US")
		if err != nil || mfaRes.Outcome != public.AuthOutcomeMFARequired || mfaRes.MFATicket == "" || len(h.oauthIdentities()) != 2 {
			t.Fatalf("One Tap mfa auto-link = (%+v, links=%d, err=%v)", mfaRes, len(h.oauthIdentities()), err)
		}

		// 6. Forged cookie, blank credential, verifier failure burns nonce, rate limit enforced.
		forgedRaw := make([]byte, 32)
		for i := range forgedRaw {
			forgedRaw[i] = byte(255 - i)
		}
		_, err = h.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential: "valid", BrowserBinding: base64.RawURLEncoding.EncodeToString(forgedRaw), ClientIP: "198.51.100.4",
		}, "en-US")
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeOAuthInvalidState)

		errCfg, err := h.fedSvc.BeginGoogleOneTap(t.Context(), "", "198.51.100.4")
		okResult(t, err)
		_, err = h.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential: "   ", BrowserBinding: errCfg.BrowserBinding, ClientIP: "198.51.100.4",
		}, "en-US")
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

		provider.verifyErr = errors.New("nonce mismatch")
		_, err = h.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential: "bad-jwt", BrowserBinding: errCfg.BrowserBinding, ClientIP: "198.51.100.4",
		}, "en-US")
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeOAuthInvalidIdentity)

		provider.verifyErr = nil
		_, err = h.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential: "another-jwt", BrowserBinding: errCfg.BrowserBinding, ClientIP: "198.51.100.4",
		}, "en-US")
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeOAuthInvalidState)

		h.fakeLimiter.SetAllow(false)
		_, err = h.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential: "jwt", BrowserBinding: cfg.BrowserBinding, ClientIP: "198.51.100.4",
		}, "en-US")
		_ = apperrtest.RequireKind(t, err, apperr.KindRateLimited)
	})

	t.Run("signup_confirmation_and_concurrent_race", func(t *testing.T) {
		t.Parallel()
		now := iamtest.DefaultNow()
		provider := &stubOneTapPGProvider{
			ProviderName: "google",
			AuthEmail:    true,
			AutoLink:     true,
			clientID:     "google-web-client.apps.googleusercontent.com",
			verifyIdentity: iamspi.ExternalAuthIdentity{
				Issuer: "https://accounts.google.com", Subject: "google-sub-confirm",
				Email: "confirm@example.com", DisplayName: "Confirm User",
				EmailVerified: true, AuthoritativeEmail: true, TokenID: "jti-confirm-1", TokenExpiry: now.Add(time.Hour),
			},
		}
		h := newIAMServiceHarness(t,
			withNow(now),
			withProviders(provider),
			withGoogleIDTokenVerifier(provider),
			withSettings(func(s *shared.CustomerSettings) { s.RequireSignupConfirmation = true }),
			withFedSettings(func(s *shared.FederationSettings) { s.GoogleOneTapEnabled = true }),
		)

		confirmCfg, err := h.fedSvc.BeginGoogleOneTap(t.Context(), "", "198.51.100.3")
		okResult(t, err)
		confirmRes, err := h.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential: "valid-confirm-token", BrowserBinding: confirmCfg.BrowserBinding, ClientIP: "198.51.100.3",
		}, "en-US")
		if err != nil || confirmRes.Outcome != public.AuthOutcomeSignupRequired || !public.IsSignupTicketShape(confirmRes.SignupTicket) {
			t.Fatalf("One Tap signup confirm = (%+v, %v)", confirmRes, err)
		}
		completed, consumed, err := h.identitySvc.CompleteSignup(t.Context(), public.CompleteSignupInput{
			SignupTicket: confirmRes.SignupTicket, Locale: "en-US",
			Client: public.LoginClient{ClientIP: "198.51.100.3", UserAgent: "Chrome/126.0"},
		})
		if err != nil || !consumed || completed.Outcome != public.AuthOutcomeAuthenticated || completed.Session.AAL != shared.AAL1 || completed.Session.StepUpVerifiedAt != nil {
			t.Fatalf("CompleteSignup(one tap) = (%+v, consumed=%v, err=%v)", completed, consumed, err)
		}

		// Concurrent double-submit of same One Tap ceremony allows strictly 1 winner.
		raceH := newIAMServiceHarness(t,
			withNow(now),
			withProviders(provider),
			withGoogleIDTokenVerifier(provider),
			withFedSettings(func(s *shared.FederationSettings) { s.GoogleOneTapEnabled = true }),
		)
		provider.verifyIdentity = iamspi.ExternalAuthIdentity{
			Issuer: "https://accounts.google.com", Subject: "google-sub-race", Email: "race@example.com",
			EmailVerified: true, AuthoritativeEmail: true, TokenID: "jti-race-1", TokenExpiry: now.Add(time.Hour),
		}
		raceCfg, err := raceH.fedSvc.BeginGoogleOneTap(t.Context(), "", "198.51.100.5")
		okResult(t, err)
		var winners atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				r, rErr := raceH.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
					Credential: "race-id-token", BrowserBinding: raceCfg.BrowserBinding, ClientIP: "198.51.100.5",
				}, "en-US")
				if rErr == nil && r.Outcome == public.AuthOutcomeAuthenticated {
					winners.Add(1)
				}
			})
		}
		wg.Wait()
		if winners.Load() != 1 {
			t.Fatalf("concurrent CompleteGoogleOneTap winners = %d, want 1", winners.Load())
		}
	})
}

func TestFederationSingleTenantOAuthBootstrapAndCancelPG(t *testing.T) {
	t.Parallel()

	runOIDC := func(t *testing.T, h *iamServiceHarness, prov *iamtest.StubIdentityProvider, sub, email, name string) public.OAuthLogin {
		t.Helper()
		var capturedState string
		prov.AuthURLFn = func(_ context.Context, state, _, _ string) (string, error) {
			capturedState = state
			return "https://idp.example.com/authorize?state=" + state, nil
		}
		prov.ExchangeIdentity = iamspi.ExternalAuthIdentity{
			Issuer: "https://idp.example.com", Subject: sub, Email: email, DisplayName: name,
			EmailVerified: true, AuthoritativeEmail: true,
		}
		start, err := h.fedSvc.StartOAuth(t.Context(), "oidc", "/", "", "", "en-US", "198.51.100.1", "en-US")
		okResult(t, err)
		out, consumed, err := h.fedSvc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
			Provider: "oidc", State: capturedState, Code: "auth-code-" + sub,
			BrowserBinding: start.BrowserBinding, ClientIP: "198.51.100.1",
		})
		if err != nil || !consumed {
			t.Fatalf("FinishOAuth(%s) = (%+v, consumed=%v, err=%v)", sub, out, consumed, err)
		}
		return out
	}

	// 1. Invite-only single-tenant bootstrap: first user becomes OWNER of default tenant, second uninvited gets INVITE_REQUIRED.
	provInv := &iamtest.StubIdentityProvider{ProviderName: "oidc", AuthEmail: true, AutoLink: true}
	hInv := newIAMServiceHarness(t, withProviders(provInv), withSettings(func(s *shared.CustomerSettings) {
		s.TenancyMode = public.TenancyModeSingle
		s.Admission = public.AdmissionPolicy{AllowTenantInviteSignup: true}
	}))
	first := runOIDC(t, hInv, provInv, "sub-1", "owner@example.com", "OIDC Owner")
	if first.Outcome != public.AuthOutcomeAuthenticated || first.Membership == nil || first.Membership.Tenant.Slug != "default" || first.Membership.Member.Role != public.RoleOwner || first.Session.StepUpVerifiedAt == nil {
		t.Fatalf("first OIDC single-tenant bootstrap = %+v", first)
	}
	returning := runOIDC(t, hInv, provInv, "sub-1", "owner@example.com", "OIDC Owner")
	if returning.Outcome != public.AuthOutcomeAuthenticated || returning.Session.StepUpVerifiedAt == nil {
		t.Fatalf("returning OIDC login = %+v", returning)
	}
	needs, err := hInv.identitySvc.NeedsInitialSetup(t.Context())
	if err != nil || needs || !hInv.hasInstanceState() {
		t.Fatalf("NeedsInitialSetup = (%v, %v), hasInstanceState=%v", needs, err, hInv.hasInstanceState())
	}
	secondInv := runOIDC(t, hInv, provInv, "sub-2", "outsider@example.com", "Outsider")
	if secondInv.Outcome != public.AuthOutcomeInviteRequired || !secondInv.User.ID.IsZero() {
		t.Fatalf("second uninvited OIDC = %+v, want INVITE_REQUIRED", secondInv)
	}

	// 2. Open single-tenant: second user joins default tenant as MEMBER, and IdP cancel consumes state + returns CodeOAuthCanceled.
	provOpen := &iamtest.StubIdentityProvider{ProviderName: "oidc", AuthEmail: true, AutoLink: true}
	hOpen := newIAMServiceHarness(t, withProviders(provOpen), withSettings(func(s *shared.CustomerSettings) {
		s.TenancyMode = public.TenancyModeSingle
		s.Admission = public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true}
	}))
	openFirst := runOIDC(t, hOpen, provOpen, "sub-a", "owner-open@example.com", "Open Owner")
	openSecond := runOIDC(t, hOpen, provOpen, "sub-b", "member-open@example.com", "Open Member")
	if openSecond.Membership == nil || openSecond.Membership.Tenant.ID != openFirst.Membership.Tenant.ID || openSecond.Membership.Member.Role != public.RoleMember {
		t.Fatalf("second OPEN OIDC = %+v, want MEMBER of %s", openSecond, openFirst.Membership.Tenant.ID)
	}

	var cancelState string
	provOpen.AuthURLFn = func(_ context.Context, state, _, _ string) (string, error) {
		cancelState = state
		return "https://idp.example.com/authorize?state=" + state, nil
	}
	startCancel, err := hOpen.fedSvc.StartOAuth(t.Context(), "oidc", "/settings/account", "", "", "en-US", "198.51.100.1", "en-US")
	okResult(t, err)
	cancelOut, consumed, cancelErr := hOpen.fedSvc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
		Provider: "oidc", State: cancelState, ProviderError: "access_denied",
		BrowserBinding: startCancel.BrowserBinding, ClientIP: "198.51.100.1",
	})
	if !consumed || cancelOut.ReturnTo != "/settings/account" || cancelOut.Provider != "oidc" {
		t.Fatalf("FinishOAuth(cancel) = (%+v, consumed=%v, err=%v)", cancelOut, consumed, cancelErr)
	}
	_ = apperrtest.RequireError(t, cancelErr, apperr.KindPermissionDenied, public.CodeOAuthCanceled)
}

func (l *recordingRateLimiterPG) Allow(_ context.Context, key string, limit int64, window time.Duration) (redis.RateLimitResult, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.windows == nil {
		l.windows = make(map[string]time.Duration)
	}
	l.windows[key] = window
	return redis.RateLimitResult{Allowed: true, Remaining: limit}, nil
}

func TestFederationDeviceFlowDefaultPATTTLAndCustomPollRateLimitWindowPG(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	const customPollWindow = 25 * time.Second
	limiter := &recordingRateLimiterPG{}
	h := newIAMServiceHarness(t,
		withNow(now),
		withRateLimiter(limiter),
		withRateSettings(shared.RateLimitSettings{
			PublicPerIP: 100,
			Window:      7 * time.Minute,
		}),
		withSettings(func(s *shared.CustomerSettings) {
			// Leave PATDefaultTTL and PATMaxTTL zero to exercise the 90-day default fallback.
			s.PATDefaultTTL = 0
			s.PATMaxTTL = 0
		}),
		withFedSettings(func(s *shared.FederationSettings) {
			s.DeviceLifetime = 10 * time.Minute
			s.DevicePollInterval = 5
			s.DevicePollRateLimitWindow = customPollWindow
		}),
	)

	user := h.seedUser()
	sess, _ := h.seedSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
	})

	start, err := h.fedSvc.StartDeviceAuthorization(t.Context(), public.DeviceStartInput{
		ClientName: "memoh-cli",
		Scopes:     []string{string(authctx.SelfRead)},
		ClientIP:   "203.0.113.10",
	})
	okResult(t, err)
	okResult(t, h.fedSvc.ApproveDeviceAuthorization(t.Context(), public.SessionActor{UserID: user.ID, SessionID: sess.ID}, start.UserCode, nil, "203.0.113.10"))

	issued, err := h.fedSvc.PollDeviceToken(t.Context(), start.DeviceCode, "203.0.113.10")
	okResult(t, err)
	wantExp := now.Add(time.Duration(shared.DefaultPATExpiryDays) * 24 * time.Hour)
	if !issued.PAT.ExpiresAt.Equal(wantExp) {
		t.Fatalf("device PAT ExpiresAt = %v, want %v (90d default)", issued.PAT.ExpiresAt, wantExp)
	}

	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	foundPollIP := false
	foundPollCode := false
	foundGeneral := false
	for key, win := range limiter.windows {
		switch {
		case strings.Contains(key, "iam:device.poll:ip:"):
			foundPollIP = true
			if win != customPollWindow {
				t.Errorf("poll IP rate window = %v, want %v", win, customPollWindow)
			}
		case strings.Contains(key, "iam:device.poll:code:"):
			foundPollCode = true
			if win != customPollWindow {
				t.Errorf("poll code rate window = %v, want %v", win, customPollWindow)
			}
		case strings.Contains(key, "iam:device.approve:ip:"):
			foundGeneral = true
			if win != 7*time.Minute {
				t.Errorf("general rate window = %v, want 7m", win)
			}
		}
	}
	if !foundPollIP || !foundPollCode || !foundGeneral {
		t.Fatalf("expected poll IP/code and general rate limit keys, got %+v", limiter.windows)
	}
}

func TestFederationOIDCLoginMFADelegationPG(t *testing.T) {
	t.Parallel()

	newProvider := func(name, issuer, sub string) *iamtest.StubIdentityProvider {
		return &iamtest.StubIdentityProvider{
			ProviderName: name,
			AuthEmail:    true,
			AutoLink:     true,
			ExchangeIdentity: iamspi.ExternalAuthIdentity{
				Issuer: issuer, Subject: sub,
				Email: "alice@example.com", EmailVerified: true, AuthoritativeEmail: true,
			},
		}
	}

	signInWith := func(t *testing.T, h *iamServiceHarness, providerName string) public.OAuthLogin {
		t.Helper()
		start, err := h.fedSvc.StartOAuth(t.Context(), providerName, "/", "", "", "en-US", "198.51.100.1", "en-US")
		okResult(t, err)
		_, state, _ := strings.Cut(start.AuthorizeURL, "state=")
		state, _, _ = strings.Cut(state, "&")
		out, consumed, err := h.fedSvc.FinishOAuth(t.Context(), public.OAuthCallbackInput{
			Provider: providerName, State: state, Code: "auth-code",
			BrowserBinding: start.BrowserBinding, ClientIP: "198.51.100.1", UserAgent: "OIDCBrowser/1.0",
		})
		if err != nil || !consumed {
			t.Fatalf("FinishOAuth(%s) = (%+v, consumed=%v, err=%v)", providerName, out, consumed, err)
		}
		return out
	}

	sessionEventMeta := func(t *testing.T, h *iamServiceHarness, sessionID uuid.UUID) (*uuid.UUID, map[string]any) {
		t.Helper()
		var (
			actorID *uuid.UUID
			rawMeta []byte
		)
		okResult(t, h.observer.QueryRow(t.Context(), `
			SELECT actor_id, metadata
			FROM public.iam_auth_security_events
			WHERE action = $1 AND target_id = $2
			ORDER BY occurred_at DESC, id DESC
			LIMIT 1`,
			shared.AuditSessionAuthenticated, public.FormatSessionID(sessionID),
		).Scan(&actorID, &rawMeta))
		var meta map[string]any
		okResult(t, json.Unmarshal(rawMeta, &meta))
		return actorID, meta
	}

	for _, tc := range []struct {
		name               string
		delegate           string
		provider           string
		strongFactor       string // "", "totp", "passkey"
		disableLoginMFA    bool
		linked             bool
		wantOutcome        public.AuthOutcome
		wantStepUpWindow   bool
		wantDelegatedAudit bool
	}{
		{
			name:         "first_link_with_totp_still_requires_mfa",
			delegate:     "oidc",
			provider:     "oidc",
			strongFactor: "totp",
			linked:       false,
			wantOutcome:  public.AuthOutcomeMFARequired,
		},
		{
			name:            "first_link_with_passkey_and_login_mfa_disabled_oidc_still_requires_mfa",
			delegate:        "oidc",
			provider:        "oidc",
			strongFactor:    "passkey",
			disableLoginMFA: true,
			linked:          false,
			wantOutcome:     public.AuthOutcomeMFARequired,
		},
		{
			name:            "first_link_with_passkey_and_login_mfa_disabled_google_still_requires_mfa",
			delegate:        "oidc",
			provider:        "google",
			strongFactor:    "passkey",
			disableLoginMFA: true,
			linked:          false,
			wantOutcome:     public.AuthOutcomeMFARequired,
		},
		{
			name:         "other_provider_does_not_inherit_delegation",
			delegate:     "oidc",
			provider:     "google",
			strongFactor: "totp",
			linked:       true,
			wantOutcome:  public.AuthOutcomeMFARequired,
		},
		{
			name:         "disabled_delegation_enforces_local_mfa",
			delegate:     "",
			provider:     "oidc",
			strongFactor: "totp",
			linked:       true,
			wantOutcome:  public.AuthOutcomeMFARequired,
		},
		{
			name:               "delegated_oidc_with_totp_issues_aal1_without_step_up",
			delegate:           "oidc",
			provider:           "oidc",
			strongFactor:       "totp",
			linked:             true,
			wantOutcome:        public.AuthOutcomeAuthenticated,
			wantStepUpWindow:   false,
			wantDelegatedAudit: true,
		},
		{
			name:               "delegated_oidc_with_passkey_issues_aal1_without_step_up",
			delegate:           "oidc",
			provider:           "oidc",
			strongFactor:       "passkey",
			linked:             true,
			wantOutcome:        public.AuthOutcomeAuthenticated,
			wantStepUpWindow:   false,
			wantDelegatedAudit: true,
		},
		{
			name:               "passkey_login_mfa_disabled_linked_google_issues_aal1_without_step_up_or_delegation",
			delegate:           "",
			provider:           "google",
			strongFactor:       "passkey",
			disableLoginMFA:    true,
			linked:             true,
			wantOutcome:        public.AuthOutcomeAuthenticated,
			wantStepUpWindow:   false,
			wantDelegatedAudit: false,
		},
		{
			name:               "passkey_login_mfa_disabled_linked_oidc_issues_aal1_without_step_up_or_delegation_audit",
			delegate:           "oidc",
			provider:           "oidc",
			strongFactor:       "passkey",
			disableLoginMFA:    true,
			linked:             true,
			wantOutcome:        public.AuthOutcomeAuthenticated,
			wantStepUpWindow:   false,
			wantDelegatedAudit: false,
		},
		{
			name:               "delegated_oidc_without_strong_factor_keeps_initial_step_up",
			delegate:           "oidc",
			provider:           "oidc",
			strongFactor:       "",
			linked:             true,
			wantOutcome:        public.AuthOutcomeAuthenticated,
			wantStepUpWindow:   true,
			wantDelegatedAudit: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts := []harnessOption{
				withProviders(
					newProvider("oidc", "https://idp.example.com", "oidc-sub-1"),
					newProvider("google", "https://accounts.google.com", "google-sub-1"),
				),
				withFedSettings(func(s *shared.FederationSettings) { s.LoginMFADelegate = tc.delegate }),
			}
			if tc.strongFactor == "passkey" {
				opts = append(opts,
					withWebAuthn(nil),
					withSettings(func(s *shared.CustomerSettings) { s.WebAuthnEnabled = true }),
				)
			}
			h := newIAMServiceHarness(t, opts...)
			now := h.currentNow()
			user := h.seedUser()
			switch tc.strongFactor {
			case "totp":
				h.seedTOTP(user.ID, []byte("totp-ct"), &now)
			case "passkey":
				h.seedPasskey(domain.Passkey{UserID: user.ID})
			}
			if tc.disableLoginMFA {
				okResult(t, h.appPool.WithinGlobalTx(t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
					return h.store.SetUserRequireLoginMFA(txCtx, tx, user.ID, false, now)
				}))
			}
			if tc.linked {
				sub := "oidc-sub-1"
				if tc.provider == "google" {
					sub = "google-sub-1"
				}
				h.seedOAuthIdentity(store.OAuthIdentity{
					UserID: user.ID, Provider: tc.provider, Subject: sub,
					ProviderEmail: user.EmailNormalized, EmailVerified: true,
				})
			}

			out := signInWith(t, h, tc.provider)
			if out.Outcome != tc.wantOutcome {
				t.Fatalf("outcome = %q, want %q (out=%+v)", out.Outcome, tc.wantOutcome, out)
			}
			if tc.wantOutcome == public.AuthOutcomeMFARequired {
				if out.MFATicket == "" {
					t.Fatalf("expected non-empty MFATicket, got %+v", out)
				}
				if !tc.linked && len(h.oauthIdentities()) != 0 {
					t.Fatalf("first auto-link must defer persistence before MFA, got %d links", len(h.oauthIdentities()))
				}
				return
			}

			if out.Session.AAL != shared.AAL1 || (out.Session.StepUpVerifiedAt != nil) != tc.wantStepUpWindow {
				t.Fatalf("session = {AAL:%q StepUpVerifiedAt:%v}, want AAL1 and hasStepUp=%v",
					out.Session.AAL, out.Session.StepUpVerifiedAt, tc.wantStepUpWindow)
			}
			_, linkErr := h.fedSvc.BeginOAuthLink(t.Context(), public.SessionActor{UserID: user.ID, SessionID: out.Session.ID}, "google", "/")
			if tc.wantStepUpWindow {
				okResult(t, linkErr)
			} else {
				_ = apperrtest.RequireCode(t, linkErr, public.CodeStepUpRequired)
			}

			actorID, meta := sessionEventMeta(t, h, out.Session.ID)
			if actorID == nil || *actorID != user.ID.UUID() {
				t.Fatalf("session audit actor_id = %v, want %s", actorID, user.ID.UUID())
			}
			if tc.wantDelegatedAudit {
				if len(meta) != 2 || meta["login_mfa_delegated"] != true || meta["provider"] != "oidc" {
					t.Fatalf("delegated session audit metadata = %+v, want {login_mfa_delegated:true provider:oidc}", meta)
				}
			} else if len(meta) != 0 {
				t.Fatalf("non-delegated session audit metadata = %+v, want empty", meta)
			}
		})
	}

	t.Run("google_one_tap_unaffected_by_oidc_delegation", func(t *testing.T) {
		t.Parallel()

		now := iamtest.DefaultNow()
		googleProv := &stubOneTapPGProvider{
			ProviderName: "google",
			AuthEmail:    true,
			AutoLink:     true,
			clientID:     "google-web-client.apps.googleusercontent.com",
			verifyIdentity: iamspi.ExternalAuthIdentity{
				Issuer: "https://accounts.google.com", Subject: "google-onetap-sub-1",
				Email: "alice@example.com", EmailVerified: true, AuthoritativeEmail: true,
				TokenID: "jti-onetap-delegate-check", TokenExpiry: now.Add(time.Hour),
			},
		}
		h := newIAMServiceHarness(t,
			withNow(now),
			withProviders(googleProv),
			withGoogleIDTokenVerifier(googleProv),
			withFedSettings(func(s *shared.FederationSettings) {
				s.GoogleOneTapEnabled = true
				s.LoginMFADelegate = "oidc"
			}),
		)
		user := h.seedUser()
		h.seedTOTP(user.ID, []byte("totp-ct"), &now)
		h.seedOAuthIdentity(store.OAuthIdentity{
			UserID: user.ID, Provider: "google", Subject: "google-onetap-sub-1",
			ProviderEmail: user.EmailNormalized, EmailVerified: true,
		})

		cfg, err := h.fedSvc.BeginGoogleOneTap(t.Context(), "", "198.51.100.9")
		okResult(t, err)
		res, err := h.fedSvc.CompleteGoogleOneTap(t.Context(), public.CompleteGoogleOneTapInput{
			Credential: "valid-google-id-token", BrowserBinding: cfg.BrowserBinding, ClientIP: "198.51.100.9",
		}, "en-US")
		if err != nil || res.Outcome != public.AuthOutcomeMFARequired || res.MFATicket == "" {
			t.Fatalf("One Tap with OIDC delegation = (%+v, %v), want MFA_REQUIRED", res, err)
		}
	})
}
