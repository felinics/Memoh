package seedlib

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/argon2"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	// DefaultLocalPassword is the deterministic local development password seeded for OSS customer accounts.
	// It satisfies the 12-character default local password policy while staying distinct from the 8-character Dex password.
	DefaultLocalPassword = "dev-password-123"
	// DefaultMFAAccountEmail is the deterministic customer admin account seeded with a verified TOTP factor.
	DefaultMFAAccountEmail = "admin-2@dev.memoh.ai"

	seedArgon2MemoryKiB     = 64 * 1024
	seedArgon2Time          = 3
	seedArgon2Threads       = 1
	seedArgon2SaltBytes     = 16
	seedArgon2KeyBytes      = 32
	seedTOTPSecretBytes     = 20
	seedTOTPPeriodSeconds   = 30
	seedTOTPDefaultKeyID    = "v1"
	seedTOTPDefaultIssuer   = "Memoh"
	seedTOTPKeyringPurpose  = "iam.totp.secret"
	seedRecoveryCodeCount   = 10
	seedRecoveryCodeBytes   = 10
	seedRecoveryGroupLen    = 4
	seedRecoveryAlphabet    = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	seedRecoveryPepperSalt  = "memoh.iam.recovery_codes.salt.v1"
	seedRecoveryPepperInfo  = "memoh.iam.recovery_code_pepper.v1"
	seedRecoveryPepperBytes = 32
	seedMinTOTPKeyLen       = 32
)

var (
	seedRecoveryEncoding = base32.NewEncoding(seedRecoveryAlphabet).WithPadding(base32.NoPadding)
	argon2HashCache      sync.Map
)

type argon2CacheKey struct {
	seed     string
	password string
	userID   uuid.UUID
}

// SeededInvitation describes a deterministic pending tenant invitation surfaced for browser testing.
type SeededInvitation struct {
	// Email is the invited recipient email address.
	Email string `json:"email"`
	// TenantSlug is the inviting tenant's URL slug.
	TenantSlug string `json:"tenant_slug"`
	// Role is the invited tenant role.
	Role string `json:"role"`
	// Token is the plaintext invitation token accepted by /teams/invites/<token>.
	Token string `json:"token"`
	// URL is the full browser URL to open the invitation acceptance page.
	URL string `json:"url,omitzero"`
}

// SeededMFAAccount describes a customer account seeded with a verified TOTP factor and single-use recovery codes.
type SeededMFAAccount struct {
	// Email is the account's login email address.
	Email string `json:"email"`
	// UserTypeID is the canonical usr_ TypeID string.
	UserTypeID string `json:"user_id"`
	// TOTPSecret is the RFC 4648 Base32 secret accepted by authenticator apps and oathtool.
	TOTPSecret string `json:"totp_secret"`
	// OTPAuthURI is the otpauth://totp/... provisioning URI for authenticator import.
	OTPAuthURI string `json:"otpauth_uri"`
	// RecoveryCodes holds the 10 formatted single-use recovery codes (XXXX-XXXX-XXXX-XXXX).
	RecoveryCodes []string `json:"recovery_codes"`
}

func seedIAMLocalPasswords(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	opts IAMOptions,
) (string, int, error) {
	if !opts.SeedLocalPasswords {
		return "", 0, nil
	}
	password := strings.TrimSpace(opts.LocalPassword)
	if password == "" {
		password = DefaultLocalPassword
	}

	targets := make([]SeededUser, 0, len(plan.named)+1)
	for _, u := range plan.users {
		if u.IsNamed || u.Email == SuspendedEmail {
			targets = append(targets, u)
		}
	}
	for _, u := range targets {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.actor_id', $1, true)`, u.ID.String()); err != nil {
			return "", 0, fmt.Errorf("set password rls scope %s: %w", u.Email, err)
		}
		hash := deterministicArgon2idHash(plan.gen, u.ID, password)
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.iam_user_passwords (user_id, password_hash, updated_at)
			VALUES ($1, $2, $3)
			ON CONFLICT (user_id) DO NOTHING`,
			u.ID, hash, u.CreatedAt,
		); err != nil {
			return "", 0, fmt.Errorf("insert local password %s: %w", u.Email, err)
		}
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.actor_id', '', true)`); err != nil {
		return "", 0, fmt.Errorf("reset password rls scope: %w", err)
	}
	return password, len(targets), nil
}

