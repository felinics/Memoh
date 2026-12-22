package transport

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/weburl"
	portalurl "github.com/felinics/memoh/v2/server/kernel/weburl/portal"
)

var _ iamv1connect.AuthServiceHandler = (*AuthHandler)(nil)

// AuthHandler serves customer-plane AuthService RPCs.
type AuthHandler struct {
	identity   AuthIdentityService
	factor     AuthFactorService
	federation AuthFederationService
	options    Options
}

// SendEmailOTP starts an email ownership challenge.
func (h *AuthHandler) SendEmailOTP(ctx context.Context, req *iamv1.SendEmailOTPRequest) (*iamv1.SendEmailOTPResponse, error) {
	meta := httpkit.RequestMetaFromContext(ctx)
	out, err := h.identity.SendEmailOTP(ctx, public.SendEmailOTPInput{
		Email:                 req.GetEmail(),
		TenantInvitationToken: req.GetTenantInvitationToken(),
		SignupInviteCode:      req.GetSignupInviteCode(),
		Locale:                req.GetLocale(),
		ClientIP:              meta.ClientIP,
	}, meta.AcceptLanguage)
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.SendEmailOTPResponse{
		ChallengeId: public.FormatChallengeID(out.ChallengeID),
		ExpiresAt:   timestamppb.New(out.ExpiresAt),
	}), nil
}

// VerifyEmailOTP verifies an email challenge and issues an HTTP-only cookie on login.
func (h *AuthHandler) VerifyEmailOTP(ctx context.Context, req *iamv1.VerifyEmailOTPRequest) (*iamv1.VerifyEmailOTPResponse, error) {
	meta := httpkit.RequestMetaFromContext(ctx)
	challengeID, _ := public.ParseChallengeUUID(req.GetChallengeId()) // Invalid and unknown challenges share the service's generic failure.
	out, err := h.identity.VerifyEmailOTP(ctx, public.VerifyEmailOTPInput{
		ChallengeID:           challengeID,
		Email:                 req.GetEmail(),
		Code:                  req.GetCode(),
		TenantInvitationToken: req.GetTenantInvitationToken(),
		SignupInviteCode:      req.GetSignupInviteCode(),
		UserDisplayName:       req.GetUserDisplayName(),
		TenantDisplayName:     req.GetTenantDisplayName(),
		ClientIP:              meta.ClientIP,
		UserAgent:             meta.UserAgent,
	})
	if err != nil {
		return nil, err
	}
	return h.buildPrimaryLoginResponse(ctx, out)
}

// VerifyEmailMagicLink verifies a one-click email magic link token and issues a session, MFA, or signup ceremony response.
func (h *AuthHandler) VerifyEmailMagicLink(ctx context.Context, req *iamv1.VerifyEmailMagicLinkRequest) (*iamv1.VerifyEmailMagicLinkResponse, error) {
	meta := httpkit.RequestMetaFromContext(ctx)
	out, err := h.identity.VerifyEmailMagicLink(ctx, public.VerifyEmailMagicLinkInput{
		MagicToken:            req.GetMagicToken(),
		TenantInvitationToken: req.GetTenantInvitationToken(),
		SignupInviteCode:      req.GetSignupInviteCode(),
		UserDisplayName:       req.GetUserDisplayName(),
		TenantDisplayName:     req.GetTenantDisplayName(),
		ClientIP:              meta.ClientIP,
		UserAgent:             meta.UserAgent,
	})
	if err != nil {
		return nil, err
	}
	login, err := h.buildPrimaryLoginResponse(ctx, out)
	if err != nil {
		return nil, err
	}
	return &iamv1.VerifyEmailMagicLinkResponse{
		Outcome:        login.GetOutcome(),
		User:           login.GetUser(),
		Tenants:        login.GetTenants(),
		ActiveTenantId: login.GetActiveTenantId(),
		MfaTicket:      login.GetMfaTicket(),
		MfaMethods:     login.GetMfaMethods(),
	}, nil
}

