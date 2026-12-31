package factor

import (
	"bytes"
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	passkeyRegister       = "REGISTER"
	passkeyLogin          = "LOGIN"
	passkeyMFA            = "MFA"
	passkeyStepUp         = "STEP_UP"
	rateLimitPasskeyBegin = "passkey.begin"
	rateLimitPasskeyFin   = "passkey.finish"
	// BeginPasskeyLogin is stateless and invoked opportunistically by WebAuthn Conditional UI
	// on login form load; scale its per-IP budget above FinishPasskeyLogin to avoid NAT exhaustion.
	passkeyBeginRateLimitMultiplier = 4
	//nolint:gosec // G101: rate-limit bucket key, not a credential.
	rateLimitPasskeyMFATicket = "iam:mfa.passkey:ticket"
	//nolint:gosec // G101: rate-limit bucket key, not a credential.
	rateLimitPasskeyMFAIP     = "iam:mfa.passkey:ip"
	passkeyMFATicketRateLimit = 10
	maxPasskeyNicknameLen     = 256
	maxPasskeysPerUser        = 32
)

func (s *Service) saveWebAuthn(
	ctx context.Context,
	purpose string,
	userID, sessionID, mfaID *uuid.UUID,
	optionsJSON string,
	stateJSON []byte,
) (public.WebAuthnOptions, error) {
	if s.ceremonies == nil {
		return public.WebAuthnOptions{}, shared.NotConfigured("ceremony store")
	}
	now := s.clock.Now()
	ttl := s.settings.FactorChallengeTTLOrDefault()
	id := public.NewChallengeID().UUID()
	if err := s.ceremonies.SaveWebAuthnChallenge(ctx, store.WebAuthnChallenge{
		ID:             id,
		Purpose:        purpose,
		UserID:         userID,
		SessionID:      sessionID,
		MFAChallengeID: mfaID,
		SessionJSON:    stateJSON,
		ExpiresAt:      now.Add(ttl),
		CreatedAt:      now,
	}, ttl); err != nil {
		return public.WebAuthnOptions{}, err
	}
	return public.WebAuthnOptions{ChallengeID: id, OptionsJSON: optionsJSON}, nil
}

func (s *Service) consumeWebAuthnState(
	ctx context.Context,
	id uuid.UUID,
	purpose string,
	userID, sessionID, mfaID *uuid.UUID,
) ([]byte, error) {
	c, err := s.consumeWebAuthnChallenge(ctx, id, purpose, userID, sessionID, mfaID)
	if err != nil {
		return nil, err
	}
	return c.SessionJSON, nil
}

func (s *Service) consumeWebAuthnChallenge(
	ctx context.Context,
	id uuid.UUID,
	purpose string,
	userID, sessionID, mfaID *uuid.UUID,
) (store.WebAuthnChallenge, error) {
	if s.ceremonies == nil {
		return store.WebAuthnChallenge{}, shared.NotConfigured("ceremony store")
	}
	c, err := s.ceremonies.ConsumeWebAuthnChallenge(ctx, id, purpose, userID, sessionID, mfaID)
	if shared.HasCode(err, public.CodePasskeyInvalid) {
		return store.WebAuthnChallenge{}, domain.PasskeyInvalid()
	}
	if err != nil {
		return store.WebAuthnChallenge{}, err
	}
	if !c.ExpiresAt.After(s.clock.Now()) {
		return store.WebAuthnChallenge{}, domain.PasskeyInvalid()
	}
	return c, nil
}

