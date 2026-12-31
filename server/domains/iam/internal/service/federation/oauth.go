package federation

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	oauthPlaneCustomer      = "CUSTOMER"
	oauthIntentLogin        = "LOGIN"
	oauthIntentLink         = "LINK"
	primaryMethodOAuth      = "OAUTH"
	rateLimitOAuthStart     = "oauth.start"
	rateLimitOAuthCallback  = "oauth.callback"
	oauthStateTokenLen      = 32
	oauthPKCEVerifierLen    = 43
	maxExternalAvatarURLLen = 2048
)

// StartOAuth begins a browser-bound customer login ceremony for any registered customer IdentityProvider.
func (s *Service) StartOAuth(ctx context.Context, providerName, returnTo, invite, signupInvite, locale, clientIP, acceptLang string) (public.OAuthStart, error) {
	provider, ok := s.providers.Lookup(providerName)
	if !ok {
		return public.OAuthStart{}, oauthUnavailable()
	}
	if err := s.rates.LimitPublicRequest(ctx, rateLimitOAuthStart, clientIP, ""); err != nil {
		return public.OAuthStart{}, err
	}
	if s.ceremonies == nil {
		return public.OAuthStart{}, shared.NotConfigured("ceremony store")
	}
	stateRow, authURL, binding, err := s.prepareOAuthState(
		ctx, provider, oauthPlaneCustomer, oauthIntentLogin,
		nil, nil,
		strings.TrimSpace(invite),
		strings.TrimSpace(signupInvite),
		domain.SafeReturnPath(returnTo),
		s.locale.ResolveForAnonymousRequest(ctx, locale, acceptLang),
	)
	if err != nil {
		return public.OAuthStart{}, err
	}
	if err := s.ceremonies.SaveOAuthState(ctx, stateRow, s.settings.StateTTLOrDefault()); err != nil {
		return public.OAuthStart{}, err
	}
	return public.OAuthStart{AuthorizeURL: authURL, BrowserBinding: binding}, nil
}

// BeginOAuthLink starts a step-up-verified ceremony to bind an external provider identity to an authenticated user.
func (s *Service) BeginOAuthLink(ctx context.Context, actor public.SessionActor, providerName, returnTo string) (public.OAuthStart, error) {
	provider, ok := s.providers.Lookup(providerName)
	if !ok {
		return public.OAuthStart{}, oauthUnavailable()
	}
	if s.ceremonies == nil {
		return public.OAuthStart{}, shared.NotConfigured("ceremony store")
	}
	if err := s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		return s.sessions.CheckSessionStepUp(txCtx, tx, user.ID, session, s.clock.Now())
	}); err != nil {
		return public.OAuthStart{}, err
	}
	stateRow, authURL, binding, err := s.prepareOAuthState(
		ctx, provider, oauthPlaneCustomer, oauthIntentLink,
		new(actor.UserID.UUID()), new(actor.SessionID),
		"", "", domain.SafeReturnPath(returnTo), "",
	)
	if err != nil {
		return public.OAuthStart{}, err
	}
	if err := s.ceremonies.SaveOAuthState(ctx, stateRow, s.settings.StateTTLOrDefault()); err != nil {
		return public.OAuthStart{}, err
	}
	return public.OAuthStart{AuthorizeURL: authURL, BrowserBinding: binding}, nil
}

// FinishOAuth completes a customer OAuth/OIDC callback using provider capability flags polymorphically
// and defers auto-link persistence until after MFA passes when MFA is required.
func (s *Service) FinishOAuth(ctx context.Context, in public.OAuthCallbackInput) (public.OAuthLogin, bool, error) {
	out, consumed, err := s.finishOAuth(ctx, in)
	if !out.Linked {
		method := metrics.AuthnMethodOAuthPrefix + strings.ToLower(strings.TrimSpace(in.Provider))
		if out.LinkRequired {
			s.metrics.RecordAuthnAttempt(ctx, method, metrics.OutcomeLinkRequired)
		} else {
			s.metrics.RecordAuthnResult(ctx, method, out.Outcome, err)
		}
	}
	return out, consumed, err
}

