package transport

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/weburl"
	"github.com/felinics/memoh/v2/server/portalurl"
)

const (
	queryParamToken           = "token"
	emailChangeStatusConfirm  = "confirm"
	emailChangeStatusCanceled = "canceled"
	emailChangeStatusInvalid  = "invalid"
	mediaTypeHTMLUTF8         = "text/html; charset=utf-8"
	headerContentTypeOptions  = "X-Content-Type-Options"
	headerContentSecurityPol  = "Content-Security-Policy"
	contentTypeOptionsNoSniff = "nosniff"
	emailChangeCancelCSP      = "default-src 'none'; form-action 'self'"
	emailChangeCancelFormHTML = `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="referrer" content="no-referrer"><title>Cancel Email Change</title></head><body><h1>Cancel Email Change</h1><p>Confirm cancellation of this email change request. Active sessions for the account will be revoked.</p><form method="post" action="%s"><input type="hidden" name="token" value="%s"><button type="submit">Confirm Cancel Email Change</button></form></body></html>`
)

var _ iamv1connect.AccountServiceHandler = (*AccountHandler)(nil)

// AccountHandler serves customer-plane AccountService RPCs and the public email-change cancellation page.
type AccountHandler struct {
	identity   AccountIdentityService
	factor     AccountFactorService
	federation AccountFederationService
	options    Options
}

// GetMe returns the authenticated user profile and active session step-up expiry (if any).
func (h *AccountHandler) GetMe(ctx context.Context, _ *iamv1.GetMeRequest) (*iamv1.GetMeResponse, error) {
	ac, _ := authctx.FromContext(ctx)
	var sessionID uuid.UUID
	if ac.CredentialKind == authctx.CredentialSession {
		sessionID, _ = public.ParseSessionUUID(ac.SessionID)
	}
	out, stepUpExpiresAt, err := h.identity.GetMe(ctx, public.UserIDFromUUID(ac.ActorID), sessionID)
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.GetMeResponse{
		User:            h.options.toProtoUser(out),
		StepUpExpiresAt: timestamp(stepUpExpiresAt),
	}), nil
}

