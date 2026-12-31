package transport_test

import (
	"context"
	"slices"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// stubTransportService consolidates all transport-layer service stubs used across
// customer, staff, internal, cookie, OAuth, and hardening transport tests.
type stubTransportService struct {
	transport.AuthIdentityService
	transport.AuthFactorService
	transport.AuthFederationService
	transport.AccountIdentityService
	transport.AccountFactorService
	transport.AccountFederationService
	transport.TenantService
	transport.CredentialService
	transport.AuthzService

	users                      []public.User
	tenants                    map[public.TenantID]public.Tenant
	stepUpExpiresAt            *time.Time
	pendingChange              *public.PendingEmailChange
	abortedChange              bool
	resentInviteID             public.TenantInvitationID
	inviteDeliveryMode         public.InvitationDeliveryMode
	manualInvitePath           string
	lastRegisterPWIn           public.RegisterWithPasswordInput
	lastLoginPWIn              public.LoginWithPasswordInput
	lastChangePWIn             public.ChangePasswordInput
	lastStepUpProof            public.StepUpProof
	lastVerifyOTPIn            public.VerifyEmailOTPInput
	lastVerifyMagicIn          public.VerifyEmailMagicLinkInput
	verifyMagicErr             error
	lastOneTapSecret           string
	oneTapConfig               public.GoogleOneTapConfig
	oneTapBeginErr             error
	lastCompleteOneTapIn       public.CompleteGoogleOneTapInput
	lastCompleteOneTapLang     string
	completeOneTapErr          error
	passkeyList                public.PasskeyList
	mfaStatus                  public.MFAStatus
	passkeyRecoveryCodes       []string
	lastPasskeyRequireLoginMFA *bool
	setLoginMFACalls           int
	lastSetLoginMFAEnabled     bool
	setLoginMFARecoveryCodes   []string
	setLoginMFAErr             error
	recoveryCompleteCalls      int
	lastRecoveryCompleteCode   string
	lastRecoveryCompleteClient public.LoginClient
	recoveryCompleteRemaining  int32
	recoveryCompleteErr        error
	declinedToken              string
	lastMyTenantsIn            public.ListMyTenantsInput
	lastSessionsIn             public.ListSessionsInput
	lastMembersIn              public.ListTenantMembersInput
	lastInvitesIn              public.ListTenantInvitationsInput
	lastTenantKeysIn           public.ListTenantAPIKeysInput
	lastPATsIn                 public.ListPersonalAccessTokensInput
	lastGrantableIn            public.GetGrantableScopesInput
	grantableScopes            []string
	grantableErr               error
	transferCalls              int
	cancelCalls                int
	lastCancelToken            string
	cancelErr                  error
	lastOAuthIn                public.OAuthCallbackInput
	oauthResult                public.OAuthLogin
	oauthConsumed              *bool
	oauthErr                   error
	lastMFATicket              string
	lastPasskeyMFATk           string
	verifyMFAErr               error
	loginResult                public.LoginResult
	pendingSignup              public.PendingSignup
	pendingSignupErr           error
	lastSignupTicket           string
	lastCompleteSignup         public.CompleteSignupInput
	completeSignupRes          public.CompleteSignupResult
	completeSignupConsumed     bool
	completeSignupErr          error
	cancelSignupTicket         string
	cancelSignupErr            error
	cancelSignupCalls          int
	lastUploadMyAvatar         public.UploadMyAvatarInput
	uploadMyAvatarErr          error
	deleteMyAvatarCalls        int
	deleteMyAvatarErr          error
	lastUploadTenantAvatar     public.UploadTenantAvatarInput
	uploadTenantAvatarErr      error
	deleteTenantAvatarID       public.TenantID
	deleteTenantAvatarErr      error
}

func (s *stubTransportService) SendEmailOTP(_ context.Context, _ public.SendEmailOTPInput, _ string) (public.SendEmailOTPResult, error) {
	return public.SendEmailOTPResult{ChallengeID: public.NewChallengeID().UUID(), ExpiresAt: time.Now().UTC().Add(5 * time.Minute)}, nil
}

func (s *stubTransportService) VerifyEmailOTP(_ context.Context, in public.VerifyEmailOTPInput) (public.LoginResult, error) {
	s.lastVerifyOTPIn = in
	return s.loginResult, nil
}

func (s *stubTransportService) VerifyEmailMagicLink(_ context.Context, in public.VerifyEmailMagicLinkInput) (public.LoginResult, error) {
	s.lastVerifyMagicIn = in
	if s.verifyMagicErr != nil {
		return public.LoginResult{}, s.verifyMagicErr
	}
	return s.loginResult, nil
}

func (s *stubTransportService) BeginGoogleOneTap(_ context.Context, existingSecret, _ string) (public.GoogleOneTapConfig, error) {
	s.lastOneTapSecret = existingSecret
	if s.oneTapBeginErr != nil {
		return public.GoogleOneTapConfig{}, s.oneTapBeginErr
	}
	return s.oneTapConfig, nil
}

func (s *stubTransportService) CompleteGoogleOneTap(_ context.Context, in public.CompleteGoogleOneTapInput, acceptLang string) (public.LoginResult, error) {
	s.lastCompleteOneTapIn = in
	s.lastCompleteOneTapLang = acceptLang
	if s.completeOneTapErr != nil {
		return public.LoginResult{}, s.completeOneTapErr
	}
	return s.loginResult, nil
}

func (s *stubTransportService) RegisterWithPassword(_ context.Context, in public.RegisterWithPasswordInput) (public.LoginResult, error) {
	s.lastRegisterPWIn = in
	return s.loginResult, nil
}

func (s *stubTransportService) LoginWithPassword(_ context.Context, in public.LoginWithPasswordInput) (public.LoginResult, error) {
	s.lastLoginPWIn = in
	return s.loginResult, nil
}

func (s *stubTransportService) GetPendingSignup(_ context.Context, rawTicket, _ string) (public.PendingSignup, error) {
	s.lastSignupTicket = rawTicket
	if s.pendingSignupErr != nil {
		return public.PendingSignup{}, s.pendingSignupErr
	}
	return s.pendingSignup, nil
}

func (s *stubTransportService) CompleteSignup(_ context.Context, in public.CompleteSignupInput) (public.CompleteSignupResult, bool, error) {
	s.lastCompleteSignup = in
	if s.completeSignupErr != nil {
		return public.CompleteSignupResult{}, s.completeSignupConsumed, s.completeSignupErr
	}
	return s.completeSignupRes, true, nil
}

func (s *stubTransportService) CancelPendingSignup(_ context.Context, rawTicket, _ string) error {
	s.cancelSignupCalls++
	s.cancelSignupTicket = rawTicket
	return s.cancelSignupErr
}

func (s *stubTransportService) ChangePassword(_ context.Context, in public.ChangePasswordInput) error {
	s.lastChangePWIn = in
	return nil
}

func (s *stubTransportService) GetMFAStatus(_ context.Context, _ public.SessionActor) (public.MFAStatus, error) {
	return s.mfaStatus, nil
}

func (s *stubTransportService) SetLoginMFA(_ context.Context, _ public.SessionActor, enabled bool) ([]string, error) {
	s.setLoginMFACalls++
	s.lastSetLoginMFAEnabled = enabled
	if s.setLoginMFAErr != nil {
		return nil, s.setLoginMFAErr
	}
	return slices.Clone(s.setLoginMFARecoveryCodes), nil
}

func (s *stubTransportService) CompleteLoginMFAWithRecoveryCode(_ context.Context, _ public.SessionActor, recoveryCode string, client public.LoginClient) (int32, error) {
	s.recoveryCompleteCalls++
	s.lastRecoveryCompleteCode = recoveryCode
	s.lastRecoveryCompleteClient = client
	if s.recoveryCompleteErr != nil {
		return 0, s.recoveryCompleteErr
	}
	return s.recoveryCompleteRemaining, nil
}

func (s *stubTransportService) VerifyStepUp(_ context.Context, _ public.SessionActor, proof public.StepUpProof) error {
	s.lastStepUpProof = proof
	return nil
}

func (s *stubTransportService) Logout(_ context.Context, user public.UserID, sessionID uuid.UUID) error {
	if user != s.loginResult.User.ID || sessionID != s.loginResult.Session.ID {
		return apperr.FieldError(public.CodeInvalidInput, "incorrect logout principal", "session_id", apperr.ViolationInvalidReference, "incorrect logout principal")
	}
	return nil
}

func (s *stubTransportService) VerifyMFAChallenge(_ context.Context, proof public.MFAProof, _ public.LoginClient) (public.LoginResult, error) {
	s.lastMFATicket = proof.Ticket
	if s.verifyMFAErr != nil {
		return public.LoginResult{}, s.verifyMFAErr
	}
	if proof.Ticket == "" {
		return public.LoginResult{}, apperr.New(apperr.KindUnauthenticated, public.CodeMFAExpired, "MFA verification session has expired")
	}
	return s.loginResult, nil
}

func (s *stubTransportService) BeginPasskeyLogin(_ context.Context, _ string) (public.WebAuthnOptions, error) {
	return public.WebAuthnOptions{ChallengeID: public.NewChallengeID().UUID(), OptionsJSON: `{}`}, nil
}

func (s *stubTransportService) FinishPasskeyLogin(_ context.Context, _ uuid.UUID, _ string, _ public.LoginClient) (public.LoginResult, error) {
	return s.loginResult, nil
}

func (s *stubTransportService) BeginPasskeyRegistration(_ context.Context, _ public.SessionActor) (public.WebAuthnOptions, error) {
	return public.WebAuthnOptions{ChallengeID: public.NewChallengeID().UUID(), OptionsJSON: `{}`}, nil
}

func (s *stubTransportService) FinishPasskeyRegistration(_ context.Context, _ public.SessionActor, _ uuid.UUID, nickname, _ string, requireLoginMFA *bool) (public.PasskeyRegistrationResult, error) {
	if requireLoginMFA != nil {
		v := *requireLoginMFA
		s.lastPasskeyRequireLoginMFA = &v
	} else {
		s.lastPasskeyRequireLoginMFA = nil
	}
	return public.PasskeyRegistrationResult{
		Passkey:       public.Passkey{ID: uuid.NewV7(), Nickname: nickname, CreatedAt: time.Now().UTC()},
		RecoveryCodes: slices.Clone(s.passkeyRecoveryCodes),
	}, nil
}

func (s *stubTransportService) ListPasskeys(_ context.Context, _ public.SessionActor) (public.PasskeyList, error) {
	if len(s.passkeyList.Items) > 0 || s.passkeyList.WebAuthnUserID != "" {
		return s.passkeyList, nil
	}
	return public.PasskeyList{
		Items: []public.Passkey{{
			ID:           uuid.NewV7(),
			Nickname:     "Key 1",
			CreatedAt:    time.Now().UTC(),
			CredentialID: "Y3JlZC0x",
			AAGUID:       "08987058-cadc-4b81-b6e1-30de50dcbe96",
		}},
		WebAuthnUserID: "AAAAAAAAAAAAAAAAAAAAAA",
	}, nil
}

func (s *stubTransportService) RenamePasskey(_ context.Context, _ public.SessionActor, id uuid.UUID, name string) (public.Passkey, error) {
	return public.Passkey{ID: id, Nickname: name, CreatedAt: time.Now().UTC()}, nil
}

func (s *stubTransportService) DeletePasskey(_ context.Context, _ public.SessionActor, _ uuid.UUID) error {
	return nil
}

func (s *stubTransportService) BeginStepUp(_ context.Context, _ public.SessionActor, _, _ string) (public.StepUpOptions, error) {
	return public.StepUpOptions{
		Methods:        []string{"email_otp"},
		EmailChallenge: &public.SendEmailOTPResult{ChallengeID: public.NewChallengeID().UUID(), ExpiresAt: time.Now().UTC().Add(5 * time.Minute)},
	}, nil
}

func (s *stubTransportService) BeginPasskeyStepUp(_ context.Context, _ public.SessionActor) (public.WebAuthnOptions, error) {
	return public.WebAuthnOptions{ChallengeID: public.NewChallengeID().UUID(), OptionsJSON: `{}`}, nil
}

func (s *stubTransportService) FinishPasskeyStepUp(_ context.Context, _ public.SessionActor, _ uuid.UUID, _ string, _ public.LoginClient) error {
	return nil
}

func (s *stubTransportService) ListOAuthIdentities(_ context.Context, _ public.SessionActor) ([]public.OAuthIdentity, error) {
	return []public.OAuthIdentity{{ID: uuid.NewV7(), Provider: "github", ProviderEmail: "ada@example.com", CreatedAt: time.Now().UTC()}}, nil
}

func (s *stubTransportService) RevokeSession(_ context.Context, _ public.UserID, _ uuid.UUID) error {
	return nil
}

func (s *stubTransportService) BeginEmailChange(_ context.Context, _ public.SessionActor, _, _ string) (public.EmailChange, error) {
	return public.EmailChange{RequestID: uuid.NewV7(), ExpiresAt: time.Now().UTC().Add(15 * time.Minute)}, nil
}

func (s *stubTransportService) ConfirmEmailChange(_ context.Context, _ public.SessionActor, _ public.EmailChangeProof) (public.RotatedSession, error) {
	return public.RotatedSession{Token: "rotated", ExpiresAt: time.Now().UTC().Add(time.Hour)}, nil
}

func (s *stubTransportService) CreateTenantAPIKey(_ context.Context, in public.CreateTenantAPIKeyInput) (public.IssuedTenantAPIKey, error) {
	return public.IssuedTenantAPIKey{
		Key:   public.TenantAPIKey{ID: uuid.NewV7(), TenantID: in.TenantID, CreatedByUserID: in.ActorID, Name: in.Name, Scopes: in.Scopes, CreatedAt: time.Now().UTC()},
		Token: "mc_tk_live_created",
	}, nil
}

func (s *stubTransportService) RotateTenantAPIKey(_ context.Context, actor public.TenantActor, in public.RotateCredentialInput) (public.IssuedTenantAPIKey, error) {
	return public.IssuedTenantAPIKey{
		Key:   public.TenantAPIKey{ID: uuid.NewV7(), TenantID: actor.TenantID, CreatedByUserID: actor.ActorID, RotatedFromID: &in.ID, CreatedAt: time.Now().UTC()},
		Token: "mc_tk_live_rotated",
	}, nil
}

func (s *stubTransportService) RevokeTenantAPIKey(_ context.Context, _ public.TenantActor, _ uuid.UUID) error {
	return nil
}

func (s *stubTransportService) CreatePersonalAccessToken(_ context.Context, in public.CreatePersonalAccessTokenInput) (public.IssuedPersonalAccessToken, error) {
	now := time.Now().UTC()
	return public.IssuedPersonalAccessToken{
		PAT:   public.PersonalAccessToken{ID: uuid.NewV7(), UserID: in.UserID, Name: in.Name, Scopes: in.Scopes, ExpiresAt: now.Add(24 * time.Hour), CreatedAt: now},
		Token: "mc_pat_live_created",
	}, nil
}

func (s *stubTransportService) RotatePersonalAccessToken(_ context.Context, user public.UserID, in public.RotateCredentialInput) (public.IssuedPersonalAccessToken, error) {
	now := time.Now().UTC()
	return public.IssuedPersonalAccessToken{
		PAT:   public.PersonalAccessToken{ID: uuid.NewV7(), UserID: user, RotatedFromID: &in.ID, ExpiresAt: now.Add(24 * time.Hour), CreatedAt: now},
		Token: "mc_pat_live_rotated",
	}, nil
}

func (s *stubTransportService) RevokePersonalAccessToken(_ context.Context, _ public.UserID, _ uuid.UUID) error {
	return nil
}

func (s *stubTransportService) BeginPasskeyMFAChallenge(_ context.Context, ticket, _ string) (public.WebAuthnOptions, error) {
	s.lastPasskeyMFATk = ticket
	if ticket == "" {
		return public.WebAuthnOptions{}, apperr.New(apperr.KindUnauthenticated, public.CodeMFAInvalid, "invalid MFA challenge")
	}
	return public.WebAuthnOptions{ChallengeID: public.NewChallengeID().UUID(), OptionsJSON: `{}`}, nil
}

func (s *stubTransportService) FinishPasskeyMFAChallenge(_ context.Context, ticket string, _ uuid.UUID, _ string, _ public.LoginClient) (public.LoginResult, error) {
	s.lastPasskeyMFATk = ticket
	if ticket == "" {
		return public.LoginResult{}, apperr.New(apperr.KindUnauthenticated, public.CodeMFAInvalid, "invalid MFA challenge")
	}
	return s.loginResult, nil
}

func (s *stubTransportService) StartOAuth(_ context.Context, _, _, _, _, _, _, _ string) (public.OAuthStart, error) {
	return public.OAuthStart{
		AuthorizeURL:   "https://github.com/login/oauth/authorize?state=st1",
		BrowserBinding: "browser-binding-1",
	}, nil
}

func (s *stubTransportService) BeginOAuthLink(_ context.Context, _ public.SessionActor, _, _ string) (public.OAuthStart, error) {
	return public.OAuthStart{
		AuthorizeURL:   "https://github.com/login/oauth/authorize?state=link1",
		BrowserBinding: "browser-binding-link-1",
	}, nil
}

func (s *stubTransportService) FinishOAuth(_ context.Context, in public.OAuthCallbackInput) (public.OAuthLogin, bool, error) {
	s.lastOAuthIn = in
	consumed := true
	if s.oauthConsumed != nil {
		consumed = *s.oauthConsumed
	}
	return s.oauthResult, consumed, s.oauthErr
}

func (s *stubTransportService) GetMe(_ context.Context, _ public.UserID, _ uuid.UUID) (public.User, *time.Time, error) {
	return s.users[0], s.stepUpExpiresAt, nil
}

func (s *stubTransportService) UploadMyAvatar(_ context.Context, in public.UploadMyAvatarInput) (public.User, error) {
	s.lastUploadMyAvatar = in
	if s.uploadMyAvatarErr != nil {
		return public.User{}, s.uploadMyAvatarErr
	}
	u := s.users[0]
	u.AvatarObjectKey = "users/" + u.ID.String() + "/01950000-0000-7000-8000-000000000001.webp"
	s.users[0] = u
	return u, nil
}

func (s *stubTransportService) DeleteMyAvatar(_ context.Context, _ public.UserID) (public.User, error) {
	s.deleteMyAvatarCalls++
	if s.deleteMyAvatarErr != nil {
		return public.User{}, s.deleteMyAvatarErr
	}
	u := s.users[0]
	u.AvatarObjectKey = ""
	s.users[0] = u
	return u, nil
}

func (s *stubTransportService) AbortPendingEmailChange(_ context.Context, _ public.SessionActor) error {
	s.abortedChange = true
	return nil
}

func (s *stubTransportService) GetPendingEmailChange(_ context.Context, _ public.UserID) (public.PendingEmailChange, bool, error) {
	if s.pendingChange == nil {
		return public.PendingEmailChange{}, false, nil
	}
	return *s.pendingChange, true, nil
}

func (s *stubTransportService) CancelEmailChange(_ context.Context, token, _ string) error {
	s.cancelCalls++
	s.lastCancelToken = token
	return s.cancelErr
}

func (s *stubTransportService) CreateTenant(_ context.Context, in public.CreateTenantInput) (public.Membership, error) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	tm := public.Tenant{
		ID:          public.NewTenantID(),
		Slug:        in.Slug,
		DisplayName: in.DisplayName,
		CreatedBy:   in.OwnerID,
		Status:      public.TenantActive,
		CreatedAt:   now,
	}
	if s.tenants == nil {
		s.tenants = make(map[public.TenantID]public.Tenant)
	}
	s.tenants[tm.ID] = tm
	return public.Membership{
		Tenant: tm,
		Member: public.TenantMember{
			TenantID: tm.ID,
			UserID:   in.OwnerID,
			Role:     public.RoleOwner,
			JoinedAt: now,
		},
	}, nil
}

