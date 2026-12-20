package domain

import (
	"strings"
	"time"
	"unicode"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// Supported RFC 8628 device authorization constants and status values.
const (
	UserCodeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"
	UserCodeLen      = 8
	UserCodeGroupLen = 4

	userCodeHyphenatedLen     = UserCodeLen + 1
	DeviceClientLabelPrefix   = "CLI ("
	DeviceClientLabelSuffix   = ")"
	maxDeviceClientLabelBytes = 128

	DeviceStatusPending  = "PENDING"
	DeviceStatusApproved = "APPROVED"
	DeviceStatusDenied   = "DENIED"
	DeviceStatusConsumed = "CONSUMED"
	DeviceStatusExpired  = "EXPIRED"

	DeviceSlowDownDeltaSeconds = int32(5)
)

// Supported PollAction outcomes for RFC 8628 device token polling.
const (
	PollActionPending PollAction = iota + 1
	PollActionSlowDown
	PollActionApproved
)

// PollAction describes the RFC 8628 state transition produced by DeviceAuthorization.Poll.
type PollAction uint8

// PollOutcome captures the RFC 8628 polling result and any interval penalty or error.
type PollOutcome struct {
	Action        PollAction
	IntervalDelta int32
	Err           error
}

// DeviceAuthorization is the aggregate governing RFC 8628 CLI device authorization grants.
type DeviceAuthorization struct {
	Record DeviceAuthorizationRecord
}

// NewDeviceAuthorization validates client metadata/scopes and creates a PENDING device grant.
func NewDeviceAuthorization(
	id uuid.UUID,
	codeHash []byte,
	userCode string,
	clientName string,
	scopes []string,
	scopedTenantID *public.TenantID,
	intervalSeconds int32,
	lifetime time.Duration,
	now time.Time,
) (*DeviceAuthorization, error) {
	if id == uuid.Nil() || len(codeHash) == 0 {
		return nil, FieldError("device_code", apperr.ViolationRequired, "device authorization id and hash are required")
	}
	name := strings.TrimSpace(clientName)
	if name == "" {
		return nil, FieldError("client_name", apperr.ViolationRequired, "client_name is required")
	}
	if len(DeviceClientLabelPrefix+name+DeviceClientLabelSuffix) > maxDeviceClientLabelBytes || strings.ContainsFunc(name, unicode.IsControl) {
		return nil, FieldError("client_name", apperr.ViolationInvalidFormat, "invalid client_name")
	}
	if scopedTenantID != nil && scopedTenantID.IsZero() {
		return nil, FieldError("scoped_tenant_id", apperr.ViolationInvalidFormat, "valid scoped_tenant_id is required")
	}
	if intervalSeconds <= 0 {
		return nil, FieldError("interval", apperr.ViolationMinValue, "positive poll interval is required")
	}
	if lifetime <= 0 {
		return nil, FieldError("expires_in", apperr.ViolationMinValue, "positive lifetime is required")
	}
	for _, s := range scopes {
		if strings.HasPrefix(s, authctx.StaffPermissionPrefix) {
			return nil, FieldError("scopes", apperr.ViolationNotAllowed, "staff scopes cannot be used for a device authorization")
		}
	}
	return &DeviceAuthorization{
		Record: DeviceAuthorizationRecord{
			ID:               id,
			DeviceCodeSHA256: codeHash,
			UserCode:         userCode,
			ClientName:       name,
			Scopes:           scopes,
			ScopedTenantID:   scopedTenantID,
			Interval:         intervalSeconds,
			Status:           DeviceStatusPending,
			ExpiresAt:        now.UTC().Add(lifetime),
		},
	}, nil
}

// RehydrateDeviceAuthorization reconstructs a DeviceAuthorization aggregate from persistence.
func RehydrateDeviceAuthorization(record DeviceAuthorizationRecord) *DeviceAuthorization {
	return &DeviceAuthorization{Record: record}
}

// NormalizeUserCode canonicalizes an 8-character RFC 8628 user code (accepting optional XXXX-XXXX hyphen).
func NormalizeUserCode(raw string) (string, error) {
	code := strings.ToUpper(strings.TrimSpace(raw))
	if code == "" {
		return "", FieldError("user_code", apperr.ViolationRequired, "user_code is required")
	}
	if len(code) == userCodeHyphenatedLen && code[UserCodeGroupLen] == '-' {
		code = code[:UserCodeGroupLen] + code[UserCodeGroupLen+1:]
	}
	if len(code) != UserCodeLen || strings.ContainsFunc(code, func(r rune) bool { return !strings.ContainsRune(UserCodeAlphabet, r) }) {
		return "", FieldError("user_code", apperr.ViolationInvalidFormat, "invalid user_code")
	}
	return code, nil
}

// ValidateDeviceScopes filters and checks device authorization scopes against allowed role permissions.
func ValidateDeviceScopes(scopes []string, allowed []authctx.Permission) ([]string, error) {
	for _, scope := range scopes {
		if strings.HasPrefix(scope, authctx.StaffPermissionPrefix) {
			return nil, FieldError("scopes", apperr.ViolationNotAllowed, "staff scopes cannot be used for a device authorization")
		}
	}
	return ValidateScopes(scopes, append(allowed, authctx.SelfRead))
}

// CanInspect verifies the grant is still pending and unexpired at now.
func (d *DeviceAuthorization) CanInspect(now time.Time) error {
	if d.Record.Status != DeviceStatusPending || !d.Record.ExpiresAt.After(now.UTC()) {
		return DeviceExpired("user_code")
	}
	return nil
}

// Approve transitions a pending unexpired grant to APPROVED for the approving user and optional scoped tenant.
func (d *DeviceAuthorization) Approve(approver public.UserID, scopedTenant *public.TenantID, now time.Time) error {
	if approver.IsZero() {
		return FieldError("user_id", apperr.ViolationRequired, "approver user_id is required")
	}
	if err := d.CanInspect(now); err != nil {
		return err
	}
	uid := approver.UUID()
	approvedAt := now.UTC()
	d.Record.Status = DeviceStatusApproved
	d.Record.ApprovedBy = &uid
	d.Record.ApprovedAt = &approvedAt
	d.Record.ScopedTenantID = scopedTenant
	return nil
}

// Deny transitions a pending unexpired grant to DENIED.
func (d *DeviceAuthorization) Deny(now time.Time) error {
	if err := d.CanInspect(now); err != nil {
		return err
	}
	d.Record.Status = DeviceStatusDenied
	return nil
}

// Poll evaluates RFC 8628 polling cadence and grant state, enforcing slow-down (+5s) when polled too fast.
func (d *DeviceAuthorization) Poll(now time.Time) PollOutcome {
	ts := now.UTC()
	if !d.Record.ExpiresAt.After(ts) || d.Record.Status == DeviceStatusExpired {
		return PollOutcome{Err: DeviceExpired("device_code")}
	}
	switch d.Record.Status {
	case DeviceStatusDenied:
		return PollOutcome{Err: apperr.New(apperr.KindPermissionDenied, public.CodeDeviceAccessDenied, "device authorization was denied")}
	case DeviceStatusConsumed:
		return PollOutcome{Err: apperr.New(apperr.KindPrecondition, public.CodeDeviceAlreadyConsumed, "device authorization was already consumed")}
	}
	if d.Record.LastPolledAt != nil && ts.Sub(*d.Record.LastPolledAt) < time.Duration(d.Record.Interval)*time.Second {
		d.Record.Interval += DeviceSlowDownDeltaSeconds
		d.Record.LastPolledAt = &ts
		return PollOutcome{
			Action:        PollActionSlowDown,
			IntervalDelta: DeviceSlowDownDeltaSeconds,
			Err: apperr.New(
				apperr.KindRateLimited,
				public.CodeDeviceSlowDown,
				"polling too quickly; increase your polling interval by five seconds",
			).WithRetryAfter(time.Duration(DeviceSlowDownDeltaSeconds) * time.Second),
		}
	}
	switch d.Record.Status {
	case DeviceStatusPending:
		d.Record.LastPolledAt = &ts
		return PollOutcome{
			Action: PollActionPending,
			Err:    apperr.FieldError(public.CodeDeviceAuthorizationPending, "device authorization is pending", "device_code", apperr.ViolationNotAllowed, "device authorization is pending"),
		}
	case DeviceStatusApproved:
		return PollOutcome{Action: PollActionApproved}
	default:
		return PollOutcome{Err: apperr.New(apperr.KindInternal, public.CodeStoreFailed, "invalid device authorization status")}
	}
}

// Consume transitions an APPROVED grant to CONSUMED once its PAT is issued.
func (d *DeviceAuthorization) Consume(now time.Time) error {
	ts := now.UTC()
	if d.Record.Status != DeviceStatusApproved || d.Record.ApprovedBy == nil || !d.Record.ExpiresAt.After(ts) {
		return DeviceExpired("device_code")
	}
	d.Record.Status = DeviceStatusConsumed
	return nil
}
