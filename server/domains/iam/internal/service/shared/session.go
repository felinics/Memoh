package shared

import (
	"context"
	"slices"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// Assurance levels and factor method names shared across auth ceremonies.
const (
	AAL1           = "AAL1"
	AAL2           = "AAL2"
	MethodPasskey  = "passkey"
	MethodTOTP     = "totp"
	MethodRecovery = "recovery_code"
	MethodEmailOTP = "email_otp"
	MethodPassword = "password"
)

const (
	// AssuranceAAL1 issues an AAL1 session with no initial step-up timestamp.
	AssuranceAAL1 SessionAssurance = iota
	// AssuranceAAL1WithStepUp issues an AAL1 session with an initial step-up timestamp for fresh interactive OAuth login.
	AssuranceAAL1WithStepUp
	// AssuranceAAL2 issues an AAL2 session with an initial step-up timestamp after passkey or strong-factor MFA verification.
	AssuranceAAL2
)

// SessionHelper centralizes customer locking, live session validation, browser session issuance,
// and enrolled factor snapshots so feature services stay small and consistent.
type SessionHelper struct {
	globalTx      db.GlobalTransactor
	users         ports.UserCoreRepository
	passkeys      ports.PasskeyRepository
	mfa           ports.MFARepository
	passwords     ports.PasswordRepository
	tenantMembers ports.TenantMemberRepository
	sessions      ports.SessionRepository
	oauth         ports.OAuthRepository
	providers     *iamspi.IdentityProviderRegistry
	security      *SecurityRecorder
	mailer        *OutboundMailer
	rates         *RateGuard
	clock         Clock
	settings      CustomerSettings
}

// NewSessionHelper constructs a SessionHelper from narrow repository ports.
func NewSessionHelper(
	globalTx db.GlobalTransactor,
	repos ports.Repositories,
	security *SecurityRecorder,
	mailer *OutboundMailer,
	rates *RateGuard,
	clock Clock,
	settings CustomerSettings,
) *SessionHelper {
	return &SessionHelper{
		globalTx:      globalTx,
		users:         repos.Users,
		passkeys:      repos.Passkeys,
		mfa:           repos.MFA,
		passwords:     repos.Passwords,
		tenantMembers: repos.TenantMembers,
		sessions:      repos.Sessions,
		oauth:         repos.OAuth,
		security:      security,
		mailer:        mailer,
		rates:         rates,
		clock:         clock,
		settings:      settings,
	}
}

// AttachIdentityProviders binds the customer identity provider registry used to decide which linked
// OAuth identities still count as usable primary login methods. Call it once during module wiring.
func (h *SessionHelper) AttachIdentityProviders(providers *iamspi.IdentityProviderRegistry) {
	if h != nil {
		h.providers = providers
	}
}

// PasskeysUsable reports whether WebAuthn is configured, so enrolled passkeys count as login and step-up factors.
func (h *SessionHelper) PasskeysUsable() bool {
	return h != nil && h.settings.WebAuthnEnabled
}

// OAuthProviderUsable reports whether provider is still registered as a customer identity provider.
func (h *SessionHelper) OAuthProviderUsable(provider string) bool {
	if h == nil {
		return false
	}
	_, ok := h.providers.Lookup(iamspi.IdentityPlaneCustomer, provider)
	return ok
}

// HasGlobalTx reports whether a global transaction runner is configured.
func (h *SessionHelper) HasGlobalTx() bool {
	return h != nil && h.globalTx != nil
}

// WithinGlobal executes fn in a global read-write transaction.
func (h *SessionHelper) WithinGlobal(ctx context.Context, fn func(context.Context, db.GlobalTx) error) error {
	if h == nil || h.globalTx == nil {
		return NotConfigured("customer database ports")
	}
	return h.globalTx.WithinGlobalTx(ctx, nil, fn)
}

// WithinGlobalRead executes fn in a read-only global transaction (app.global_tx='on').
func (h *SessionHelper) WithinGlobalRead(ctx context.Context, fn func(context.Context, db.GlobalReader) error) error {
	if h == nil || h.globalTx == nil {
		return NotConfigured("customer database ports")
	}
	return h.globalTx.WithinGlobalRead(ctx, nil, fn)
}

// WithinActorRead executes fn in a read-only actor-scoped transaction (app.actor_id=actorID).
func (h *SessionHelper) WithinActorRead(ctx context.Context, actorID public.UserID, fn func(context.Context, db.GlobalReader) error) error {
	if h == nil || h.globalTx == nil {
		return NotConfigured("customer database ports")
	}
	if ar, ok := h.globalTx.(db.ActorReadRunner); ok {
		return ar.WithinActorRead(ctx, actorID.UUID(), fn)
	}
	return h.globalTx.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return db.WithActorScope(txCtx, tx, actorID.UUID(), func(aCtx context.Context) error {
			return fn(aCtx, tx)
		})
	})
}