func (s *Service) finishOAuth(ctx context.Context, in public.OAuthCallbackInput) (public.OAuthLogin, bool, error) {
	provider, ok := s.providers.Lookup(in.Provider)
	if !ok {
		return public.OAuthLogin{}, false, oauthUnavailable()
	}
	if err := s.rates.LimitPublicRequest(ctx, rateLimitOAuthCallback, in.ClientIP, ""); err != nil {
		return public.OAuthLogin{}, false, err
	}
	stateRow, err := s.consumeCustomerOAuthState(ctx, provider.Name(), in)
	if err != nil {
		return public.OAuthLogin{}, false, err
	}
	meta := public.OAuthLogin{
		ReturnTo:   stateRow.ReturnTo,
		Provider:   provider.Name(),
		LinkIntent: stateRow.Intent == oauthIntentLink,
	}
	if strings.TrimSpace(in.ProviderError) != "" || strings.TrimSpace(in.Code) == "" {
		return meta, true, oauthCanceled()
	}
	ext, err := provider.Exchange(ctx, in.Code, stateRow.Verifier, stateRow.Nonce)
	if err != nil {
		return meta, true, wrapOAuthExchangeError(err)
	}
	ext, err = normalizeExternalIdentity(ext, in.DisplayName)
	if err != nil {
		return meta, true, err
	}
	if stateRow.Intent == oauthIntentLink {
		if linkErr := s.finishOAuthLink(ctx, stateRow, provider.Name(), ext); linkErr != nil {
			return meta, true, linkErr
		}
		meta.Linked = true
		return meta, true, nil
	}
	out, err := s.completeCustomerOAuthLogin(ctx, provider, stateRow, ext, in.LoginClient, shared.AssuranceAAL1WithStepUp)
	out.ReturnTo = stateRow.ReturnTo
	out.Provider = provider.Name()
	return out, true, err
}

// ListOAuthIdentities returns customer-visible metadata for all external identities linked to the actor.
func (s *Service) ListOAuthIdentities(ctx context.Context, actor public.SessionActor) ([]public.OAuthIdentity, error) {
	if s.store == nil {
		return nil, shared.NotConfigured("oauth repository")
	}
	var out []public.OAuthIdentity
	err := s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, _ public.Session) error {
		var listErr error
		out, listErr = s.store.ListOAuthIdentities(txCtx, tx, user.ID)
		return listErr
	})
	return out, err
}

// UnlinkOAuthIdentity removes all links for providerName after step-up and anti-lockout verification.
func (s *Service) UnlinkOAuthIdentity(ctx context.Context, actor public.SessionActor, providerName string) error {
	if s.store == nil {
		return shared.NotConfigured("oauth repository")
	}
	normalized := strings.ToLower(strings.TrimSpace(providerName))
	if normalized == "" {
		return domain.FieldError("provider", apperr.ViolationRequired, "provider is required")
	}
	return s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		now := s.clock.Now()
		if err := s.sessions.CheckSessionStepUp(txCtx, tx, user.ID, session, now); err != nil {
			return err
		}
		enrolled, err := s.sessions.LoadEnrolledFactors(txCtx, tx, user)
		if err != nil {
			return err
		}
		if valErr := domain.RehydrateUser(user, enrolled).ValidateFactorRemoval(domain.FactorRef{
			Kind:     domain.FactorOAuth,
			Provider: normalized,
		}); valErr != nil {
			return valErr
		}
		deletedIDs, err := s.store.DeleteOAuthIdentities(txCtx, tx, user.ID, normalized)
		if err != nil {
			return err
		}
		return s.security.EmitFactorAlert(
			txCtx, tx, user,
			shared.AuditOAuthUnlink, shared.AuditTargetOAuthIdentity, public.FormatOAuthIdentityID(deletedIDs[0]),
			public.SecurityAlertOAuthUnlinked, normalized, "", now,
		)
	})
}