func (s *stubTransportService) GetCurrentTenant(_ context.Context, tenantID public.TenantID) (public.Tenant, public.Role, error) {
	tm, ok := s.tenants[tenantID]
	if !ok {
		return public.Tenant{}, "", apperr.New(apperr.KindNotFound, public.CodeTenantNotFound, "tenant not found")
	}
	return tm, public.RoleOwner, nil
}

func (s *stubTransportService) ListSessions(_ context.Context, in public.ListSessionsInput) (public.ListSessionsResult, error) {
	s.lastSessionsIn = in
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	return public.ListSessionsResult{
		Items: []public.SessionView{{
			ID:        in.CurrentSessionID,
			UserID:    in.UserID,
			CreatedAt: now,
			ExpiresAt: now.Add(24 * time.Hour),
			Current:   true,
		}},
		NextPageToken: "next-sessions",
		PrevPageToken: "prev-sessions",
	}, nil
}

func (s *stubTransportService) ListMyTenants(_ context.Context, in public.ListMyTenantsInput) (public.ListMyTenantsResult, error) {
	s.lastMyTenantsIn = in
	out := make([]public.Membership, 0, len(s.tenants))
	for _, tm := range s.tenants {
		out = append(out, public.Membership{
			Tenant: tm,
			Member: public.TenantMember{TenantID: tm.ID, UserID: in.ActorID, Role: public.RoleOwner, JoinedAt: tm.CreatedAt},
		})
	}
	return public.ListMyTenantsResult{
		Items:         out,
		NextPageToken: "next-tenants",
		PrevPageToken: "prev-tenants",
	}, nil
}