// UpdateMyProfile updates the authenticated customer's display_name, locale, and/or handle.
func (h *AccountHandler) UpdateMyProfile(ctx context.Context, req *iamv1.UpdateMyProfileRequest) (*iamv1.UpdateMyProfileResponse, error) {
	userID, err := customerUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.identity.UpdateMyProfile(ctx, public.UpdateMyProfileInput{
		UserID:      userID,
		DisplayName: req.DisplayName,
		Locale:      req.Locale,
		Handle:      req.Handle,
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.UpdateMyProfileResponse{User: h.options.toProtoUser(out)}, nil
}

// UploadMyAvatar uploads and sanitizes a new avatar image for the authenticated customer.
func (h *AccountHandler) UploadMyAvatar(ctx context.Context, req *iamv1.UploadMyAvatarRequest) (*iamv1.UploadMyAvatarResponse, error) {
	userID, err := customerUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.identity.UploadMyAvatar(ctx, public.UploadMyAvatarInput{
		UserID:      userID,
		ImageData:   req.GetImageData(),
		ContentType: req.GetContentType(),
	})
	if err != nil {
		return nil, err
	}
	return &iamv1.UploadMyAvatarResponse{User: h.options.toProtoUser(out)}, nil
}

// DeleteMyAvatar removes the authenticated customer's current avatar.
func (h *AccountHandler) DeleteMyAvatar(ctx context.Context, _ *iamv1.DeleteMyAvatarRequest) (*iamv1.DeleteMyAvatarResponse, error) {
	userID, err := customerUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.identity.DeleteMyAvatar(ctx, userID)
	if err != nil {
		return nil, err
	}
	return &iamv1.DeleteMyAvatarResponse{User: h.options.toProtoUser(out)}, nil
}

// DeleteMyAccount erases the signed-in customer's credentials and clears the browser cookie.
func (h *AccountHandler) DeleteMyAccount(ctx context.Context, _ *iamv1.DeleteMyAccountRequest) (*iamv1.DeleteMyAccountResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.identity.DeleteMyAccount(ctx, actor); err != nil {
		return nil, err
	}
	resp := sensitiveResponse(ctx, &iamv1.DeleteMyAccountResponse{})
	setCustomerSessionCookie(ctx, h.options, "", time.Time{})
	return resp, nil
}

// ListSessions returns keyset-paginated active sessions for the current customer.
func (h *AccountHandler) ListSessions(ctx context.Context, req *iamv1.ListSessionsRequest) (*iamv1.ListSessionsResponse, error) {
	user, id, err := sessionActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.identity.ListSessions(ctx, public.ListSessionsInput{
		UserID:           user,
		CurrentSessionID: id,
		PageSize:         req.GetPageSize(),
		PageToken:        req.GetPageToken(),
	})
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.ListSessionsResponse{
		Items:         mapItems(out.Items, toProtoSession),
		NextPageToken: out.NextPageToken,
		PrevPageToken: out.PrevPageToken,
	}), nil
}

// RevokeSession revokes a session owned by the current customer.
func (h *AccountHandler) RevokeSession(ctx context.Context, req *iamv1.RevokeSessionRequest) (*iamv1.RevokeSessionResponse, error) {
	user, current, err := sessionActor(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParseSessionUUID(req.GetSessionId())
	if err != nil {
		return nil, err
	}
	if err := h.identity.RevokeSession(ctx, user, id); err != nil {
		return nil, err
	}
	if id == current {
		setCustomerSessionCookie(ctx, h.options, "", time.Time{})
	}
	return &iamv1.RevokeSessionResponse{}, nil
}

// RevokeOtherSessions revokes all other sessions owned by the current customer.
func (h *AccountHandler) RevokeOtherSessions(ctx context.Context, _ *iamv1.RevokeOtherSessionsRequest) (*iamv1.RevokeOtherSessionsResponse, error) {
	user, current, err := sessionActor(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.identity.RevokeOtherSessions(ctx, user, current); err != nil {
		return nil, err
	}
	return &iamv1.RevokeOtherSessionsResponse{}, nil
}

// BeginPasskeyRegistration returns creation options for the current browser session.
func (h *AccountHandler) BeginPasskeyRegistration(ctx context.Context, _ *iamv1.BeginPasskeyRegistrationRequest) (*iamv1.BeginPasskeyRegistrationResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.factor.BeginPasskeyRegistration(ctx, actor)
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.BeginPasskeyRegistrationResponse{ChallengeId: public.FormatChallengeID(out.ChallengeID), OptionsJson: out.OptionsJSON}), nil
}

// FinishPasskeyRegistration returns metadata for the newly bound passkey and any initial one-time recovery codes.
func (h *AccountHandler) FinishPasskeyRegistration(ctx context.Context, req *iamv1.FinishPasskeyRegistrationRequest) (*iamv1.FinishPasskeyRegistrationResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParseChallengeUUID(req.GetChallengeId())
	if err != nil {
		return nil, err
	}
	out, err := h.factor.FinishPasskeyRegistration(ctx, actor, id, req.GetNickname(), req.GetCredentialCreationResponseJson(), req.RequireLoginMfa)
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.FinishPasskeyRegistrationResponse{
		Passkey:       toProtoPasskey(out.Passkey),
		RecoveryCodes: out.RecoveryCodes,
	}), nil
}

// ListPasskeys lists the current customer's passkey metadata and WebAuthn user handle.
func (h *AccountHandler) ListPasskeys(ctx context.Context, _ *iamv1.ListPasskeysRequest) (*iamv1.ListPasskeysResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.factor.ListPasskeys(ctx, actor)
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.ListPasskeysResponse{
		Items:          mapItems(out.Items, toProtoPasskey),
		WebauthnUserId: out.WebAuthnUserID,
	}), nil
}