// WithinFactors executes fn inside a global transaction after confirming core session repositories are wired.
func (h *SessionHelper) WithinFactors(ctx context.Context, fn func(context.Context, db.GlobalTx) error) error {
	if h == nil || h.users == nil || h.sessions == nil {
		return NotConfigured("factor database ports")
	}
	return h.WithinGlobal(ctx, fn)
}

// ActiveUser fetches userID and verifies it is ACTIVE.
func (h *SessionHelper) ActiveUser(ctx context.Context, r db.GlobalReader, id public.UserID) (public.User, error) {
	if h == nil || h.users == nil {
		return public.User{}, NotConfigured("user repository")
	}
	user, err := h.users.GetUserByID(ctx, r, id)
	if err != nil {
		return public.User{}, err
	}
	if err := domain.RehydrateUser(user, domain.EnrolledFactors{}).RequireActive(); err != nil {
		return public.User{}, err
	}
	return user, nil
}

// ActiveUserForWrite locks userID FOR UPDATE and verifies it is ACTIVE.
func (h *SessionHelper) ActiveUserForWrite(ctx context.Context, tx db.WriteTx, id public.UserID) (public.User, error) {
	if h == nil || h.users == nil {
		return public.User{}, NotConfigured("user repository")
	}
	user, err := h.users.LockCustomer(ctx, tx, id)
	if err == nil {
		if actErr := domain.RehydrateUser(user, domain.EnrolledFactors{}).RequireActive(); actErr != nil {
			return public.User{}, actErr
		}
	}
	return user, err
}

// ActiveUserForShare share-locks userID FOR SHARE and verifies it is ACTIVE.
func (h *SessionHelper) ActiveUserForShare(ctx context.Context, tx db.WriteTx, id public.UserID) (public.User, error) {
	if h == nil || h.users == nil {
		return public.User{}, NotConfigured("user repository")
	}
	user, err := h.users.LockCustomerForShare(ctx, tx, id)
	if err != nil {
		return public.User{}, err
	}
	if actErr := domain.RehydrateUser(user, domain.EnrolledFactors{}).RequireActive(); actErr != nil {
		return public.User{}, actErr
	}
	return user, nil
}

// LockActiveCustomer locks userID FOR UPDATE and returns CodeUserInactive if missing or inactive.
func (h *SessionHelper) LockActiveCustomer(ctx context.Context, tx db.WriteTx, id public.UserID) (public.User, error) {
	if h == nil || h.users == nil {
		return public.User{}, NotConfigured("user repository")
	}
	user, err := h.users.LockCustomer(ctx, tx, id)
	if HasCode(err, public.CodeUserNotFound) || (err == nil && user.Status != public.UserActive) {
		return public.User{}, apperr.New(apperr.KindUnauthenticated, public.CodeUserInactive, "account is not active")
	}
	return user, err
}

// FindUser looks up a user by normalized email, returning (false, zero, nil) if absent.
func (h *SessionHelper) FindUser(ctx context.Context, r db.GlobalReader, email string) (bool, public.User, error) {
	if h == nil || h.users == nil {
		return false, public.User{}, NotConfigured("user repository")
	}
	user, err := h.users.GetUserByNormalizedEmail(ctx, r, email)
	if HasCode(err, public.CodeUserNotFound) {
		return false, public.User{}, nil
	}
	return err == nil, user, err
}