// BeginGoogleOneTap returns Google One Tap client configuration and binds a server-issued nonce secret in an HttpOnly cookie.
func (h *AuthHandler) BeginGoogleOneTap(ctx context.Context, _ *iamv1.BeginGoogleOneTapRequest) (*iamv1.BeginGoogleOneTapResponse, error) {
	setNoStoreHeader(ctx)
	existingSecret := resolveOneTapNonceCookie(ctx)
	out, err := h.federation.BeginGoogleOneTap(ctx, existingSecret, loginClient(ctx).ClientIP)
	if err != nil {
		return nil, err
	}
	if !out.Enabled {
		return &iamv1.BeginGoogleOneTapResponse{Enabled: false}, nil
	}
	setOneTapNonceCookie(ctx, h.options, out.BrowserBinding)
	return &iamv1.BeginGoogleOneTapResponse{
		Enabled:  true,
		ClientId: out.ClientID,
		Nonce:    out.Nonce,
	}, nil
}

// CompleteGoogleOneTap verifies a Google Identity Services ID token against the browser-bound nonce cookie,
// clearing the nonce cookie on every attempt.
func (h *AuthHandler) CompleteGoogleOneTap(ctx context.Context, req *iamv1.CompleteGoogleOneTapRequest) (*iamv1.CompleteGoogleOneTapResponse, error) {
	setNoStoreHeader(ctx)
	defer clearOneTapNonceCookie(ctx, h.options)

	meta := httpkit.RequestMetaFromContext(ctx)
	browserBinding := resolveOneTapNonceCookie(ctx)
	out, err := h.federation.CompleteGoogleOneTap(ctx, public.CompleteGoogleOneTapInput{
		Credential:            req.GetCredential(),
		BrowserBinding:        browserBinding,
		TenantInvitationToken: req.GetTenantInvitationToken(),
		SignupInviteCode:      req.GetSignupInviteCode(),
		Locale:                req.GetLocale(),
		LoginClient:           loginClient(ctx),
	}, meta.AcceptLanguage)
	if err != nil {
		return nil, err
	}
	login, err := h.buildPrimaryLoginResponse(ctx, out)
	if err != nil {
		return nil, err
	}
	return &iamv1.CompleteGoogleOneTapResponse{
		Outcome:        login.GetOutcome(),
		User:           login.GetUser(),
		Tenants:        login.GetTenants(),
		ActiveTenantId: login.GetActiveTenantId(),
		MfaTicket:      login.GetMfaTicket(),
		MfaMethods:     login.GetMfaMethods(),
	}, nil
}

// RegisterWithPassword creates a customer account authenticated by a local password.
func (h *AuthHandler) RegisterWithPassword(
	ctx context.Context,
	req *iamv1.RegisterWithPasswordRequest,
) (*iamv1.RegisterWithPasswordResponse, error) {
	out, err := h.identity.RegisterWithPassword(ctx, public.RegisterWithPasswordInput{
		Email:                 req.GetEmail(),
		Password:              req.GetPassword(),
		DisplayName:           req.GetDisplayName(),
		TenantDisplayName:     req.GetTenantDisplayName(),
		TenantInvitationToken: req.GetTenantInvitationToken(),
		SignupInviteCode:      req.GetSignupInviteCode(),
		Locale:                req.GetLocale(),
		AcceptedAgreements:    fromProtoAcceptedLegalDocuments(req.GetAcceptedAgreements()),
		Client:                loginClient(ctx),
	})
	if err != nil {
		return nil, err
	}
	setNoStoreHeader(ctx)
	resp := &iamv1.RegisterWithPasswordResponse{}
	switch out.Outcome {
	case public.AuthOutcomeAuthenticated:
		login, err := h.authenticatedLogin(ctx, out)
		if err != nil {
			return nil, err
		}
		resp.Outcome = login.GetOutcome()
		resp.User = login.GetUser()
		resp.Tenants = login.GetTenants()
		resp.ActiveTenantId = login.GetActiveTenantId()
	case public.AuthOutcomeWaitlistRequired:
		// Password registration does not verify email ownership and must never issue an admission ticket cookie.
		resp.Outcome = iamv1.AuthOutcome_AUTH_OUTCOME_WAITLIST_REQUIRED
	case public.AuthOutcomeInviteRequired:
		resp.Outcome = iamv1.AuthOutcome_AUTH_OUTCOME_INVITE_REQUIRED
	default:
		return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid registration outcome")
	}
	return resp, nil
}

