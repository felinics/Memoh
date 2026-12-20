package domain

import (
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

// Credential validation bounds and token prefix markers.
const (
	maxCredentialNameBytes = 128
	wildcardScope          = "*"
	tenantKeyTokenPrefix   = "mc_tk_"
	patTokenPrefix         = "mc_pat_"
)

// TenantAPIKey is the aggregate guarding tenant API key issuance, rotation grace, and revocation.
type TenantAPIKey struct {
	Record public.TenantAPIKey
}

// PersonalAccessToken is the aggregate guarding user-owned PAT issuance, rotation grace, and revocation.
type PersonalAccessToken struct {
	Record public.PersonalAccessToken
}

// ValidateCredentialMetadata validates credential name and optional future expiration.
func ValidateCredentialMetadata(in public.CreateCredentialInput, now time.Time) (string, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return "", FieldError("name", apperr.ViolationRequired, "credential name is required")
	}
	if len(name) > maxCredentialNameBytes {
		return "", FieldErrorWithParams("name", apperr.ViolationMaxLength, "credential name must be 1 to 128 bytes", map[string]string{
			paramMax: strconv.Itoa(maxCredentialNameBytes),
		})
	}
	if in.ExpiresAt != nil && !in.ExpiresAt.After(now.UTC()) {
		return "", FieldError("expires_at", apperr.ViolationMustBeAfter, "expires_at must be in the future")
	}
	return name, nil
}

// ValidateAllowedEnvironment enforces that a credential environment matches the deployment's active environment.
func ValidateAllowedEnvironment(env, allowedEnv string) error {
	if allowedEnv != "" && env != allowedEnv {
		return FieldError("environment", apperr.ViolationNotAllowed, "credential environment is not enabled for this deployment")
	}
	return nil
}

// MachineCredentialEnvironment extracts the verified environment segment from a structured machine token.
func MachineCredentialEnvironment(token string) string {
	prefix, ok := crypto.VerifyStructuredTokenCRC32(token)
	if !ok {
		return ""
	}
	if env, cut := strings.CutPrefix(prefix, tenantKeyTokenPrefix); cut && public.ValidEnvironment(env) {
		return env
	}
	if env, cut := strings.CutPrefix(prefix, patTokenPrefix); cut && public.ValidEnvironment(env) {
		return env
	}
	return ""
}

// ValidateScopes verifies explicit non-wildcard scopes are a subset of allowed permissions.
func ValidateScopes(scopes []string, allowed []authctx.Permission) ([]string, error) {
	if len(scopes) == 0 {
		return nil, FieldError("scopes", apperr.ViolationMinItems, "explicit credential scopes are required")
	}
	if len(scopes) > len(allowed) {
		return nil, FieldErrorWithParams("scopes", apperr.ViolationMaxItems, "explicit credential scopes exceed allowed permissions", map[string]string{
			paramMax: strconv.Itoa(len(allowed)),
		})
	}
	out := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		if strings.Contains(scope, wildcardScope) || !slices.Contains(allowed, authctx.Permission(scope)) {
			return nil, FieldError("scopes", apperr.ViolationNotAllowed, "credential scope is not grantable")
		}
		if !slices.Contains(out, scope) {
			out = append(out, scope)
		}
	}
	return out, nil
}

// ComputeRotationGrace calculates a bounded overlap window for credential rotation.
func ComputeRotationGrace(requested *time.Duration, defaultGrace, maxGrace time.Duration, now time.Time) (time.Time, error) {
	grace := defaultGrace
	if requested != nil {
		grace = *requested
	}
	if grace < 0 || grace > maxGrace {
		return time.Time{}, FieldErrorWithParams("grace_seconds", apperr.ViolationOutOfRange, "rotation grace must be between 0 and max_rotation_grace", map[string]string{
			paramMin: "0",
			paramMax: strconv.Itoa(int(maxGrace / time.Second)),
		})
	}
	return now.UTC().Add(grace), nil
}

// ComputePATExpiry resolves and bounds a Personal Access Token expiration timestamp.
func ComputePATExpiry(requested *time.Time, defaultTTL, maxTTL time.Duration, now time.Time) (time.Time, error) {
	if defaultTTL <= 0 || maxTTL < defaultTTL {
		return time.Time{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "PAT expiry policy is not configured")
	}
	ts := now.UTC()
	if requested == nil {
		return ts.Add(defaultTTL), nil
	}
	if requested.After(ts.Add(maxTTL)) {
		return time.Time{}, FieldErrorWithParams("expires_at", apperr.ViolationOutOfRange, "expires_at exceeds the maximum PAT lifetime", map[string]string{
			"max_seconds": strconv.Itoa(int(maxTTL / time.Second)),
		})
	}
	return requested.UTC(), nil
}