// LockLiveSession locks a customer browser session and verifies it is neither revoked nor expired.
func (h *SessionHelper) LockLiveSession(ctx context.Context, tx db.GlobalTx, id uuid.UUID) (public.Session, error) {
	if h == nil || h.sessions == nil {
		return public.Session{}, NotConfigured("session repository")
	}
	session, err := h.sessions.LockCustomerSession(ctx, tx, id)
	if err != nil && !HasCode(err, public.CodeSessionNotFound) {
		return public.Session{}, err
	}
	if err != nil || session.RevokedAt != nil || !session.ExpiresAt.After(h.clock.Now()) {
		return public.Session{}, apperr.New(apperr.KindUnauthenticated, public.CodeSessionNotFound, "session is not active")
	}
	return session, nil
}

// ResolveCallerSession resolves an interactive customer browser session ID from explicitSessionID or ctx.
// Non-session callers (such as personal access tokens or direct service calls) return (uuid.Nil(), false, nil).
func ResolveCallerSession(ctx context.Context, userID public.UserID, explicitSessionID uuid.UUID) (uuid.UUID, bool, error) {
	if explicitSessionID != uuid.Nil() {
		return explicitSessionID, true, nil
	}
	ac, ok := authctx.FromContext(ctx)
	if !ok || ac.CredentialKind != authctx.CredentialSession {
		return uuid.Nil(), false, nil
	}
	if ac.Plane != authctx.PlaneCustomer || ac.ActorID != userID.UUID() || ac.SessionID == "" {
		return uuid.Nil(), false, apperr.New(apperr.KindUnauthenticated, public.CodeSessionNotFound, "session is not active")
	}
	id, err := public.ParseSessionUUID(ac.SessionID)
	if err != nil {
		return uuid.Nil(), false, apperr.New(apperr.KindUnauthenticated, public.CodeSessionNotFound, "session is not active")
	}
	return id, true, nil
}

// VerifyCallerSessionTx locks and verifies the caller's live browser session when hasSession is true.
func (h *SessionHelper) VerifyCallerSessionTx(ctx context.Context, tx db.GlobalTx, userID public.UserID, sessionID uuid.UUID, hasSession bool) error {
	if !hasSession {
		return nil
	}
	session, err := h.LockLiveSession(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	if session.UserID != userID {
		return apperr.New(apperr.KindUnauthenticated, public.CodeSessionNotFound, "session is not active")
	}
	return nil
}

// AuthenticatedFactorTx locks the customer and their live browser session in a single global transaction.
func (h *SessionHelper) AuthenticatedFactorTx(ctx context.Context, actor public.SessionActor, fn func(context.Context, db.GlobalTx, public.User, public.Session) error) error {
	return h.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		user, err := h.LockActiveCustomer(txCtx, tx, actor.UserID)
		if err != nil {
			return err
		}
		session, err := h.LockLiveSession(txCtx, tx, actor.SessionID)
		if err != nil {
			return err
		}
		if session.UserID != user.ID {
			return apperr.New(apperr.KindUnauthenticated, public.CodeSessionNotFound, "session is not active")
		}
		return fn(txCtx, tx, user, session)
	})
}

// EmailLoginAvailable reports whether email OTP login is configured and usable for user.
func (h *SessionHelper) EmailLoginAvailable(user public.User) bool {
	if h == nil || h.settings.OTPPepper.IsEmpty() || !h.mailer.CanEnqueue() || !h.rates.Configured() {
		return false
	}
	_, err := domain.NormalizeIdentityEmail(user.EmailNormalized)
	return user.Status == public.UserActive && err == nil
}

// HasStrongFactor reports whether userID has a usable passkey (WebAuthn configured) or a verified TOTP factor.
func (h *SessionHelper) HasStrongFactor(ctx context.Context, tx db.GlobalTx, userID public.UserID) (bool, error) {
	if h == nil {
		return false, nil
	}
	if h.passkeys != nil && h.PasskeysUsable() {
		keys, err := h.passkeys.ListPasskeys(ctx, tx, userID)
		if err != nil {
			return false, err
		}
		if len(keys) > 0 {
			return true, nil
		}
	}
	if h.mfa != nil {
		factor, err := h.mfa.GetTOTPFactor(ctx, tx, userID)
		if err != nil {
			return false, err
		}
		if factor.VerifiedAt != nil {
			return true, nil
		}
	}
	return false, nil
}

