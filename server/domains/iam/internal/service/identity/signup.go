package identity

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	primaryMethodOAuth      = "OAUTH"
	rateLimitSignupInspect  = "signup.inspect"
	rateLimitSignupComplete = "signup.complete"
	rateLimitSignupCancel   = "signup.cancel"
	signupTicketRandomLen   = 32
	signupRateDigestBytes   = 8
)

// IssueSignupTicketInput carries verified prospective user identity context used to mint a short-lived signup ticket.
type IssueSignupTicketInput struct {
	Email                 string
	AuthMethod            string
	SuggestedDisplayName  string
	SuggestedTenantName   string
	TenantInvitationToken string
	SignupInviteCode      string
	Locale                string
	ReturnTo              string
	Client                public.LoginClient
	PendingOAuth          *domain.PendingOAuthSignupRecord
}

// RequiresSignupConfirmation reports whether new OAuth and email OTP signups pause for explicit pre-signup consent.
func (s *Service) RequiresSignupConfirmation() bool {
	return s.settings.RequireSignupConfirmation
}

// IssueSignupTicket stores a short-lived one-time pre-signup confirmation ticket in CeremonyStore
// outside any PostgreSQL transaction and returns an AuthOutcomeSignupRequired result carrying the raw ticket once.
func (s *Service) IssueSignupTicket(ctx context.Context, in IssueSignupTicketInput) (public.LoginResult, error) {
	if s.ceremonies == nil {
		return public.LoginResult{}, shared.NotConfigured("ceremony store")
	}
	email, err := domain.NormalizeIdentityEmail(in.Email)
	if err != nil {
		return public.LoginResult{}, err
	}
	rawTicket, _, digest, err := crypto.GenerateStructuredToken(public.SignupTicketTokenPrefix, signupTicketRandomLen)
	if err != nil {
		return public.LoginResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate signup ticket")
	}
	now := s.clock.Now()
	ttl := s.settings.SignupTicketTTLOrDefault()
	var pendingOAuth *domain.PendingOAuthSignupRecord
	if in.PendingOAuth != nil {
		cp := *in.PendingOAuth
		pendingOAuth = &cp
	}
	record := domain.SignupTicketRecord{
		TicketID:              uuid.NewV7(),
		EmailNormalized:       email,
		AuthMethod:            strings.TrimSpace(in.AuthMethod),
		SuggestedDisplayName:  sanitizeOptionalDisplayNameHint(in.SuggestedDisplayName),
		SuggestedTenantName:   sanitizeOptionalDisplayNameHint(in.SuggestedTenantName),
		TenantInvitationToken: strings.TrimSpace(in.TenantInvitationToken),
		SignupInviteCode:      strings.TrimSpace(in.SignupInviteCode),
		Locale:                strings.TrimSpace(in.Locale),
		ReturnTo:              safeSignupReturnPath(in.ReturnTo),
		IPMasked:              authctx.MaskIP(in.Client.ClientIP),
		UserAgentSummary:      authctx.SummarizeUserAgent(in.Client.UserAgent),
		IssuedAt:              now,
		ExpiresAt:             now.Add(ttl),
		PendingOAuth:          pendingOAuth,
	}
	if saveErr := s.ceremonies.SaveSignupTicket(ctx, digest[:], record, ttl); saveErr != nil {
		return public.LoginResult{}, saveErr
	}
	return public.LoginResult{
		Outcome:      public.AuthOutcomeSignupRequired,
		SignupTicket: rawTicket,
	}, nil
}

