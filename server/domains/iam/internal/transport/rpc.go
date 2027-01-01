// Package transport mounts customer and internal ConnectRPC services and OAuth/email HTTP routes for IAM.
package transport

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	iamauthzv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1/iamauthzv1connect"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	defaultMFATicketTTL       = time.Duration(shared.DefaultFactorChallengeTTLMinutes) * time.Minute
	defaultSignupTicketTTL    = time.Duration(shared.DefaultSignupTicketTTLMinutes) * time.Minute
	defaultOAuthStateTTL      = time.Duration(shared.DefaultOAuthStateTTLMinutes) * time.Minute
	defaultOneTapNonceTTL     = time.Duration(shared.DefaultOAuthStateTTLMinutes) * time.Minute
	defaultAdmissionTicketTTL = 15 * time.Minute

	serviceNameAuth          = "AuthService"
	serviceNameAccount       = "AccountService"
	serviceNameTenant        = "TenantService"
	serviceNameCredential    = "CredentialService"
	serviceNameNativeSession = "NativeSessionService"
	serviceNameAuthz         = "AuthzService"
)

// AuthIdentityService is the narrow identity sub-service contract used by AuthHandler
// and internal lifecycle reconciliation reads on AuthzHandler.
type AuthIdentityService interface {
	public.LifecycleReader
	SendEmailOTP(ctx context.Context, in public.SendEmailOTPInput, acceptLang string) (public.SendEmailOTPResult, error)
	VerifyEmailOTP(ctx context.Context, in public.VerifyEmailOTPInput) (public.LoginResult, error)
	VerifyEmailMagicLink(ctx context.Context, in public.VerifyEmailMagicLinkInput) (public.LoginResult, error)
	RegisterWithPassword(ctx context.Context, in public.RegisterWithPasswordInput) (public.LoginResult, error)
	LoginWithPassword(ctx context.Context, in public.LoginWithPasswordInput) (public.LoginResult, error)
	GetPendingSignup(ctx context.Context, rawTicket, clientIP string) (public.PendingSignup, error)
	CompleteSignup(ctx context.Context, in public.CompleteSignupInput) (result public.CompleteSignupResult, consumed bool, err error)
	CancelPendingSignup(ctx context.Context, rawTicket, clientIP string) error
	Logout(ctx context.Context, userID public.UserID, currentID uuid.UUID) error
}

// AuthFactorService is the narrow factor sub-service contract used by AuthHandler.
type AuthFactorService interface {
	BeginPasskeyLogin(ctx context.Context, clientIP string) (public.WebAuthnOptions, error)
	FinishPasskeyLogin(ctx context.Context, challengeID uuid.UUID, rawJSON string, client public.LoginClient) (public.LoginResult, error)
	VerifyMFAChallenge(ctx context.Context, proof public.MFAProof, client public.LoginClient) (public.LoginResult, error)
	BeginPasskeyMFAChallenge(ctx context.Context, ticket, clientIP string) (public.WebAuthnOptions, error)
	FinishPasskeyMFAChallenge(ctx context.Context, ticket string, challengeID uuid.UUID, assertion string, client public.LoginClient) (public.LoginResult, error)
}

// AuthFederationService is the narrow federation sub-service contract used by AuthHandler and OAuth routes.
type AuthFederationService interface {
	StartOAuth(ctx context.Context, providerName, returnTo, invite, signupInvite, locale, clientIP, acceptLang string) (public.OAuthStart, error)
	FinishOAuth(ctx context.Context, in public.OAuthCallbackInput) (result public.OAuthLogin, consumed bool, err error)
	BeginGoogleOneTap(ctx context.Context, existingSecret, clientIP string) (public.GoogleOneTapConfig, error)
	CompleteGoogleOneTap(ctx context.Context, in public.CompleteGoogleOneTapInput, acceptLang string) (public.LoginResult, error)
	StartDeviceAuthorization(ctx context.Context, in public.DeviceStartInput) (public.DeviceStart, error)
	InspectDeviceAuthorization(ctx context.Context, actor public.SessionActor, rawUserCode, clientIP string) (public.DeviceDetails, error)
	ApproveDeviceAuthorization(ctx context.Context, actor public.SessionActor, rawUserCode string, overrideTenant *public.TenantID, clientIP string) error
	DenyDeviceAuthorization(ctx context.Context, actor public.SessionActor, rawUserCode, clientIP string) error
	PollDeviceToken(ctx context.Context, rawDeviceCode, clientIP string) (public.IssuedPersonalAccessToken, error)
}

