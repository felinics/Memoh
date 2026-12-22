package iamtest

import (
	"bytes"
	"context"
	"encoding/base64"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var (
	_ ports.UserCoreRepository      = (*UserRepo)(nil)
	_ ports.SecurityEventRepository = (*SecurityEventRepo)(nil)
	_ ports.PasskeyRepository       = (*PasskeyRepo)(nil)
	_ ports.MFARepository           = (*MFARepo)(nil)
	_ ports.PasswordRepository      = (*PasswordRepo)(nil)
)

// UserRepo is a thread-safe in-memory UserCoreRepository.
type UserRepo struct {
	mu             sync.Mutex
	users          map[public.UserID]public.User
	order          []public.UserID
	tombstoned     bool
	lastListByIDs  []public.UserID
	listByIDsCalls int
}

// SecurityEventRepo is a thread-safe in-memory SecurityEventRepository.
type SecurityEventRepo struct {
	mu     sync.Mutex
	events []ports.AuthSecurityEvent
}

// PasskeyRepo is a thread-safe in-memory PasskeyRepository.
type PasskeyRepo struct {
	mu   sync.Mutex
	keys []ports.Passkey
}

// MFARepo is a thread-safe in-memory MFARepository.
type MFARepo struct {
	mu                sync.Mutex
	passkeys          *PasskeyRepo
	passwords         *PasswordRepo
	totp              map[public.UserID]ports.TOTPFactor
	recoveryCodes     map[public.UserID][]ports.RecoveryCode
	usedRecoveryCodes map[public.UserID][]ports.RecoveryCode
}

// PasswordRepo is a thread-safe in-memory PasswordRepository.
type PasswordRepo struct {
	mu          sync.Mutex
	passwords   map[public.UserID]ports.UserPassword
	lookupCalls int
}

// NewUserRepo constructs an initialized UserRepo.
func NewUserRepo() *UserRepo {
	return &UserRepo{users: make(map[public.UserID]public.User)}
}

// NewSecurityEventRepo constructs an initialized SecurityEventRepo.
func NewSecurityEventRepo() *SecurityEventRepo {
	return &SecurityEventRepo{}
}

// NewPasskeyRepo constructs an initialized PasskeyRepo.
func NewPasskeyRepo() *PasskeyRepo {
	return &PasskeyRepo{}
}

// NewMFARepo constructs an initialized MFARepo linked to an optional PasskeyRepo.
func NewMFARepo(passkeys *PasskeyRepo) *MFARepo {
	return &MFARepo{
		passkeys:          passkeys,
		totp:              make(map[public.UserID]ports.TOTPFactor),
		recoveryCodes:     make(map[public.UserID][]ports.RecoveryCode),
		usedRecoveryCodes: make(map[public.UserID][]ports.RecoveryCode),
	}
}

// SetPasswordRepo attaches an optional PasswordRepo so GetMFAStatus reports HasPassword.
func (r *MFARepo) SetPasswordRepo(passwords *PasswordRepo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.passwords = passwords
}

// NewPasswordRepo constructs an initialized PasswordRepo.
func NewPasswordRepo() *PasswordRepo {
	return &PasswordRepo{passwords: make(map[public.UserID]ports.UserPassword)}
}

func (r *UserRepo) Seed(users ...public.User) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, u := range users {
		if _, exists := r.users[u.ID]; !exists {
			r.order = append(r.order, u.ID)
		}
		r.users[u.ID] = u
	}
}

func (r *UserRepo) Get(id public.UserID) (public.User, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[id]
	return u, ok
}

func (r *UserRepo) Tombstoned() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tombstoned
}

func (r *UserRepo) LastListByIDs() []public.UserID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]public.UserID(nil), r.lastListByIDs...)
}

func (r *UserRepo) ListByIDsCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listByIDsCalls
}

func (r *UserRepo) LockAdmissionEmail(context.Context, db.WriteTx, string) error { return nil }

func (r *UserRepo) InsertUser(_ context.Context, _ db.Tx, user public.User) (public.User, error) {
	r.Seed(user)
	return user, nil
}

func (r *UserRepo) GetUserByID(_ context.Context, _ db.GlobalReader, id public.UserID) (public.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[id]
	if !ok {
		return public.User{}, apperr.New(apperr.KindNotFound, public.CodeUserNotFound, errMsgNotFound)
	}
	return u, nil
}

func (r *UserRepo) ListUsersByIDs(_ context.Context, _ db.GlobalReader, ids []public.UserID) ([]public.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listByIDsCalls++
	r.lastListByIDs = append([]public.UserID(nil), ids...)
	out := make([]public.User, 0, len(ids))
	for _, id := range ids {
		if u, ok := r.users[id]; ok {
			out = append(out, u)
		}
	}
	return out, nil
}