func (s *stubTransportService) UpdateTenant(_ context.Context, in public.UpdateTenantInput) (public.Tenant, error) {
	tm, ok := s.tenants[in.TenantID]
	if !ok {
		return public.Tenant{}, apperr.New(apperr.KindNotFound, public.CodeTenantNotFound, "tenant not found")
	}
	if in.DisplayName != nil {
		tm.DisplayName = *in.DisplayName
	}
	if in.Slug != nil {
		tm.Slug = *in.Slug
	}
	s.tenants[in.TenantID] = tm
	return tm, nil
}

func (s *stubTransportService) UploadTenantAvatar(_ context.Context, in public.UploadTenantAvatarInput) (public.Tenant, error) {
	s.lastUploadTenantAvatar = in
	if s.uploadTenantAvatarErr != nil {
		return public.Tenant{}, s.uploadTenantAvatarErr
	}
	tm, ok := s.tenants[in.TenantID]
	if !ok {
		return public.Tenant{}, apperr.New(apperr.KindNotFound, public.CodeTenantNotFound, "tenant not found")
	}
	tm.AvatarObjectKey = "tenants/" + tm.ID.String() + "/01950000-0000-7000-8000-000000000002.webp"
	s.tenants[in.TenantID] = tm
	return tm, nil
}