// AccountIdentityService is the narrow identity sub-service contract used by AccountHandler.
type AccountIdentityService interface {
	GetMe(ctx context.Context, userID public.UserID, sessionID uuid.UUID) (public.User, *time.Time, error)
	UpdateMyProfile(ctx context.Context, in public.UpdateMyProfileInput) (public.User, error)
	UploadMyAvatar(ctx context.Context, in public.UploadMyAvatarInput) (public.User, error)
	DeleteMyAvatar(ctx context.Context, userID public.UserID) (public.User, error)
	DeleteMyAccount(ctx context.Context, actor public.SessionActor) error
	ListSessions(ctx context.Context, in public.ListSessionsInput) (public.ListSessionsResult, error)
	RevokeSession(ctx context.Context, userID public.UserID, id uuid.UUID) error
	RevokeOtherSessions(ctx context.Context, userID public.UserID, currentID uuid.UUID) error
	BeginEmailChange(ctx context.Context, actor public.SessionActor, newEmail, clientIP string) (public.EmailChange, error)
	GetPendingEmailChange(ctx context.Context, userID public.UserID) (public.PendingEmailChange, bool, error)
	ConfirmEmailChange(ctx context.Context, actor public.SessionActor, proof public.EmailChangeProof) (public.RotatedSession, error)
	AbortPendingEmailChange(ctx context.Context, actor public.SessionActor) error
	CancelEmailChange(ctx context.Context, token, clientIP string) error
	ChangePassword(ctx context.Context, in public.ChangePasswordInput) error
}

// AccountFactorService is the narrow factor sub-service contract used by AccountHandler.
type AccountFactorService interface {
	BeginPasskeyRegistration(ctx context.Context, actor public.SessionActor) (public.WebAuthnOptions, error)
	FinishPasskeyRegistration(ctx context.Context, actor public.SessionActor, challengeID uuid.UUID, nickname, rawJSON string, requireLoginMFA *bool) (public.PasskeyRegistrationResult, error)
	ListPasskeys(ctx context.Context, actor public.SessionActor) (public.PasskeyList, error)
	RenamePasskey(ctx context.Context, actor public.SessionActor, id uuid.UUID, name string) (public.Passkey, error)
	DeletePasskey(ctx context.Context, actor public.SessionActor, id uuid.UUID) error
	GetMFAStatus(ctx context.Context, actor public.SessionActor) (public.MFAStatus, error)
	SetLoginMFA(ctx context.Context, actor public.SessionActor, enabled bool) ([]string, error)
	CompleteLoginMFAWithRecoveryCode(ctx context.Context, actor public.SessionActor, recoveryCode string, client public.LoginClient) (int32, error)
	BeginTOTPEnrollment(ctx context.Context, actor public.SessionActor) (public.TOTPEnrollment, error)
	ConfirmTOTPEnrollment(ctx context.Context, actor public.SessionActor, code string) ([]string, error)
	DisableTOTP(ctx context.Context, actor public.SessionActor) error
	RegenerateRecoveryCodes(ctx context.Context, actor public.SessionActor) ([]string, error)
	BeginStepUp(ctx context.Context, actor public.SessionActor, preferredMethod, clientIP string) (public.StepUpOptions, error)
	VerifyStepUp(ctx context.Context, actor public.SessionActor, proof public.StepUpProof) error
	BeginPasskeyStepUp(ctx context.Context, actor public.SessionActor) (public.WebAuthnOptions, error)
	FinishPasskeyStepUp(ctx context.Context, actor public.SessionActor, challengeID uuid.UUID, assertion string, client public.LoginClient) error
}