// LoginWithPassword authenticates a customer account using an email address and local password.
func (h *AuthHandler) LoginWithPassword(
	ctx context.Context,
	req *iamv1.LoginWithPasswordRequest,
) (*iamv1.LoginWithPasswordResponse, error) {
	out, err := h.identity.LoginWithPassword(ctx, public.LoginWithPasswordInput{
		Email:    req.GetEmail(),
		Password: req.GetPassword(),
		Client:   loginClient(ctx),
	})
	if err != nil {
		return nil, err
	}
	setNoStoreHeader(ctx)
	resp := &iamv1.LoginWithPasswordResponse{}
	switch out.Outcome {
	case public.AuthOutcomeAuthenticated:
		login, err := h.authenticatedLogin(ctx, out)
		if err != nil {
			return nil, err
		}
		resp.Outcome = login.GetOutcome()
		resp.User = login.GetUser()
		resp.Tenants = login.GetTenants()
		resp.ActiveTenantId = login.GetActiveTenantId()
	case public.AuthOutcomeMFARequired:
		resp.Outcome = iamv1.AuthOutcome_AUTH_OUTCOME_MFA_REQUIRED
		resp.MfaTicket = out.MFATicket
		resp.MfaMethods = out.MFAMethods
		setMFATicketCookie(ctx, h.options, out.MFATicket)
	default:
		return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid login outcome")
	}
	return resp, nil
}

// BeginPasskeyLogin returns discoverable credential options.
func (h *AuthHandler) BeginPasskeyLogin(ctx context.Context, _ *iamv1.BeginPasskeyLoginRequest) (*iamv1.BeginPasskeyLoginResponse, error) {
	out, err := h.factor.BeginPasskeyLogin(ctx, loginClient(ctx).ClientIP)
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.BeginPasskeyLoginResponse{ChallengeId: public.FormatChallengeID(out.ChallengeID), OptionsJson: out.OptionsJSON}), nil
}

// FinishPasskeyLogin sets a session cookie after a valid discoverable assertion.
func (h *AuthHandler) FinishPasskeyLogin(ctx context.Context, req *iamv1.FinishPasskeyLoginRequest) (*iamv1.FinishPasskeyLoginResponse, error) {
	id, err := public.ParseChallengeUUID(req.GetChallengeId())
	if err != nil {
		return nil, err
	}
	out, err := h.factor.FinishPasskeyLogin(ctx, id, req.GetCredentialAssertionResponseJson(), loginClient(ctx))
	if err != nil {
		return nil, err
	}
	login, err := h.authenticatedLogin(ctx, out)
	if err != nil {
		return nil, err
	}
	return &iamv1.FinishPasskeyLoginResponse{
		Outcome:        login.GetOutcome(),
		User:           login.GetUser(),
		Tenants:        login.GetTenants(),
		ActiveTenantId: login.GetActiveTenantId(),
	}, nil
}

// VerifyMFAChallenge sets a session cookie after the ticket and proof are accepted.
func (h *AuthHandler) VerifyMFAChallenge(ctx context.Context, req *iamv1.VerifyMFAChallengeRequest) (*iamv1.VerifyMFAChallengeResponse, error) {
	ticket, hasCookie := resolveMFATicket(ctx, req.GetMfaTicket())
	out, err := h.factor.VerifyMFAChallenge(ctx, public.MFAProof{
		Ticket:       ticket,
		TOTPCode:     req.GetTotpCode(),
		RecoveryCode: req.GetRecoveryCode(),
	}, loginClient(ctx))
	if err != nil {
		if hasCookie && hasAppErrCode(err, public.CodeMFAExpired) {
			clearMFATicketCookie(ctx, h.options)
		}
		return nil, err
	}
	login, err := h.authenticatedLogin(ctx, out)
	if err != nil {
		return nil, err
	}
	if hasCookie {
		clearMFATicketCookie(ctx, h.options)
	}
	return &iamv1.VerifyMFAChallengeResponse{
		Outcome:                login.GetOutcome(),
		User:                   login.GetUser(),
		Tenants:                login.GetTenants(),
		ActiveTenantId:         login.GetActiveTenantId(),
		RecoveryCodesRemaining: out.RecoveryCodesRemaining,
		UsedRecoveryCode:       out.UsedRecoveryCode,
	}, nil
}