func (s *stubTransportService) DeleteTenantAvatar(_ context.Context, actor public.TenantActor) (public.Tenant, error) {
	s.deleteTenantAvatarID = actor.TenantID
	if s.deleteTenantAvatarErr != nil {
		return public.Tenant{}, s.deleteTenantAvatarErr
	}
	tm, ok := s.tenants[actor.TenantID]
	if !ok {
		return public.Tenant{}, apperr.New(apperr.KindNotFound, public.CodeTenantNotFound, "tenant not found")
	}
	tm.AvatarObjectKey = ""
	s.tenants[actor.TenantID] = tm
	return tm, nil
}

func (s *stubTransportService) TransferOwnership(_ context.Context, in public.TenantMemberInput) (public.TenantMember, error) {
	s.transferCalls++
	return public.TenantMember{TenantID: in.TenantID, UserID: in.UserID, Role: public.RoleOwner, JoinedAt: time.Now().UTC()}, nil
}

func (s *stubTransportService) ListTenantMembers(_ context.Context, in public.ListTenantMembersInput) (public.ListTenantMembersResult, error) {
	s.lastMembersIn = in
	return public.ListTenantMembersResult{
		Items: []public.TenantMember{{
			TenantID: in.TenantID, UserID: in.ActorID, Role: public.RoleOwner,
			JoinedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			Email:    "ada@memoh.ai", DisplayName: "Ada Lovelace", UserStatus: public.UserActive,
		}},
		NextPageToken: "next-members",
		PrevPageToken: "prev-members",
	}, nil
}