// RenamePasskey changes the label of a passkey belonging to the current customer.
func (h *AccountHandler) RenamePasskey(ctx context.Context, req *iamv1.RenamePasskeyRequest) (*iamv1.RenamePasskeyResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParsePasskeyUUID(req.GetPasskeyId())
	if err != nil {
		return nil, err
	}
	out, err := h.factor.RenamePasskey(ctx, actor, id, req.GetNickname())
	if err != nil {
		return nil, err
	}
	return &iamv1.RenamePasskeyResponse{Passkey: toProtoPasskey(out)}, nil
}

// DeletePasskey removes a passkey belonging to the current customer.
func (h *AccountHandler) DeletePasskey(ctx context.Context, req *iamv1.DeletePasskeyRequest) (*iamv1.DeletePasskeyResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParsePasskeyUUID(req.GetPasskeyId())
	if err != nil {
		return nil, err
	}
	if err := h.factor.DeletePasskey(ctx, actor, id); err != nil {
		return nil, err
	}
	return &iamv1.DeletePasskeyResponse{}, nil
}

// GetMFAStatus reports the current customer's factor metadata.
func (h *AccountHandler) GetMFAStatus(ctx context.Context, _ *iamv1.GetMFAStatusRequest) (*iamv1.GetMFAStatusResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.factor.GetMFAStatus(ctx, actor)
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.GetMFAStatusResponse{
		TotpEnabled:            out.TOTPEnabled,
		PasskeyCount:           out.PasskeyCount,
		RecoveryCodesRemaining: out.RecoveryCodesRemaining,
		HasPassword:            out.HasPassword,
		// Always populate explicit presence so newer portals can distinguish legacy servers that omit field 5.
		LoginMfaEnabled:        new(out.LoginMFAEnabled),
		LoginRecoveryExpiresAt: timestamp(out.LoginRecoveryExpiresAt),
	}), nil
}

// SetLoginMFA enables or disables the login MFA policy for non-passkey sign-in.
func (h *AccountHandler) SetLoginMFA(ctx context.Context, req *iamv1.SetLoginMFARequest) (*iamv1.SetLoginMFAResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	// Reject omitted enabled so an empty proto request can never silently disable login MFA.
	if req.Enabled == nil {
		return nil, apperr.FieldError(public.CodeInvalidInput, "enabled is required", "enabled", apperr.ViolationRequired, "enabled is required")
	}
	codes, err := h.factor.SetLoginMFA(ctx, actor, req.GetEnabled())
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.SetLoginMFAResponse{RecoveryCodes: codes}), nil
}

// CompleteLoginMFAWithRecoveryCode verifies a backup recovery code on a fresh AAL1 browser session
// and upgrades that session to AAL2 with fresh step-up assurance.
func (h *AccountHandler) CompleteLoginMFAWithRecoveryCode(ctx context.Context, req *iamv1.CompleteLoginMFAWithRecoveryCodeRequest) (*iamv1.CompleteLoginMFAWithRecoveryCodeResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	remaining, err := h.factor.CompleteLoginMFAWithRecoveryCode(ctx, actor, req.GetRecoveryCode(), loginClient(ctx))
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.CompleteLoginMFAWithRecoveryCodeResponse{RecoveryCodesRemaining: remaining}), nil
}

// BeginTOTPEnrollment returns a one-time provisioning secret with caching disabled.
func (h *AccountHandler) BeginTOTPEnrollment(ctx context.Context, _ *iamv1.BeginTOTPEnrollmentRequest) (*iamv1.BeginTOTPEnrollmentResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.factor.BeginTOTPEnrollment(ctx, actor)
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.BeginTOTPEnrollmentResponse{SecretBase32: out.SecretBase32, OtpauthUri: out.OTPAuthURI}), nil
}