// BeginPasskeyMFAChallenge returns assertion options bound to an MFA ticket.
func (h *AuthHandler) BeginPasskeyMFAChallenge(ctx context.Context, req *iamv1.BeginPasskeyMFAChallengeRequest) (*iamv1.BeginPasskeyMFAChallengeResponse, error) {
	ticket, hasCookie := resolveMFATicket(ctx, req.GetMfaTicket())
	out, err := h.factor.BeginPasskeyMFAChallenge(ctx, ticket, loginClient(ctx).ClientIP)
	if err != nil {
		if hasCookie && hasAppErrCode(err, public.CodeMFAExpired) {
			clearMFATicketCookie(ctx, h.options)
		}
		return nil, err
	}
	return noStore(ctx, &iamv1.BeginPasskeyMFAChallengeResponse{ChallengeId: public.FormatChallengeID(out.ChallengeID), OptionsJson: out.OptionsJSON}), nil
}

// FinishPasskeyMFAChallenge sets the session cookie after a valid bound assertion.
func (h *AuthHandler) FinishPasskeyMFAChallenge(ctx context.Context, req *iamv1.FinishPasskeyMFAChallengeRequest) (*iamv1.FinishPasskeyMFAChallengeResponse, error) {
	id, err := public.ParseChallengeUUID(req.GetChallengeId())
	if err != nil {
		return nil, err
	}
	ticket, hasCookie := resolveMFATicket(ctx, req.GetMfaTicket())
	out, err := h.factor.FinishPasskeyMFAChallenge(ctx, ticket, id, req.GetAssertionJson(), loginClient(ctx))
	if err != nil {
		if hasCookie && hasAppErrCode(err, public.CodeMFAExpired) {
			clearMFATicketCookie(ctx, h.options)
		}
		return nil, err
	}
	login, err := h.authenticatedLogin(ctx, out)
	if err != nil {
		return nil, err
	}
	if hasCookie {
		clearMFATicketCookie(ctx, h.options)
	}
	return &iamv1.FinishPasskeyMFAChallengeResponse{
		Outcome:        login.GetOutcome(),
		User:           login.GetUser(),
		Tenants:        login.GetTenants(),
		ActiveTenantId: login.GetActiveTenantId(),
	}, nil
}

