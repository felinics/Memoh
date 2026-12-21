package store

import (
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	webAuthnChallengeKeyPrefix = "iam:webauthn:v1:"
	oauthStateKeyPrefix        = "iam:oauth_state:v1:"
	oneTapNonceKeyPrefix       = "iam:one_tap:nonce:v1:"
	oneTapReplayKeyPrefix      = "iam:one_tap:replay:v1:"
	otpContextKeyPrefix        = "iam:otp:ctx:v1:"
	magicLinkContextKeyPrefix  = "iam:magic:ctx:v1:"
	mfaTicketKeyPrefix         = "iam:mfa:ticket:v1:"
	mfaTriesKeyPrefix          = "iam:mfa:tries:"
	signupTicketKeyPrefix      = "iam:signup:ticket:v1:"

	defaultMFATriesTTL = 5 * time.Minute
)

var _ ports.CeremonyStore = (*CeremonyStore)(nil)

// CeremonyStore persists short-lived WebAuthn challenges, plane-namespaced OAuth states,
// and MFA verification tickets in kernel/redis.EphemeralStore outside PostgreSQL transactions.
type CeremonyStore struct {
	ephemeral *redis.EphemeralStore
	nowFn     func() time.Time
}

// NewCeremonyStore constructs a CeremonyStore backed by ephemeral (nil fails closed on calls).
func NewCeremonyStore(ephemeral *redis.EphemeralStore, now func() time.Time) *CeremonyStore {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &CeremonyStore{
		ephemeral: ephemeral,
		nowFn:     now,
	}
}

// SaveWebAuthnChallenge writes an ephemeral WebAuthn ceremony record with ttl.
func (s *CeremonyStore) SaveWebAuthnChallenge(ctx context.Context, challenge ports.WebAuthnChallenge, ttl time.Duration) error {
	if err := s.requireConfigured(); err != nil {
		return err
	}
	if challenge.ID == uuid.Nil() || ttl <= 0 {
		return domain.FieldError("challenge", apperr.ViolationInvalidFormat, "valid WebAuthn challenge id and ttl are required")
	}
	raw, err := json.Marshal(challenge)
	if err != nil {
		return storeError(err, "failed to encode WebAuthn challenge")
	}
	return storeError(s.ephemeral.Set(ctx, webAuthnChallengeKey(challenge.ID), raw, ttl), "failed to save WebAuthn challenge")
}

// ConsumeWebAuthnChallenge verifies purpose, expiry, and optional owner/session/MFA bindings before atomically deleting the challenge.
func (s *CeremonyStore) ConsumeWebAuthnChallenge(
	ctx context.Context,
	id uuid.UUID,
	purpose string,
	expectedUserID, expectedSessionID, expectedMFAChallengeID *uuid.UUID,
) (ports.WebAuthnChallenge, error) {
	if err := s.requireConfigured(); err != nil {
		return ports.WebAuthnChallenge{}, err
	}
	if id == uuid.Nil() || strings.TrimSpace(purpose) == "" {
		return ports.WebAuthnChallenge{}, domain.PasskeyInvalid()
	}
	key := webAuthnChallengeKey(id)
	raw, found, err := s.ephemeral.Get(ctx, key)
	if err != nil {
		return ports.WebAuthnChallenge{}, storeError(err, "failed to load WebAuthn challenge")
	}
	if !found {
		return ports.WebAuthnChallenge{}, domain.PasskeyInvalid()
	}
	var c ports.WebAuthnChallenge
	if unmarshalErr := json.Unmarshal(raw, &c); unmarshalErr != nil {
		return ports.WebAuthnChallenge{}, domain.PasskeyInvalid()
	}
	if c.Purpose != purpose || !c.ExpiresAt.After(s.now()) ||
		!sameOptionalUUID(expectedUserID, c.UserID) ||
		!sameOptionalUUID(expectedSessionID, c.SessionID) ||
		!sameOptionalUUID(expectedMFAChallengeID, c.MFAChallengeID) {
		return ports.WebAuthnChallenge{}, domain.PasskeyInvalid()
	}
	deleted, err := s.ephemeral.DeleteIfEqual(ctx, key, raw)
	if err != nil {
		return ports.WebAuthnChallenge{}, storeError(err, "failed to consume WebAuthn challenge")
	}
	if !deleted {
		return ports.WebAuthnChallenge{}, domain.PasskeyInvalid()
	}
	return c, nil
}