// BeginPasskeyRegistration checks enrollment authority in PG and saves WebAuthn creation options outside PG.
func (s *Service) BeginPasskeyRegistration(ctx context.Context, actor public.SessionActor) (public.WebAuthnOptions, error) {
	if s.wa == nil {
		return public.WebAuthnOptions{}, passkeyDisabled()
	}
	var (
		userUUID    uuid.UUID
		sessionID   uuid.UUID
		optionsJSON string
		stateJSON   []byte
	)
	err := s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		keys, factor, facErr := s.customerFactors(txCtx, tx, user.ID)
		if facErr != nil {
			return facErr
		}
		if len(keys) >= maxPasskeysPerUser {
			return domain.PasskeyLimitExceeded()
		}
		if enrollErr := domain.CheckEnrollmentForAssurance(
			session.CreatedAt, session.AAL, session.StepUpVerifiedAt,
			s.hasStrongFactor(keys, factor),
			s.settings.FirstFactorWindowOrDefault(), s.settings.StepUpWindow,
			s.clock.Now(),
		); enrollErr != nil {
			return enrollErr
		}
		unusedCodes, unusedErr := s.store.ListUnusedRecoveryCodes(txCtx, tx, user.ID)
		if unusedErr != nil {
			return unusedErr
		}
		if len(unusedCodes) == 0 {
			if _, pepErr := s.recoveryCodePepper(); pepErr != nil {
				return pepErr
			}
		}
		var regErr error
		optionsJSON, stateJSON, regErr = s.wa.BeginRegistration(user, keys, &session.ID)
		if regErr != nil {
			return regErr
		}
		userUUID = user.ID.UUID()
		sessionID = session.ID
		return nil
	})
	if err != nil {
		return public.WebAuthnOptions{}, err
	}
	return s.saveWebAuthn(ctx, passkeyRegister, &userUUID, &sessionID, nil, optionsJSON, stateJSON)
}

// FinishPasskeyRegistration consumes the WebAuthn challenge outside PG and saves the key, initial recovery codes, session upgrade, and alert.
// Enrollment assurance is enforced once by BeginPasskeyRegistration: the short-lived challenge is bound to the
// authorizing session, so finishing it never re-fails when the step-up window lapses during the browser prompt.
func (s *Service) FinishPasskeyRegistration(
	ctx context.Context,
	actor public.SessionActor,
	id uuid.UUID,
	nickname, rawJSON string,
	requireLoginMFA *bool,
) (public.PasskeyRegistrationResult, error) {
	if s.wa == nil {
		return public.PasskeyRegistrationResult{}, passkeyDisabled()
	}
	nickname, err := s.passkeyNickname(nickname)
	if err != nil {
		return public.PasskeyRegistrationResult{}, err
	}
	if actor.UserID.IsZero() || actor.SessionID == uuid.Nil() {
		return public.PasskeyRegistrationResult{}, domain.PasskeyInvalid()
	}
	challenge, err := s.consumeWebAuthnChallenge(ctx, id, passkeyRegister, new(actor.UserID.UUID()), new(actor.SessionID), nil)
	if err != nil {
		return public.PasskeyRegistrationResult{}, err
	}
	var (
		out     public.PasskeyRegistrationResult
		coseAlg string
	)
	err = s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		if user.CredentialsRevokedAt != nil && !challenge.CreatedAt.After(*user.CredentialsRevokedAt) {
			return domain.PasskeyInvalid()
		}
		var regErr error
		out, coseAlg, regErr = s.finishPasskeyRegistrationTx(txCtx, tx, user, session, challenge.SessionJSON, nickname, rawJSON, requireLoginMFA)
		return regErr
	})
	if err != nil {
		return public.PasskeyRegistrationResult{}, err
	}
	s.metrics.RecordWebAuthnRegistration(ctx, coseAlg)
	return out, nil
}