// Logout revokes the current session and expires its cookie.
func (h *AuthHandler) Logout(ctx context.Context, _ *iamv1.LogoutRequest) (*iamv1.LogoutResponse, error) {
	user, id, err := sessionActor(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.identity.Logout(ctx, user, id); err != nil {
		return nil, err
	}
	setCustomerSessionCookie(ctx, h.options, "", time.Time{})
	return noStore(ctx, &iamv1.LogoutResponse{}), nil
}

// StartDeviceAuthorization returns the device code and browser verification links.
func (h *AuthHandler) StartDeviceAuthorization(ctx context.Context, req *iamv1.StartDeviceAuthorizationRequest) (*iamv1.StartDeviceAuthorizationResponse, error) {
	tenant, err := optionalTenantPtr(req.GetScopedTenantId())
	if err != nil {
		return nil, err
	}
	out, err := h.federation.StartDeviceAuthorization(ctx, public.DeviceStartInput{
		ClientName:     req.GetClientName(),
		Scopes:         req.GetScopes(),
		ScopedTenantID: tenant,
		ClientIP:       httpkit.RequestMetaFromContext(ctx).ClientIP,
	})
	if err != nil {
		return nil, err
	}
	devicePath := h.options.deviceVerifyPath()
	uri := h.options.FrontendBaseURL + devicePath
	completePath := portalurl.DeviceWithCode(out.UserCode)
	if devicePath != portalurl.PathDevice {
		completePath = weburl.AppendQuery(devicePath, url.Values{portalurl.ParamUserCode: {out.UserCode}})
	}
	return noStore(ctx, &iamv1.StartDeviceAuthorizationResponse{
		DeviceCode:              out.DeviceCode,
		UserCode:                out.UserCode,
		VerificationUri:         uri,
		VerificationUriComplete: h.options.FrontendBaseURL + completePath,
		ExpiresIn:               out.ExpiresIn,
		Interval:                out.Interval,
	}), nil
}

// InspectDeviceAuthorization returns pending consent details to the browser.
func (h *AuthHandler) InspectDeviceAuthorization(ctx context.Context, req *iamv1.InspectDeviceAuthorizationRequest) (*iamv1.InspectDeviceAuthorizationResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.federation.InspectDeviceAuthorization(ctx, actor, req.GetUserCode(), loginClient(ctx).ClientIP)
	if err != nil {
		return nil, err
	}
	msg := &iamv1.InspectDeviceAuthorizationResponse{
		ClientName:      out.ClientName,
		RequestedScopes: out.RequestedScopes,
		ExpiresAt:       timestamppb.New(out.ExpiresAt),
	}
	if out.ScopedTenantID != nil {
		msg.ScopedTenantId = out.ScopedTenantID.String()
	}
	return noStore(ctx, msg), nil
}

// ApproveDeviceAuthorization records an authenticated browser's consent.
func (h *AuthHandler) ApproveDeviceAuthorization(ctx context.Context, req *iamv1.ApproveDeviceAuthorizationRequest) (*iamv1.ApproveDeviceAuthorizationResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	tenant, err := optionalTenantPtr(req.GetScopedTenantId())
	if err != nil {
		return nil, err
	}
	if err := h.federation.ApproveDeviceAuthorization(ctx, actor, req.GetUserCode(), tenant, loginClient(ctx).ClientIP); err != nil {
		return nil, err
	}
	return &iamv1.ApproveDeviceAuthorizationResponse{}, nil
}

// DenyDeviceAuthorization records an authenticated browser's refusal.
func (h *AuthHandler) DenyDeviceAuthorization(ctx context.Context, req *iamv1.DenyDeviceAuthorizationRequest) (*iamv1.DenyDeviceAuthorizationResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.federation.DenyDeviceAuthorization(ctx, actor, req.GetUserCode(), loginClient(ctx).ClientIP); err != nil {
		return nil, err
	}
	return &iamv1.DenyDeviceAuthorizationResponse{}, nil
}

// PollDeviceToken returns a Bearer PAT only on successful redemption.
func (h *AuthHandler) PollDeviceToken(ctx context.Context, req *iamv1.PollDeviceTokenRequest) (*iamv1.PollDeviceTokenResponse, error) {
	out, err := h.federation.PollDeviceToken(ctx, req.GetDeviceCode(), loginClient(ctx).ClientIP)
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.PollDeviceTokenResponse{
		AccessToken: out.Token,
		TokenType:   httpkit.AuthSchemeBearer,
		ExpiresAt:   timestamppb.New(out.PAT.ExpiresAt),
		Pat:         toProtoPAT(out.PAT),
	}), nil
}

// GetPendingSignup returns verified identity and live legal consent requirements for a pending signup ceremony.
func (h *AuthHandler) GetPendingSignup(ctx context.Context, _ *iamv1.GetPendingSignupRequest) (*iamv1.GetPendingSignupResponse, error) {
	setNoStoreHeader(ctx)
	ticket := resolveSignupTicketCookie(ctx)
	out, err := h.identity.GetPendingSignup(ctx, ticket, loginClient(ctx).ClientIP)
	if err != nil {
		if hasAppErrCode(err, public.CodeSignupTicketInvalid) {
			clearSignupTicketCookie(ctx, h.options)
		}
		return nil, err
	}
	return &iamv1.GetPendingSignupResponse{
		PendingSignup: toProtoPendingSignup(out),
	}, nil
}