// AccountFederationService is the narrow federation sub-service contract used by AccountHandler.
type AccountFederationService interface {
	BeginOAuthLink(ctx context.Context, actor public.SessionActor, providerName, returnTo string) (public.OAuthStart, error)
	ListOAuthIdentities(ctx context.Context, actor public.SessionActor) ([]public.OAuthIdentity, error)
	UnlinkOAuthIdentity(ctx context.Context, actor public.SessionActor, providerName string) error
}

// TenantService is the narrow tenant sub-service contract used by TenantHandler.
type TenantService interface {
	GetCurrentTenant(ctx context.Context, tenantID public.TenantID) (public.Tenant, public.Role, error)
	ListMyTenants(ctx context.Context, in public.ListMyTenantsInput) (public.ListMyTenantsResult, error)
	CreateTenant(ctx context.Context, in public.CreateTenantInput) (public.Membership, error)
	UpdateTenant(ctx context.Context, in public.UpdateTenantInput) (public.Tenant, error)
	UploadTenantAvatar(ctx context.Context, in public.UploadTenantAvatarInput) (public.Tenant, error)
	DeleteTenantAvatar(ctx context.Context, actor public.TenantActor) (public.Tenant, error)
	ScheduleTenantDeletion(ctx context.Context, actor public.TenantActor) (public.Tenant, error)
	RestoreTenant(ctx context.Context, actor public.TenantActor) (public.Tenant, error)
	LeaveTenant(ctx context.Context, actor public.TenantActor) error
	TransferOwnership(ctx context.Context, in public.TenantMemberInput) (public.TenantMember, error)
	ListTenantMembers(ctx context.Context, in public.ListTenantMembersInput) (public.ListTenantMembersResult, error)
	UpdateMemberRole(ctx context.Context, in public.UpdateMemberRoleInput) (public.TenantMember, error)
	RemoveMember(ctx context.Context, in public.TenantMemberInput) error
	CreateInvitation(ctx context.Context, in public.CreateTenantInvitationInput) (public.IssuedTenantInvitation, error)
	ListInvitations(ctx context.Context, in public.ListTenantInvitationsInput) (public.ListTenantInvitationsResult, error)
	ResendInvitation(ctx context.Context, in public.ResendTenantInvitationInput) (public.IssuedTenantInvitation, error)
	RevokeInvitation(ctx context.Context, in public.RevokeTenantInvitationInput) (public.TenantInvitation, error)
	InspectTenantInvitation(ctx context.Context, in public.InspectTenantInvitationInput) (public.TenantInvitationPreview, error)
	AcceptTenantInvitation(ctx context.Context, in public.RespondTenantInvitationInput) (public.Membership, error)
	DeclineTenantInvitation(ctx context.Context, in public.RespondTenantInvitationInput) error
}

// CredentialService is the narrow credential sub-service contract used by CredentialHandler.
type CredentialService interface {
	GetGrantableScopes(ctx context.Context, in public.GetGrantableScopesInput) ([]string, error)
	CreateTenantAPIKey(ctx context.Context, in public.CreateTenantAPIKeyInput) (public.IssuedTenantAPIKey, error)
	ListTenantAPIKeys(ctx context.Context, in public.ListTenantAPIKeysInput) (public.ListTenantAPIKeysResult, error)
	RotateTenantAPIKey(ctx context.Context, actor public.TenantActor, in public.RotateCredentialInput) (public.IssuedTenantAPIKey, error)
	RevokeTenantAPIKey(ctx context.Context, actor public.TenantActor, id uuid.UUID) error
	CreatePersonalAccessToken(ctx context.Context, in public.CreatePersonalAccessTokenInput) (public.IssuedPersonalAccessToken, error)
	ListPersonalAccessTokens(ctx context.Context, in public.ListPersonalAccessTokensInput) (public.ListPersonalAccessTokensResult, error)
	RotatePersonalAccessToken(ctx context.Context, user public.UserID, in public.RotateCredentialInput) (public.IssuedPersonalAccessToken, error)
	RevokePersonalAccessToken(ctx context.Context, user public.UserID, id uuid.UUID) error
}