// SaveOAuthState writes a plane- and provider-namespaced browser-bound OAuth state with ttl.
func (s *CeremonyStore) SaveOAuthState(ctx context.Context, state ports.OAuthState, ttl time.Duration) error {
	if err := s.requireConfigured(); err != nil {
		return err
	}
	if strings.TrimSpace(state.Plane) == "" || strings.TrimSpace(state.Provider) == "" || len(state.StateSHA256) == 0 || ttl <= 0 {
		return domain.FieldError("state", apperr.ViolationInvalidFormat, "valid OAuth state metadata and ttl are required")
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return storeError(err, "failed to encode OAuth state")
	}
	return storeError(s.ephemeral.Set(ctx, oauthStateKey(state.Plane, state.Provider, state.StateSHA256), raw, ttl), "failed to save OAuth state")
}

// ConsumeOAuthState verifies browser binding in constant time before deleting state via DeleteIfEqual
// so an attacker without the initiating browser cookie cannot burn a victim's OAuth ceremony.
func (s *CeremonyStore) ConsumeOAuthState(ctx context.Context, plane, provider string, stateDigest, browserBindingDigest []byte) (ports.OAuthState, error) {
	if err := s.requireConfigured(); err != nil {
		return ports.OAuthState{}, err
	}
	if strings.TrimSpace(plane) == "" || strings.TrimSpace(provider) == "" || len(stateDigest) == 0 || len(browserBindingDigest) == 0 {
		return ports.OAuthState{}, oauthStateInvalid()
	}
	key := oauthStateKey(plane, provider, stateDigest)
	raw, found, err := s.ephemeral.Get(ctx, key)
	if err != nil {
		return ports.OAuthState{}, storeError(err, "failed to load OAuth state")
	}
	if !found {
		return ports.OAuthState{}, oauthStateInvalid()
	}
	var st ports.OAuthState
	if unmarshalErr := json.Unmarshal(raw, &st); unmarshalErr != nil {
		return ports.OAuthState{}, oauthStateInvalid()
	}
	if st.Plane != plane || st.Provider != provider || !st.ExpiresAt.After(s.now()) {
		return ports.OAuthState{}, oauthStateInvalid()
	}
	if !crypto.ConstantTimeEqual(st.BrowserBindingSHA256, browserBindingDigest) {
		return ports.OAuthState{}, oauthStateInvalid()
	}
	deleted, err := s.ephemeral.DeleteIfEqual(ctx, key, raw)
	if err != nil {
		return ports.OAuthState{}, storeError(err, "failed to consume OAuth state")
	}
	if !deleted {
		return ports.OAuthState{}, oauthStateInvalid()
	}
	return st, nil
}

// SaveOneTapNonce persists a server-issued Google One Tap nonce secret digest and expiry timestamp with ttl.
func (s *CeremonyStore) SaveOneTapNonce(ctx context.Context, secretDigest []byte, ttl time.Duration) error {
	if err := s.requireConfigured(); err != nil {
		return err
	}
	if len(secretDigest) == 0 || ttl <= 0 {
		return domain.FieldError("nonce", apperr.ViolationInvalidFormat, "valid one tap nonce digest and ttl are required")
	}
	expiresAt := s.now().Add(ttl).UTC().Format(time.RFC3339Nano)
	return storeError(s.ephemeral.Set(ctx, oneTapNonceKey(secretDigest), []byte(expiresAt), ttl), "failed to save one tap nonce")
}