// CompleteSignup validates explicit legal consent, consumes the signup ticket, provisions the account, and issues a browser session.
func (h *AuthHandler) CompleteSignup(ctx context.Context, req *iamv1.CompleteSignupRequest) (*iamv1.CompleteSignupResponse, error) {
	setNoStoreHeader(ctx)
	ticket := resolveSignupTicketCookie(ctx)
	out, consumed, err := h.identity.CompleteSignup(ctx, public.CompleteSignupInput{
		SignupTicket:       ticket,
		DisplayName:        req.GetDisplayName(),
		TenantDisplayName:  req.GetTenantDisplayName(),
		Locale:             req.GetLocale(),
		AcceptedAgreements: fromProtoAcceptedLegalDocuments(req.GetAcceptedAgreements()),
		Client:             loginClient(ctx),
	})
	if err != nil {
		if consumed || hasAppErrCode(err, public.CodeSignupTicketInvalid) {
			clearSignupTicketCookie(ctx, h.options)
		}
		return nil, err
	}
	defer clearSignupTicketCookie(ctx, h.options)
	resp := &iamv1.CompleteSignupResponse{ReturnTo: out.ReturnTo}
	switch out.Outcome {
	case public.AuthOutcomeAuthenticated:
		login, loginErr := h.authenticatedLogin(ctx, out.LoginResult)
		if loginErr != nil {
			return nil, loginErr
		}
		resp.Outcome = login.GetOutcome()
		resp.User = login.GetUser()
		resp.Tenants = login.GetTenants()
		resp.ActiveTenantId = login.GetActiveTenantId()
	case public.AuthOutcomeWaitlistRequired:
		if strings.TrimSpace(out.AdmissionTicket) != "" {
			setAdmissionTicketCookie(ctx, h.options, out.AdmissionTicket, out.AdmissionTicketTTL)
		}
		resp.Outcome = iamv1.AuthOutcome_AUTH_OUTCOME_WAITLIST_REQUIRED
	case public.AuthOutcomeInviteRequired:
		resp.Outcome = iamv1.AuthOutcome_AUTH_OUTCOME_INVITE_REQUIRED
	default:
		return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid signup completion outcome")
	}
	return resp, nil
}

// CancelPendingSignup destroys any pending signup completion ticket and clears its HttpOnly ceremony cookie.
func (h *AuthHandler) CancelPendingSignup(ctx context.Context, _ *iamv1.CancelPendingSignupRequest) (*iamv1.CancelPendingSignupResponse, error) {
	setNoStoreHeader(ctx)
	ticket := resolveSignupTicketCookie(ctx)
	if err := h.identity.CancelPendingSignup(ctx, ticket, loginClient(ctx).ClientIP); err != nil {
		return nil, err
	}
	clearSignupTicketCookie(ctx, h.options)
	return &iamv1.CancelPendingSignupResponse{}, nil
}

func (h *AuthHandler) buildPrimaryLoginResponse(ctx context.Context, out public.LoginResult) (*iamv1.VerifyEmailOTPResponse, error) {
	setNoStoreHeader(ctx)
	resp := &iamv1.VerifyEmailOTPResponse{}
	switch out.Outcome {
	case public.AuthOutcomeAuthenticated:
		msg, err := h.authenticatedLogin(ctx, out)
		if err != nil {
			return nil, err
		}
		resp = msg
	case public.AuthOutcomeMFARequired:
		resp.Outcome = iamv1.AuthOutcome_AUTH_OUTCOME_MFA_REQUIRED
		resp.MfaTicket = out.MFATicket
		resp.MfaMethods = out.MFAMethods
		setMFATicketCookie(ctx, h.options, out.MFATicket)
	case public.AuthOutcomeSignupRequired:
		if !public.IsSignupTicketShape(out.SignupTicket) {
			return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid signup confirmation ticket")
		}
		resp.Outcome = iamv1.AuthOutcome_AUTH_OUTCOME_SIGNUP_REQUIRED
		setSignupTicketCookie(ctx, h.options, out.SignupTicket)
	case public.AuthOutcomeWaitlistRequired:
		resp.Outcome = iamv1.AuthOutcome_AUTH_OUTCOME_WAITLIST_REQUIRED
		if strings.TrimSpace(out.AdmissionTicket) != "" {
			setAdmissionTicketCookie(ctx, h.options, out.AdmissionTicket, out.AdmissionTicketTTL)
		}
	case public.AuthOutcomeInviteRequired:
		resp.Outcome = iamv1.AuthOutcome_AUTH_OUTCOME_INVITE_REQUIRED
	default:
		return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid login outcome")
	}
	return resp, nil
}