func (s *stubTransportService) CreateInvitation(_ context.Context, in public.CreateTenantInvitationInput) (public.IssuedTenantInvitation, error) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	mode := s.inviteDeliveryMode
	if mode == "" {
		mode = public.InvitationDeliveryModeEmail
	}
	return public.IssuedTenantInvitation{
		Invitation: public.TenantInvitation{
			ID: public.NewTenantInvitationID(), TenantID: in.TenantID, EmailNormalized: in.Email, Role: in.Role,
			InvitedByUserID: in.ActorID, Status: public.TenantInvitationPending,
			ExpiresAt: now.Add(7 * 24 * time.Hour), CreatedAt: now,
		},
		DeliveryMode:     mode,
		ManualInvitePath: s.manualInvitePath,
	}, nil
}

func (s *stubTransportService) ResendInvitation(_ context.Context, in public.ResendTenantInvitationInput) (public.IssuedTenantInvitation, error) {
	s.resentInviteID = in.InvitationID
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	mode := s.inviteDeliveryMode
	if mode == "" {
		mode = public.InvitationDeliveryModeEmail
	}
	return public.IssuedTenantInvitation{
		Invitation: public.TenantInvitation{
			ID: in.InvitationID, TenantID: in.TenantID, EmailNormalized: "guest@example.com", Role: public.RoleMember,
			InvitedByUserID: in.ActorID, Status: public.TenantInvitationPending,
			ExpiresAt: now.Add(7 * 24 * time.Hour), CreatedAt: now,
		},
		DeliveryMode:     mode,
		ManualInvitePath: s.manualInvitePath,
	}, nil
}