func (s *Service) finishPasskeyRegistrationTx(
	ctx context.Context,
	tx db.GlobalTx,
	user public.User,
	session public.Session,
	stateJSON []byte,
	nickname, rawJSON string,
	requireLoginMFA *bool,
) (public.PasskeyRegistrationResult, string, error) {
	keys, totpFactor, err := s.customerFactors(ctx, tx, user.ID)
	if err != nil {
		return public.PasskeyRegistrationResult{}, "", err
	}
	if len(keys) >= maxPasskeysPerUser {
		return public.PasskeyRegistrationResult{}, "", domain.PasskeyLimitExceeded()
	}
	isFirstStrongFactor := len(keys) == 0 && totpFactor.VerifiedAt == nil
	now := s.clock.Now()
	cred, err := s.wa.FinishRegistration(user, keys, stateJSON, &session.ID, rawJSON)
	if err != nil {
		return public.PasskeyRegistrationResult{}, "", err
	}
	metadata := public.Passkey{
		ID: uuid.NewV7(), Nickname: nickname, CreatedAt: now,
		BackupEligible: cred.BackupEligible, BackupState: cred.BackupState,
	}
	out, err := s.store.InsertPasskey(ctx, tx, domain.Passkey{
		Passkey: metadata, UserID: user.ID, CredentialID: cred.CredentialID, PublicKey: cred.PublicKey,
		AttestationType: cred.AttestationType, AAGUID: cred.AAGUID, SignCount: cred.SignCount, Transports: cred.Transports,
	})
	if err != nil {
		return public.PasskeyRegistrationResult{}, "", err
	}
	// Only the very first strong-factor enrollment initializes the login MFA preference.
	// Newer clients pass explicit false for quick passkey sign-in; legacy clients omit the field and keep true.
	if isFirstStrongFactor {
		desired := true
		if requireLoginMFA != nil {
			desired = *requireLoginMFA
		}
		if setErr := s.store.SetUserRequireLoginMFA(ctx, tx, user.ID, desired, now); setErr != nil {
			return public.PasskeyRegistrationResult{}, "", setErr
		}
	}
	recoveryCodes, err := s.ensureInitialRecoveryCodes(ctx, tx, user.ID, now)
	if err != nil {
		return public.PasskeyRegistrationResult{}, "", err
	}
	if err := s.store.VerifySessionStepUp(ctx, tx, session.ID, shared.AAL2, now); err != nil {
		return public.PasskeyRegistrationResult{}, "", err
	}
	if err := s.store.ClearOtherSessionsStepUp(ctx, tx, user.ID, session.ID); err != nil {
		return public.PasskeyRegistrationResult{}, "", err
	}
	return public.PasskeyRegistrationResult{
		Passkey:       out,
		RecoveryCodes: recoveryCodes,
	}, cred.COSEAlgorithm, s.security.EmitFactorAlert(ctx, tx, user, shared.AuditPasskeyRegister, shared.AuditTargetPasskey, public.FormatPasskeyID(out.ID), public.SecurityAlertPasskeyAdded, "", "", now)
}

// BeginPasskeyLogin starts a discoverable assertion without selecting a user or opening a PG transaction.
func (s *Service) BeginPasskeyLogin(ctx context.Context, clientIP string) (public.WebAuthnOptions, error) {
	if s.wa == nil {
		return public.WebAuthnOptions{}, passkeyDisabled()
	}
	if err := s.rates.LimitPublicIPScaled(ctx, rateLimitPasskeyBegin, clientIP, passkeyBeginRateLimitMultiplier); err != nil {
		return public.WebAuthnOptions{}, err
	}
	optionsJSON, stateJSON, err := s.wa.BeginDiscoverableLogin()
	if err != nil {
		return public.WebAuthnOptions{}, err
	}
	return s.saveWebAuthn(ctx, passkeyLogin, nil, nil, nil, optionsJSON, stateJSON)
}

// FinishPasskeyLogin verifies a discoverable assertion and issues an AAL2 session directly.
func (s *Service) FinishPasskeyLogin(ctx context.Context, id uuid.UUID, rawJSON string, client public.LoginClient) (public.LoginResult, error) {
	out, err := s.finishPasskeyLogin(ctx, id, rawJSON, client)
	s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodPasskey, out.Outcome, err)
	return out, err
}

func (s *Service) finishPasskeyLogin(ctx context.Context, id uuid.UUID, rawJSON string, client public.LoginClient) (public.LoginResult, error) {
	if s.wa == nil {
		return public.LoginResult{}, passkeyDisabled()
	}
	if err := s.rates.LimitPublicRequest(ctx, rateLimitPasskeyFin, client.ClientIP, ""); err != nil {
		return public.LoginResult{}, err
	}
	rawID, err := s.wa.ParseAssertionRawID(rawJSON)
	if err != nil {
		return public.LoginResult{}, err
	}
	stateJSON, err := s.consumeWebAuthnState(ctx, id, passkeyLogin, nil, nil, nil)
	if err != nil {
		return public.LoginResult{}, err
	}
	var (
		out    public.LoginResult
		denial error
	)
	err = s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		out, denial = s.verifyPasskeyLoginTx(txCtx, tx, stateJSON, rawID, rawJSON, client)
		return nilIfCloneDenial(denial)
	})
	if err != nil {
		return public.LoginResult{}, err
	}
	if denial != nil {
		return public.LoginResult{}, denial
	}
	return out, nil
}