// GetPendingSignup inspects an active signup ticket without consuming it and resolves live required legal documents
// and tenant provisioning context. Secret admission tokens bound to the ticket are never returned.
func (s *Service) GetPendingSignup(ctx context.Context, rawTicket, clientIP string) (public.PendingSignup, error) {
	if limitErr := s.rates.LimitPublicRequest(ctx, rateLimitSignupInspect, clientIP, ""); limitErr != nil {
		return public.PendingSignup{}, limitErr
	}
	if s.ceremonies == nil {
		return public.PendingSignup{}, shared.NotConfigured("ceremony store")
	}
	trimmed := strings.TrimSpace(rawTicket)
	if !public.IsSignupTicketShape(trimmed) {
		return public.PendingSignup{}, domain.SignupTicketInvalid()
	}
	digest := crypto.SHA256Sum(trimmed)
	rec, err := s.ceremonies.GetSignupTicket(ctx, digest[:])
	if err != nil {
		return public.PendingSignup{}, err
	}
	mode, invitedTenantName, invitedRole := s.resolvePendingSignupTenant(ctx, rec)
	oauthProvider := ""
	if rec.PendingOAuth != nil {
		oauthProvider = rec.PendingOAuth.Provider
	}
	return public.PendingSignup{
		Email:                  rec.EmailNormalized,
		AuthMethod:             rec.AuthMethod,
		OAuthProvider:          oauthProvider,
		SuggestedDisplayName:   rec.SuggestedDisplayName,
		SuggestedTenantName:    rec.SuggestedTenantName,
		TenantMode:             mode,
		InvitedTenantName:      invitedTenantName,
		InvitedRole:            invitedRole,
		Locale:                 rec.Locale,
		ReturnTo:               safeSignupReturnPath(rec.ReturnTo),
		RequiredLegalDocuments: s.settings.RequiredLegalDocs(),
		ExpiresAt:              rec.ExpiresAt,
	}, nil
}

// CompleteSignup validates caller inputs and explicit legal agreement acceptances BEFORE atomically consuming
// the signup ticket via GetDel, then provisions the user, initial tenant, immutable legal acceptance records,
// and browser session inside a single PostgreSQL transaction.
// The consumed return value is true once atomic GetDel succeeds so callers always clear dead ceremony cookies
// on any post-consumption error while preserving cookies on pre-consumption validation retries.
func (s *Service) CompleteSignup(ctx context.Context, in public.CompleteSignupInput) (public.CompleteSignupResult, bool, error) {
	res, consumed, err := s.completeSignup(ctx, in)
	s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodSignupComplete, res.Outcome, err)
	return res, consumed, err
}

func (s *Service) completeSignup(ctx context.Context, in public.CompleteSignupInput) (public.CompleteSignupResult, bool, error) {
	trimmedTicket := strings.TrimSpace(in.SignupTicket)
	ticketBucket := ""
	var digest [32]byte
	if public.IsSignupTicketShape(trimmedTicket) {
		digest = crypto.SHA256Sum(trimmedTicket)
		ticketBucket = hex.EncodeToString(digest[:signupRateDigestBytes])
	}
	if limitErr := s.rates.LimitPublicRequest(ctx, rateLimitSignupComplete, in.Client.ClientIP, ticketBucket); limitErr != nil {
		return public.CompleteSignupResult{}, false, limitErr
	}
	if s.ceremonies == nil {
		return public.CompleteSignupResult{}, false, shared.NotConfigured("ceremony store")
	}
	if !public.IsSignupTicketShape(trimmedTicket) {
		return public.CompleteSignupResult{}, false, domain.SignupTicketInvalid()
	}

	// Step 1: Non-destructive peek so invalid inputs or stale legal versions never burn the ticket.
	peeked, err := s.ceremonies.GetSignupTicket(ctx, digest[:])
	if err != nil {
		return public.CompleteSignupResult{}, false, err
	}

	// Step 2: Validate all effective mutable profile fields (including fallback hints) and fail-closed
	// legal acceptances BEFORE burning the ticket.
	displayName, tenantDisplayName, canonicalLocale, acceptedDocs, err := s.validateCompleteSignupInput(in, peeked)
	if err != nil {
		return public.CompleteSignupResult{}, false, err
	}
	if len(acceptedDocs) > 0 && s.store == nil {
		return public.CompleteSignupResult{}, false, shared.NotConfigured("legal acceptance repository")
	}

	// Step 3: Atomically consume the single-use ticket via GetDel to defeat concurrent double-submit replay.
	consumed, err := s.ceremonies.ConsumeSignupTicket(ctx, digest[:])
	if err != nil {
		return public.CompleteSignupResult{}, false, err
	}

	res, provErr := s.provisionConsumedSignup(ctx, consumed, displayName, tenantDisplayName, canonicalLocale, acceptedDocs, in.Client)
	return res, true, provErr
}