// NewTenantAPIKey validates metadata/scopes and constructs a TenantAPIKey aggregate stamped with the active environment.
func NewTenantAPIKey(
	id uuid.UUID,
	tenantID public.TenantID,
	createdBy public.UserID,
	prefix string,
	environment string,
	in public.CreateTenantAPIKeyInput,
	grantable []authctx.Permission,
	now time.Time,
) (*TenantAPIKey, error) {
	env := strings.TrimSpace(environment)
	v := apperr.NewValidator(public.CodeInvalidInput, "key id, tenant_id, creator, and environment are required")
	if id == uuid.Nil() {
		v.Add("key_id", apperr.ViolationRequired, "key_id is required")
	}
	if tenantID.IsZero() {
		v.Add("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if createdBy.IsZero() {
		v.Add("created_by_user_id", apperr.ViolationRequired, "created_by_user_id is required")
	}
	if !public.ValidEnvironment(env) {
		v.Add("environment", apperr.ViolationInvalidFormat, "invalid credential environment")
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	name, err := ValidateCredentialMetadata(in.CreateCredentialInput, now)
	if err != nil {
		return nil, err
	}
	scopes, err := ValidateScopes(in.Scopes, grantable)
	if err != nil {
		return nil, err
	}
	return &TenantAPIKey{
		Record: public.TenantAPIKey{
			ID:              id,
			TenantID:        tenantID,
			Name:            name,
			KeyPrefix:       prefix,
			Scopes:          scopes,
			Environment:     env,
			CreatedByUserID: createdBy,
			ExpiresAt:       in.ExpiresAt,
			CreatedAt:       now.UTC(),
		},
	}, nil
}

// RehydrateTenantAPIKey reconstructs a TenantAPIKey aggregate from persistence.
func RehydrateTenantAPIKey(record public.TenantAPIKey) *TenantAPIKey {
	return &TenantAPIKey{Record: record}
}

// CanRotate checks that the key is active, unrevoked, not already superseded, and still valid at now.
func (k *TenantAPIKey) CanRotate(now time.Time) error {
	ts := now.UTC()
	if k.Record.RevokedAt != nil || k.Record.GraceEndsAt != nil || (k.Record.ExpiresAt != nil && !k.Record.ExpiresAt.After(ts)) {
		return apperr.New(apperr.KindPrecondition, public.CodeKeyNotRotatable, "credential cannot be rotated")
	}
	return nil
}

// Rotate sets the predecessor grace deadline and produces the successor TenantAPIKey.
func (k *TenantAPIKey) Rotate(newID uuid.UUID, newPrefix string, graceEnd, now time.Time) (*TenantAPIKey, error) {
	if err := k.CanRotate(now); err != nil {
		return nil, err
	}
	k.Record.GraceEndsAt = &graceEnd
	rotatedFrom := k.Record.ID
	return &TenantAPIKey{
		Record: public.TenantAPIKey{
			ID:              newID,
			TenantID:        k.Record.TenantID,
			Name:            k.Record.Name,
			KeyPrefix:       newPrefix,
			Scopes:          slices.Clone(k.Record.Scopes),
			Environment:     k.Record.Environment,
			CreatedByUserID: k.Record.CreatedByUserID,
			ExpiresAt:       k.Record.ExpiresAt,
			RotatedFromID:   &rotatedFrom,
			CreatedAt:       now.UTC(),
		},
	}, nil
}

// NewPersonalAccessToken validates metadata, expiry, and scopes and constructs a PAT aggregate stamped with the active environment.
func NewPersonalAccessToken(
	id uuid.UUID,
	userID public.UserID,
	prefix string,
	environment string,
	in public.CreatePersonalAccessTokenInput,
	grantable []authctx.Permission,
	defaultTTL, maxTTL time.Duration,
	now time.Time,
) (*PersonalAccessToken, error) {
	env := strings.TrimSpace(environment)
	v := apperr.NewValidator(public.CodeInvalidInput, "pat id, user_id, and environment are required")
	if id == uuid.Nil() {
		v.Add("token_id", apperr.ViolationRequired, "token_id is required")
	}
	if userID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if !public.ValidEnvironment(env) {
		v.Add("environment", apperr.ViolationInvalidFormat, "invalid credential environment")
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	name, err := ValidateCredentialMetadata(in.CreateCredentialInput, now)
	if err != nil {
		return nil, err
	}
	expiry, err := ComputePATExpiry(in.ExpiresAt, defaultTTL, maxTTL, now)
	if err != nil {
		return nil, err
	}
	scopes, err := ValidateScopes(in.Scopes, grantable)
	if err != nil {
		return nil, err
	}
	return &PersonalAccessToken{
		Record: public.PersonalAccessToken{
			ID:             id,
			UserID:         userID,
			Name:           name,
			TokenPrefix:    prefix,
			Scopes:         scopes,
			ScopedTenantID: in.ScopedTenantID,
			Environment:    env,
			ExpiresAt:      expiry,
			CreatedAt:      now.UTC(),
		},
	}, nil
}

// RehydratePersonalAccessToken reconstructs a PersonalAccessToken aggregate from persistence.
func RehydratePersonalAccessToken(record public.PersonalAccessToken) *PersonalAccessToken {
	return &PersonalAccessToken{Record: record}
}

// CanRotate checks whether the PAT is active, unrevoked, and not already rotated.
func (p *PersonalAccessToken) CanRotate(now time.Time) error {
	ts := now.UTC()
	if p.Record.RevokedAt != nil || p.Record.GraceEndsAt != nil || !p.Record.ExpiresAt.After(ts) {
		return apperr.New(apperr.KindPrecondition, public.CodeKeyNotRotatable, "credential cannot be rotated")
	}
	return nil
}

// Rotate sets the predecessor grace deadline and constructs the successor PersonalAccessToken.
func (p *PersonalAccessToken) Rotate(newID uuid.UUID, newPrefix string, graceEnd, now time.Time) (*PersonalAccessToken, error) {
	if err := p.CanRotate(now); err != nil {
		return nil, err
	}
	p.Record.GraceEndsAt = &graceEnd
	rotatedFrom := p.Record.ID
	return &PersonalAccessToken{
		Record: public.PersonalAccessToken{
			ID:             newID,
			UserID:         p.Record.UserID,
			Name:           p.Record.Name,
			TokenPrefix:    newPrefix,
			Scopes:         slices.Clone(p.Record.Scopes),
			ScopedTenantID: p.Record.ScopedTenantID,
			Environment:    p.Record.Environment,
			ExpiresAt:      p.Record.ExpiresAt,
			RotatedFromID:  &rotatedFrom,
			CreatedAt:      now.UTC(),
		},
	}, nil
}