// CheckSessionStepUp enforces recent step-up verification on session and requires AAL2
// whenever userID has a strong factor (Passkey or verified TOTP) enrolled.
func (h *SessionHelper) CheckSessionStepUp(ctx context.Context, tx db.GlobalTx, userID public.UserID, session public.Session, now time.Time) error {
	hasStrong, err := h.HasStrongFactor(ctx, tx, userID)
	if err != nil {
		return err
	}
	return domain.CheckStepUpForAssurance(session.AAL, session.StepUpVerifiedAt, hasStrong, h.settings.StepUpWindow, now)
}

// HasLocalPassword reports whether local password authentication is enabled and the user has a password stored.
func (h *SessionHelper) HasLocalPassword(ctx context.Context, tx db.GlobalTx, userID public.UserID) (bool, error) {
	if h == nil || !h.settings.LocalPasswordEnabled || h.passwords == nil {
		return false, nil
	}
	return h.passwords.HasUserPassword(ctx, tx, userID)
}

// LoadEnrolledFactors builds the User aggregate's anti-lockout factor snapshot inside an active GlobalTx.
// Only login methods usable under the current deployment configuration are counted: passkeys require
// WebAuthn to be configured and linked OAuth identities require their provider to remain registered.
func (h *SessionHelper) LoadEnrolledFactors(ctx context.Context, tx db.GlobalTx, user public.User) (domain.EnrolledFactors, error) {
	if h == nil || h.passkeys == nil || h.mfa == nil {
		return domain.EnrolledFactors{}, NotConfigured("factor database ports")
	}
	var passkeyIDs []uuid.UUID
	if h.PasskeysUsable() {
		keys, err := h.passkeys.ListPasskeys(ctx, tx, user.ID)
		if err != nil {
			return domain.EnrolledFactors{}, err
		}
		passkeyIDs = make([]uuid.UUID, 0, len(keys))
		for _, k := range keys {
			passkeyIDs = append(passkeyIDs, k.ID)
		}
	}
	factor, err := h.mfa.GetTOTPFactor(ctx, tx, user.ID)
	if err != nil {
		return domain.EnrolledFactors{}, err
	}
	hasPassword, err := h.HasLocalPassword(ctx, tx, user.ID)
	if err != nil {
		return domain.EnrolledFactors{}, err
	}
	var oauthProviders []string
	if h.oauth != nil {
		links, listErr := h.oauth.ListOAuthIdentities(ctx, tx, user.ID)
		if listErr != nil {
			return domain.EnrolledFactors{}, listErr
		}
		for _, link := range links {
			if h.OAuthProviderUsable(link.Provider) {
				oauthProviders = append(oauthProviders, link.Provider)
			}
		}
	}
	return domain.EnrolledFactors{
		PasskeyIDs:                 passkeyIDs,
		HasVerifiedTOTP:            factor.VerifiedAt != nil,
		HasLocalPassword:           hasPassword,
		OAuthProviders:             oauthProviders,
		PrimaryEmailLoginAvailable: h.EmailLoginAvailable(user),
	}, nil
}

// CompleteSessionLogin lists visible/restorable tenants (matching ListMyTenants), resolves a healthy default landing tenant,
// and issues a browser session.
func (h *SessionHelper) CompleteSessionLogin(ctx context.Context, tx db.GlobalTx, user public.User, client public.LoginClient, assurance SessionAssurance) (public.LoginResult, error) {
	if h == nil || h.tenantMembers == nil {
		return public.LoginResult{}, NotConfigured("tenant member repository")
	}
	var tenants []public.Membership
	if err := db.WithActorScope(ctx, tx, user.ID.UUID(), func(aCtx context.Context) error {
		var listErr error
		tenants, listErr = h.tenantMembers.ListUserMemberships(aCtx, tx, ports.ListUserMembershipsFilter{
			UserID:      user.ID,
			VisibleOnly: true,
			Limit:       pagination.MaxPageSize,
		})
		return listErr
	}); err != nil {
		return public.LoginResult{}, err
	}
	visibleTenants := slices.DeleteFunc(tenants, func(m public.Membership) bool {
		return !domain.RehydrateTenant(m.Tenant, nil).IsSelectableBy(m.Member.Role)
	})
	var landing *public.Membership
	if resolved, ok := domain.ResolveDefaultMembership(visibleTenants); ok {
		landing = &resolved
	}
	out, err := h.IssueBrowserSession(ctx, tx, user, landing, client, assurance)
	if err != nil {
		return public.LoginResult{}, err
	}
	out.Tenants = visibleTenants
	return out, nil
}