// AuthzService is the narrow internal verification contract used by AuthzHandler.
type AuthzService interface {
	ResolveAccess(ctx context.Context, in credential.ResolveAccessInput) (credential.ResolveAccessResult, error)
}

// NativeSessionService is the narrow native-session sub-service contract used by NativeSessionHandler.
type NativeSessionService interface {
	ClaimWorkspaceEnrollment(context.Context, public.EnrollmentClaim) (public.NewEnrollmentReceipt, error)
	ClaimWorkspaceEnrollmentReuse(context.Context, public.EnrollmentClaim, public.UserID, public.SessionID) (public.EnrollmentReceipt, error)
	CompleteWorkspaceEnrollment(context.Context, iamspi.PortalCompletion) (time.Time, error)
	StartNativeLogin(ctx context.Context, in public.StartNativeLoginInput) (public.StartNativeLoginResult, error)
	InspectNativeLogin(ctx context.Context, actor public.SessionActor, rawUserCode, clientIP string) (public.NativeLoginDetails, error)
	ApproveNativeLogin(ctx context.Context, actor public.SessionActor, rawUserCode string, selectedTenant *public.TenantID, clientIP string) error
	DenyNativeLogin(ctx context.Context, actor public.SessionActor, rawUserCode, clientIP string) error
	PollNativeLogin(ctx context.Context, rawDeviceCode, rawVerifier, clientIP string) (public.PollNativeLoginResult, error)
	IssueNativeTicket(ctx context.Context, in public.IssueNativeTicketInput) (public.IssuedNativeTicket, error)
	SwitchNativeTeam(ctx context.Context, in public.SwitchNativeTeamInput) (public.SwitchedNativeTeam, error)
	RevokeNativeSession(ctx context.Context, userID public.UserID, callerSessionID, requestedSessionID public.SessionID) (bool, error)
}

// AvatarReader validates avatar routes and serves immutable avatar objects over HTTP.
type AvatarReader interface {
	ValidatePath(kind, id, file string) (string, error)
	Head(ctx context.Context, key string) (int64, error)
	Open(ctx context.Context, key string) (io.ReadCloser, int64, error)
}

// Services bundles the orthogonal IAM domain service collaborators wired into the 5 transport handlers.
type Services struct {
	AuthIdentity      AuthIdentityService
	AuthFactor        AuthFactorService
	AuthFederation    AuthFederationService
	AccountIdentity   AccountIdentityService
	AccountFactor     AccountFactorService
	AccountFederation AccountFederationService
	Tenant            TenantService
	Credential        CredentialService
	NativeSession     NativeSessionService
	Authz             AuthzService
	Providers         *iamspi.IdentityProviderRegistry
	Avatars           AvatarReader
}

// Options controls cookie and redirect route settings for IAM HTTP and ConnectRPC handlers.
type Options struct {
	SessionCookieName        string
	MFATicketTTL             time.Duration
	SignupTicketTTL          time.Duration
	OAuthStateTTL            time.Duration
	OneTapNonceTTL           time.Duration
	AdmissionTicketTTL       time.Duration
	PublicBaseURL            string
	AvatarPublicBaseURL      string
	FrontendBaseURL          string
	CustomerAuthorizeOrigins []string
	LoginPath                string
	MFAPath                  string
	SignupCompletePath       string
	RestrictedSignupPath     string
	DeviceVerifyPath         string
	EmailChangeCancelPath    string
	EmailChangeResultPath    string
	EmailChangeEnabled       bool
	WebAuthnEnabled          bool
	WebAuthnRelatedOrigins   []string
	LocalPasswordEnabled     bool
	AvatarsEnabled           bool
	Now                      func() time.Time
}