// RefreshOneTapNonce performs a read-only liveness check for an active server-issued One Tap nonce secret digest.
// It returns true only when the key still exists and retains more than half of ttl, never rewriting the key so a
// concurrent ConsumeOneTapNonce deletion can never be resurrected.
func (s *CeremonyStore) RefreshOneTapNonce(ctx context.Context, secretDigest []byte, ttl time.Duration) (bool, error) {
	if err := s.requireConfigured(); err != nil {
		return false, err
	}
	if len(secretDigest) == 0 || ttl <= 0 {
		return false, nil
	}
	raw, found, err := s.ephemeral.Get(ctx, oneTapNonceKey(secretDigest))
	if err != nil {
		return false, storeError(err, "failed to check one tap nonce")
	}
	if !found {
		return false, nil
	}
	expiresAt, parseErr := time.Parse(time.RFC3339Nano, string(raw))
	if parseErr != nil {
		return false, storeError(parseErr, "failed to decode one tap nonce expiry")
	}
	return expiresAt.Sub(s.now()) > ttl/2, nil
}

// ConsumeOneTapNonce atomically claims and deletes a server-issued One Tap nonce secret digest via GetDel.
func (s *CeremonyStore) ConsumeOneTapNonce(ctx context.Context, secretDigest []byte) (bool, error) {
	if err := s.requireConfigured(); err != nil {
		return false, err
	}
	if len(secretDigest) == 0 {
		return false, nil
	}
	_, found, err := s.ephemeral.GetDel(ctx, oneTapNonceKey(secretDigest))
	if err != nil {
		return false, storeError(err, "failed to consume one tap nonce")
	}
	return found, nil
}

// ClaimOneTapToken atomically records a verified One Tap ID token digest via SetNX so replays are rejected through exp.
func (s *CeremonyStore) ClaimOneTapToken(ctx context.Context, tokenDigest []byte, ttl time.Duration) (bool, error) {
	if err := s.requireConfigured(); err != nil {
		return false, err
	}
	if len(tokenDigest) == 0 || ttl <= 0 {
		return false, domain.FieldError("credential", apperr.ViolationInvalidFormat, "valid one tap token digest and ttl are required")
	}
	claimed, err := s.ephemeral.SetNX(ctx, oneTapTokenKey(tokenDigest), []byte("1"), ttl)
	if err != nil {
		return false, storeError(err, "failed to claim one tap token")
	}
	return claimed, nil
}

// SaveOTPChallengeContext stores ephemeral signup admission tokens bound to an email OTP / magic link challenge.
func (s *CeremonyStore) SaveOTPChallengeContext(
	ctx context.Context,
	challengeID uuid.UUID,
	magicTokenDigest []byte,
	meta ports.OTPChallengeContext,
	ttl time.Duration,
) error {
	if err := s.requireConfigured(); err != nil {
		return err
	}
	if challengeID == uuid.Nil() || ttl <= 0 {
		return domain.FieldError("challenge", apperr.ViolationInvalidFormat, "valid OTP challenge id and ttl are required")
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return storeError(err, "failed to encode OTP challenge context")
	}
	if err := s.ephemeral.Set(ctx, otpContextKey(challengeID), raw, ttl); err != nil {
		return storeError(err, "failed to save OTP challenge context")
	}
	if len(magicTokenDigest) > 0 {
		if err := s.ephemeral.Set(ctx, magicLinkContextKey(magicTokenDigest), raw, ttl); err != nil {
			_ = s.ephemeral.Delete(ctx, otpContextKey(challengeID))
			return storeError(err, "failed to save magic link challenge context")
		}
	}
	return nil
}

// GetOTPChallengeContext reads ephemeral signup admission tokens associated with challengeID without consuming them.
func (s *CeremonyStore) GetOTPChallengeContext(ctx context.Context, challengeID uuid.UUID) (ports.OTPChallengeContext, bool, error) {
	if err := s.requireConfigured(); err != nil {
		return ports.OTPChallengeContext{}, false, err
	}
	if challengeID == uuid.Nil() {
		return ports.OTPChallengeContext{}, false, nil
	}
	return s.loadOTPChallengeContext(ctx, otpContextKey(challengeID))
}