func (s *Service) validateCompleteSignupInput(
	in public.CompleteSignupInput,
	peeked domain.SignupTicketRecord,
) (string, string, string, []public.LegalDocument, error) {
	rawDisplayName := firstNonEmpty(in.DisplayName, peeked.SuggestedDisplayName)
	displayName, err := domain.ValidateOptionalDisplayName(rawDisplayName, "display_name")
	if err != nil {
		return "", "", "", nil, err
	}
	rawTenantName := firstNonEmpty(in.TenantDisplayName, peeked.SuggestedTenantName)
	tenantDisplayName, err := domain.ValidateOptionalDisplayName(rawTenantName, "tenant_display_name")
	if err != nil {
		return "", "", "", nil, err
	}
	canonicalLocale := ""
	if strings.TrimSpace(in.Locale) != "" {
		var locErr error
		canonicalLocale, locErr = s.locale.ValidateSupported(in.Locale)
		if locErr != nil {
			return "", "", "", nil, apperr.WrapFieldError(
				locErr, public.CodeInvalidInput, "unsupported or invalid locale",
				"locale", apperr.ViolationInvalidFormat, "unsupported or invalid locale",
			)
		}
	}
	acceptedDocs, err := domain.ValidateAcceptedLegalDocuments(s.settings.RequiredLegalDocs(), in.AcceptedAgreements)
	if err != nil {
		return "", "", "", nil, err
	}
	return displayName, tenantDisplayName, canonicalLocale, acceptedDocs, nil
}

func (s *Service) provisionConsumedSignup(
	ctx context.Context,
	consumed domain.SignupTicketRecord,
	displayName, tenantDisplayName, canonicalLocale string,
	acceptedDocs []public.LegalDocument,
	client public.LoginClient,
) (public.CompleteSignupResult, error) {
	effectiveDisplayName := firstNonEmpty(displayName, consumed.SuggestedDisplayName)
	effectiveTenantName := firstNonEmpty(tenantDisplayName, consumed.SuggestedTenantName)
	effectiveLocale := firstNonEmpty(canonicalLocale, consumed.Locale)
	returnTo := safeSignupReturnPath(consumed.ReturnTo)

	signup, err := s.buildCompletedSignup(consumed, effectiveDisplayName, effectiveTenantName, acceptedDocs, client)
	if err != nil {
		return public.CompleteSignupResult{}, err
	}

	for range 2 {
		decision, decErr := s.evaluateCompletedSignup(ctx, consumed, effectiveDisplayName, effectiveLocale)
		if decErr != nil {
			return public.CompleteSignupResult{}, decErr
		}
		if decision.Email == "" {
			if decision.VerifiedAdmissionEmail != "" {
				issued := s.IssueAdmissionTicketIfEligible(ctx, decision)
				decision.Result.AdmissionTicket = issued.Token
				decision.Result.AdmissionTicketTTL = issued.TTL
			}
			return public.CompleteSignupResult{
				LoginResult: decision.Result,
				ReturnTo:    returnTo,
			}, nil
		}
		loginRes, provErr := s.ProvisionVerifiedUser(ctx, signup, decision)
		if errors.Is(provErr, ErrConcurrentSignup) {
			return public.CompleteSignupResult{}, apperr.New(apperr.KindConflict, public.CodeEmailTaken, "an account with this email already exists")
		}
		if errors.Is(provErr, ErrAdmissionChanged) {
			continue
		}
		if provErr != nil {
			return public.CompleteSignupResult{}, provErr
		}
		s.logger.InfoContext(ctx, "iam pre-signup confirmation completed",
			slog.String("user_id", loginRes.User.ID.String()),
			slog.String("auth_method", consumed.AuthMethod),
			slog.Int("accepted_legal_documents", len(acceptedDocs)),
		)
		return public.CompleteSignupResult{
			LoginResult: loginRes,
			ReturnTo:    returnTo,
		}, nil
	}
	return public.CompleteSignupResult{}, apperr.New(apperr.KindDependency, public.CodeAdmissionDenied, "admission changed; retry sign-in")
}