func (s *Service) prepareOAuthState(
	ctx context.Context,
	provider iamspi.IdentityProvider,
	plane, intent string,
	initiatorUserID, initiatorSessionID *uuid.UUID,
	inviteToken, signupInviteCode, returnTo, locale string,
) (store.OAuthState, string, string, error) {
	stateToken, err := crypto.RandomBase62(oauthStateTokenLen)
	if err != nil {
		return store.OAuthState{}, "", "", apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate oauth state")
	}
	binding, err := crypto.RandomBase62(oauthStateTokenLen)
	if err != nil {
		return store.OAuthState{}, "", "", apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate oauth binding")
	}
	verifier, err := crypto.RandomBase62(oauthPKCEVerifierLen)
	if err != nil {
		return store.OAuthState{}, "", "", apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate pkce verifier")
	}
	nonce, err := crypto.RandomBase62(oauthStateTokenLen)
	if err != nil {
		return store.OAuthState{}, "", "", apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate oauth nonce")
	}
	authURL, err := provider.AuthURL(ctx, stateToken, verifier, nonce)
	if err != nil {
		return store.OAuthState{}, "", "", err
	}
	stateDigest := crypto.SHA256Sum(stateToken)
	bindingDigest := crypto.SHA256Sum(binding)
	row := store.OAuthState{
		ID:                   uuid.NewV4(),
		Plane:                plane,
		Provider:             provider.Name(),
		Intent:               intent,
		StateSHA256:          stateDigest[:],
		BrowserBindingSHA256: bindingDigest[:],
		Verifier:             verifier,
		Nonce:                nonce,
		InitiatorUserID:      initiatorUserID,
		InitiatorSessionID:   initiatorSessionID,
		InviteToken:          inviteToken,
		SignupInviteCode:     signupInviteCode,
		ReturnTo:             returnTo,
		Locale:               locale,
		ExpiresAt:            s.clock.Now().Add(s.settings.StateTTLOrDefault()),
	}
	return row, authURL, binding, nil
}

func (s *Service) consumeCustomerOAuthState(ctx context.Context, providerName string, in public.OAuthCallbackInput) (store.OAuthState, error) {
	return s.consumeOAuthState(ctx, oauthPlaneCustomer, providerName, in)
}

func (s *Service) consumeOAuthState(ctx context.Context, plane, providerName string, in public.OAuthCallbackInput) (store.OAuthState, error) {
	if strings.TrimSpace(in.State) == "" || strings.TrimSpace(in.BrowserBinding) == "" {
		return store.OAuthState{}, oauthInvalidState()
	}
	if s.ceremonies == nil {
		return store.OAuthState{}, shared.NotConfigured("ceremony store")
	}
	stateDigest := crypto.SHA256Sum(in.State)
	bindingDigest := crypto.SHA256Sum(in.BrowserBinding)
	row, err := s.ceremonies.ConsumeOAuthState(ctx, plane, providerName, stateDigest[:], bindingDigest[:])
	if err != nil {
		if shared.HasCode(err, public.CodeOAuthInvalidState) {
			return store.OAuthState{}, oauthInvalidState()
		}
		return store.OAuthState{}, err
	}
	if !row.ExpiresAt.After(s.clock.Now()) {
		return store.OAuthState{}, oauthInvalidState()
	}
	return row, nil
}