// GetMagicLinkContext reads ephemeral signup admission tokens associated with magicTokenDigest without consuming them.
func (s *CeremonyStore) GetMagicLinkContext(ctx context.Context, magicTokenDigest []byte) (ports.OTPChallengeContext, bool, error) {
	if err := s.requireConfigured(); err != nil {
		return ports.OTPChallengeContext{}, false, err
	}
	if len(magicTokenDigest) == 0 {
		return ports.OTPChallengeContext{}, false, nil
	}
	return s.loadOTPChallengeContext(ctx, magicLinkContextKey(magicTokenDigest))
}

// DeleteOTPChallengeContext idempotently removes ephemeral signup admission tokens for a challenge and its paired magic link.
func (s *CeremonyStore) DeleteOTPChallengeContext(ctx context.Context, challengeID uuid.UUID, magicTokenDigest []byte) error {
	if err := s.requireConfigured(); err != nil {
		return err
	}
	if challengeID != uuid.Nil() {
		if err := s.ephemeral.Delete(ctx, otpContextKey(challengeID)); err != nil {
			return storeError(err, "failed to delete OTP challenge context")
		}
	}
	if len(magicTokenDigest) > 0 {
		if err := s.ephemeral.Delete(ctx, magicLinkContextKey(magicTokenDigest)); err != nil {
			return storeError(err, "failed to delete magic link challenge context")
		}
	}
	return nil
}

// SaveMFAChallenge persists a pending MFA verification ticket (including any merged deferred OAuth link) with ttl.
func (s *CeremonyStore) SaveMFAChallenge(ctx context.Context, ticketDigest []byte, challenge domain.MFAChallengeRecord, ttl time.Duration) error {
	if err := s.requireConfigured(); err != nil {
		return err
	}
	if len(ticketDigest) == 0 || ttl <= 0 {
		return domain.FieldError("mfa_ticket", apperr.ViolationInvalidFormat, "valid MFA challenge digest and ttl are required")
	}
	raw, err := json.Marshal(challenge)
	if err != nil {
		return storeError(err, "failed to encode MFA challenge")
	}
	return storeError(s.ephemeral.Set(ctx, mfaTicketKey(ticketDigest), raw, ttl), "failed to save MFA challenge")
}

// GetMFAChallenge reads an active MFA verification ticket without consuming it or counting an attempt.
func (s *CeremonyStore) GetMFAChallenge(ctx context.Context, ticketDigest []byte) (domain.MFAChallengeRecord, error) {
	if err := s.requireConfigured(); err != nil {
		return domain.MFAChallengeRecord{}, err
	}
	if len(ticketDigest) == 0 {
		return domain.MFAChallengeRecord{}, domain.MFAExpired()
	}
	raw, found, err := s.ephemeral.Get(ctx, mfaTicketKey(ticketDigest))
	if err != nil {
		return domain.MFAChallengeRecord{}, storeError(err, "failed to load MFA challenge")
	}
	if !found {
		return domain.MFAChallengeRecord{}, domain.MFAExpired()
	}
	var c domain.MFAChallengeRecord
	if err := json.Unmarshal(raw, &c); err != nil {
		return domain.MFAChallengeRecord{}, domain.MFAExpired()
	}
	if !c.ExpiresAt.After(s.now()) {
		return domain.MFAChallengeRecord{}, domain.MFAExpired()
	}
	return c, nil
}

// RecordMFAAttempt atomically increments the hard attempt cap for ticketDigest via IncrWithTTL.
// Once count exceeds maxAttempts, it immediately deletes the MFA ticket and rejects with CodeMFAExpired.
func (s *CeremonyStore) RecordMFAAttempt(ctx context.Context, ticketDigest []byte, maxAttempts int32, ttl time.Duration) (int64, error) {
	if err := s.requireConfigured(); err != nil {
		return 0, err
	}
	if len(ticketDigest) == 0 {
		return 0, domain.MFAExpired()
	}
	if maxAttempts <= 0 {
		maxAttempts = domain.DefaultMFAMaxAttempts
	}
	if ttl <= 0 {
		ttl = defaultMFATriesTTL
	}
	count, err := s.ephemeral.IncrWithTTL(ctx, mfaTriesKey(ticketDigest), ttl)
	if err != nil {
		return 0, storeError(err, "failed to record MFA verification attempt")
	}
	if count > int64(maxAttempts) {
		_ = s.ephemeral.Delete(ctx, mfaTicketKey(ticketDigest))
		return count, domain.MFAExpired()
	}
	return count, nil
}

