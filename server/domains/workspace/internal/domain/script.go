package domain

import (
	"maps"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	// DeriveEnvVar is the environment variable carrying the original invocation script
	// text when a custom script derived from a builtin executor is expanded on the server.
	DeriveEnvVar = "MEMOH_CMD"

	// MaxWorkspaceScripts caps the number of custom scripts stored per workspace.
	MaxWorkspaceScripts = 100

	// MaxScriptNameLength is the maximum character length of a custom script name.
	MaxScriptNameLength = 64

	// MaxScriptBodyBytes caps the UTF-8 byte length of a custom wrapper script.
	MaxScriptBodyBytes = 256 << 10

	// MaxScriptDescriptionLength caps the character length of a script description.
	MaxScriptDescriptionLength = 500
)

var validScriptNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// WorkspaceScript is a tenant-scoped custom script derived from one builtin executor.
type WorkspaceScript struct {
	TenantID     uuid.UUID
	WorkspaceID  public.WorkspaceID
	Name         string
	BaseExecutor string
	Script       string
	Description  string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// ValidateScriptName normalizes and validates a custom script identifier.
func ValidateScriptName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" || !validScriptNameRE.MatchString(name) {
		return "", apperr.FieldError(
			public.CodeInvalidInput,
			"invalid custom script name",
			"name",
			apperr.ViolationInvalidFormat,
			"name must be 1-64 characters starting with an ASCII letter or digit and containing only letters, digits, '.', '_' or '-'",
		)
	}
	return name, nil
}

// ValidateBaseExecutor normalizes and validates a builtin base executor name.
func ValidateBaseExecutor(raw string) (string, error) {
	base := strings.TrimSpace(raw)
	if base == "" || len(base) > MaxScriptNameLength || !utf8.ValidString(base) || strings.ContainsAny(base, ",\x00\r\n") {
		return "", apperr.FieldError(
			public.CodeInvalidInput,
			"invalid base executor",
			"base_executor",
			apperr.ViolationInvalidFormat,
			"base_executor must be a non-empty builtin executor name",
		)
	}
	return base, nil
}

// ValidateScriptBody validates a custom wrapper script body.
func ValidateScriptBody(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" || len(raw) > MaxScriptBodyBytes || !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return "", apperr.FieldError(
			public.CodeInvalidInput,
			"invalid custom script body",
			"script",
			apperr.ViolationInvalidFormat,
			"script must be non-empty UTF-8 without NUL bytes and at most 256 KiB",
		)
	}
	return raw, nil
}

// ValidateScriptDescription normalizes and validates an optional custom script description.
func ValidateScriptDescription(raw string) (string, error) {
	desc := strings.TrimSpace(raw)
	if !utf8.ValidString(desc) || strings.ContainsRune(desc, 0) || utf8.RuneCountInString(desc) > MaxScriptDescriptionLength {
		return "", apperr.FieldError(
			public.CodeInvalidInput,
			"invalid custom script description",
			"description",
			apperr.ViolationMaxLength,
			"description must be valid UTF-8 without NUL bytes and at most 500 characters",
		)
	}
	return desc, nil
}

// ApplyDerivedScript expands a custom script invocation into its underlying builtin
// executor, wrapper script body, and environment map with MEMOH_CMD set to userScript.
func ApplyDerivedScript(custom WorkspaceScript, userScript string, userEnv map[string]string) (string, string, map[string]string) {
	env := make(map[string]string, len(userEnv)+1)
	for k, v := range userEnv {
		if strings.EqualFold(k, DeriveEnvVar) {
			continue
		}
		env[k] = v
	}
	env[DeriveEnvVar] = userScript
	return custom.BaseExecutor, custom.Script, maps.Clone(env)
}