// Handlers holds the symmetric ConnectRPC handlers and HTTP federation route mounts for IAM.
type Handlers struct {
	Auth          *AuthHandler
	Account       *AccountHandler
	Tenant        *TenantHandler
	Credential    *CredentialHandler
	NativeSession *NativeSessionHandler
	Authz         *AuthzHandler

	oauth     *customerOAuthRoutes
	avatars   AvatarReader
	options   Options
	providers *iamspi.IdentityProviderRegistry
}

// New constructs all symmetric IAM ConnectRPC handlers and HTTP OAuth/email route bindings.
func New(svcs Services, opts Options) *Handlers {
	h := &Handlers{
		Auth:          &AuthHandler{identity: svcs.AuthIdentity, factor: svcs.AuthFactor, federation: svcs.AuthFederation, options: opts},
		Account:       &AccountHandler{identity: svcs.AccountIdentity, factor: svcs.AccountFactor, federation: svcs.AccountFederation, options: opts},
		Tenant:        &TenantHandler{svc: svcs.Tenant, options: opts},
		Credential:    &CredentialHandler{svc: svcs.Credential},
		NativeSession: &NativeSessionHandler{svc: svcs.NativeSession, options: opts},
		Authz:         &AuthzHandler{svc: svcs.Authz, lifecycle: svcs.AuthIdentity},
		oauth:         &customerOAuthRoutes{federation: svcs.AuthFederation, providers: svcs.Providers, options: opts},
		avatars:       svcs.Avatars,
		options:       opts,
		providers:     svcs.Providers,
	}
	return h
}

// RegisterPublic mounts the 5 customer-plane memoh.iam.v1 ConnectRPC services plus dynamic OAuth, avatar, and email-change HTTP routes.
func (h *Handlers) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if reg == nil {
		return
	}
	h.oauth.register(router)
	h.registerAvatarRoutes(router)
	h.registerWellKnownRoutes(router)
	if h.options.EmailChangeEnabled {
		h.Account.registerEmailChangeCancelPage(router)
	}
	registerAuthCeremonyCookies(router)
	reg.MountRouter(router, iamv1.File_memoh_iam_v1_auth_proto.Services().ByName(serviceNameAuth), func(srv *connect.Server) {
		iamv1connect.RegisterAuthServiceHandler(srv, h.Auth)
	})
	reg.MountRouter(router, iamv1.File_memoh_iam_v1_account_proto.Services().ByName(serviceNameAccount), func(srv *connect.Server) {
		iamv1connect.RegisterAccountServiceHandler(srv, h.Account)
	})
	reg.MountRouter(router, iamv1.File_memoh_iam_v1_tenant_proto.Services().ByName(serviceNameTenant), func(srv *connect.Server) {
		iamv1connect.RegisterTenantServiceHandler(srv, h.Tenant)
	})
	reg.MountRouter(router, iamv1.File_memoh_iam_v1_credential_proto.Services().ByName(serviceNameCredential), func(srv *connect.Server) {
		iamv1connect.RegisterCredentialServiceHandler(srv, h.Credential)
	})
	h.RegisterNativeSessionService(reg, router)
}

// RegisterNativeSessionService mounts memoh.iam.v1.NativeSessionService onto reg and router.
func (h *Handlers) RegisterNativeSessionService(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if reg == nil || h == nil || h.NativeSession == nil {
		return
	}
	reg.MountRouter(router, iamv1.File_memoh_iam_v1_native_session_proto.Services().ByName(serviceNameNativeSession), func(srv *connect.Server) {
		iamv1connect.RegisterNativeSessionServiceHandler(srv, h.NativeSession)
	})
}

// RegisterInternal mounts the internal H2C memoh.iam.authz.v1.AuthzService.
func (h *Handlers) RegisterInternal(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if reg == nil {
		return
	}
	reg.MountRouter(router, iamauthzv1.File_memoh_iam_authz_v1_authz_proto.Services().ByName(serviceNameAuthz), func(srv *connect.Server) {
		iamauthzv1connect.RegisterAuthzServiceHandler(srv, h.Authz)
	})
}

