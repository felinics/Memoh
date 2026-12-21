package iamtest

import (
	"bytes"
	"context"
	"encoding/hex"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var (
	_ ports.OTPRepository         = (*OTPRepo)(nil)
	_ ports.CeremonyStore         = (*CeremonyRepo)(nil)
	_ ports.EmailChangeRepository = (*EmailChangeRepo)(nil)
	_ ports.DeviceAuthRepository  = (*DeviceAuthRepo)(nil)
	_ ports.MaintenanceRepository = (*MaintenanceRepo)(nil)
)

// OTPRepo is a thread-safe in-memory OTPRepository.
type OTPRepo struct {
	mu    sync.Mutex
	items map[uuid.UUID]domain.OTPChallengeRecord
}

// CeremonyRepo is a thread-safe in-memory ports.CeremonyStore for unit tests.
type CeremonyRepo struct {
	mu                sync.Mutex
	nowFn             func() time.Time
	webAuthn          map[uuid.UUID]ports.WebAuthnChallenge
	webAuthnFallback  *ports.WebAuthnChallenge
	oauthStates       map[string]ports.OAuthState
	oneTapNonces      map[[32]byte]time.Time
	oneTapTokens      map[[32]byte]time.Time
	otpContexts       map[uuid.UUID]ports.OTPChallengeContext
	magicContexts     map[[32]byte]ports.OTPChallengeContext
	mfaByDigest       map[[32]byte]domain.MFAChallengeRecord
	mfaTries          map[[32]byte]int64
	mfaCreateCount    int
	signupByDigest    map[[32]byte]domain.SignupTicketRecord
	signupCreateCount int
}

// EmailChangeRepo is a thread-safe in-memory EmailChangeRepository.
type EmailChangeRepo struct {
	mu         sync.Mutex
	changes    map[uuid.UUID]domain.EmailChangeRecord
	abortedIDs []uuid.UUID
	abortCalls int
}

// DeviceAuthRepo is a thread-safe in-memory DeviceAuthRepository.
type DeviceAuthRepo struct {
	mu    sync.Mutex
	items map[uuid.UUID]domain.DeviceAuthorizationRecord
}

// MaintenanceRepo is a thread-safe in-memory MaintenanceRepository.
type MaintenanceRepo struct {
	mu          sync.Mutex
	returnCount int64
	lastLimit   int32
}

// NewOTPRepo constructs an initialized OTPRepo.
func NewOTPRepo() *OTPRepo {
	return &OTPRepo{items: make(map[uuid.UUID]domain.OTPChallengeRecord)}
}

// NewCeremonyRepo constructs an initialized CeremonyRepo with an optional clock function.
func NewCeremonyRepo(now func() time.Time) *CeremonyRepo {
	return &CeremonyRepo{
		nowFn:          now,
		webAuthn:       make(map[uuid.UUID]ports.WebAuthnChallenge),
		oauthStates:    make(map[string]ports.OAuthState),
		oneTapNonces:   make(map[[32]byte]time.Time),
		oneTapTokens:   make(map[[32]byte]time.Time),
		otpContexts:    make(map[uuid.UUID]ports.OTPChallengeContext),
		magicContexts:  make(map[[32]byte]ports.OTPChallengeContext),
		mfaByDigest:    make(map[[32]byte]domain.MFAChallengeRecord),
		mfaTries:       make(map[[32]byte]int64),
		signupByDigest: make(map[[32]byte]domain.SignupTicketRecord),
	}
}

// NewEmailChangeRepo constructs an initialized EmailChangeRepo.
func NewEmailChangeRepo() *EmailChangeRepo {
	return &EmailChangeRepo{changes: make(map[uuid.UUID]domain.EmailChangeRecord)}
}

// NewDeviceAuthRepo constructs an initialized DeviceAuthRepo.
func NewDeviceAuthRepo() *DeviceAuthRepo {
	return &DeviceAuthRepo{items: make(map[uuid.UUID]domain.DeviceAuthorizationRecord)}
}

// NewMaintenanceRepo constructs an initialized MaintenanceRepo.
func NewMaintenanceRepo() *MaintenanceRepo {
	return &MaintenanceRepo{}
}

func (r *OTPRepo) CreateOTPChallenge(_ context.Context, _ db.GlobalExec, challenge domain.OTPChallengeRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items[challenge.ID] = challenge
	return nil
}

func (r *OTPRepo) GetOTPChallengeEmail(_ context.Context, _ db.GlobalReader, id uuid.UUID) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.items[id]
	if !ok {
		return "", apperr.New(apperr.KindNotFound, public.CodeOTPChallengeNotFound, errMsgNotFound)
	}
	return c.EmailNormalized, nil
}