func (r *UserRepo) GetUserByNormalizedEmail(_ context.Context, _ db.GlobalReader, normalizedEmail string) (public.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range r.order {
		u := r.users[id]
		if u.EmailNormalized == normalizedEmail {
			return u, nil
		}
	}
	return public.User{}, apperr.New(apperr.KindNotFound, public.CodeUserNotFound, errMsgNotFound)
}

func (r *UserRepo) ListUsersByNormalizedEmails(_ context.Context, _ db.GlobalReader, normalizedEmails []string) ([]public.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	wanted := make(map[string]struct{}, len(normalizedEmails))
	for _, em := range normalizedEmails {
		wanted[em] = struct{}{}
	}
	out := make([]public.User, 0, len(wanted))
	for _, id := range r.order {
		u := r.users[id]
		if _, ok := wanted[u.EmailNormalized]; ok {
			out = append(out, u)
		}
	}
	return out, nil
}

func (r *UserRepo) HasActiveUserByNormalizedEmail(_ context.Context, _ db.GlobalReader, normalizedEmail string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range r.order {
		u := r.users[id]
		if u.EmailNormalized == normalizedEmail && u.Status == public.UserActive {
			return true, nil
		}
	}
	return false, nil
}

func (r *UserRepo) UpdateUserProfile(_ context.Context, _ db.GlobalExec, id public.UserID, displayName, locale string, updatedAt time.Time) (public.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[id]
	if !ok {
		return public.User{}, apperr.New(apperr.KindNotFound, public.CodeUserNotFound, errMsgNotFound)
	}
	u.DisplayName = displayName
	u.Locale = locale
	u.UpdatedAt = updatedAt
	r.users[id] = u
	return u, nil
}

func (r *UserRepo) UpdateUserAvatar(_ context.Context, _ db.GlobalExec, id public.UserID, avatarObjectKey string, updatedAt time.Time) (public.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[id]
	if !ok || u.Status != public.UserActive {
		return public.User{}, apperr.New(apperr.KindNotFound, public.CodeUserNotFound, errMsgNotFound)
	}
	u.AvatarObjectKey = avatarObjectKey
	u.UpdatedAt = updatedAt
	r.users[id] = u
	return u, nil
}

func (r *UserRepo) UpdateUserStatus(_ context.Context, _ db.GlobalExec, id public.UserID, status public.UserStatus, updatedAt time.Time) (public.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[id]
	if !ok {
		return public.User{}, apperr.New(apperr.KindNotFound, public.CodeUserNotFound, errMsgNotFound)
	}
	u.Status = status
	u.UpdatedAt = updatedAt
	r.users[id] = u
	return u, nil
}

func (r *UserRepo) UpdateUserEmail(_ context.Context, _ db.GlobalTx, id public.UserID, normalizedEmail string, updatedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[id]
	if !ok {
		return apperr.New(apperr.KindNotFound, public.CodeUserNotFound, errMsgNotFound)
	}
	for otherID, other := range r.users {
		if otherID != id && other.EmailNormalized == normalizedEmail {
			return apperr.New(apperr.KindConflict, public.CodeEmailUnavailable, "email address is unavailable")
		}
	}
	u.Email = normalizedEmail
	u.EmailNormalized = normalizedEmail
	u.UpdatedAt = updatedAt
	r.users[id] = u
	return nil
}

func (r *UserRepo) BumpUserCredentialsRevokedAt(_ context.Context, _ db.WriteTx, userID public.UserID, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.users[userID]
	if !ok {
		return nil
	}
	if u.CredentialsRevokedAt == nil || at.After(*u.CredentialsRevokedAt) {
		u.CredentialsRevokedAt = new(at)
	}
	r.users[userID] = u
	return nil
}

func (r *UserRepo) LockCustomer(ctx context.Context, _ db.WriteTx, id public.UserID) (public.User, error) {
	return r.GetUserByID(ctx, nil, id)
}

func (r *UserRepo) LockCustomerForShare(ctx context.Context, _ db.WriteTx, id public.UserID) (public.User, error) {
	return r.GetUserByID(ctx, nil, id)
}

func (r *UserRepo) TombstoneCustomer(_ context.Context, _ db.GlobalTx, user public.User, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	user.AvatarObjectKey = ""
	if user.CredentialsRevokedAt == nil || at.After(*user.CredentialsRevokedAt) {
		user.CredentialsRevokedAt = new(at)
	}
	r.users[user.ID] = user
	r.tombstoned = true
	return nil
}