func nilIfCloneDenial(err error) error {
	if shared.HasCode(err, public.CodePasskeyCloned) {
		return nil
	}
	return err
}

func (s *Service) verifyPasskeyLoginTx(
	ctx context.Context,
	tx db.GlobalTx,
	stateJSON []byte,
	rawID []byte,
	rawJSON string,
	client public.LoginClient,
) (public.LoginResult, error) {
	if s.store == nil {
		return public.LoginResult{}, shared.NotConfigured("passkey repository")
	}
	uid, findErr := s.store.FindPasskeyOwner(ctx, tx, rawID)
	if shared.HasCode(findErr, public.CodePasskeyNotFound) {
		return public.LoginResult{}, apperr.New(apperr.KindUnauthenticated, public.CodePasskeyNotFound, "passkey is not recognized")
	}
	if findErr != nil {
		return public.LoginResult{}, findErr
	}
	user, lockErr := s.sessions.LockActiveCustomer(ctx, tx, uid)
	if shared.HasCode(lockErr, public.CodeUserInactive) {
		return public.LoginResult{}, domain.PasskeyInvalid()
	}
	if lockErr != nil {
		return public.LoginResult{}, lockErr
	}
	keys, listErr := s.store.ListPasskeys(ctx, tx, user.ID)
	if listErr != nil {
		return public.LoginResult{}, listErr
	}
	res, valErr := s.wa.FinishDiscoverableLogin(user, keys, stateJSON, rawJSON)
	if valErr != nil {
		return public.LoginResult{}, valErr
	}
	if recErr := s.recordPasskeyAssertion(ctx, tx, user, keys, res, s.clock.Now(), client); recErr != nil {
		return public.LoginResult{}, recErr
	}
	return s.sessions.CompleteSessionLogin(ctx, tx, user, client, shared.SessionIssueOptions{Assurance: shared.AssuranceAAL2})
}

func (s *Service) recordPasskeyAssertion(
	ctx context.Context,
	tx db.GlobalTx,
	user public.User,
	keys []domain.Passkey,
	res domain.WebAuthnAssertionResult,
	now time.Time,
	client public.LoginClient,
) error {
	for _, key := range keys {
		if !bytes.Equal(key.CredentialID, res.CredentialID) {
			continue
		}
		if !key.BackupEligible && key.SignCount > 0 && int64(res.AssertedCounter) <= key.SignCount {
			return s.recordPasskeyCloneTx(ctx, tx, user, key, now, client)
		}
		key.SignCount, key.BackupState = res.NewSignCount, res.BackupState
		return s.store.UsePasskey(ctx, tx, key, now)
	}
	return domain.PasskeyInvalid()
}

func (s *Service) recordPasskeyCloneTx(
	ctx context.Context,
	tx db.GlobalTx,
	user public.User,
	key domain.Passkey,
	now time.Time,
	client public.LoginClient,
) error {
	if alertErr := s.security.EmitSecurityAlert(ctx, tx, user, domain.AuthSecurityEvent{
		OccurredAt:       now,
		ActorType:        shared.SecurityActorCustomer,
		ActorID:          new(user.ID.UUID()),
		Action:           shared.AuditPasskeyCloneDetected,
		TargetType:       shared.AuditTargetPasskey,
		TargetID:         public.FormatPasskeyID(key.ID),
		Outcome:          shared.SecurityOutcomeFailure,
		IPMasked:         authctx.MaskIP(client.ClientIP),
		UserAgentSummary: authctx.SummarizeUserAgent(client.UserAgent),
	}, public.SecurityAlertPasskeyCloned, "", ""); alertErr != nil {
		return alertErr
	}
	return apperr.New(apperr.KindPermissionDenied, public.CodePasskeyCloned, "passkey signature counter did not advance")
}

