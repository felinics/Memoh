package domain

import (
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

// Native session lifecycle constants, token TTLs, and PKCE bounds.
const (
	SessionSourceBrowser = "browser"
	SessionSourceNative  = "native"

	NativeDeviceCodePrefix    = "mc_ndev"
	NativeDeviceCodeRandomLen = 32
	NativeTicketRandomLen     = 32
	NativeRootGrantRandomLen  = 32

	NativeUserTicketTTL = 5 * time.Minute
	NativeLinkTicketTTL = 60 * time.Second

	maxNativeClientNameRunes = 120
	minPKCEVerifierLen       = 43
	maxPKCEVerifierLen       = 128
)

type workspaceCredentialPrefix struct{}

// NativeAuthorizationRecord holds pure persistence state for a PKCE-bound native device login ceremony.
type NativeAuthorizationRecord struct {
	ID                      uuid.UUID
	DeviceCodeSHA256        []byte
	UserCode                string
	ClientName              string
	VerifierChallengeSHA256 []byte
	Status                  string
	ApprovedUserID          *uuid.UUID
	ApprovedTenantID        *public.TenantID
	PollIntervalSeconds     int32
	LastPolledAt            *time.Time
	ApprovedAt              *time.Time
	ConsumedAt              *time.Time
	ExpiresAt               time.Time
	ClientIPMasked          string
	UserAgentSummary        string
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// NativePollOutcome captures the 5-state polling transition for a native device login ceremony.
type NativePollOutcome struct {
	Status        public.NativeLoginPollStatus
	IntervalDelta int32
	RecordPoll    bool
	AlreadyUsed   bool
}

// NativeAuthorization is the aggregate governing PKCE-bound native daemon device login ceremonies.
type NativeAuthorization struct {
	Record NativeAuthorizationRecord
}

// NativeSessionRecord captures authoritative parent native session state from public.iam_sessions.
type NativeSessionRecord struct {
	ID                uuid.UUID
	UserID            public.UserID
	UserStatus        public.UserStatus
	ActiveTenantID    *public.TenantID
	LinkTenantID      *public.TenantID
	ContextGeneration int64
	ExpiresAt         time.Time
	AbsoluteExpiresAt time.Time
	RevokedAt         *time.Time
	TokenSHA256       []byte
}

// NativeTicketRecord captures a persisted short-lived audience-bound native ticket.
type NativeTicketRecord struct {
	ID                    uuid.UUID
	TokenSHA256           []byte
	SessionID             uuid.UUID
	UserID                public.UserID
	TenantID              *public.TenantID
	Audience              public.NativeTicketAudience
	ContextGeneration     int64
	WorkspaceCredentialID *uuid.UUID
	ExpiresAt             time.Time
	CreatedAt             time.Time
}

func (workspaceCredentialPrefix) Prefix() string { return "wcr" }

// ParsePKCEVerifierChallenge decodes and validates a canonical unpadded base64url SHA-256 PKCE challenge.
func ParsePKCEVerifierChallenge(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, FieldError("verifier_challenge", apperr.ViolationRequired, "verifier_challenge is required")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(trimmed)
	if err != nil || len(decoded) != sha256.Size || base64.RawURLEncoding.EncodeToString(decoded) != trimmed {
		return nil, FieldError("verifier_challenge", apperr.ViolationInvalidFormat, "verifier_challenge must be a canonical base64url SHA-256 digest")
	}
	return decoded, nil
}

// ValidatePKCEVerifier checks RFC 7636 verifier length and character-set constraints.
func ValidatePKCEVerifier(raw string) (string, error) {
	if raw == "" {
		return "", FieldError("verifier", apperr.ViolationRequired, "verifier is required")
	}
	if len(raw) < minPKCEVerifierLen || len(raw) > maxPKCEVerifierLen {
		return "", FieldErrorWithParams("verifier", apperr.ViolationInvalidFormat, "verifier must be 43 to 128 RFC 7636 characters", map[string]string{
			paramMin: strconv.Itoa(minPKCEVerifierLen),
			paramMax: strconv.Itoa(maxPKCEVerifierLen),
		})
	}
	for i := range len(raw) {
		if !isPKCEVerifierByte(raw[i]) {
			return "", FieldError("verifier", apperr.ViolationInvalidFormat, "verifier contains invalid characters")
		}
	}
	return raw, nil
}

func isPKCEVerifierByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '-' || b == '.' || b == '_' || b == '~'
}

// VerifyPKCEVerifier verifies SHA-256(verifier) against expectedChallengeSHA256 in constant time.
func VerifyPKCEVerifier(verifier string, expectedChallengeSHA256 []byte) error {
	if len(expectedChallengeSHA256) != sha256.Size {
		return apperr.New(apperr.KindUnauthenticated, public.CodeNativeLoginInvalidVerifier, "invalid login verifier")
	}
	sum := sha256.Sum256([]byte(verifier))
	if !crypto.ConstantTimeEqual(sum[:], expectedChallengeSHA256) {
		return apperr.New(apperr.KindUnauthenticated, public.CodeNativeLoginInvalidVerifier, "invalid login verifier")
	}
	return nil
}

// ValidateNativeClientName trims, defaults, and checks bounds and control characters for a native client name.
func ValidateNativeClientName(raw, fallback string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		name = strings.TrimSpace(fallback)
	}
	if name == "" {
		return "", FieldError("client_name", apperr.ViolationRequired, "client_name is required")
	}
	if utf8.RuneCountInString(name) > maxNativeClientNameRunes || strings.ContainsFunc(name, unicode.IsControl) {
		return "", FieldErrorWithParams("client_name", apperr.ViolationInvalidFormat, "client_name must be 1 to 120 non-control characters", map[string]string{
			paramMax: strconv.Itoa(maxNativeClientNameRunes),
		})
	}
	return name, nil
}