func (r *UserRepo) EraseCustomerCredentials(context.Context, db.GlobalTx, public.UserID) (ports.ErasedCredentials, error) {
	return ports.ErasedCredentials{}, nil
}

func (r *SecurityEventRepo) Events() []ports.AuthSecurityEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ports.AuthSecurityEvent(nil), r.events...)
}

func (r *SecurityEventRepo) InsertAuthSecurityEvent(_ context.Context, _ db.GlobalExec, event ports.AuthSecurityEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return nil
}

func populatePasskeyMetadata(key *ports.Passkey) {
	if key.Passkey.CredentialID == "" && len(key.CredentialID) > 0 {
		key.Passkey.CredentialID = base64.RawURLEncoding.EncodeToString(key.CredentialID)
	}
	if key.Passkey.AAGUID == "" && len(key.AAGUID) == 16 {
		var id uuid.UUID
		copy(id[:], key.AAGUID)
		if id != uuid.Nil() {
			key.Passkey.AAGUID = id.String()
		}
	}
}

func (r *PasskeyRepo) Seed(keys ...ports.Passkey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, k := range keys {
		populatePasskeyMetadata(&k)
		r.keys = append(r.keys, k)
	}
}

func (r *PasskeyRepo) ListPasskeys(_ context.Context, _ db.GlobalTx, userID public.UserID) ([]ports.Passkey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []ports.Passkey
	for _, k := range r.keys {
		if k.UserID == userID {
			populatePasskeyMetadata(&k)
			out = append(out, k)
		}
	}
	return out, nil
}

func (r *PasskeyRepo) InsertPasskey(_ context.Context, _ db.GlobalTx, key ports.Passkey) (public.Passkey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	populatePasskeyMetadata(&key)
	r.keys = append(r.keys, key)
	return key.Passkey, nil
}

func (r *PasskeyRepo) FindPasskeyOwner(_ context.Context, _ db.GlobalTx, credID []byte) (public.UserID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, k := range r.keys {
		if bytes.Equal(k.CredentialID, credID) {
			return k.UserID, nil
		}
	}
	return public.UserID{}, apperr.New(apperr.KindNotFound, public.CodePasskeyNotFound, errMsgNotFound)
}

func (r *PasskeyRepo) UsePasskey(_ context.Context, _ db.GlobalTx, key ports.Passkey, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.keys {
		if r.keys[i].ID == key.ID {
			r.keys[i].SignCount = key.SignCount
			r.keys[i].BackupState = key.BackupState
			r.keys[i].LastUsedAt = &at
			return nil
		}
	}
	return nil
}

func (r *PasskeyRepo) RenamePasskey(_ context.Context, _ db.GlobalTx, userID public.UserID, id uuid.UUID, nickname string) (public.Passkey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.keys {
		if r.keys[i].UserID == userID && r.keys[i].ID == id {
			r.keys[i].Nickname = nickname
			return r.keys[i].Passkey, nil
		}
	}
	return public.Passkey{}, apperr.New(apperr.KindNotFound, public.CodePasskeyNotFound, errMsgNotFound)
}

func (r *PasskeyRepo) DeletePasskey(_ context.Context, _ db.GlobalTx, userID public.UserID, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.keys {
		if r.keys[i].UserID == userID && r.keys[i].ID == id {
			r.keys = append(r.keys[:i], r.keys[i+1:]...)
			return nil
		}
	}
	return apperr.New(apperr.KindNotFound, public.CodePasskeyNotFound, errMsgNotFound)
}

func (r *PasskeyRepo) DeleteAllPasskeys(_ context.Context, _ db.GlobalTx, userID public.UserID) (int32, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	kept := r.keys[:0]
	var removed int
	for _, k := range r.keys {
		if k.UserID == userID {
			removed++
			continue
		}
		kept = append(kept, k)
	}
	r.keys = kept
	return int32Len(removed), nil
}

func (r *PasskeyRepo) countForUser(userID public.UserID) int32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int
	for _, k := range r.keys {
		if k.UserID == userID {
			n++
		}
	}
	return int32Len(n)
}

func (r *MFARepo) SeedTOTP(factor ports.TOTPFactor) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.totp[factor.UserID] = factor
}

func (r *MFARepo) TOTP(userID public.UserID) (ports.TOTPFactor, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f, ok := r.totp[userID]
	return f, ok
}