func (s *Service) finishOAuthLink(ctx context.Context, stateRow store.OAuthState, providerName string, ext iamspi.ExternalAuthIdentity) error {
	if stateRow.InitiatorUserID == nil || stateRow.InitiatorSessionID == nil {
		return oauthInvalidState()
	}
	actor := public.SessionActor{
		UserID:    public.UserIDFromUUID(*stateRow.InitiatorUserID),
		SessionID: *stateRow.InitiatorSessionID,
	}
	return s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, _ public.Session) error {
		now := s.clock.Now()
		if err := s.store.LockOAuthSubject(txCtx, tx, providerName, ext.Subject); err != nil {
			return err
		}
		existing, err := s.store.FindOAuthIdentity(txCtx, tx, providerName, ext.Subject)
		if err == nil {
			if existing.UserID != user.ID {
				return apperr.New(apperr.KindConflict, public.CodeOAuthAlreadyLinked, "identity is already linked")
			}
			return s.store.RecordOAuthUse(txCtx, tx, existing.ID, user.ID, now)
		}
		if !shared.HasCode(err, public.CodeOAuthIdentityNotFound) {
			return err
		}
		link := store.OAuthIdentity{
			ID:            uuid.NewV7(),
			Provider:      providerName,
			ProviderEmail: ext.Email,
			UserID:        user.ID,
			Subject:       ext.Subject,
			EmailVerified: ext.EmailVerified && ext.Email != "",
		}
		if err := s.store.CreateOAuthIdentity(txCtx, tx, link); err != nil {
			return err
		}
		return s.security.EmitFactorAlert(
			txCtx, tx, user,
			shared.AuditOAuthLink, shared.AuditTargetOAuthIdentity, public.FormatOAuthIdentityID(link.ID),
			public.SecurityAlertOAuthLinked, providerName, "", now,
		)
	})
}

func (s *Service) completeCustomerOAuthLogin(
	ctx context.Context,
	provider iamspi.IdentityProvider,
	stateRow store.OAuthState,
	ext iamspi.ExternalAuthIdentity,
	client public.LoginClient,
	assurance shared.SessionAssurance,
) (public.OAuthLogin, error) {
	for range 2 {
		out, decision, mfaGate, pendingLink, err := s.evaluateCustomerOAuthLogin(ctx, provider, stateRow, ext, client, assurance)
		if err != nil {
			return public.OAuthLogin{}, err
		}
		if mfaGate.HasStrongFactor() {
			mfaRes, mfaErr := s.factorSvc.IssueMFAChallenge(ctx, mfaGate, primaryMethodOAuth, client, pendingLink)
			if mfaErr != nil {
				return public.OAuthLogin{}, mfaErr
			}
			return public.OAuthLogin{LoginResult: mfaRes}, nil
		}
		if decision.Email == "" {
			if decision.VerifiedAdmissionEmail != "" {
				issued := s.identitySvc.IssueAdmissionTicketIfEligible(ctx, decision)
				out.AdmissionTicket = issued.Token
				out.AdmissionTicketTTL = issued.TTL
			}
			return out, nil
		}
		if s.identitySvc.RequiresSignupConfirmation() {
			return s.issueOAuthSignupTicket(ctx, provider.Name(), stateRow, ext, decision, client, assurance)
		}
		loginRes, provErr := s.identitySvc.ProvisionVerifiedUser(ctx, s.oauthSignup(provider.Name(), stateRow, ext, client, assurance), decision)
		if !errors.Is(provErr, identity.ErrConcurrentSignup) && !errors.Is(provErr, identity.ErrAdmissionChanged) {
			return public.OAuthLogin{LoginResult: loginRes}, provErr
		}
	}
	return public.OAuthLogin{}, apperr.New(apperr.KindDependency, public.CodeAdmissionDenied, "admission changed; retry sign-in")
}

func (s *Service) issueOAuthSignupTicket(
	ctx context.Context,
	providerName string,
	stateRow store.OAuthState,
	ext iamspi.ExternalAuthIdentity,
	decision identity.LoginDecision,
	client public.LoginClient,
	assurance shared.SessionAssurance,
) (public.OAuthLogin, error) {
	suggestedName := strings.TrimSpace(ext.DisplayName)
	if suggestedName == "" {
		suggestedName = strings.TrimSpace(decision.FallbackDisplayName)
	}
	signupRes, signupErr := s.identitySvc.IssueSignupTicket(ctx, identity.IssueSignupTicketInput{
		Email:                 decision.Email,
		AuthMethod:            primaryMethodOAuth,
		SuggestedDisplayName:  suggestedName,
		TenantInvitationToken: stateRow.InviteToken,
		SignupInviteCode:      stateRow.SignupInviteCode,
		Locale:                decision.Locale,
		ReturnTo:              stateRow.ReturnTo,
		Client:                client,
		PendingOAuth: &domain.PendingOAuthSignupRecord{
			Provider:           providerName,
			Subject:            ext.Subject,
			ProviderEmail:      ext.Email,
			EmailVerified:      ext.EmailVerified,
			SkipInitialStepUp:  assurance == shared.AssuranceAAL1,
			SuggestedAvatarURL: ext.AvatarURL,
		},
	})
	if signupErr != nil {
		return public.OAuthLogin{}, signupErr
	}
	return public.OAuthLogin{LoginResult: signupRes}, nil
}

