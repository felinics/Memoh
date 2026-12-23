package avatar

import (
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	// KindUsers is the object-key namespace segment for user avatars.
	KindUsers = "users"
	// KindTenants is the object-key namespace segment for tenant avatars.
	KindTenants = "tenants"

	webpExtension = ".webp"
)

// NewUserKey generates a versioned random WebP object key for userID.
func NewUserKey(userID public.UserID) (string, error) {
	if userID.IsZero() {
		return "", apperr.FieldError(public.CodeInvalidInput, "user_id is required", "user_id", apperr.ViolationRequired, "user_id is required")
	}
	return KindUsers + "/" + userID.String() + "/" + uuid.NewV7().String() + webpExtension, nil
}

// NewTenantKey generates a versioned random WebP object key for tenantID.
func NewTenantKey(tenantID public.TenantID) (string, error) {
	if tenantID.IsZero() {
		return "", apperr.FieldError(public.CodeInvalidInput, "tenant_id is required", "tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	return KindTenants + "/" + tenantID.String() + "/" + uuid.NewV7().String() + webpExtension, nil
}

// ValidatePath validates raw HTTP route segments and returns the canonical S3 object key.
// Rejects path traversal, unexpected kinds, non-canonical IDs, and non-UUIDv7 filenames.
func ValidatePath(kind, id, file string) (string, error) {
	if hasUnsafePathChars(kind) || hasUnsafePathChars(id) || hasUnsafePathChars(file) {
		return "", invalidAvatarPathError()
	}
	if err := validateKindAndID(kind, id); err != nil {
		return "", err
	}
	if err := validateAvatarFilename(file); err != nil {
		return "", err
	}
	return kind + "/" + id + "/" + file, nil
}

func validateKindAndID(kind, id string) error {
	switch kind {
	case KindUsers:
		parsed, err := public.ParseUserID(id)
		if err != nil || parsed.IsZero() || parsed.String() != id {
			return invalidAvatarPathError()
		}
	case KindTenants:
		parsed, err := public.ParseTenantID(id)
		if err != nil || parsed.IsZero() || parsed.String() != id {
			return invalidAvatarPathError()
		}
	default:
		return invalidAvatarPathError()
	}
	return nil
}

func validateAvatarFilename(file string) error {
	stem, ok := strings.CutSuffix(file, webpExtension)
	if !ok {
		return invalidAvatarPathError()
	}
	ver, err := uuid.Parse(stem)
	if err != nil || ver == uuid.Nil() || !isUUIDv7(ver) || ver.String()+webpExtension != file {
		return invalidAvatarPathError()
	}
	return nil
}

func isUUIDv7(u uuid.UUID) bool {
	return u[6]>>4 == 7 && u[8]>>6 == 2
}

// ValidateKey enforces that key strictly matches the canonical versioned avatar key grammar.
func ValidateKey(key string) error {
	if key == "" || strings.Contains(key, "..") || strings.ContainsRune(key, '\\') {
		return invalidAvatarPathError()
	}
	parts := strings.Split(key, "/")
	if len(parts) != 3 {
		return invalidAvatarPathError()
	}
	validated, err := ValidatePath(parts[0], parts[1], parts[2])
	if err != nil || validated != key {
		return invalidAvatarPathError()
	}
	return nil
}

func hasUnsafePathChars(seg string) bool {
	return seg == "" ||
		strings.Contains(seg, "..") ||
		strings.ContainsAny(seg, "/\\\x00 \t\r\n")
}

func invalidAvatarPathError() error {
	return apperr.FieldError(public.CodeInvalidInput, "invalid avatar key", "key", apperr.ViolationInvalidFormat, "invalid avatar key")
}