func registerAuthCeremonyCookies(router *httpkit.Router) {
	if router == nil {
		return
	}
	for _, proc := range []string{
		iamv1connect.AuthServiceVerifyMFAChallengeProcedure,
		iamv1connect.AuthServiceBeginPasskeyMFAChallengeProcedure,
		iamv1connect.AuthServiceFinishPasskeyMFAChallengeProcedure,
	} {
		router.RegisterCeremonyCookies(http.MethodPost, proc, public.HostMFATicketCookieName, public.LocalMFATicketCookieName)
	}
	for _, proc := range []string{
		iamv1connect.AuthServiceGetPendingSignupProcedure,
		iamv1connect.AuthServiceCompleteSignupProcedure,
		iamv1connect.AuthServiceCancelPendingSignupProcedure,
	} {
		router.RegisterCeremonyCookies(http.MethodPost, proc, public.HostSignupTicketCookieName, public.LocalSignupTicketCookieName)
	}
	for _, proc := range []string{
		iamv1connect.AuthServiceBeginGoogleOneTapProcedure,
		iamv1connect.AuthServiceCompleteGoogleOneTapProcedure,
	} {
		router.RegisterCeremonyCookies(http.MethodPost, proc, public.HostOneTapNonceCookieName, public.LocalOneTapNonceCookieName)
	}
}

func (o Options) mfaTicketTTL() time.Duration {
	if o.MFATicketTTL > 0 {
		return o.MFATicketTTL
	}
	return defaultMFATicketTTL
}

func (o Options) signupTicketTTL() time.Duration {
	if o.SignupTicketTTL > 0 {
		return o.SignupTicketTTL
	}
	return defaultSignupTicketTTL
}

func (o Options) oauthStateTTL() time.Duration {
	if o.OAuthStateTTL > 0 {
		return o.OAuthStateTTL
	}
	return defaultOAuthStateTTL
}

func (o Options) oneTapNonceTTL() time.Duration {
	if o.OneTapNonceTTL > 0 {
		return o.OneTapNonceTTL
	}
	return defaultOneTapNonceTTL
}

func (o Options) admissionTicketTTL() time.Duration {
	if o.AdmissionTicketTTL > 0 {
		return o.AdmissionTicketTTL
	}
	return defaultAdmissionTicketTTL
}

func (o Options) loginPath() string {
	if v := strings.TrimSpace(o.LoginPath); v != "" {
		return v
	}
	return shared.DefaultLoginPath
}

func (o Options) mfaPath() string {
	if v := strings.TrimSpace(o.MFAPath); v != "" {
		return v
	}
	return shared.DefaultMFAPath
}

func (o Options) signupCompletePath() string {
	if v := strings.TrimSpace(o.SignupCompletePath); v != "" {
		return v
	}
	return shared.DefaultSignupCompletePath
}

func (o Options) restrictedSignupPath() string {
	if v := strings.TrimSpace(o.RestrictedSignupPath); v != "" {
		return v
	}
	return o.loginPath()
}

func (o Options) deviceVerifyPath() string {
	if v := strings.TrimSpace(o.DeviceVerifyPath); v != "" {
		return v
	}
	return shared.DefaultDeviceVerifyPath
}

func (o Options) emailChangeCancelPath() string {
	if v := strings.TrimSpace(o.EmailChangeCancelPath); v != "" {
		return v
	}
	return public.EmailChangeCancelPath
}

func (o Options) emailChangeResultPath() string {
	if v := strings.TrimSpace(o.EmailChangeResultPath); v != "" {
		return v
	}
	return shared.DefaultEmailChangeResultPath
}

func mergeOrigins(groups ...[]string) []string {
	var out []string
	for _, group := range groups {
		for _, raw := range group {
			v := strings.TrimSpace(raw)
			if v != "" && !slices.Contains(out, v) {
				out = append(out, v)
			}
		}
	}
	return out
}