func (s *Service) evaluateCustomerOAuthLogin(
	ctx context.Context,
	provider iamspi.IdentityProvider,
	stateRow store.OAuthState,
	ext iamspi.ExternalAuthIdentity,
	client public.LoginClient,
	assurance shared.SessionAssurance,
) (public.OAuthLogin, identity.LoginDecision, factor.MFAGate, *domain.PendingOAuthLinkRecord, error) {
	var (
		out         public.OAuthLogin
		decision    identity.LoginDecision
		mfaGate     factor.MFAGate
		pendingLink *domain.PendingOAuthLinkRecord
	)
	err := s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		out, decision, mfaGate, pendingLink = public.OAuthLogin{}, identity.LoginDecision{}, factor.MFAGate{}, nil
		now := s.clock.Now()
		if err := s.store.LockOAuthSubject(txCtx, tx, provider.Name(), ext.Subject); err != nil {
			return err
		}
		existing, err := s.store.FindOAuthIdentity(txCtx, tx, provider.Name(), ext.Subject)
		if err == nil {
			res, gate, loginErr := s.loginExistingOAuthLink(txCtx, tx, existing, client, assurance, now)
			out.LoginResult = res
			mfaGate = gate
			return loginErr
		}
		if !shared.HasCode(err, public.CodeOAuthIdentityNotFound) {
			return err
		}
		if !ext.EmailVerified || ext.Email == "" {
			return apperr.New(apperr.KindPermissionDenied, public.CodeOAuthEmailUnverified, "provider email must be verified")
		}
		if s.store != nil {
			if lockErr := s.store.LockAdmissionEmail(txCtx, tx, ext.Email); lockErr != nil {
				return lockErr
			}
		}
		known, user, err := s.sessions.FindUser(txCtx, tx, ext.Email)
		if err != nil {
			return err
		}
		if known {
			res, linkRequired, gate, deferredLink, linkErr := s.loginMatchedEmailUser(txCtx, tx, provider, user, ext, client, assurance, now)
			out.LoginResult = res
			out.LinkRequired = linkRequired
			mfaGate = gate
			pendingLink = deferredLink
			return linkErr
		}
		var decErr error
		decision, decErr = s.identitySvc.DecideVerifiedSignup(txCtx, tx, ext.Email, stateRow.InviteToken, stateRow.SignupInviteCode, ext.DisplayName, stateRow.Locale)
		if decErr == nil && decision.Email == "" {
			out.LoginResult = decision.Result
		}
		return decErr
	})
	return out, decision, mfaGate, pendingLink, err
}

// resolveLinkedOAuthLoginSession decides whether an already-linked OAuth/OIDC sign-in must
// complete local MFA or can issue a session directly:
//   - No usable strong factor: preserve defaultAssurance (keeping the initial AAL1 step-up window on interactive OAuth).
//   - Strong factor enrolled with login MFA toggle disabled: issue AAL1 with no initial step-up and no delegation audit.
//   - Strong factor enrolled with login MFA required: only the configured built-in OIDC delegate skips the challenge
//     (issuing AAL1 with no step-up and recording delegation metadata); all other providers return a challenge gate.
func (s *Service) resolveLinkedOAuthLoginSession(
	provider string,
	defaultAssurance shared.SessionAssurance,
	gate factor.MFAGate,
) (bool, shared.SessionIssueOptions) {
	if !gate.HasStrongFactor() {
		return false, shared.SessionIssueOptions{Assurance: defaultAssurance}
	}
	if !gate.RequiredForLogin() {
		return false, shared.SessionIssueOptions{Assurance: shared.AssuranceAAL1}
	}
	if s.settings.LoginMFADelegate != "" && provider == s.settings.LoginMFADelegate {
		// Delegated sign-in skips only the local login MFA challenge and never grants an initial step-up window.
		return false, shared.SessionIssueOptions{
			Assurance:                 shared.AssuranceAAL1,
			DelegatedLoginMFAProvider: provider,
		}
	}
	return true, shared.SessionIssueOptions{}
}

