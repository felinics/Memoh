package shared

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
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

// SessionIssueOptions selects initial session assurance and optional explicit audit context
// recorded on the session authentication security event.
type SessionIssueOptions struct {
	Assurance SessionAssurance
	// DelegatedLoginMFAProvider names the identity provider when a local sign-in MFA challenge was
	// explicitly delegated to that provider during session issuance.
	DelegatedLoginMFAProvider string
}

// SessionHelper centralizes customer locking, live session validation, browser session issuance,
// and enrolled factor snapshots so feature services stay small and consistent.
type SessionHelper struct {
	globalTx  db.GlobalTransactor
	actorRead db.ActorReadRunner
	store     *store.Store
	providers *iamspi.IdentityProviderRegistry
	security  *SecurityRecorder
	mailer    *OutboundMailer
	rates     *RateGuard
	clock     Clock
	settings  CustomerSettings
}

// NewSessionHelper constructs a SessionHelper backed by the concrete IAM store.
func NewSessionHelper(
	globalTx db.GlobalTransactor,
	actorRead db.ActorReadRunner,
	st *store.Store,
	security *SecurityRecorder,
	mailer *OutboundMailer,
	rates *RateGuard,
	clock Clock,
	settings CustomerSettings,
) *SessionHelper {
	return &SessionHelper{
		globalTx:  globalTx,
		actorRead: actorRead,
		store:     st,
		security:  security,
		mailer:    mailer,
		rates:     rates,
		clock:     clock,
		settings:  settings,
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
	_, ok := h.providers.Lookup(provider)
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
	if h == nil || (h.actorRead == nil && h.globalTx == nil) {
		return NotConfigured("customer database ports")
	}
	if h.actorRead != nil {
		return h.actorRead.WithinActorRead(ctx, actorID.UUID(), fn)
	}
	return h.globalTx.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return db.WithActorScope(txCtx, tx, actorID.UUID(), func(aCtx context.Context) error {
			return fn(aCtx, tx)
		})
	})
}

// WithinFactors executes fn inside a global transaction after confirming the IAM store is wired.
func (h *SessionHelper) WithinFactors(ctx context.Context, fn func(context.Context, db.GlobalTx) error) error {
	if h == nil || h.store == nil {
		return NotConfigured("factor database ports")
	}
	return h.WithinGlobal(ctx, fn)
}

// ActiveUser fetches userID and verifies it is ACTIVE.
func (h *SessionHelper) ActiveUser(ctx context.Context, r db.GlobalReader, id public.UserID) (public.User, error) {
	if h == nil || h.store == nil {
		return public.User{}, NotConfigured("user store")
	}
	user, err := h.store.GetUserByID(ctx, r, id)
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
	if h == nil || h.store == nil {
		return public.User{}, NotConfigured("user store")
	}
	user, err := h.store.LockCustomer(ctx, tx, id)
	if err == nil {
		if actErr := domain.RehydrateUser(user, domain.EnrolledFactors{}).RequireActive(); actErr != nil {
			return public.User{}, actErr
		}
	}
	return user, err
}

// ActiveUserForShare share-locks userID FOR SHARE and verifies it is ACTIVE.
func (h *SessionHelper) ActiveUserForShare(ctx context.Context, tx db.WriteTx, id public.UserID) (public.User, error) {
	if h == nil || h.store == nil {
		return public.User{}, NotConfigured("user store")
	}
	user, err := h.store.LockCustomerForShare(ctx, tx, id)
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
	if h == nil || h.store == nil {
		return public.User{}, NotConfigured("user store")
	}
	user, err := h.store.LockCustomer(ctx, tx, id)
	if HasCode(err, public.CodeUserNotFound) || (err == nil && user.Status != public.UserActive) {
		return public.User{}, apperr.New(apperr.KindUnauthenticated, public.CodeUserInactive, "account is not active")
	}
	return user, err
}

// FindUser looks up a user by normalized email, returning (false, zero, nil) if absent.
func (h *SessionHelper) FindUser(ctx context.Context, r db.GlobalReader, email string) (bool, public.User, error) {
	if h == nil || h.store == nil {
		return false, public.User{}, NotConfigured("user store")
	}
	user, err := h.store.GetUserByNormalizedEmail(ctx, r, email)
	if HasCode(err, public.CodeUserNotFound) {
		return false, public.User{}, nil
	}
	return err == nil, user, err
}