// ConfirmTOTPEnrollment returns the initial set of one-time recovery codes.
func (h *AccountHandler) ConfirmTOTPEnrollment(ctx context.Context, req *iamv1.ConfirmTOTPEnrollmentRequest) (*iamv1.ConfirmTOTPEnrollmentResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	codes, err := h.factor.ConfirmTOTPEnrollment(ctx, actor, req.GetCode())
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.ConfirmTOTPEnrollmentResponse{RecoveryCodes: codes}), nil
}

// DisableTOTP removes the customer's TOTP factor.
func (h *AccountHandler) DisableTOTP(ctx context.Context, _ *iamv1.DisableTOTPRequest) (*iamv1.DisableTOTPResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.factor.DisableTOTP(ctx, actor); err != nil {
		return nil, err
	}
	return &iamv1.DisableTOTPResponse{}, nil
}

// RegenerateRecoveryCodes returns a replacement set of one-time codes.
func (h *AccountHandler) RegenerateRecoveryCodes(ctx context.Context, _ *iamv1.RegenerateRecoveryCodesRequest) (*iamv1.RegenerateRecoveryCodesResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	codes, err := h.factor.RegenerateRecoveryCodes(ctx, actor)
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.RegenerateRecoveryCodesResponse{RecoveryCodes: codes}), nil
}

// BeginStepUp returns the available reauthentication methods for this session.
func (h *AccountHandler) BeginStepUp(ctx context.Context, req *iamv1.BeginStepUpRequest) (*iamv1.BeginStepUpResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.factor.BeginStepUp(ctx, actor, req.GetPreferredMethod(), loginClient(ctx).ClientIP)
	if err != nil {
		return nil, err
	}
	msg := &iamv1.BeginStepUpResponse{Methods: out.Methods}
	if out.EmailChallenge != nil {
		msg.ChallengeId = public.FormatChallengeID(out.EmailChallenge.ChallengeID)
		msg.ExpiresAt = timestamppb.New(out.EmailChallenge.ExpiresAt)
	}
	return noStore(ctx, msg), nil
}

// VerifyStepUp submits an email OTP, TOTP, or local password proof for this session.
func (h *AccountHandler) VerifyStepUp(ctx context.Context, req *iamv1.VerifyStepUpRequest) (*iamv1.VerifyStepUpResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	var id uuid.UUID
	if req.GetChallengeId() != "" {
		id, err = public.ParseChallengeUUID(req.GetChallengeId())
		if err != nil {
			return nil, err
		}
	}
	if err := h.factor.VerifyStepUp(ctx, actor, public.StepUpProof{
		ChallengeID: id,
		OTPCode:     req.GetOtpCode(),
		TOTPCode:    req.GetTotpCode(),
		Password:    req.GetPassword(),
	}); err != nil {
		return nil, err
	}
	return &iamv1.VerifyStepUpResponse{}, nil
}

// ChangePassword sets or rotates the authenticated customer's local password.
func (h *AccountHandler) ChangePassword(
	ctx context.Context,
	req *iamv1.ChangePasswordRequest,
) (*iamv1.ChangePasswordResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.identity.ChangePassword(ctx, public.ChangePasswordInput{
		Actor:               actor,
		CurrentPassword:     req.GetCurrentPassword(),
		NewPassword:         req.GetNewPassword(),
		RevokeOtherSessions: req.GetRevokeOtherSessions(),
	}); err != nil {
		return nil, err
	}
	return sensitiveResponse(ctx, &iamv1.ChangePasswordResponse{}), nil
}

// BeginPasskeyStepUp starts a passkey assertion for this session.
func (h *AccountHandler) BeginPasskeyStepUp(ctx context.Context, _ *iamv1.BeginPasskeyStepUpRequest) (*iamv1.BeginPasskeyStepUpResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.factor.BeginPasskeyStepUp(ctx, actor)
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.BeginPasskeyStepUpResponse{ChallengeId: public.FormatChallengeID(out.ChallengeID), OptionsJson: out.OptionsJSON}), nil
}