// ListPasskeys lists only the authenticated customer's credentials along with their WebAuthn user handle.
func (s *Service) ListPasskeys(ctx context.Context, actor public.SessionActor) (public.PasskeyList, error) {
	if s.store == nil {
		return public.PasskeyList{}, shared.NotConfigured("passkey repository")
	}
	var out public.PasskeyList
	err := s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, _ public.Session) error {
		keys, err := s.store.ListPasskeys(txCtx, tx, user.ID)
		if err != nil {
			return err
		}
		items := make([]public.Passkey, 0, len(keys))
		for _, key := range keys {
			items = append(items, key.Passkey)
		}
		uidBytes := user.ID.UUID()
		out = public.PasskeyList{
			Items:          items,
			WebAuthnUserID: base64.RawURLEncoding.EncodeToString(uidBytes[:]),
		}
		return nil
	})
	return out, err
}

// RenamePasskey updates a customer-facing label, not credential material.
func (s *Service) RenamePasskey(ctx context.Context, actor public.SessionActor, id uuid.UUID, name string) (public.Passkey, error) {
	name, err := s.passkeyNickname(name)
	if err != nil {
		return public.Passkey{}, err
	}
	if s.store == nil {
		return public.Passkey{}, shared.NotConfigured("passkey repository")
	}
	var out public.Passkey
	err = s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, _ public.Session) error {
		var renameErr error
		out, renameErr = s.store.RenamePasskey(txCtx, tx, user.ID, id, name)
		return renameErr
	})
	return out, err
}

func (s *Service) passkeyNickname(name string) (string, error) {
	name = strings.TrimSpace(name)
	if len(name) > maxPasskeyNicknameLen || !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return "", domain.FieldError("nickname", apperr.ViolationInvalidFormat, "invalid passkey nickname")
	}
	if name == "" {
		name = s.settings.PasskeyNicknameOrDefault()
	}
	return name, nil
}

// DeletePasskey removes the credential only when an independent primary login path remains,
// and cleans up unused recovery codes if no strong factor remains. Passkeys stay deletable while
// WebAuthn is disabled so customers can clean up credentials that no longer work.
func (s *Service) DeletePasskey(ctx context.Context, actor public.SessionActor, id uuid.UUID) error {
	if s.store == nil {
		return shared.NotConfigured("passkey repository")
	}
	return s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		now := s.clock.Now()
		if err := s.sessions.CheckSessionStepUp(txCtx, tx, user.ID, session, now); err != nil {
			return err
		}
		keys, err := s.store.ListPasskeys(txCtx, tx, user.ID)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(keys, func(k domain.Passkey) bool { return k.ID == id }) {
			return domain.PasskeyNotFound()
		}
		factors, err := s.sessions.LoadEnrolledFactors(txCtx, tx, user)
		if err != nil {
			return err
		}
		userAgg := domain.RehydrateUser(user, factors)
		if err := userAgg.ValidateFactorRemoval(domain.FactorRef{Kind: domain.FactorPasskey, PasskeyID: id}); err != nil {
			return err
		}
		if err := s.store.DeletePasskey(txCtx, tx, user.ID, id); err != nil {
			return err
		}
		// Purge unused recovery codes once no strong factor (usable passkey or verified TOTP) remains.
		remainingUsable := len(slices.DeleteFunc(slices.Clone(factors.PasskeyIDs), func(k uuid.UUID) bool { return k == id }))
		if remainingUsable == 0 && !factors.HasVerifiedTOTP {
			if err := s.store.DeleteRecoveryCodes(txCtx, tx, user.ID, true); err != nil {
				return err
			}
		}
		// Reset login MFA preference to the safe default only when no persistent strong factor remains.
		if len(keys)-1 == 0 && !factors.HasVerifiedTOTP {
			if err := s.store.SetUserRequireLoginMFA(txCtx, tx, user.ID, true, now); err != nil {
				return err
			}
		}
		return s.security.EmitFactorAlert(txCtx, tx, user, shared.AuditPasskeyDelete, shared.AuditTargetPasskey, public.FormatPasskeyID(id), public.SecurityAlertPasskeyRemoved, "", "", now)
	})
}