func (r *OTPRepo) GetOTPChallengeForUpdate(_ context.Context, _ db.WriteTx, id uuid.UUID) (domain.OTPChallengeRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.items[id]
	if !ok {
		return domain.OTPChallengeRecord{}, apperr.New(apperr.KindNotFound, public.CodeOTPInvalid, errMsgNotFound)
	}
	return c, nil
}

func (r *OTPRepo) GetOTPChallengeEmailByMagicToken(_ context.Context, _ db.GlobalReader, magicTokenSHA256 []byte) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(magicTokenSHA256) == 0 {
		return "", apperr.New(apperr.KindNotFound, public.CodeOTPChallengeNotFound, errMsgNotFound)
	}
	for _, c := range r.items {
		if len(c.MagicTokenSHA256) > 0 && bytes.Equal(c.MagicTokenSHA256, magicTokenSHA256) {
			return c.EmailNormalized, nil
		}
	}
	return "", apperr.New(apperr.KindNotFound, public.CodeOTPChallengeNotFound, errMsgNotFound)
}

func (r *OTPRepo) GetOTPChallengeForUpdateByMagicToken(_ context.Context, _ db.WriteTx, magicTokenSHA256 []byte) (domain.OTPChallengeRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(magicTokenSHA256) == 0 {
		return domain.OTPChallengeRecord{}, apperr.New(apperr.KindNotFound, public.CodeOTPChallengeNotFound, errMsgNotFound)
	}
	for _, c := range r.items {
		if len(c.MagicTokenSHA256) > 0 && bytes.Equal(c.MagicTokenSHA256, magicTokenSHA256) {
			return c, nil
		}
	}
	return domain.OTPChallengeRecord{}, apperr.New(apperr.KindNotFound, public.CodeOTPChallengeNotFound, errMsgNotFound)
}

func (r *OTPRepo) AttemptOrConsumeOTPChallenge(_ context.Context, _ db.WriteTx, id uuid.UUID, at time.Time, consume bool) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.items[id]
	if !ok {
		return false, nil
	}
	if consume {
		c.ConsumedAt = &at
	} else {
		c.Attempts++
	}
	r.items[id] = c
	return true, nil
}

func (r *OTPRepo) LockStepUpOTP(ctx context.Context, tx db.GlobalTx, id uuid.UUID) (domain.OTPChallengeRecord, error) {
	return r.GetOTPChallengeForUpdate(ctx, tx, id)
}

func (r *OTPRepo) ExpireEmailOTPChallenges(_ context.Context, _ db.GlobalTx, normalizedEmail string, expiredAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, c := range r.items {
		if c.EmailNormalized == normalizedEmail && c.ConsumedAt == nil && c.ExpiresAt.After(expiredAt) {
			c.ExpiresAt = expiredAt
			r.items[id] = c
		}
	}
	return nil
}

// SetClock configures the clock used to check ceremony expiry in unit tests.
func (r *CeremonyRepo) SetClock(now func() time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nowFn = now
}

// SeedWebAuthn installs a WebAuthn challenge directly for tests.
func (r *CeremonyRepo) SeedWebAuthn(challenge ports.WebAuthnChallenge) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.webAuthn[challenge.ID] = challenge
}

// SetWebAuthnFallback configures a fallback WebAuthn challenge returned when an ID is not explicitly seeded.
func (r *CeremonyRepo) SetWebAuthnFallback(challenge ports.WebAuthnChallenge) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.webAuthnFallback = &challenge
}

