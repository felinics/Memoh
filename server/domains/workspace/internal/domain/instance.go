package domain

import (
	"strings"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// NormalizeDaemonInstanceID trims and validates the instance ID a daemon
// sends in its handshake.
func NormalizeDaemonInstanceID(raw string) (string, error) {
	instanceID := strings.TrimSpace(raw)
	if instanceID == "" || len(instanceID) > 256 {
		return "", apperr.FieldError(public.CodeInvalidInput, "instance_id is required and must not exceed 256 bytes", "instance_id", apperr.ViolationInvalidFormat, "instance_id must contain 1 to 256 bytes")
	}
	return instanceID, nil
}