// BeginPasskeyMFAChallenge binds an account-scoped assertion to a pending MFA ticket
// with all CeremonyStore operations strictly outside PostgreSQL transactions.
func (s *Service) BeginPasskeyMFAChallenge(ctx context.Context, ticket, clientIP string) (public.WebAuthnOptions, error) {
	if s.wa == nil {
		return public.WebAuthnOptions{}, passkeyDisabled()
	}
	if err := s.limitPasskeyMFA(ctx, ticket, clientIP); err != nil {
		return public.WebAuthnOptions{}, err
	}
	digest, err := s.parseMFATicketDigest(ticket)
	if err != nil {
		return public.WebAuthnOptions{}, err
	}
	challenge, err := s.ceremonies.GetMFAChallenge(ctx, digest[:])
	if err != nil {
		return public.WebAuthnOptions{}, err
	}
	var (
		optionsJSON        string
		stateJSON          []byte
		deleteTicketOnFail bool
	)
	err = s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		deleteTicketOnFail = false
		user, keys, _, valErr := s.validatePendingMFATx(txCtx, tx, challenge, s.clock.Now())
		if valErr != nil {
			deleteTicketOnFail = shared.HasCode(valErr, public.CodeMFAExpired)
			return valErr
		}
		if len(keys) == 0 {
			return domain.MFAInvalid()
		}
		var beginErr error
		optionsJSON, stateJSON, beginErr = s.wa.BeginUserLogin(user, keys, nil)
		return beginErr
	})
	if err != nil {
		if deleteTicketOnFail {
			_ = s.ceremonies.DeleteMFAChallenge(ctx, digest[:])
		}
		return public.WebAuthnOptions{}, err
	}
	return s.saveWebAuthn(ctx, passkeyMFA, new(challenge.UserID.UUID()), nil, &challenge.ChallengeID, optionsJSON, stateJSON)
}

// FinishPasskeyMFAChallenge enforces the hard CeremonyStore attempt cap, verifies the bound passkey assertion,
// atomically claims the single-use MFA ticket via GetDel outside PG, and completes any merged deferred OAuth link.
func (s *Service) FinishPasskeyMFAChallenge(ctx context.Context, ticket string, id uuid.UUID, assertion string, client public.LoginClient) (public.LoginResult, error) {
	out, err := s.finishPasskeyMFAChallenge(ctx, ticket, id, assertion, client)
	s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodPasskey, out.Outcome, err)
	return out, err
}