// ConsumeMFAChallenge atomically claims and deletes an MFA ticket via GetDel so concurrent requests can never mint duplicate sessions.
func (s *CeremonyStore) ConsumeMFAChallenge(ctx context.Context, ticketDigest []byte) (domain.MFAChallengeRecord, error) {
	if err := s.requireConfigured(); err != nil {
		return domain.MFAChallengeRecord{}, err
	}
	if len(ticketDigest) == 0 {
		return domain.MFAChallengeRecord{}, domain.MFAExpired()
	}
	raw, found, err := s.ephemeral.GetDel(ctx, mfaTicketKey(ticketDigest))
	if err != nil {
		return domain.MFAChallengeRecord{}, storeError(err, "failed to consume MFA challenge")
	}
	if !found {
		return domain.MFAChallengeRecord{}, domain.MFAExpired()
	}
	var c domain.MFAChallengeRecord
	if err := json.Unmarshal(raw, &c); err != nil {
		return domain.MFAChallengeRecord{}, domain.MFAExpired()
	}
	if !c.ExpiresAt.After(s.now()) {
		return domain.MFAChallengeRecord{}, domain.MFAExpired()
	}
	_ = s.ephemeral.Delete(ctx, mfaTriesKey(ticketDigest))
	return c, nil
}

// DeleteMFAChallenge unconditionally removes an MFA verification ticket.
func (s *CeremonyStore) DeleteMFAChallenge(ctx context.Context, ticketDigest []byte) error {
	if err := s.requireConfigured(); err != nil {
		return err
	}
	if len(ticketDigest) == 0 {
		return nil
	}
	return storeError(s.ephemeral.Delete(ctx, mfaTicketKey(ticketDigest)), "failed to delete MFA challenge")
}

// SaveSignupTicket persists a short-lived pre-signup confirmation ticket with ttl.
func (s *CeremonyStore) SaveSignupTicket(ctx context.Context, ticketDigest []byte, ticket domain.SignupTicketRecord, ttl time.Duration) error {
	if err := s.requireConfigured(); err != nil {
		return err
	}
	if len(ticketDigest) == 0 || ttl <= 0 {
		return domain.FieldError("signup_ticket", apperr.ViolationInvalidFormat, "valid signup ticket digest and ttl are required")
	}
	raw, err := json.Marshal(ticket)
	if err != nil {
		return storeError(err, "failed to encode signup ticket")
	}
	return storeError(s.ephemeral.Set(ctx, signupTicketKey(ticketDigest), raw, ttl), "failed to save signup ticket")
}

// GetSignupTicket reads an active pre-signup confirmation ticket without consuming it.
func (s *CeremonyStore) GetSignupTicket(ctx context.Context, ticketDigest []byte) (domain.SignupTicketRecord, error) {
	return s.loadSignupTicket(ctx, ticketDigest, false)
}

// ConsumeSignupTicket atomically claims and deletes a pre-signup confirmation ticket via GetDel
// so concurrent submissions can never provision duplicate accounts.
func (s *CeremonyStore) ConsumeSignupTicket(ctx context.Context, ticketDigest []byte) (domain.SignupTicketRecord, error) {
	return s.loadSignupTicket(ctx, ticketDigest, true)
}

// DeleteSignupTicket idempotently removes a pending pre-signup confirmation ticket.
func (s *CeremonyStore) DeleteSignupTicket(ctx context.Context, ticketDigest []byte) error {
	if err := s.requireConfigured(); err != nil {
		return err
	}
	if len(ticketDigest) == 0 {
		return nil
	}
	return storeError(s.ephemeral.Delete(ctx, signupTicketKey(ticketDigest)), "failed to delete signup ticket")
}