// MFACreateCount returns how many MFA verification tickets were saved.
func (r *CeremonyRepo) MFACreateCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mfaCreateCount
}

// HasMFAChallenge reports whether an MFA challenge is currently stored for ticketDigest.
func (r *CeremonyRepo) HasMFAChallenge(ticketDigest []byte) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(ticketDigest) != 32 {
		return false
	}
	_, ok := r.mfaByDigest[[32]byte(ticketDigest)]
	return ok
}

func (r *CeremonyRepo) SaveWebAuthnChallenge(_ context.Context, challenge ports.WebAuthnChallenge, ttl time.Duration) error {
	if challenge.ID == uuid.Nil() || ttl <= 0 {
		return domain.FieldError("challenge", apperr.ViolationInvalidFormat, "valid WebAuthn challenge id and ttl are required")
	}
	r.SeedWebAuthn(challenge)
	return nil
}

func (r *CeremonyRepo) ConsumeWebAuthnChallenge(
	_ context.Context,
	id uuid.UUID,
	purpose string,
	expectedUserID, expectedSessionID, expectedMFAChallengeID *uuid.UUID,
) (ports.WebAuthnChallenge, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.webAuthn[id]
	if !ok {
		return r.fallbackWebAuthnChallenge(id, purpose)
	}
	if c.Purpose != purpose || (r.nowFn != nil && !c.ExpiresAt.After(r.nowFn().UTC())) ||
		!sameOptUUID(expectedUserID, c.UserID) ||
		!sameOptUUID(expectedSessionID, c.SessionID) ||
		!sameOptUUID(expectedMFAChallengeID, c.MFAChallengeID) {
		return ports.WebAuthnChallenge{}, domain.PasskeyInvalid()
	}
	delete(r.webAuthn, id)
	return c, nil
}