func (h *AuthHandler) authenticatedLogin(ctx context.Context, out public.LoginResult) (*iamv1.VerifyEmailOTPResponse, error) {
	if out.Outcome != public.AuthOutcomeAuthenticated || out.User.ID.IsZero() || !public.IsSessionTokenShape(out.SessionToken) {
		return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid authenticated login result")
	}
	activeTenantID := activeTenantIDFromLogin(out)
	backfillWideEventAuth(ctx, authctx.PlaneCustomer, out.User.ID.UUID(), activeTenantUUIDFromLogin(out))
	msg := &iamv1.VerifyEmailOTPResponse{
		Outcome:        iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED,
		User:           h.options.toProtoUser(out.User),
		Tenants:        mapItems(out.Tenants, h.options.toProtoMembership),
		ActiveTenantId: activeTenantID,
	}
	setNoStoreHeader(ctx)
	setCustomerSessionCookie(ctx, h.options, out.SessionToken, out.Session.ExpiresAt)
	return msg, nil
}

func resolveMFATicket(ctx context.Context, explicit string) (string, bool) {
	cookieTicket, hasCookie := resolveMFATicketCookie(ctx)
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed, hasCookie
	}
	return cookieTicket, hasCookie
}

func resolveMFATicketCookie(ctx context.Context) (string, bool) {
	local := httpkit.RequestMetaFromContext(ctx).LocalPlainHTTP
	names := []string{public.HostMFATicketCookieName}
	if local {
		names = []string{public.LocalMFATicketCookieName, public.HostMFATicketCookieName}
	}
	for _, name := range names {
		if value, ok := httpkit.CeremonyCookie(ctx, name); ok {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed, true
			}
		}
	}
	if info, ok := connect.CallInfoForServerContext(ctx); ok && len(info.RequestHeader().Values(httpkit.HeaderCookie)) > 0 {
		req := &http.Request{Header: http.Header{httpkit.HeaderCookie: info.RequestHeader().Values(httpkit.HeaderCookie)}}
		for _, name := range names {
			if cookies := req.CookiesNamed(name); len(cookies) == 1 {
				if trimmed := strings.TrimSpace(cookies[0].Value); trimmed != "" {
					return trimmed, true
				}
			}
		}
	}
	return "", false
}

func resolveSignupTicketCookie(ctx context.Context) string {
	return resolveCeremonyCookie(ctx, public.HostSignupTicketCookieName, public.LocalSignupTicketCookieName)
}

func resolveOneTapNonceCookie(ctx context.Context) string {
	return resolveCeremonyCookie(ctx, public.HostOneTapNonceCookieName, public.LocalOneTapNonceCookieName)
}

func resolveCeremonyCookie(ctx context.Context, hostName, localName string) string {
	local := httpkit.RequestMetaFromContext(ctx).LocalPlainHTTP
	names := []string{hostName}
	if local {
		names = []string{localName, hostName}
	}
	for _, name := range names {
		if value, ok := httpkit.CeremonyCookie(ctx, name); ok {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
	}
	if info, ok := connect.CallInfoForServerContext(ctx); ok && len(info.RequestHeader().Values(httpkit.HeaderCookie)) > 0 {
		req := &http.Request{Header: http.Header{httpkit.HeaderCookie: info.RequestHeader().Values(httpkit.HeaderCookie)}}
		for _, name := range names {
			if cookies := req.CookiesNamed(name); len(cookies) == 1 {
				if trimmed := strings.TrimSpace(cookies[0].Value); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}
