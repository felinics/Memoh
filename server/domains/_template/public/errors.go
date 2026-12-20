package public

import "github.com/felinics/memoh/v2/server/kernel/apperr"

// Stable machine-readable error codes owned by the template domain.
const (
	// CodeInvalidInput indicates request validation failure in the template domain.
	CodeInvalidInput = "template.invalid_input"
	// CodeNotFound indicates the requested template item does not exist.
	CodeNotFound = "template.not_found"
	// CodeConflict indicates a state or uniqueness conflict on a template item.
	CodeConflict = "template.conflict"
	// CodeQuotaExceeded indicates the tenant has reached its template item quota.
	CodeQuotaExceeded = "template.quota_exceeded"
	// CodeFeatureBlocked indicates the template feature flag is disabled for this caller.
	CodeFeatureBlocked = "template.feature_disabled"
	// CodeStoreFailed indicates an unexpected persistence failure in the template store.
	CodeStoreFailed = "template.store_failed"
)

// ErrNotFound constructs a safe domain NotFound error.
func ErrNotFound() *apperr.Error {
	return apperr.New(apperr.KindNotFound, CodeNotFound, "template item not found")
}