func (s *stubTransportService) ListInvitations(_ context.Context, in public.ListTenantInvitationsInput) (public.ListTenantInvitationsResult, error) {
	s.lastInvitesIn = in
	return public.ListTenantInvitationsResult{
		Items: []public.TenantInvitation{{
			ID: public.NewTenantInvitationID(), TenantID: in.TenantID, EmailNormalized: "guest@example.com", Role: public.RoleMember,
			InvitedByUserID: in.ActorID, Status: public.TenantInvitationPending,
			ExpiresAt: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		}},
		NextPageToken: "next-invites",
		PrevPageToken: "prev-invites",
	}, nil
}

func (s *stubTransportService) InspectTenantInvitation(_ context.Context, in public.InspectTenantInvitationInput) (public.TenantInvitationPreview, error) {
	if in.Token == "bad" {
		return public.TenantInvitationPreview{}, apperr.New(apperr.KindNotFound, public.CodeTenantInvitationNotFound, "invitation not found")
	}
	return public.TenantInvitationPreview{
		TenantName:  "Ada Labs",
		TenantSlug:  "ada-labs",
		Role:        public.RoleMember,
		MaskedEmail: "b***@example.com",
		Status:      public.TenantInvitationPending,
		ExpiresAt:   time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
	}, nil
}