// FinishPasskeyStepUp submits the passkey assertion for this session.
func (h *AccountHandler) FinishPasskeyStepUp(ctx context.Context, req *iamv1.FinishPasskeyStepUpRequest) (*iamv1.FinishPasskeyStepUpResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParseChallengeUUID(req.GetChallengeId())
	if err != nil {
		return nil, err
	}
	if err := h.factor.FinishPasskeyStepUp(ctx, actor, id, req.GetAssertionJson(), loginClient(ctx)); err != nil {
		return nil, err
	}
	return &iamv1.FinishPasskeyStepUpResponse{}, nil
}

// BeginOAuthLink starts the provider ceremony for an authenticated customer.
func (h *AccountHandler) BeginOAuthLink(ctx context.Context, req *iamv1.BeginOAuthLinkRequest) (*iamv1.BeginOAuthLinkResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.federation.BeginOAuthLink(ctx, actor, req.GetProvider(), req.GetReturnTo())
	if err != nil {
		return nil, err
	}
	resp := noStore(ctx, &iamv1.BeginOAuthLinkResponse{AuthorizeUrl: out.AuthorizeURL})
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		info.ResponseHeader().Add(httpkit.HeaderSetCookie, customerCeremony.cookie(ctx, out.BrowserBinding, h.options.oauthStateTTL()).String())
	}
	return resp, nil
}

// ListOAuthIdentities returns the caller's provider links without subject identifiers.
func (h *AccountHandler) ListOAuthIdentities(ctx context.Context, _ *iamv1.ListOAuthIdentitiesRequest) (*iamv1.ListOAuthIdentitiesResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.federation.ListOAuthIdentities(ctx, actor)
	if err != nil {
		return nil, err
	}
	return noStore(ctx, &iamv1.ListOAuthIdentitiesResponse{Items: mapItems(out, func(in public.OAuthIdentity) *iamv1.OAuthIdentity {
		return &iamv1.OAuthIdentity{
			Id:            public.FormatOAuthIdentityID(in.ID),
			Provider:      in.Provider,
			ProviderEmail: in.ProviderEmail,
			CreatedAt:     timestamppb.New(in.CreatedAt),
			LastUsedAt:    timestamp(in.LastUsedAt),
		}
	})}), nil
}

// UnlinkOAuthIdentity removes the caller's links to a provider.
func (h *AccountHandler) UnlinkOAuthIdentity(ctx context.Context, req *iamv1.UnlinkOAuthIdentityRequest) (*iamv1.UnlinkOAuthIdentityResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.federation.UnlinkOAuthIdentity(ctx, actor, req.GetProvider()); err != nil {
		return nil, err
	}
	return &iamv1.UnlinkOAuthIdentityResponse{}, nil
}

// BeginEmailChange starts a short-lived email address change.
func (h *AccountHandler) BeginEmailChange(ctx context.Context, req *iamv1.BeginEmailChangeRequest) (*iamv1.BeginEmailChangeResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.identity.BeginEmailChange(ctx, actor, req.GetNewEmail(), httpkit.RequestMetaFromContext(ctx).ClientIP)
	if err != nil {
		return nil, err
	}
	return sensitiveResponse(ctx, &iamv1.BeginEmailChangeResponse{
		RequestId: public.FormatEmailChangeID(out.RequestID),
		ExpiresAt: timestamppb.New(out.ExpiresAt),
	}), nil
}

// GetPendingEmailChange returns the authenticated customer's active, unexpired email change request, if any.
func (h *AccountHandler) GetPendingEmailChange(ctx context.Context, _ *iamv1.GetPendingEmailChangeRequest) (*iamv1.GetPendingEmailChangeResponse, error) {
	userID, err := customerUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	out, found, err := h.identity.GetPendingEmailChange(ctx, userID)
	if err != nil {
		return nil, err
	}
	var pending *iamv1.PendingEmailChange
	if found {
		pending = toProtoPendingEmailChange(out)
	}
	return noStore(ctx, &iamv1.GetPendingEmailChangeResponse{Pending: pending}), nil
}