func deterministicArgon2idHash(gen *Generator, userID uuid.UUID, password string) string {
	key := argon2CacheKey{seed: gen.Seed(), password: password, userID: userID}
	if cached, ok := argon2HashCache.Load(key); ok {
		if s, okStr := cached.(string); okStr {
			return s
		}
	}
	saltSrc := gen.Bytes32("local-password-salt", userID.String())
	salt := saltSrc[:seedArgon2SaltBytes]
	sum := argon2.IDKey([]byte(password), salt, seedArgon2Time, seedArgon2MemoryKiB, seedArgon2Threads, seedArgon2KeyBytes)
	encoded := fmt.Sprintf(
		"$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		seedArgon2MemoryKiB,
		seedArgon2Time,
		seedArgon2Threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(sum),
	)
	argon2HashCache.Store(key, encoded)
	return encoded
}

func seedIAMMFAAccount(
	ctx context.Context,
	tx pgx.Tx,
	plan iamSeedPlan,
	opts IAMOptions,
) (*SeededMFAAccount, int, int, error) {
	totpKey := opts.TOTPEncryptionKey
	if len(strings.TrimSpace(totpKey)) < seedMinTOTPKeyLen {
		return nil, 0, 0, nil
	}
	target := findNamedByRole(plan.named, string(iampub.RoleAdmin), 2)
	if target == nil {
		return nil, 0, 0, nil
	}

	secretBase32, ciphertext, err := sealSeedTOTPSecret(plan.gen, target.customer.UserID, totpKey, opts.TOTPKeyID)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("seal totp secret for %s: %w", target.customer.Email, err)
	}
	if _, err = tx.Exec(ctx, `
		INSERT INTO public.iam_totp_factors
			(user_id, secret_ciphertext, verified_at, last_used_step, created_at, updated_at)
		VALUES ($1, $2, $3, 0, $3, $3)
		ON CONFLICT (user_id) DO NOTHING`,
		target.customer.UserID, ciphertext, target.createdAt,
	); err != nil {
		return nil, 0, 0, fmt.Errorf("insert totp factor for %s: %w", target.customer.Email, err)
	}

	pepper, err := resolveSeedRecoveryPepper(opts.OTPPepper, totpKey)
	if err != nil {
		return nil, 0, 0, err
	}
	codes, err := seedIAMRecoveryCodes(ctx, tx, plan.gen, target.customer.UserID, target.createdAt, pepper)
	if err != nil {
		return nil, 0, 0, err
	}

	issuer := strings.TrimSpace(opts.TOTPIssuer)
	if issuer == "" {
		issuer = seedTOTPDefaultIssuer
	}
	return &SeededMFAAccount{
		Email:         target.customer.Email,
		UserTypeID:    target.customer.UserTypeID,
		TOTPSecret:    secretBase32,
		OTPAuthURI:    formatSeedOTPAuthURI(issuer, target.customer.Email, secretBase32),
		RecoveryCodes: codes,
	}, 1, len(codes), nil
}

func sealSeedTOTPSecret(gen *Generator, userID uuid.UUID, totpKey, keyID string) (string, []byte, error) {
	kid := strings.TrimSpace(keyID)
	if kid == "" {
		kid = seedTOTPDefaultKeyID
	}
	kr, err := kcrypto.NewKeyringFromSecret(kid, totpKey, nil)
	if err != nil {
		return "", nil, fmt.Errorf("build totp keyring: %w", err)
	}
	secretBase32 := deriveTOTPSecretBase32(gen, userID)
	env, err := kr.Encrypt(seedTOTPKeyringPurpose, []byte(secretBase32), userID.String())
	if err != nil {
		return "", nil, fmt.Errorf("encrypt totp secret: %w", err)
	}
	ciphertext, err := json.Marshal(env)
	if err != nil {
		return "", nil, fmt.Errorf("marshal totp envelope: %w", err)
	}
	return secretBase32, ciphertext, nil
}

func deriveTOTPSecretBase32(gen *Generator, userID uuid.UUID) string {
	secretRaw := gen.Bytes32("totp-secret", userID.String())
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secretRaw[:seedTOTPSecretBytes])
}

// DeterministicMFATOTPSecret derives the unpadded RFC 4648 Base32 TOTP secret seeded for admin-2 under seed.
func DeterministicMFATOTPSecret(seed string) string {
	gen := NewGenerator(seed)
	uid := gen.UUID("customer-admin", "2")
	return deriveTOTPSecretBase32(gen, uid)
}