func (s *stubTransportService) DeclineTenantInvitation(_ context.Context, in public.RespondTenantInvitationInput) error {
	s.declinedToken = in.Token
	return nil
}

func (s *stubTransportService) GetGrantableScopes(_ context.Context, in public.GetGrantableScopesInput) ([]string, error) {
	s.lastGrantableIn = in
	if s.grantableErr != nil {
		return nil, s.grantableErr
	}
	return s.grantableScopes, nil
}

func (s *stubTransportService) ListTenantAPIKeys(_ context.Context, in public.ListTenantAPIKeysInput) (public.ListTenantAPIKeysResult, error) {
	s.lastTenantKeysIn = in
	prevID := uuid.NewV7()
	return public.ListTenantAPIKeysResult{
		Items: []public.TenantAPIKey{{
			ID: uuid.NewV7(), TenantID: in.TenantID, Name: "CI", KeyPrefix: "mc_tk_live_123", Environment: public.EnvLive,
			CreatedByUserID: in.ActorID, RotatedFromID: &prevID, CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		}},
		NextPageToken: "next-keys",
		PrevPageToken: "prev-keys",
	}, nil
}

func (s *stubTransportService) ListPersonalAccessTokens(_ context.Context, in public.ListPersonalAccessTokensInput) (public.ListPersonalAccessTokensResult, error) {
	s.lastPATsIn = in
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	prevID := uuid.NewV7()
	return public.ListPersonalAccessTokensResult{
		Items: []public.PersonalAccessToken{{
			ID: uuid.NewV7(), UserID: in.UserID, Name: "CLI", TokenPrefix: "mc_pat_live_123", Environment: public.EnvLive,
			RotatedFromID: &prevID, ExpiresAt: now.Add(24 * time.Hour), CreatedAt: now,
		}},
		NextPageToken: "next-pats",
		PrevPageToken: "prev-pats",
	}, nil
}