// ParseWorkspaceCredentialUUID strictly decodes a non-zero "wcr_<base32>" workspace credential TypeID
// without importing the workspace domain package.
func ParseWorkspaceCredentialUUID(raw string) (uuid.UUID, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return uuid.Nil(), FieldError("workspace_credential_id", apperr.ViolationRequired, "workspace_credential_id is required")
	}
	id, err := typeid.Parse[workspaceCredentialPrefix](trimmed)
	if err != nil {
		return uuid.Nil(), apperr.WrapFieldError(err, public.CodeInvalidInput, "valid workspace_credential_id is required", "workspace_credential_id", apperr.ViolationInvalidFormat, "must be a valid workspace_credential_id")
	}
	if id.IsZero() {
		return uuid.Nil(), FieldError("workspace_credential_id", apperr.ViolationInvalidFormat, "workspace_credential_id must not be zero")
	}
	return id.UUID(), nil
}

// FormatWorkspaceCredentialID formats u as a canonical "wcr_<base32>" TypeID, returning "" for uuid.Nil().
func FormatWorkspaceCredentialID(u uuid.UUID) string {
	return typeid.FromUUID[workspaceCredentialPrefix](u).String()
}

// NativeTicketTokenPrefix returns the structured token prefix for audience and environment.
func NativeTicketTokenPrefix(audience public.NativeTicketAudience, environment string) (string, error) {
	env := strings.TrimSpace(environment)
	if !public.ValidEnvironment(env) {
		return "", FieldError("environment", apperr.ViolationInvalidFormat, "invalid credential environment")
	}
	switch audience {
	case public.NativeTicketAudienceAPI:
		return public.NativeAPITicketTokenPrefix + env, nil
	case public.NativeTicketAudienceConnector:
		return public.NativeConnectorTicketTokenPrefix + env, nil
	case public.NativeTicketAudienceLink:
		return public.NativeLinkTicketTokenPrefix + env, nil
	default:
		return "", FieldError("audience", apperr.ViolationInvalidEnum, "unsupported native ticket audience")
	}
}

// NativeRootGrantTokenPrefixForEnv returns the structured token prefix for a native root grant in environment.
func NativeRootGrantTokenPrefixForEnv(environment string) (string, error) {
	env := strings.TrimSpace(environment)
	if !public.ValidEnvironment(env) {
		return "", FieldError("environment", apperr.ViolationInvalidFormat, "invalid credential environment")
	}
	return public.NativeRootGrantTokenPrefix + env, nil
}

// ComputeNativeTicketExpiry computes the short-lived ticket deadline for audience,
// strictly clamped to the parent native session's idle and absolute expirations.
func ComputeNativeTicketExpiry(audience public.NativeTicketAudience, now, sessionExpiresAt, sessionAbsoluteExpiresAt time.Time) (time.Time, bool) {
	ts := now.UTC()
	ceiling := sessionExpiresAt.UTC()
	if abs := sessionAbsoluteExpiresAt.UTC(); abs.Before(ceiling) {
		ceiling = abs
	}
	if !ceiling.After(ts) {
		return time.Time{}, false
	}
	var ttl time.Duration
	switch audience {
	case public.NativeTicketAudienceAPI, public.NativeTicketAudienceConnector:
		ttl = NativeUserTicketTTL
	case public.NativeTicketAudienceLink:
		ttl = NativeLinkTicketTTL
	default:
		return time.Time{}, false
	}
	target := ts.Add(ttl)
	if ceiling.Before(target) {
		target = ceiling
	}
	if !target.After(ts) {
		return time.Time{}, false
	}
	return target, true
}