func (s *Service) evaluateCompletedSignup(
	ctx context.Context,
	consumed domain.SignupTicketRecord,
	displayName, locale string,
) (LoginDecision, error) {
	if s.store == nil || s.tenantSvc == nil {
		return LoginDecision{}, shared.NotConfigured("customer signup ports")
	}
	var decision LoginDecision
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		decision = LoginDecision{}
		if consumed.PendingOAuth != nil && s.store != nil {
			if lockErr := s.store.LockOAuthSubject(txCtx, tx, consumed.PendingOAuth.Provider, consumed.PendingOAuth.Subject); lockErr != nil {
				return lockErr
			}
			_, findOAuthErr := s.store.FindOAuthIdentity(txCtx, tx, consumed.PendingOAuth.Provider, consumed.PendingOAuth.Subject)
			if findOAuthErr == nil {
				return ErrConcurrentSignup
			}
			if !shared.HasCode(findOAuthErr, public.CodeOAuthIdentityNotFound) {
				return findOAuthErr
			}
		}
		if lockErr := s.store.LockAdmissionEmail(txCtx, tx, consumed.EmailNormalized); lockErr != nil {
			return lockErr
		}
		known, _, findErr := s.sessions.FindUser(txCtx, tx, consumed.EmailNormalized)
		if findErr != nil {
			return findErr
		}
		if known {
			return ErrConcurrentSignup
		}
		var decErr error
		decision, decErr = s.DecideVerifiedSignup(
			txCtx, tx, consumed.EmailNormalized,
			consumed.TenantInvitationToken, consumed.SignupInviteCode,
			displayName, locale,
		)
		return decErr
	})
	if errors.Is(err, ErrConcurrentSignup) {
		return LoginDecision{}, apperr.New(apperr.KindConflict, public.CodeEmailTaken, "an account with this email already exists")
	}
	return decision, err
}

func (s *Service) buildCompletedSignup(
	consumed domain.SignupTicketRecord,
	displayName, tenantDisplayName string,
	acceptedDocs []public.LegalDocument,
	client public.LoginClient,
) (VerifiedSignup, error) {
	if consumed.PendingOAuth != nil {
		return s.buildCompletedOAuthSignup(consumed, *consumed.PendingOAuth, displayName, tenantDisplayName, acceptedDocs, client)
	}
	authMethod := consumed.AuthMethod
	if authMethod == "" {
		authMethod = primaryMethodEmailOTP
	}
	return VerifiedSignup{
		Client:                 client,
		TenantInvitationToken:  consumed.TenantInvitationToken,
		SignupInviteCode:       consumed.SignupInviteCode,
		UserDisplayName:        displayName,
		TenantDisplayName:      tenantDisplayName,
		AuthMethod:             authMethod,
		AcceptedLegalDocuments: acceptedDocs,
		Validate:               func(context.Context, db.Tx, string) error { return nil },
		Bind: func(ctx context.Context, tx db.Tx, user public.User) error {
			return s.recordSignupCompletedEvent(ctx, tx, user.ID, client, s.clock.Now())
		},
	}, nil
}