// IssueBrowserSession mints a new browser session token, persists its digest, records the security event,
// and emits a new-device sign-in alert when a returning user signs in from an unrecognized device or IP prefix.
func (h *SessionHelper) IssueBrowserSession(
	ctx context.Context,
	tx db.WriteTx,
	user public.User,
	membership *public.Membership,
	client public.LoginClient,
	assurance SessionAssurance,
) (public.LoginResult, error) {
	if h == nil || h.sessions == nil {
		return public.LoginResult{}, NotConfigured("session repository")
	}
	now := h.clock.Now()
	token, err := crypto.RandomBase62(public.SessionTokenLength)
	if err != nil {
		return public.LoginResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate session")
	}
	digest := crypto.SHA256Sum(token)
	metadata := public.Session{
		ID:               uuid.NewV4(),
		UserID:           user.ID,
		UserAgentSummary: authctx.SummarizeUserAgent(client.UserAgent),
		IPMasked:         authctx.MaskIP(client.ClientIP),
		CreatedAt:        now,
		ExpiresAt:        now.Add(h.settings.SessionTTL),
		AAL:              AAL1,
	}
	switch assurance {
	case AssuranceAAL2:
		metadata.AAL = AAL2
		metadata.StepUpVerifiedAt = &now
	case AssuranceAAL1WithStepUp:
		metadata.StepUpVerifiedAt = &now
	case AssuranceAAL1:
	}
	prior, err := h.sessions.ListRecentCustomerSessionsForDeviceCheck(ctx, tx, user.ID)
	if err != nil {
		return public.LoginResult{}, err
	}
	session, err := h.sessions.CreateSession(ctx, tx, metadata, digest[:])
	if err != nil {
		return public.LoginResult{}, err
	}
	if err := h.recordAndAlertBrowserSession(ctx, tx, user, prior, session, now); err != nil {
		return public.LoginResult{}, err
	}
	return public.LoginResult{
		Outcome:      public.AuthOutcomeAuthenticated,
		User:         user,
		Membership:   membership,
		Session:      session,
		SessionToken: token,
	}, nil
}

func (h *SessionHelper) recordAndAlertBrowserSession(
	ctx context.Context,
	tx db.WriteTx,
	user public.User,
	prior []ports.SessionDeviceSnapshot,
	session public.Session,
	now time.Time,
) error {
	authEventID := uuid.NewV7()
	if err := h.security.RecordEvent(ctx, tx, ports.AuthSecurityEvent{
		ID:               authEventID,
		OccurredAt:       now,
		ActorType:        SecurityActorCustomer,
		ActorID:          new(user.ID.UUID()),
		Action:           AuditSessionAuthenticated,
		TargetType:       AuditTargetSession,
		TargetID:         public.FormatSessionID(session.ID),
		Outcome:          SecurityOutcomeSuccess,
		IPMasked:         session.IPMasked,
		UserAgentSummary: session.UserAgentSummary,
	}); err != nil {
		return err
	}
	if newFP, isNew := detectNewDeviceLogin(prior, session.UserAgentSummary, session.IPMasked); isNew && h.security != nil && h.security.CanPublishAlerts() {
		return h.security.PublishDeviceLoginAlert(ctx, tx, user, authEventID, newFP, session.IPMasked, now)
	}
	return nil
}

func detectNewDeviceLogin(prior []ports.SessionDeviceSnapshot, userAgentSummary, ipMasked string) (string, bool) {
	if len(prior) == 0 {
		return "", false
	}
	newFP := domain.DeviceFingerprint(userAgentSummary)
	for _, prev := range prior {
		if domain.DeviceFingerprint(prev.UserAgentSummary) == newFP && prev.IPMasked == ipMasked {
			return newFP, false
		}
	}
	return newFP, true
}