// NewNativeAuthorization validates inputs and constructs a PENDING PKCE-bound native login ceremony.
func NewNativeAuthorization(
	id uuid.UUID,
	deviceCodeSHA256 []byte,
	userCode string,
	clientName string,
	verifierChallengeSHA256 []byte,
	intervalSeconds int32,
	lifetime time.Duration,
	ipMasked, userAgentSummary string,
	now time.Time,
) (*NativeAuthorization, error) {
	if id == uuid.Nil() {
		return nil, FieldError("id", apperr.ViolationRequired, "authorization id is required")
	}
	if len(deviceCodeSHA256) != sha256.Size {
		return nil, FieldError("device_code", apperr.ViolationInvalidFormat, "device_code digest must be 32 bytes")
	}
	if len(verifierChallengeSHA256) != sha256.Size {
		return nil, FieldError("verifier_challenge", apperr.ViolationInvalidFormat, "verifier_challenge digest must be 32 bytes")
	}
	if _, err := NormalizeUserCode(userCode); err != nil {
		return nil, err
	}
	if intervalSeconds <= 0 {
		return nil, FieldError("interval_seconds", apperr.ViolationMinValue, "positive poll interval is required")
	}
	if lifetime <= 0 {
		return nil, FieldError("expires_in_seconds", apperr.ViolationMinValue, "positive lifetime is required")
	}
	ts := now.UTC()
	return &NativeAuthorization{
		Record: NativeAuthorizationRecord{
			ID:                      id,
			DeviceCodeSHA256:        deviceCodeSHA256,
			UserCode:                userCode,
			ClientName:              clientName,
			VerifierChallengeSHA256: verifierChallengeSHA256,
			Status:                  DeviceStatusPending,
			PollIntervalSeconds:     intervalSeconds,
			ExpiresAt:               ts.Add(lifetime),
			ClientIPMasked:          ipMasked,
			UserAgentSummary:        userAgentSummary,
			CreatedAt:               ts,
			UpdatedAt:               ts,
		},
	}, nil
}

// RehydrateNativeAuthorization reconstructs a NativeAuthorization aggregate from persistence.
func RehydrateNativeAuthorization(rec NativeAuthorizationRecord) *NativeAuthorization {
	return &NativeAuthorization{Record: rec}
}

// CanInspect verifies that the native login ceremony is still pending and unexpired at now.
func (a *NativeAuthorization) CanInspect(now time.Time) error {
	if a.Record.Status != DeviceStatusPending || !a.Record.ExpiresAt.After(now.UTC()) {
		return apperr.New(apperr.KindNotFound, public.CodeNativeLoginNotPending, "native login authorization is not pending or has expired")
	}
	return nil
}

// Approve transitions a pending, unexpired native login ceremony to APPROVED.
func (a *NativeAuthorization) Approve(approver public.UserID, tenant *public.TenantID, now time.Time) error {
	if approver.IsZero() {
		return FieldError("user_id", apperr.ViolationRequired, "approver user_id is required")
	}
	if err := a.CanInspect(now); err != nil {
		return err
	}
	ts := now.UTC()
	uid := approver.UUID()
	a.Record.Status = DeviceStatusApproved
	a.Record.ApprovedUserID = &uid
	a.Record.ApprovedTenantID = tenant
	a.Record.ApprovedAt = &ts
	a.Record.UpdatedAt = ts
	return nil
}

// Deny transitions a pending, unexpired native login ceremony to DENIED.
func (a *NativeAuthorization) Deny(now time.Time) error {
	if err := a.CanInspect(now); err != nil {
		return err
	}
	a.Record.Status = DeviceStatusDenied
	a.Record.UpdatedAt = now.UTC()
	return nil
}

// Poll evaluates polling cadence and state transitions for PollNativeLogin after PKCE verification succeeds.
func (a *NativeAuthorization) Poll(now time.Time) NativePollOutcome {
	ts := now.UTC()
	if a.Record.Status == DeviceStatusConsumed || a.Record.ConsumedAt != nil {
		return NativePollOutcome{Status: public.NativeLoginPollExpired, AlreadyUsed: true}
	}
	if !a.Record.ExpiresAt.After(ts) || a.Record.Status == DeviceStatusExpired {
		return NativePollOutcome{Status: public.NativeLoginPollExpired}
	}
	if a.Record.Status == DeviceStatusDenied {
		return NativePollOutcome{Status: public.NativeLoginPollDenied}
	}
	if a.Record.LastPolledAt != nil && ts.Sub(*a.Record.LastPolledAt) < time.Duration(a.Record.PollIntervalSeconds)*time.Second {
		a.Record.PollIntervalSeconds += DeviceSlowDownDeltaSeconds
		a.Record.LastPolledAt = &ts
		return NativePollOutcome{
			Status:        public.NativeLoginPollSlowDown,
			IntervalDelta: DeviceSlowDownDeltaSeconds,
			RecordPoll:    true,
		}
	}
	switch a.Record.Status {
	case DeviceStatusPending:
		a.Record.LastPolledAt = &ts
		return NativePollOutcome{
			Status:     public.NativeLoginPollPending,
			RecordPoll: true,
		}
	case DeviceStatusApproved:
		return NativePollOutcome{Status: public.NativeLoginPollApproved}
	default:
		return NativePollOutcome{Status: public.NativeLoginPollExpired}
	}
}

// IsActiveAt reports whether the parent native session is unrevoked, unexpired, and owned by an active user at now.
func (s NativeSessionRecord) IsActiveAt(now time.Time) bool {
	ts := now.UTC()
	return s.UserStatus == public.UserActive &&
		s.RevokedAt == nil &&
		ts.Before(s.ExpiresAt) &&
		ts.Before(s.AbsoluteExpiresAt)
}