func (s *Service) buildCompletedOAuthSignup(
	consumed domain.SignupTicketRecord,
	pending domain.PendingOAuthSignupRecord,
	displayName, tenantDisplayName string,
	acceptedDocs []public.LegalDocument,
	client public.LoginClient,
) (VerifiedSignup, error) {
	if s.store == nil {
		return VerifiedSignup{}, shared.NotConfigured("oauth repository")
	}
	assurance := shared.AssuranceAAL1WithStepUp
	if pending.SkipInitialStepUp {
		assurance = shared.AssuranceAAL1
	}
	return VerifiedSignup{
		Client:                 client,
		TenantInvitationToken:  consumed.TenantInvitationToken,
		SignupInviteCode:       consumed.SignupInviteCode,
		UserDisplayName:        displayName,
		TenantDisplayName:      tenantDisplayName,
		SuggestedAvatarURL:     pending.SuggestedAvatarURL,
		AuthMethod:             primaryMethodOAuth,
		SessionAssurance:       assurance,
		AcceptedLegalDocuments: acceptedDocs,
		Validate: func(ctx context.Context, tx db.Tx, _ string) error {
			return s.validatePendingOAuthSubjectTx(ctx, tx, pending.Provider, pending.Subject)
		},
		Bind: func(ctx context.Context, tx db.Tx, user public.User) error {
			return s.bindPendingOAuthSignupTx(ctx, tx, user, pending, client)
		},
	}, nil
}

func (s *Service) validatePendingOAuthSubjectTx(ctx context.Context, tx db.Tx, provider, subject string) error {
	if err := s.store.LockOAuthSubject(ctx, tx, provider, subject); err != nil {
		return err
	}
	_, err := s.store.FindOAuthIdentity(ctx, tx, provider, subject)
	if err == nil {
		return ErrConcurrentSignup
	}
	if !shared.HasCode(err, public.CodeOAuthIdentityNotFound) {
		return err
	}
	return nil
}

func (s *Service) bindPendingOAuthSignupTx(
	ctx context.Context,
	tx db.Tx,
	user public.User,
	pending domain.PendingOAuthSignupRecord,
	client public.LoginClient,
) error {
	now := s.clock.Now()
	link := store.OAuthIdentity{
		ID:            uuid.NewV7(),
		Provider:      pending.Provider,
		ProviderEmail: pending.ProviderEmail,
		UserID:        user.ID,
		Subject:       pending.Subject,
		EmailVerified: pending.EmailVerified,
	}
	if err := s.store.CreateOAuthIdentity(ctx, tx, link); err != nil {
		return err
	}
	if err := s.store.RecordOAuthUse(ctx, tx, link.ID, user.ID, now); err != nil {
		return err
	}
	return s.recordSignupCompletedEvent(ctx, tx, user.ID, client, now)
}

func (s *Service) recordSignupCompletedEvent(
	ctx context.Context,
	tx db.Tx,
	userID public.UserID,
	client public.LoginClient,
	now time.Time,
) error {
	return s.security.RecordEvent(ctx, tx, domain.AuthSecurityEvent{
		ID:               uuid.NewV7(),
		OccurredAt:       now,
		ActorType:        shared.SecurityActorCustomer,
		ActorID:          new(userID.UUID()),
		Action:           shared.AuditSignupCompleted,
		TargetType:       shared.AuditTargetUser,
		TargetID:         userID.String(),
		Outcome:          shared.SecurityOutcomeSuccess,
		IPMasked:         authctx.MaskIP(client.ClientIP),
		UserAgentSummary: authctx.SummarizeUserAgent(client.UserAgent),
	})
}