// LockLiveSession locks a customer browser session and verifies it is neither revoked nor expired.
func (h *SessionHelper) LockLiveSession(ctx context.Context, tx db.GlobalTx, id uuid.UUID) (public.Session, error) {
	if h == nil || h.store == nil {
		return public.Session{}, NotConfigured("session store")
	}
	session, err := h.store.LockCustomerSession(ctx, tx, id)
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
		if session.SessionSource == domain.SessionSourceNative {
			return apperr.New(apperr.KindPermissionDenied, authctx.CodeCustomerOnly, "interactive browser session required")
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
	if h == nil || h.store == nil {
		return false, nil
	}
	if h.PasskeysUsable() {
		keys, err := h.store.ListPasskeys(ctx, tx, userID)
		if err != nil {
			return false, err
		}
		if len(keys) > 0 {
			return true, nil
		}
	}
	factor, err := h.store.GetTOTPFactor(ctx, tx, userID)
	if err != nil {
		return false, err
	}
	if factor.VerifiedAt != nil {
		return true, nil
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
	if h == nil || !h.settings.LocalPasswordEnabled || h.store == nil {
		return false, nil
	}
	return h.store.HasUserPassword(ctx, tx, userID)
}

// LoadEnrolledFactors builds the User aggregate's anti-lockout factor snapshot inside an active GlobalTx.
// Only login methods usable under the current deployment configuration are counted: passkeys require
// WebAuthn to be configured and linked OAuth identities require their provider to remain registered.
func (h *SessionHelper) LoadEnrolledFactors(ctx context.Context, tx db.GlobalTx, user public.User) (domain.EnrolledFactors, error) {
	if h == nil || h.store == nil {
		return domain.EnrolledFactors{}, NotConfigured("factor database ports")
	}
	var passkeyIDs []uuid.UUID
	if h.PasskeysUsable() {
		keys, err := h.store.ListPasskeys(ctx, tx, user.ID)
		if err != nil {
			return domain.EnrolledFactors{}, err
		}
		passkeyIDs = make([]uuid.UUID, 0, len(keys))
		for _, k := range keys {
			passkeyIDs = append(passkeyIDs, k.ID)
		}
	}
	factor, err := h.store.GetTOTPFactor(ctx, tx, user.ID)
	if err != nil {
		return domain.EnrolledFactors{}, err
	}
	hasPassword, err := h.HasLocalPassword(ctx, tx, user.ID)
	if err != nil {
		return domain.EnrolledFactors{}, err
	}
	links, listErr := h.store.ListOAuthIdentities(ctx, tx, user.ID)
	if listErr != nil {
		return domain.EnrolledFactors{}, listErr
	}
	var oauthProviders []string
	for _, link := range links {
		if h.OAuthProviderUsable(link.Provider) {
			oauthProviders = append(oauthProviders, link.Provider)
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
func (h *SessionHelper) CompleteSessionLogin(
	ctx context.Context,
	tx db.GlobalTx,
	user public.User,
	client public.LoginClient,
	opts SessionIssueOptions,
) (public.LoginResult, error) {
	if h == nil || h.store == nil {
		return public.LoginResult{}, NotConfigured("tenant member store")
	}
	var tenants []public.Membership
	if err := db.WithActorScope(ctx, tx, user.ID.UUID(), func(aCtx context.Context) error {
		var listErr error
		tenants, listErr = h.store.ListUserMemberships(aCtx, tx, store.ListUserMembershipsFilter{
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
	out, err := h.IssueBrowserSession(ctx, tx, user, landing, client, opts)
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
	opts SessionIssueOptions,
) (public.LoginResult, error) {
	if h == nil || h.store == nil {
		return public.LoginResult{}, NotConfigured("session store")
	}
	now := h.clock.Now()
	token, err := crypto.RandomBase62(public.SessionTokenLength)
	if err != nil {
		return public.LoginResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate session")
	}
	digest := crypto.SHA256Sum(token)
	maxTTL := h.settings.SessionMaxTTLOrDefault()
	idleTTL := min(h.settings.SessionIdleTTLOrDefault(), maxTTL)
	metadata := public.Session{
		ID:                uuid.NewV4(),
		UserID:            user.ID,
		UserAgentSummary:  authctx.SummarizeUserAgent(client.UserAgent),
		IPMasked:          authctx.MaskIP(client.ClientIP),
		CreatedAt:         now,
		ExpiresAt:         now.Add(idleTTL),
		AbsoluteExpiresAt: now.Add(maxTTL),
		AAL:               AAL1,
	}
	switch opts.Assurance {
	case AssuranceAAL2:
		metadata.AAL = AAL2
		metadata.StepUpVerifiedAt = &now
	case AssuranceAAL1WithStepUp:
		metadata.StepUpVerifiedAt = &now
	case AssuranceAAL1:
	}
	prior, err := h.store.ListRecentCustomerSessionsForDeviceCheck(ctx, tx, user.ID)
	if err != nil {
		return public.LoginResult{}, err
	}
	session, err := h.store.CreateSession(ctx, tx, metadata, digest[:])
	if err != nil {
		return public.LoginResult{}, err
	}
	if err := h.recordAndAlertBrowserSession(ctx, tx, user, prior, session, now, opts); err != nil {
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
	prior []store.SessionDeviceSnapshot,
	session public.Session,
	now time.Time,
	opts SessionIssueOptions,
) error {
	eventMeta, err := marshalSessionAuthMetadata(opts)
	if err != nil {
		return err
	}
	authEventID := uuid.NewV7()
	if err := h.security.RecordEvent(ctx, tx, domain.AuthSecurityEvent{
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
		Metadata:         eventMeta,
	}); err != nil {
		return err
	}
	if newFP, isNew := detectNewDeviceLogin(prior, session.UserAgentSummary, session.IPMasked); isNew && h.security != nil && h.security.CanPublishAlerts() {
		return h.security.PublishDeviceLoginAlert(ctx, tx, user, authEventID, newFP, session.IPMasked, now)
	}
	return nil
}

func marshalSessionAuthMetadata(opts SessionIssueOptions) (jsontext.Value, error) {
	if opts.DelegatedLoginMFAProvider == "" {
		return nil, nil
	}
	raw, err := json.Marshal(struct {
		LoginMFADelegated bool   `json:"login_mfa_delegated"`
		Provider          string `json:"provider"`
	}{
		LoginMFADelegated: true,
		Provider:          opts.DelegatedLoginMFAProvider,
	})
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to marshal session authentication metadata")
	}
	return raw, nil
}

func detectNewDeviceLogin(prior []store.SessionDeviceSnapshot, userAgentSummary, ipMasked string) (string, bool) {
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