func (r *MFARepo) GetMFAStatus(_ context.Context, _ db.GlobalTx, userID public.UserID) (public.MFAStatus, error) {
	r.mu.Lock()
	totpFac := r.totp[userID]
	codeCount := int32Len(len(r.recoveryCodes[userID]))
	passkeyRepo := r.passkeys
	passwordRepo := r.passwords
	r.mu.Unlock()

	var passkeyCount int32
	if passkeyRepo != nil {
		passkeyCount = passkeyRepo.countForUser(userID)
	}
	var hasPassword bool
	if passwordRepo != nil {
		hasPassword = passwordRepo.hasForUser(userID)
	}
	return public.MFAStatus{
		TOTPEnabled:            totpFac.VerifiedAt != nil,
		PasskeyCount:           passkeyCount,
		RecoveryCodesRemaining: codeCount,
		HasPassword:            hasPassword,
	}, nil
}

func (r *MFARepo) GetTOTPFactor(_ context.Context, _ db.GlobalTx, userID public.UserID) (ports.TOTPFactor, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.totp[userID], nil
}

func (r *MFARepo) UpsertPendingTOTP(_ context.Context, _ db.GlobalTx, factor ports.TOTPFactor) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.totp[factor.UserID] = factor
	return nil
}

func (r *MFARepo) RecordTOTPStep(_ context.Context, _ db.GlobalTx, userID public.UserID, step int64, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	fac := r.totp[userID]
	fac.LastUsedStep = step
	fac.VerifiedAt = &at
	fac.UpdatedAt = at
	r.totp[userID] = fac
	return nil
}

func (r *MFARepo) DeleteTOTP(_ context.Context, _ db.GlobalTx, userID public.UserID) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.totp[userID]
	delete(r.totp, userID)
	return ok, nil
}

func (r *MFARepo) ListUnusedRecoveryCodes(_ context.Context, _ db.GlobalTx, userID public.UserID) ([]ports.RecoveryCode, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ports.RecoveryCode(nil), r.recoveryCodes[userID]...), nil
}

func (r *MFARepo) DeleteRecoveryCodes(_ context.Context, _ db.GlobalTx, userID public.UserID, unusedOnly bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.recoveryCodes, userID)
	if !unusedOnly {
		delete(r.usedRecoveryCodes, userID)
	}
	return nil
}

func (r *MFARepo) DeleteAllRecoveryCodes(_ context.Context, _ db.GlobalTx, userID public.UserID) (int32, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := int32Len(len(r.recoveryCodes[userID]))
	delete(r.recoveryCodes, userID)
	delete(r.usedRecoveryCodes, userID)
	return n, nil
}

// TotalRecoveryCodeCount returns both unused and consumed recovery code rows stored for userID.
func (r *MFARepo) TotalRecoveryCodeCount(userID public.UserID) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.recoveryCodes[userID]) + len(r.usedRecoveryCodes[userID])
}

func (r *MFARepo) InsertRecoveryCode(_ context.Context, _ db.GlobalTx, userID public.UserID, code ports.RecoveryCode, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recoveryCodes[userID] = append(r.recoveryCodes[userID], code)
	return nil
}

func (r *MFARepo) UseRecoveryCode(_ context.Context, _ db.GlobalTx, id uuid.UUID, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for uid, list := range r.recoveryCodes {
		for i, c := range list {
			if c.ID == id {
				r.recoveryCodes[uid] = append(list[:i], list[i+1:]...)
				r.usedRecoveryCodes[uid] = append(r.usedRecoveryCodes[uid], c)
				return nil
			}
		}
	}
	return nil
}

func (r *PasswordRepo) Seed(p ports.UserPassword) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.passwords[p.UserID] = p
}

func (r *PasswordRepo) Get(userID public.UserID) (ports.UserPassword, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.passwords[userID]
	return p, ok
}

func (r *PasswordRepo) LookupCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lookupCalls
}

func (r *PasswordRepo) GetUserPasswordHash(_ context.Context, _ db.GlobalTx, userID public.UserID) (ports.UserPassword, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lookupCalls++
	p, ok := r.passwords[userID]
	return p, ok, nil
}

func (r *PasswordRepo) HasUserPassword(_ context.Context, _ db.GlobalTx, userID public.UserID) (bool, error) {
	return r.hasForUser(userID), nil
}

func (r *PasswordRepo) UpsertUserPassword(_ context.Context, _ db.WriteTx, userID public.UserID, passwordHash string, updatedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.passwords[userID] = ports.UserPassword{
		UserID:       userID,
		PasswordHash: passwordHash,
		UpdatedAt:    updatedAt,
	}
	return nil
}

func (r *PasswordRepo) DeleteUserPassword(_ context.Context, _ db.WriteTx, userID public.UserID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.passwords, userID)
	return nil
}

func (r *PasswordRepo) hasForUser(userID public.UserID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.passwords[userID]
	return ok
}