func (s *stubTransportService) ResolveAccess(_ context.Context, in credential.ResolveAccessInput) (credential.ResolveAccessResult, error) {
	keyID := public.NewTenantAPIKeyID().String()
	issuerID := public.NewUserID().String()
	return credential.ResolveAccessResult{
		Valid: true, Allowed: in.BearerToken == "good", Plane: authctx.PlaneMachine,
		CredentialKind: authctx.CredentialTenantAPIKey, CredentialID: keyID, CredentialIssuerID: issuerID, ActorID: keyID,
		TenantID: in.TenantID.String(), TenantStatus: string(public.TenantActive), Permissions: []string{string(public.PermTenantRead)},
		CacheTTLSeconds: 15,
	}, nil
}

func (s *stubTransportService) GetTenantLifecycleState(_ context.Context, tenantID public.TenantID) (public.TenantLifecycleState, error) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	delAfter := now.Add(7 * 24 * time.Hour)
	return public.TenantLifecycleState{
		Found:       true,
		TenantID:    tenantID,
		Status:      public.TenantPendingDeletion,
		Suspended:   false,
		DeleteAfter: &delAfter,
		ResolvedAt:  now,
	}, nil
}

func (s *stubTransportService) GetUserLifecycleState(_ context.Context, userID public.UserID) (public.UserLifecycleState, error) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	suspAt := now.Add(-time.Hour)
	return public.UserLifecycleState{
		Found:       true,
		UserID:      userID,
		Status:      public.UserSuspended,
		SuspendedAt: &suspAt,
		ResolvedAt:  now,
	}, nil
}

func (s *stubTransportService) services(providers *iamspi.IdentityProviderRegistry) transport.Services {
	return transport.Services{
		AuthIdentity:      s,
		AuthFactor:        s,
		AuthFederation:    s,
		AccountIdentity:   s,
		AccountFactor:     s,
		AccountFederation: s,
		Tenant:            s,
		Credential:        s,
		Authz:             s,
		Providers:         providers,
	}
}