func (s *Service) loginExistingOAuthLink(
	ctx context.Context,
	tx db.GlobalTx,
	existing store.OAuthIdentity,
	client public.LoginClient,
	assurance shared.SessionAssurance,
	now time.Time,
) (public.LoginResult, factor.MFAGate, error) {
	user, err := s.sessions.LockActiveCustomer(ctx, tx, existing.UserID)
	if err != nil {
		return public.LoginResult{}, factor.MFAGate{}, err
	}
	if useErr := s.store.RecordOAuthUse(ctx, tx, existing.ID, user.ID, now); useErr != nil {
		return public.LoginResult{}, factor.MFAGate{}, useErr
	}
	gate, err := s.factorSvc.CheckPrimaryLoginMFA(ctx, tx, user)
	if err != nil {
		return public.LoginResult{}, factor.MFAGate{}, err
	}
	challengeRequired, issueOpts := s.resolveLinkedOAuthLoginSession(existing.Provider, assurance, gate)
	if challengeRequired {
		return public.LoginResult{}, gate, nil
	}
	res, err := s.sessions.CompleteSessionLogin(ctx, tx, user, client, issueOpts)
	return res, factor.MFAGate{}, err
}

func (s *Service) loginMatchedEmailUser(
	ctx context.Context,
	tx db.GlobalTx,
	provider iamspi.IdentityProvider,
	user public.User,
	ext iamspi.ExternalAuthIdentity,
	client public.LoginClient,
	assurance shared.SessionAssurance,
	now time.Time,
) (public.LoginResult, bool, factor.MFAGate, *domain.PendingOAuthLinkRecord, error) {
	if !provider.AllowsAutoLink() || !provider.AuthoritativeEmail() || !ext.AuthoritativeEmail {
		return public.LoginResult{}, true, factor.MFAGate{}, nil, nil
	}
	locked, err := s.sessions.LockActiveCustomer(ctx, tx, user.ID)
	if err != nil {
		return public.LoginResult{}, false, factor.MFAGate{}, nil, err
	}
	// First-time auto-linking always checks HasStrongFactor (not RequiredForLogin) so disabling
	// the login MFA toggle can never downgrade initial external identity binding.
	gate, err := s.factorSvc.CheckPrimaryLoginMFA(ctx, tx, locked)
	if err != nil {
		return public.LoginResult{}, false, factor.MFAGate{}, nil, err
	}
	if gate.HasStrongFactor() {
		return public.LoginResult{}, false, gate, &domain.PendingOAuthLinkRecord{
			UserID:        locked.ID,
			Provider:      provider.Name(),
			Subject:       ext.Subject,
			ProviderEmail: ext.Email,
			EmailVerified: ext.EmailVerified,
		}, nil
	}
	link := store.OAuthIdentity{
		ID:            uuid.NewV7(),
		Provider:      provider.Name(),
		ProviderEmail: ext.Email,
		UserID:        locked.ID,
		Subject:       ext.Subject,
		EmailVerified: ext.EmailVerified,
	}
	if createErr := s.store.CreateOAuthIdentity(ctx, tx, link); createErr != nil {
		return public.LoginResult{}, false, factor.MFAGate{}, nil, createErr
	}
	if useErr := s.store.RecordOAuthUse(ctx, tx, link.ID, locked.ID, now); useErr != nil {
		return public.LoginResult{}, false, factor.MFAGate{}, nil, useErr
	}
	if alertErr := s.security.EmitFactorAlert(
		ctx, tx, locked,
		shared.AuditOAuthLink, shared.AuditTargetOAuthIdentity, public.FormatOAuthIdentityID(link.ID),
		public.SecurityAlertOAuthLinked, provider.Name(), "", now,
	); alertErr != nil {
		return public.LoginResult{}, false, factor.MFAGate{}, nil, alertErr
	}
	res, err := s.sessions.CompleteSessionLogin(ctx, tx, locked, client, shared.SessionIssueOptions{Assurance: assurance})
	return res, false, factor.MFAGate{}, nil, err
}