func (s *Service) finishPasskeyMFAChallenge(ctx context.Context, ticket string, id uuid.UUID, assertion string, client public.LoginClient) (public.LoginResult, error) {
	if err := s.limitPasskeyMFA(ctx, ticket, client.ClientIP); err != nil {
		return public.LoginResult{}, err
	}
	if s.wa == nil {
		return public.LoginResult{}, passkeyDisabled()
	}
	ticketDigest, challenge, attemptCount, err := s.beginMFAAttempt(ctx, ticket)
	if err != nil {
		return public.LoginResult{}, err
	}
	stateJSON, err := s.consumeWebAuthnState(ctx, id, passkeyMFA, new(challenge.UserID.UUID()), nil, &challenge.ChallengeID)
	if err != nil {
		if shared.HasCode(err, public.CodePasskeyInvalid) {
			s.recordProofFailure(ctx, challenge.UserID, shared.AuditMFAVerify, authctx.MaskIP(client.ClientIP), authctx.SummarizeUserAgent(client.UserAgent))
			if attemptCount >= int64(challenge.MaxAttempts) {
				_ = s.ceremonies.DeleteMFAChallenge(ctx, ticketDigest[:])
				return public.LoginResult{}, domain.MFAExpired()
			}
			return public.LoginResult{}, domain.MFAInvalid()
		}
		return public.LoginResult{}, err
	}
	res, denial, err := s.verifyPasskeyMFATx(ctx, challenge, stateJSON, assertion, client)
	if err != nil {
		if shared.HasCode(err, public.CodeMFAExpired) {
			_ = s.ceremonies.DeleteMFAChallenge(ctx, ticketDigest[:])
		}
		return public.LoginResult{}, err
	}
	if denial != nil {
		if attemptCount >= int64(challenge.MaxAttempts) {
			_ = s.ceremonies.DeleteMFAChallenge(ctx, ticketDigest[:])
			if shared.HasCode(denial, public.CodeMFAInvalid) {
				denial = domain.MFAExpired()
			}
		}
		return public.LoginResult{}, denial
	}
	return s.finalizeMFAChallengeLogin(ctx, ticketDigest, client, func(txCtx context.Context, tx db.GlobalTx, user public.User, now time.Time) error {
		keys, listErr := s.store.ListPasskeys(txCtx, tx, user.ID)
		if listErr != nil {
			return listErr
		}
		if recErr := s.recordPasskeyAssertion(txCtx, tx, user, keys, res, now, client); recErr != nil {
			if shared.HasCode(recErr, public.CodePasskeyInvalid) {
				return domain.MFAInvalid()
			}
			return recErr
		}
		return nil
	})
}

func (s *Service) verifyPasskeyMFATx(
	ctx context.Context,
	challenge domain.MFAChallengeRecord,
	stateJSON []byte,
	assertion string,
	client public.LoginClient,
) (domain.WebAuthnAssertionResult, error, error) {
	var (
		res    domain.WebAuthnAssertionResult
		denial error
	)
	err := s.sessions.WithinFactors(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		res, denial = domain.WebAuthnAssertionResult{}, nil
		now := s.clock.Now()
		user, keys, _, valErr := s.validatePendingMFATx(txCtx, tx, challenge, now)
		if valErr != nil {
			return valErr
		}
		var assertErr error
		res, assertErr = s.wa.FinishUserLogin(user, keys, stateJSON, nil, assertion)
		if assertErr == nil {
			assertErr = s.checkPasskeyCloneTx(txCtx, tx, user, keys, res, now, client)
		}
		switch {
		case shared.HasCode(assertErr, public.CodePasskeyInvalid):
			denial = domain.MFAInvalid()
			return s.recordProofFailureTx(txCtx, tx, user.ID, shared.AuditMFAVerify, authctx.MaskIP(client.ClientIP), authctx.SummarizeUserAgent(client.UserAgent), now)
		case shared.HasCode(assertErr, public.CodePasskeyCloned):
			denial = assertErr
			return nil
		default:
			return assertErr
		}
	})
	return res, denial, err
}

func (s *Service) checkPasskeyCloneTx(
	ctx context.Context,
	tx db.GlobalTx,
	user public.User,
	keys []domain.Passkey,
	res domain.WebAuthnAssertionResult,
	now time.Time,
	client public.LoginClient,
) error {
	for _, key := range keys {
		if !bytes.Equal(key.CredentialID, res.CredentialID) {
			continue
		}
		if !key.BackupEligible && key.SignCount > 0 && int64(res.AssertedCounter) <= key.SignCount {
			return s.recordPasskeyCloneTx(ctx, tx, user, key, now, client)
		}
		return nil
	}
	return domain.PasskeyInvalid()
}

func (s *Service) limitPasskeyMFA(ctx context.Context, ticket, clientIP string) error {
	if err := s.rates.AllowBucket(ctx, rateLimitPasskeyMFAIP, public.RateIPKey(clientIP), s.rates.PublicIPLimit()); err != nil {
		return err
	}
	if ticket != "" {
		return s.rates.AllowBucket(ctx, rateLimitPasskeyMFATicket, ticket, passkeyMFATicketRateLimit)
	}
	return nil
}