// ParseTOTPSecretInput normalizes a raw Base32 TOTP secret or otpauth://totp/... provisioning URI.
func ParseTOTPSecretInput(raw string) (string, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("totp secret is empty")
	}
	label := "custom"
	secretRaw := trimmed
	if strings.HasPrefix(strings.ToLower(trimmed), "otpauth://") {
		parsed, err := url.Parse(trimmed)
		if err != nil {
			return "", "", fmt.Errorf("parse otpauth uri: %w", err)
		}
		secretRaw = strings.TrimSpace(parsed.Query().Get("secret"))
		if pathLabel := strings.TrimPrefix(parsed.Path, "/"); pathLabel != "" {
			label = pathLabel
		}
	}
	normalized := strings.ToUpper(strings.NewReplacer(" ", "", "-", "", "\t", "", "\n", "", "\r", "").Replace(secretRaw))
	normalized = strings.TrimRight(normalized, "=")
	if normalized == "" {
		return "", "", errors.New("totp secret is empty")
	}
	decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(normalized)
	if err != nil || len(decoded) == 0 {
		return "", "", errors.New("invalid base32 totp secret")
	}
	return normalized, label, nil
}

func formatSeedOTPAuthURI(issuer, email, secretBase32 string) string {
	return fmt.Sprintf(
		"otpauth://totp/%s:%s?algorithm=SHA1&digits=6&issuer=%s&period=30&secret=%s",
		url.PathEscape(issuer),
		url.PathEscape(email),
		url.QueryEscape(issuer),
		url.QueryEscape(secretBase32),
	)
}

func resolveSeedRecoveryPepper(otpPepper, totpKey string) ([]byte, error) {
	if strings.TrimSpace(otpPepper) != "" {
		return []byte(otpPepper), nil
	}
	derived, err := hkdf.Key(sha256.New, []byte(strings.TrimSpace(totpKey)), []byte(seedRecoveryPepperSalt), seedRecoveryPepperInfo, seedRecoveryPepperBytes)
	if err != nil {
		return nil, fmt.Errorf("derive seed recovery code pepper: %w", err)
	}
	return derived, nil
}

// GenerateTOTPCode computes the current 6-digit RFC 6238 SHA-1 TOTP code for secretBase32 at at.
func GenerateTOTPCode(secretBase32 string, at time.Time) (string, error) {
	return totp.GenerateCode(secretBase32, at)
}

// GenerateTOTPCodeWithTTL computes the 6-digit TOTP code and remaining validity seconds (1..30) at at.
func GenerateTOTPCodeWithTTL(secretBase32 string, at time.Time) (string, int, error) {
	code, err := totp.GenerateCode(secretBase32, at)
	if err != nil {
		return "", 0, err
	}
	elapsed := int(at.UTC().Unix() % seedTOTPPeriodSeconds)
	if elapsed < 0 {
		elapsed += seedTOTPPeriodSeconds
	}
	return code, seedTOTPPeriodSeconds - elapsed, nil
}

func seedIAMRecoveryCodes(
	ctx context.Context,
	tx pgx.Tx,
	gen *Generator,
	userID uuid.UUID,
	createdAt time.Time,
	pepper []byte,
) ([]string, error) {
	codes := make([]string, 0, seedRecoveryCodeCount)
	for i := range seedRecoveryCodeCount {
		key := userID.String() + ":" + strconv.Itoa(i+1)
		id := gen.UUID("recovery-code", key)
		raw := gen.Bytes32("recovery-code-entropy", key)
		normalized := seedRecoveryEncoding.EncodeToString(raw[:seedRecoveryCodeBytes])
		formatted := normalized[:seedRecoveryGroupLen] + "-" +
			normalized[seedRecoveryGroupLen:2*seedRecoveryGroupLen] + "-" +
			normalized[2*seedRecoveryGroupLen:3*seedRecoveryGroupLen] + "-" +
			normalized[3*seedRecoveryGroupLen:]
		codeHMAC := kcrypto.HMACSHA256(pepper, userID.String()+"\x00"+normalized)
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.iam_recovery_codes (id, user_id, code_hmac, created_at)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (id) DO NOTHING`,
			id, userID, codeHMAC, createdAt,
		); err != nil {
			return nil, fmt.Errorf("insert recovery code %d: %w", i+1, err)
		}
		codes = append(codes, formatted)
	}
	return codes, nil
}