func (s *Service) oauthSignup(
	providerName string,
	stateRow store.OAuthState,
	ext iamspi.ExternalAuthIdentity,
	client public.LoginClient,
	assurance shared.SessionAssurance,
) identity.VerifiedSignup {
	return identity.VerifiedSignup{
		Client:                client,
		TenantInvitationToken: stateRow.InviteToken,
		SignupInviteCode:      stateRow.SignupInviteCode,
		UserDisplayName:       ext.DisplayName,
		SuggestedAvatarURL:    ext.AvatarURL,
		AuthMethod:            primaryMethodOAuth,
		SessionAssurance:      assurance,
		Validate: func(ctx context.Context, tx db.Tx, _ string) error {
			if err := s.store.LockOAuthSubject(ctx, tx, providerName, ext.Subject); err != nil {
				return err
			}
			_, err := s.store.FindOAuthIdentity(ctx, tx, providerName, ext.Subject)
			if err == nil {
				return identity.ErrConcurrentSignup
			}
			if !shared.HasCode(err, public.CodeOAuthIdentityNotFound) {
				return err
			}
			return nil
		},
		Bind: func(ctx context.Context, tx db.Tx, user public.User) error {
			now := s.clock.Now()
			link := store.OAuthIdentity{
				ID:            uuid.NewV7(),
				Provider:      providerName,
				ProviderEmail: ext.Email,
				UserID:        user.ID,
				Subject:       ext.Subject,
				EmailVerified: ext.EmailVerified,
			}
			if err := s.store.CreateOAuthIdentity(ctx, tx, link); err != nil {
				return err
			}
			return s.store.RecordOAuthUse(ctx, tx, link.ID, user.ID, now)
		},
	}
}

func normalizeExternalIdentity(ext iamspi.ExternalAuthIdentity, fallbackDisplayName string) (iamspi.ExternalAuthIdentity, error) {
	ext.Subject = strings.TrimSpace(ext.Subject)
	if ext.Subject == "" {
		return iamspi.ExternalAuthIdentity{}, apperr.New(apperr.KindPermissionDenied, public.CodeOAuthInvalidIdentity, "external identity subject is missing")
	}
	if strings.TrimSpace(ext.Email) != "" {
		email, err := domain.NormalizeIdentityEmail(ext.Email)
		if err != nil {
			return iamspi.ExternalAuthIdentity{}, apperr.New(apperr.KindPermissionDenied, public.CodeOAuthInvalidIdentity, "external identity email is invalid")
		}
		ext.Email = email
	}
	ext.DisplayName = strings.TrimSpace(ext.DisplayName)
	if ext.DisplayName == "" {
		ext.DisplayName = strings.TrimSpace(fallbackDisplayName)
	}
	ext.AvatarURL = sanitizeExternalAvatarURL(ext.AvatarURL)
	return ext, nil
}

func sanitizeExternalAvatarURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxExternalAvatarURLLen {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil {
		return ""
	}
	return trimmed
}

func wrapOAuthExchangeError(err error) error {
	if _, ok := errors.AsType[*apperr.Error](err); ok {
		return err
	}
	return apperr.Wrap(err, apperr.KindPermissionDenied, public.CodeOAuthInvalidIdentity, "external identity verification failed")
}

func oauthUnavailable() error {
	return apperr.FieldError(public.CodeOAuthUnavailable, "identity provider is not configured", "provider", apperr.ViolationNotAllowed, "identity provider is not configured")
}

func oauthInvalidState() error {
	return apperr.New(apperr.KindPermissionDenied, public.CodeOAuthInvalidState, "invalid or expired authorization state")
}

func oauthCanceled() error {
	return apperr.New(apperr.KindPermissionDenied, public.CodeOAuthCanceled, "authorization was canceled by the identity provider")
}