func (r *CeremonyRepo) SaveOAuthState(_ context.Context, state ports.OAuthState, ttl time.Duration) error {
	if strings.TrimSpace(state.Plane) == "" || strings.TrimSpace(state.Provider) == "" || len(state.StateSHA256) == 0 || ttl <= 0 {
		return domain.FieldError("state", apperr.ViolationInvalidFormat, "valid OAuth state metadata and ttl are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.oauthStates[oauthStateKey(state.Plane, state.Provider, state.StateSHA256)] = state
	return nil
}

func (r *CeremonyRepo) ConsumeOAuthState(_ context.Context, plane, provider string, stateDigest, browserBindingDigest []byte) (ports.OAuthState, error) {
	if strings.TrimSpace(plane) == "" || strings.TrimSpace(provider) == "" || len(stateDigest) == 0 || len(browserBindingDigest) == 0 {
		return ports.OAuthState{}, apperr.New(apperr.KindPermissionDenied, public.CodeOAuthInvalidState, "invalid or expired authorization state")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := oauthStateKey(plane, provider, stateDigest)
	st, ok := r.oauthStates[key]
	if !ok || st.Plane != plane || st.Provider != provider || (r.nowFn != nil && !st.ExpiresAt.After(r.nowFn().UTC())) {
		return ports.OAuthState{}, apperr.New(apperr.KindPermissionDenied, public.CodeOAuthInvalidState, "invalid or expired authorization state")
	}
	if !crypto.ConstantTimeEqual(st.BrowserBindingSHA256, browserBindingDigest) {
		return ports.OAuthState{}, apperr.New(apperr.KindPermissionDenied, public.CodeOAuthInvalidState, "invalid or expired authorization state")
	}
	delete(r.oauthStates, key)
	return st, nil
}

func (r *CeremonyRepo) SaveOneTapNonce(_ context.Context, secretDigest []byte, ttl time.Duration) error {
	if len(secretDigest) != 32 || ttl <= 0 {
		return domain.FieldError("nonce", apperr.ViolationInvalidFormat, "valid one tap nonce digest and ttl are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.oneTapNonces[[32]byte(secretDigest)] = r.nowUTC().Add(ttl)
	return nil
}

func (r *CeremonyRepo) RefreshOneTapNonce(_ context.Context, secretDigest []byte, ttl time.Duration) (bool, error) {
	if len(secretDigest) != 32 || ttl <= 0 {
		return false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	exp, ok := r.oneTapNonces[[32]byte(secretDigest)]
	if !ok {
		return false, nil
	}
	return exp.Sub(r.nowUTC()) > ttl/2, nil
}

func (r *CeremonyRepo) ConsumeOneTapNonce(_ context.Context, secretDigest []byte) (bool, error) {
	if len(secretDigest) != 32 {
		return false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := [32]byte(secretDigest)
	exp, ok := r.oneTapNonces[key]
	if !ok {
		return false, nil
	}
	delete(r.oneTapNonces, key)
	if !exp.After(r.nowUTC()) {
		return false, nil
	}
	return true, nil
}

func (r *CeremonyRepo) ClaimOneTapToken(_ context.Context, tokenDigest []byte, ttl time.Duration) (bool, error) {
	if len(tokenDigest) != 32 || ttl <= 0 {
		return false, domain.FieldError("credential", apperr.ViolationInvalidFormat, "valid one tap token digest and ttl are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := [32]byte(tokenDigest)
	now := r.nowUTC()
	if exp, ok := r.oneTapTokens[key]; ok && exp.After(now) {
		return false, nil
	}
	r.oneTapTokens[key] = now.Add(ttl)
	return true, nil
}

func (r *CeremonyRepo) SaveOTPChallengeContext(
	_ context.Context,
	challengeID uuid.UUID,
	magicTokenDigest []byte,
	meta ports.OTPChallengeContext,
	ttl time.Duration,
) error {
	if challengeID == uuid.Nil() || ttl <= 0 {
		return domain.FieldError("challenge", apperr.ViolationInvalidFormat, "valid OTP challenge id and ttl are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.otpContexts[challengeID] = meta
	if len(magicTokenDigest) == 32 {
		r.magicContexts[[32]byte(magicTokenDigest)] = meta
	}
	return nil
}

func (r *CeremonyRepo) GetOTPChallengeContext(_ context.Context, challengeID uuid.UUID) (ports.OTPChallengeContext, bool, error) {
	if challengeID == uuid.Nil() {
		return ports.OTPChallengeContext{}, false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	meta, ok := r.otpContexts[challengeID]
	if !ok || (r.nowFn != nil && !meta.ExpiresAt.After(r.nowFn().UTC())) {
		return ports.OTPChallengeContext{}, false, nil
	}
	return meta, true, nil
}

func (r *CeremonyRepo) GetMagicLinkContext(_ context.Context, magicTokenDigest []byte) (ports.OTPChallengeContext, bool, error) {
	if len(magicTokenDigest) != 32 {
		return ports.OTPChallengeContext{}, false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	meta, ok := r.magicContexts[[32]byte(magicTokenDigest)]
	if !ok || (r.nowFn != nil && !meta.ExpiresAt.After(r.nowFn().UTC())) {
		return ports.OTPChallengeContext{}, false, nil
	}
	return meta, true, nil
}

func (r *CeremonyRepo) DeleteOTPChallengeContext(_ context.Context, challengeID uuid.UUID, magicTokenDigest []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.otpContexts, challengeID)
	if len(magicTokenDigest) == 32 {
		delete(r.magicContexts, [32]byte(magicTokenDigest))
	}
	return nil
}

func (r *CeremonyRepo) SaveMFAChallenge(_ context.Context, ticketDigest []byte, challenge domain.MFAChallengeRecord, ttl time.Duration) error {
	if len(ticketDigest) != 32 || ttl <= 0 {
		return domain.FieldError("mfa_ticket", apperr.ViolationInvalidFormat, "valid MFA challenge digest and ttl are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mfaCreateCount++
	r.mfaByDigest[[32]byte(ticketDigest)] = challenge
	return nil
}

func (r *CeremonyRepo) GetMFAChallenge(_ context.Context, ticketDigest []byte) (domain.MFAChallengeRecord, error) {
	if len(ticketDigest) != 32 {
		return domain.MFAChallengeRecord{}, domain.MFAExpired()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.mfaByDigest[[32]byte(ticketDigest)]
	if !ok || (r.nowFn != nil && !c.ExpiresAt.After(r.nowFn().UTC())) {
		return domain.MFAChallengeRecord{}, domain.MFAExpired()
	}
	return c, nil
}

func (r *CeremonyRepo) RecordMFAAttempt(_ context.Context, ticketDigest []byte, maxAttempts int32, _ time.Duration) (int64, error) {
	if len(ticketDigest) != 32 {
		return 0, domain.MFAExpired()
	}
	if maxAttempts <= 0 {
		maxAttempts = domain.DefaultMFAMaxAttempts
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := [32]byte(ticketDigest)
	r.mfaTries[key]++
	count := r.mfaTries[key]
	if count > int64(maxAttempts) {
		delete(r.mfaByDigest, key)
		return count, domain.MFAExpired()
	}
	return count, nil
}

func (r *CeremonyRepo) ConsumeMFAChallenge(_ context.Context, ticketDigest []byte) (domain.MFAChallengeRecord, error) {
	if len(ticketDigest) != 32 {
		return domain.MFAChallengeRecord{}, domain.MFAExpired()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := [32]byte(ticketDigest)
	c, ok := r.mfaByDigest[key]
	if !ok {
		return domain.MFAChallengeRecord{}, domain.MFAExpired()
	}
	delete(r.mfaByDigest, key)
	delete(r.mfaTries, key)
	if r.nowFn != nil && !c.ExpiresAt.After(r.nowFn().UTC()) {
		return domain.MFAChallengeRecord{}, domain.MFAExpired()
	}
	return c, nil
}

func (r *CeremonyRepo) DeleteMFAChallenge(_ context.Context, ticketDigest []byte) error {
	if len(ticketDigest) != 32 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.mfaByDigest, [32]byte(ticketDigest))
	return nil
}

func (r *CeremonyRepo) SaveSignupTicket(_ context.Context, ticketDigest []byte, ticket domain.SignupTicketRecord, ttl time.Duration) error {
	if len(ticketDigest) != 32 || ttl <= 0 {
		return domain.FieldError("signup_ticket", apperr.ViolationInvalidFormat, "valid signup ticket digest and ttl are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.signupCreateCount++
	r.signupByDigest[[32]byte(ticketDigest)] = ticket
	return nil
}

func (r *CeremonyRepo) GetSignupTicket(_ context.Context, ticketDigest []byte) (domain.SignupTicketRecord, error) {
	if len(ticketDigest) != 32 {
		return domain.SignupTicketRecord{}, domain.SignupTicketInvalid()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.signupByDigest[[32]byte(ticketDigest)]
	if !ok || (r.nowFn != nil && !t.ExpiresAt.After(r.nowFn().UTC())) {
		return domain.SignupTicketRecord{}, domain.SignupTicketInvalid()
	}
	return t, nil
}

func (r *CeremonyRepo) ConsumeSignupTicket(_ context.Context, ticketDigest []byte) (domain.SignupTicketRecord, error) {
	if len(ticketDigest) != 32 {
		return domain.SignupTicketRecord{}, domain.SignupTicketInvalid()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := [32]byte(ticketDigest)
	t, ok := r.signupByDigest[key]
	if !ok {
		return domain.SignupTicketRecord{}, domain.SignupTicketInvalid()
	}
	delete(r.signupByDigest, key)
	if r.nowFn != nil && !t.ExpiresAt.After(r.nowFn().UTC()) {
		return domain.SignupTicketRecord{}, domain.SignupTicketInvalid()
	}
	return t, nil
}

func (r *CeremonyRepo) DeleteSignupTicket(_ context.Context, ticketDigest []byte) error {
	if len(ticketDigest) != 32 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.signupByDigest, [32]byte(ticketDigest))
	return nil
}

// SignupTicketCount returns the number of currently stored pending signup tickets.
func (r *CeremonyRepo) SignupTicketCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.signupByDigest)
}

func (r *CeremonyRepo) nowUTC() time.Time {
	if r.nowFn != nil {
		return r.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (r *CeremonyRepo) fallbackWebAuthnChallenge(id uuid.UUID, purpose string) (ports.WebAuthnChallenge, error) {
	if r.webAuthnFallback == nil {
		return ports.WebAuthnChallenge{}, domain.PasskeyInvalid()
	}
	c := *r.webAuthnFallback
	c.ID = id
	if c.Purpose == "" {
		c.Purpose = purpose
	}
	if len(c.SessionJSON) == 0 {
		c.SessionJSON = []byte("{}")
	}
	return c, nil
}

func oauthStateKey(plane, provider string, digest []byte) string {
	return strings.ToLower(strings.TrimSpace(plane)) + ":" + strings.ToLower(strings.TrimSpace(provider)) + ":" + hex.EncodeToString(digest)
}

func sameOptUUID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (r *EmailChangeRepo) SetAbortedIDs(ids ...uuid.UUID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.abortedIDs = append([]uuid.UUID(nil), ids...)
}

func (r *EmailChangeRepo) AbortCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.abortCalls
}

func (r *EmailChangeRepo) InsertEmailChange(_ context.Context, _ db.GlobalTx, change domain.EmailChangeRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.changes[change.RequestID] = change
	return nil
}

func (r *EmailChangeRepo) GetPendingEmailChangeByUser(_ context.Context, _ db.GlobalReader, userID public.UserID, now time.Time) (public.PendingEmailChange, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.changes {
		if c.UserID == userID && c.Status == domain.EmailChangeStatusPending && c.ExpiresAt.After(now) {
			return public.PendingEmailChange{
				RequestID: c.RequestID,
				NewEmail:  c.NewEmail,
				ExpiresAt: c.ExpiresAt,
				CreatedAt: c.CreatedAt,
			}, true, nil
		}
	}
	return public.PendingEmailChange{}, false, nil
}

func (r *EmailChangeRepo) LockEmailChange(_ context.Context, _ db.GlobalTx, userID public.UserID, id uuid.UUID) (domain.EmailChangeRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.changes[id]
	if !ok || c.UserID != userID {
		return domain.EmailChangeRecord{}, apperr.New(apperr.KindNotFound, public.CodeEmailChangeInvalid, errMsgNotFound)
	}
	return c, nil
}

func (r *EmailChangeRepo) FindEmailChangeByCancelDigest(_ context.Context, _ db.GlobalTx, digest []byte) (uuid.UUID, public.UserID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.changes {
		if bytes.Equal(c.CancelDigest, digest) {
			return c.RequestID, c.UserID, nil
		}
	}
	return uuid.Nil(), public.UserID{}, apperr.New(apperr.KindNotFound, public.CodeEmailChangeInvalid, errMsgNotFound)
}

func (r *EmailChangeRepo) IncrementEmailChangeAttempts(_ context.Context, _ db.GlobalTx, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.changes[id]; ok {
		c.Attempts++
		r.changes[id] = c
	}
	return nil
}

func (r *EmailChangeRepo) CompleteEmailChange(_ context.Context, _ db.GlobalTx, change domain.EmailChangeRecord, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	change.Status = domain.EmailChangeStatusCompleted
	r.changes[change.RequestID] = change
	return nil
}

func (r *EmailChangeRepo) CancelEmailChange(_ context.Context, _ db.GlobalTx, change domain.EmailChangeRecord, _ time.Time) ([][]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change.Status = domain.EmailChangeStatusCanceled
	r.changes[change.RequestID] = change
	return nil, nil
}

func (r *EmailChangeRepo) AbortPendingEmailChanges(_ context.Context, _ db.GlobalTx, userID public.UserID) ([]uuid.UUID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.abortCalls++
	if len(r.abortedIDs) > 0 {
		return append([]uuid.UUID(nil), r.abortedIDs...), nil
	}
	var aborted []uuid.UUID
	for id, c := range r.changes {
		if c.UserID == userID && c.Status == domain.EmailChangeStatusPending {
			delete(r.changes, id)
			aborted = append(aborted, id)
		}
	}
	return aborted, nil
}

func (r *DeviceAuthRepo) CreateDeviceAuthorization(_ context.Context, _ db.GlobalTx, dev domain.DeviceAuthorizationRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items[dev.ID] = dev
	return nil
}

func (r *DeviceAuthRepo) GetPendingDeviceAuthorization(_ context.Context, _ db.GlobalTx, userCode string, _ bool, now time.Time) (domain.DeviceAuthorizationRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, dev := range r.items {
		if dev.UserCode == userCode && dev.Status == domain.DeviceStatusPending && dev.ExpiresAt.After(now) {
			return dev, nil
		}
	}
	return domain.DeviceAuthorizationRecord{}, apperr.New(apperr.KindNotFound, public.CodeDeviceExpiredToken, errMsgNotFound)
}

func (r *DeviceAuthRepo) GetDeviceAuthorizationByHash(ctx context.Context, tx db.GlobalTx, digest []byte) (domain.DeviceAuthorizationRecord, error) {
	return r.LockDeviceAuthorization(ctx, tx, digest)
}

func (r *DeviceAuthRepo) LockDeviceAuthorization(_ context.Context, _ db.GlobalTx, digest []byte) (domain.DeviceAuthorizationRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, dev := range r.items {
		if bytes.Equal(dev.DeviceCodeSHA256, digest) {
			return dev, nil
		}
	}
	return domain.DeviceAuthorizationRecord{}, apperr.New(apperr.KindNotFound, public.CodeDeviceExpiredToken, errMsgNotFound)
}

func (r *DeviceAuthRepo) ApproveDeviceAuthorization(_ context.Context, _ db.GlobalTx, id uuid.UUID, userID public.UserID, tenantID *public.TenantID, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if dev, ok := r.items[id]; ok {
		dev.Status = domain.DeviceStatusApproved
		dev.ApprovedBy = new(userID.UUID())
		dev.ApprovedAt = new(at.UTC())
		dev.ScopedTenantID = tenantID
		r.items[id] = dev
	}
	return nil
}

func (r *DeviceAuthRepo) DenyDeviceAuthorization(_ context.Context, _ db.GlobalTx, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if dev, ok := r.items[id]; ok {
		dev.Status = domain.DeviceStatusDenied
		r.items[id] = dev
	}
	return nil
}

func (r *DeviceAuthRepo) CancelApprovedDeviceAuthorizationsByApprover(_ context.Context, _ db.GlobalTx, userID public.UserID) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	uid := userID.UUID()
	var n int64
	for id, dev := range r.items {
		if dev.Status == domain.DeviceStatusApproved && dev.ApprovedBy != nil && *dev.ApprovedBy == uid {
			dev.Status = domain.DeviceStatusDenied
			r.items[id] = dev
			n++
		}
	}
	return n, nil
}

func (r *DeviceAuthRepo) RecordDevicePoll(_ context.Context, _ db.GlobalTx, id uuid.UUID, at time.Time, intervalDelta int32) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if dev, ok := r.items[id]; ok {
		dev.LastPolledAt = &at
		dev.Interval += intervalDelta
		r.items[id] = dev
	}
	return nil
}

func (r *DeviceAuthRepo) ConsumeDeviceAuthorization(_ context.Context, _ db.GlobalTx, id uuid.UUID, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if dev, ok := r.items[id]; ok {
		dev.Status = domain.DeviceStatusConsumed
		r.items[id] = dev
	}
	return nil
}

func (r *MaintenanceRepo) SetReturnCount(n int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.returnCount = n
}

func (r *MaintenanceRepo) LastLimit() int32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastLimit
}

func (r *MaintenanceRepo) PurgeExpiredOperationalStateBatch(_ context.Context, _ db.GlobalExec, _ time.Time, batchLimit int32) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastLimit = batchLimit
	return r.returnCount, nil
}
