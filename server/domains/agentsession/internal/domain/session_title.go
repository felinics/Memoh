package domain

import (
	"strings"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// MaxConversationTitleRunes applies to both root titles and subagent names.
const MaxConversationTitleRunes = 200

// NormalizeSubagentName applies the same display name rules to creation and rename.
func NormalizeSubagentName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || strings.ContainsAny(name, "\r\n\x00") {
		return "", apperr.FieldError(public.CodeInvalidInput, "invalid chat request", "name",
			apperr.ViolationRequired, "subagent name must be nonblank single-line UTF-8")
	}
	if utf8.RuneCountInString(name) > MaxConversationTitleRunes {
		return "", apperr.FieldError(public.CodeInvalidInput, "invalid chat request", "name",
			apperr.ViolationMaxLength, "subagent name exceeds 200 characters")
	}
	return name, nil
}