// ConfirmEmailChange completes the cutover and sends the rotated cookie only to the current browser.
func (h *AccountHandler) ConfirmEmailChange(ctx context.Context, req *iamv1.ConfirmEmailChangeRequest) (*iamv1.ConfirmEmailChangeResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	id, err := public.ParseEmailChangeUUID(req.GetRequestId())
	if err != nil {
		return nil, err
	}
	out, err := h.identity.ConfirmEmailChange(ctx, actor, public.EmailChangeProof{
		RequestID: id,
		NewCode:   req.GetNewEmailCode(),
	})
	if err != nil {
		return nil, err
	}
	resp := sensitiveResponse(ctx, &iamv1.ConfirmEmailChangeResponse{})
	setCustomerSessionCookie(ctx, h.options, out.Token, out.ExpiresAt)
	return resp, nil
}

// AbortPendingEmailChange cancels the caller's own pending email change without revoking active sessions.
func (h *AccountHandler) AbortPendingEmailChange(ctx context.Context, _ *iamv1.AbortPendingEmailChangeRequest) (*iamv1.AbortPendingEmailChangeResponse, error) {
	actor, err := factorActor(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.identity.AbortPendingEmailChange(ctx, actor); err != nil {
		return nil, err
	}
	return sensitiveResponse(ctx, &iamv1.AbortPendingEmailChangeResponse{}), nil
}

// CancelEmailChange redeems a private capability mailed to the previous email address.
func (h *AccountHandler) CancelEmailChange(ctx context.Context, req *iamv1.CancelEmailChangeRequest) (*iamv1.CancelEmailChangeResponse, error) {
	if err := h.identity.CancelEmailChange(ctx, req.GetCancelToken(), httpkit.RequestMetaFromContext(ctx).ClientIP); err != nil {
		return nil, err
	}
	return sensitiveResponse(ctx, &iamv1.CancelEmailChangeResponse{}), nil
}

func (h *AccountHandler) registerEmailChangeCancelPage(router *httpkit.Router) {
	if router == nil || h.identity == nil {
		return
	}
	cancelPath := h.options.emailChangeCancelPath()
	router.RegisterRawHTTP(httpkit.RawRouteSpec{
		OperationID: "iam-email-change-cancel-page",
		Method:      http.MethodGet,
		Path:        cancelPath,
	}, authctx.Public, func(w http.ResponseWriter, r *http.Request) {
		h.handleEmailChangeCancelGet(w, r, cancelPath)
	})
	router.RegisterRawHTTP(httpkit.RawRouteSpec{
		OperationID: "iam-email-change-cancel-submit",
		Method:      http.MethodPost,
		Path:        cancelPath,
	}, authctx.Public, func(w http.ResponseWriter, r *http.Request) {
		h.handleEmailChangeCancelPost(w, r)
	})
}

func (h *AccountHandler) handleEmailChangeCancelGet(w http.ResponseWriter, r *http.Request, cancelPath string) {
	w.Header().Set(httpkit.HeaderCacheControl, httpkit.CacheControlNoStore)
	w.Header().Set(httpkit.HeaderReferrerPolicy, httpkit.ReferrerPolicyNoReferrer)
	w.Header().Set(headerContentTypeOptions, contentTypeOptionsNoSniff)
	w.Header().Set(headerContentSecurityPol, emailChangeCancelCSP)

	token := strings.TrimSpace(r.URL.Query().Get(queryParamToken))
	if token == "" {
		// Fragment-bound email links (#token) never send the secret on GET previews.
		loc := h.options.FrontendBaseURL + h.emailChangeStatusPath(emailChangeStatusConfirm)
		http.Redirect(w, r, loc, http.StatusSeeOther)
		return
	}
	if !public.IsEmailChangeCancelTokenShape(token) {
		httpkit.WriteError(r.Context(), w, apperr.FieldError(public.CodeInvalidInput, "invalid email change cancel token", "token", apperr.ViolationInvalidFormat, "invalid email change cancel token"))
		return
	}
	w.Header().Set(httpkit.HeaderContentType, mediaTypeHTMLUTF8)
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, emailChangeCancelFormHTML, html.EscapeString(cancelPath), html.EscapeString(token))
}