// CancelPendingSignup idempotently deletes a pending signup ticket without consuming any invitations or waitlist grants.
func (s *Service) CancelPendingSignup(ctx context.Context, rawTicket, clientIP string) error {
	if limitErr := s.rates.LimitPublicRequest(ctx, rateLimitSignupCancel, clientIP, ""); limitErr != nil {
		return limitErr
	}
	if s.ceremonies == nil {
		return nil
	}
	trimmed := strings.TrimSpace(rawTicket)
	if !public.IsSignupTicketShape(trimmed) {
		return nil
	}
	digest := crypto.SHA256Sum(trimmed)
	return s.ceremonies.DeleteSignupTicket(ctx, digest[:])
}

func (s *Service) recordLegalAcceptancesTx(
	ctx context.Context,
	tx db.Tx,
	userID public.UserID,
	docs []public.LegalDocument,
	client public.LoginClient,
	signupMethod string,
	now time.Time,
) error {
	if len(docs) == 0 {
		return nil
	}
	if s.store == nil {
		return shared.NotConfigured("legal acceptance repository")
	}
	ipMasked := authctx.MaskIP(client.ClientIP)
	uaSummary := authctx.SummarizeUserAgent(client.UserAgent)
	return db.WithActorScope(ctx, tx, userID.UUID(), func(aCtx context.Context) error {
		for _, doc := range docs {
			_, err := s.store.InsertLegalAcceptance(aCtx, tx, public.LegalAcceptance{
				ID:               uuid.NewV7(),
				UserID:           userID,
				DocumentType:     doc.Type,
				DocumentVersion:  doc.Version,
				DocumentURL:      doc.URL,
				AcceptedAt:       now.UTC(),
				IPMasked:         ipMasked,
				UserAgentSummary: uaSummary,
				SignupMethod:     signupMethod,
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) resolvePendingSignupTenant(
	ctx context.Context,
	rec domain.SignupTicketRecord,
) (public.SignupTenantMode, string, public.Role) {
	if rec.TenantInvitationToken != "" && s.tenantSvc != nil {
		if tenantName, role, ok := s.inspectPendingSignupInvite(ctx, rec.TenantInvitationToken, rec.EmailNormalized); ok {
			return public.SignupTenantModeJoinInvitedTenant, tenantName, role
		}
	}
	if s.settings.IsSingleTenant() {
		needsSetup, err := s.NeedsInitialSetup(ctx)
		if err == nil && needsSetup {
			return public.SignupTenantModeBootstrapInstance, "", ""
		}
		return public.SignupTenantModeJoinDefaultTenant, "", ""
	}
	return public.SignupTenantModeCreatePersonal, "", ""
}

func (s *Service) inspectPendingSignupInvite(ctx context.Context, token, email string) (string, public.Role, bool) {
	var inv public.TenantInvitation
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var discErr error
		inv, discErr = s.tenantSvc.DiscoverInvitation(txCtx, tx, token, email, s.clock.Now())
		return discErr
	})
	if err != nil || inv.ID.IsZero() {
		return "", "", false
	}
	if s.tx == nil || s.store == nil {
		return "", inv.Role, true
	}
	var tenantRec public.Tenant
	readErr := s.tx.WithinTenantRead(ctx, inv.TenantID.UUID(), func(txCtx context.Context, r db.Reader) error {
		var getErr error
		tenantRec, getErr = s.store.GetTenantByID(txCtx, r, inv.TenantID)
		return getErr
	})
	if readErr != nil || tenantRec.Status == public.TenantDeleted {
		return "", "", false
	}
	return tenantRec.DisplayName, inv.Role, true
}

func safeSignupReturnPath(raw string) string {
	safe := domain.SafeReturnPath(raw)
	lower := strings.ToLower(safe)
	if lower == "/signup" || strings.HasPrefix(lower, "/signup/") || strings.HasPrefix(lower, "/signup?") {
		return "/"
	}
	return safe
}

func sanitizeOptionalDisplayNameHint(raw string) string {
	clean, err := domain.ValidateOptionalDisplayName(raw, "display_name")
	if err != nil {
		return ""
	}
	return clean
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