func (s *CeremonyStore) loadSignupTicket(ctx context.Context, ticketDigest []byte, consume bool) (domain.SignupTicketRecord, error) {
	if err := s.requireConfigured(); err != nil {
		return domain.SignupTicketRecord{}, err
	}
	if len(ticketDigest) == 0 {
		return domain.SignupTicketRecord{}, domain.SignupTicketInvalid()
	}
	key := signupTicketKey(ticketDigest)
	var (
		raw   []byte
		found bool
		err   error
	)
	if consume {
		raw, found, err = s.ephemeral.GetDel(ctx, key)
	} else {
		raw, found, err = s.ephemeral.Get(ctx, key)
	}
	if err != nil {
		return domain.SignupTicketRecord{}, storeError(err, "failed to load signup ticket")
	}
	if !found {
		return domain.SignupTicketRecord{}, domain.SignupTicketInvalid()
	}
	var ticket domain.SignupTicketRecord
	if unmarshalErr := json.Unmarshal(raw, &ticket); unmarshalErr != nil || !ticket.ExpiresAt.After(s.now()) {
		return domain.SignupTicketRecord{}, domain.SignupTicketInvalid()
	}
	return ticket, nil
}

func (s *CeremonyStore) loadOTPChallengeContext(ctx context.Context, key string) (ports.OTPChallengeContext, bool, error) {
	raw, found, err := s.ephemeral.Get(ctx, key)
	if err != nil {
		return ports.OTPChallengeContext{}, false, storeError(err, "failed to load OTP challenge context")
	}
	if !found {
		return ports.OTPChallengeContext{}, false, nil
	}
	var meta ports.OTPChallengeContext
	if unmarshalErr := json.Unmarshal(raw, &meta); unmarshalErr != nil {
		return ports.OTPChallengeContext{}, false, storeError(unmarshalErr, "failed to decode OTP challenge context")
	}
	if !meta.ExpiresAt.After(s.now()) {
		return ports.OTPChallengeContext{}, false, nil
	}
	return meta, true, nil
}

func (s *CeremonyStore) requireConfigured() error {
	if s == nil || s.ephemeral == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "ceremony store is not configured")
	}
	return nil
}

func (s *CeremonyStore) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn().UTC()
	}
	return time.Now().UTC()
}

func webAuthnChallengeKey(id uuid.UUID) string {
	return webAuthnChallengeKeyPrefix + id.String()
}

func oauthStateKey(plane, provider string, stateDigest []byte) string {
	return oauthStateKeyPrefix + strings.ToLower(strings.TrimSpace(plane)) + ":" +
		strings.ToLower(strings.TrimSpace(provider)) + ":" + hex.EncodeToString(stateDigest)
}

func oneTapNonceKey(secretDigest []byte) string {
	return oneTapNonceKeyPrefix + hex.EncodeToString(secretDigest)
}

func oneTapTokenKey(tokenDigest []byte) string {
	return oneTapReplayKeyPrefix + hex.EncodeToString(tokenDigest)
}

func otpContextKey(challengeID uuid.UUID) string {
	return otpContextKeyPrefix + challengeID.String()
}

func magicLinkContextKey(magicTokenDigest []byte) string {
	return magicLinkContextKeyPrefix + hex.EncodeToString(magicTokenDigest)
}

func mfaTicketKey(ticketDigest []byte) string {
	return mfaTicketKeyPrefix + hex.EncodeToString(ticketDigest)
}

func mfaTriesKey(ticketDigest []byte) string {
	return mfaTriesKeyPrefix + hex.EncodeToString(ticketDigest)
}

func signupTicketKey(ticketDigest []byte) string {
	return signupTicketKeyPrefix + hex.EncodeToString(ticketDigest)
}

func oauthStateInvalid() error {
	return apperr.New(apperr.KindPermissionDenied, public.CodeOAuthInvalidState, "invalid or expired authorization state")
}

func sameOptionalUUID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