// BeginPasskeyStepUp starts a strong assertion for the current session outside PG transactions.
func (s *Service) BeginPasskeyStepUp(ctx context.Context, actor public.SessionActor) (public.WebAuthnOptions, error) {
	if s.wa == nil {
		return public.WebAuthnOptions{}, passkeyDisabled()
	}
	var (
		userUUID    uuid.UUID
		sessionID   uuid.UUID
		optionsJSON string
		stateJSON   []byte
	)
	err := s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		if s.store == nil {
			return shared.NotConfigured("passkey repository")
		}
		keys, listErr := s.store.ListPasskeys(txCtx, tx, user.ID)
		if listErr != nil {
			return listErr
		}
		if len(keys) == 0 {
			return domain.PasskeyNotFound()
		}
		var beginErr error
		optionsJSON, stateJSON, beginErr = s.wa.BeginUserLogin(user, keys, &session.ID)
		if beginErr != nil {
			return beginErr
		}
		userUUID = user.ID.UUID()
		sessionID = session.ID
		return nil
	})
	if err != nil {
		return public.WebAuthnOptions{}, err
	}
	return s.saveWebAuthn(ctx, passkeyStepUp, &userUUID, &sessionID, nil, optionsJSON, stateJSON)
}

// FinishPasskeyStepUp upgrades exactly the session that began the ceremony.
func (s *Service) FinishPasskeyStepUp(ctx context.Context, actor public.SessionActor, id uuid.UUID, assertion string, client public.LoginClient) error {
	if s.wa == nil {
		err := passkeyDisabled()
		s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodStepUp, "", err)
		return err
	}
	if actor.UserID.IsZero() || actor.SessionID == uuid.Nil() {
		err := domain.PasskeyInvalid()
		s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodStepUp, "", err)
		return err
	}
	stateJSON, err := s.consumeWebAuthnState(ctx, id, passkeyStepUp, new(actor.UserID.UUID()), new(actor.SessionID), nil)
	if err != nil {
		if shared.HasCode(err, public.CodePasskeyInvalid) {
			s.recordProofFailure(ctx, actor.UserID, shared.AuditStepUpVerify, authctx.MaskIP(client.ClientIP), authctx.SummarizeUserAgent(client.UserAgent))
		}
		s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodStepUp, "", err)
		return err
	}
	var denial error
	err = s.sessions.AuthenticatedFactorTx(ctx, actor, func(txCtx context.Context, tx db.GlobalTx, user public.User, session public.Session) error {
		denial = nil
		now := s.clock.Now()
		if finErr := s.finishBoundPasskeyTx(txCtx, tx, user, stateJSON, &session.ID, assertion, now, client); finErr != nil {
			if shared.HasCode(finErr, public.CodePasskeyCloned) {
				denial = finErr
				return nil
			}
			if shared.HasCode(finErr, public.CodePasskeyInvalid) {
				denial = finErr
				return s.recordProofFailureTx(txCtx, tx, user.ID, shared.AuditStepUpVerify, authctx.MaskIP(client.ClientIP), authctx.SummarizeUserAgent(client.UserAgent), now)
			}
			return finErr
		}
		return s.store.VerifySessionStepUp(txCtx, tx, session.ID, shared.AAL2, now)
	})
	if err != nil {
		s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodStepUp, "", err)
		return err
	}
	if denial != nil {
		s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodStepUp, "", denial)
		return denial
	}
	s.metrics.RecordAuthnResult(ctx, metrics.AuthnMethodStepUp, public.AuthOutcomeAuthenticated, nil)
	return nil
}

func (s *Service) finishBoundPasskeyTx(
	ctx context.Context,
	tx db.GlobalTx,
	user public.User,
	stateJSON []byte,
	sessionID *uuid.UUID,
	rawJSON string,
	now time.Time,
	client public.LoginClient,
) error {
	if s.store == nil {
		return shared.NotConfigured("passkey repository")
	}
	keys, err := s.store.ListPasskeys(ctx, tx, user.ID)
	if err != nil {
		return err
	}
	res, err := s.wa.FinishUserLogin(user, keys, stateJSON, sessionID, rawJSON)
	if err != nil {
		return err
	}
	return s.recordPasskeyAssertion(ctx, tx, user, keys, res, now, client)
}