func (h *AccountHandler) handleEmailChangeCancelPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	w.Header().Set(httpkit.HeaderCacheControl, httpkit.CacheControlNoStore)
	w.Header().Set(httpkit.HeaderReferrerPolicy, httpkit.ReferrerPolicyNoReferrer)

	media, _, mediaErr := mime.ParseMediaType(r.Header.Get(httpkit.HeaderContentType))
	if mediaErr != nil {
		httpkit.WriteError(ctx, w, apperr.FieldError(public.CodeInvalidInput, "unsupported content type", "content_type", apperr.ViolationNotAllowed, "unsupported content type"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxFormPostBodyBytes)
	switch media {
	case httpkit.MediaTypeFormURLEncoded:
		h.handleEmailChangeCancelFormPost(ctx, w, r)
	case httpkit.MediaTypeJSON:
		h.handleEmailChangeCancelJSONPost(ctx, w, r)
	default:
		httpkit.WriteError(ctx, w, apperr.FieldError(public.CodeInvalidInput, "unsupported content type", "content_type", apperr.ViolationNotAllowed, "unsupported content type"))
	}
}

func (h *AccountHandler) handleEmailChangeCancelFormPost(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		if _, isMax := errors.AsType[*http.MaxBytesError](err); isMax {
			httpkit.WriteError(ctx, w, err)
			return
		}
		httpkit.WriteError(ctx, w, apperr.FieldError(public.CodeInvalidInput, "invalid form body", "body", apperr.ViolationInvalidSyntax, "invalid form body"))
		return
	}
	status := emailChangeStatusCanceled
	if err := h.identity.CancelEmailChange(ctx, strings.TrimSpace(r.PostForm.Get(queryParamToken)), httpkit.RequestMetaFromContext(ctx).ClientIP); err != nil {
		status = emailChangeStatusInvalid
	}
	loc := h.options.FrontendBaseURL + h.emailChangeStatusPath(status)
	http.Redirect(w, r, loc, http.StatusSeeOther)
}

func (h *AccountHandler) emailChangeStatusPath(status string) string {
	resultPath := h.options.emailChangeResultPath()
	if resultPath == portalurl.PathEmailChange {
		return portalurl.EmailChangeCancelStatus(status)
	}
	return weburl.AppendQuery(resultPath, url.Values{portalurl.ParamStatus: {status}})
}

func (h *AccountHandler) handleEmailChangeCancelJSONPost(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	token, err := parseEmailChangeCancelJSON(r.Body)
	if err != nil {
		httpkit.WriteError(ctx, w, err)
		return
	}
	if err := h.identity.CancelEmailChange(ctx, token, httpkit.RequestMetaFromContext(ctx).ClientIP); err != nil {
		httpkit.WriteError(ctx, w, err)
		return
	}
	httpkit.WriteJSON(w, http.StatusOK, map[string]string{"status": emailChangeStatusCanceled})
}

func parseEmailChangeCancelJSON(body io.Reader) (string, error) {
	var payload struct {
		Token string `json:"token"`
	}
	if err := json.UnmarshalRead(body, &payload, json.RejectUnknownMembers(true)); err != nil {
		if _, isMax := errors.AsType[*http.MaxBytesError](err); isMax {
			return "", err
		}
		return "", apperr.WrapFieldError(err, public.CodeInvalidInput, "invalid JSON body", "body", apperr.ViolationInvalidSyntax, "invalid JSON body")
	}
	return strings.TrimSpace(payload.Token), nil
}
