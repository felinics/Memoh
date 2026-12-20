package domain

import (
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const maxActionPathBytes = 2048

// NormalizeOptionalUUID returns nil when id is nil or uuid.Nil(), and otherwise returns a defensive copy.
func NormalizeOptionalUUID(id *uuid.UUID) *uuid.UUID {
	if id == nil || *id == uuid.Nil() {
		return nil
	}
	cp := *id
	return &cp
}

// SanitizeRelativeActionPath ensures optional action_path values are valid UTF-8, bounded,
// control-character-free relative in-app paths starting with '/'.
func SanitizeRelativeActionPath(rawPath string) (string, error) {
	if !utf8.ValidString(rawPath) || strings.IndexFunc(rawPath, unicode.IsControl) >= 0 {
		return "", apperr.FieldError(
			public.CodeInvalidInput,
			"action_path must be a relative in-app path starting with '/'",
			"action_path",
			apperr.ViolationInvalidCharacters,
			"must be valid UTF-8 without control characters",
		)
	}
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > maxActionPathBytes {
		return "", apperr.FieldErrorWithParams(
			public.CodeInvalidInput,
			"action_path exceeds maximum length",
			"action_path",
			apperr.ViolationMaxLength,
			"must not exceed maximum byte length",
			map[string]string{"max": strconv.Itoa(maxActionPathBytes)},
		)
	}
	if !strings.HasPrefix(trimmed, "/") ||
		strings.HasPrefix(trimmed, "//") ||
		strings.ContainsRune(trimmed, '\\') {
		return "", apperr.FieldError(
			public.CodeInvalidInput,
			"action_path must be a relative in-app path starting with '/'",
			"action_path",
			apperr.ViolationInvalidFormat,
			"must be a relative in-app path starting with '/'",
		)
	}
	return trimmed, nil
}

// NewInboxItem validates category, explicit severity, text, and relative action path invariants
// and constructs a personal InboxItem.
func NewInboxItem(in public.CreateInboxItemInput, canonicalLocale string, now time.Time) (public.InboxItem, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "invalid inbox item input")
	if in.RecipientUserID == uuid.Nil() {
		v.Add("recipient_user_id", apperr.ViolationRequired, "recipient_user_id is required")
	}
	cat := validateInboxCategory(v, in.Category)
	sev := validateInboxSeverity(v, in.Severity)
	title := strings.TrimSpace(in.Title)
	if title == "" {
		v.Add("title", apperr.ViolationRequired, "title is required")
	}
	body := strings.TrimSpace(in.Body)
	if body == "" {
		v.Add("body", apperr.ViolationRequired, "body is required")
	}
	actionPath, err := SanitizeRelativeActionPath(in.ActionPath)
	if err != nil {
		if !appendFieldViolations(v, err) {
			return public.InboxItem{}, err
		}
	}
	if valErr := v.Err(); valErr != nil {
		return public.InboxItem{}, valErr
	}
	return public.InboxItem{
		ID:              public.NewInboxItemID(),
		RecipientUserID: in.RecipientUserID,
		ScopeTenantID:   NormalizeOptionalUUID(in.ScopeTenantID),
		Category:        cat,
		Severity:        sev,
		Locale:          canonicalLocale,
		Title:           title,
		Body:            body,
		ActionPath:      actionPath,
		CreatedAt:       now.UTC(),
	}, nil
}

// NormalizeReadStateFilter validates and normalizes a personal inbox read-state filter,
// defaulting an empty value to ReadStateAll.
func NormalizeReadStateFilter(raw public.ReadStateFilter) (public.ReadStateFilter, error) {
	norm := public.ReadStateFilter(strings.ToUpper(strings.TrimSpace(string(raw))))
	if norm == "" {
		return public.ReadStateAll, nil
	}
	if !norm.Valid() {
		return "", apperr.FieldError(
			public.CodeInvalidInput,
			"invalid read_state filter",
			"read_state",
			apperr.ViolationInvalidEnum,
			"must be a valid read_state filter",
		)
	}
	return norm, nil
}

// NormalizeSeverityFilter trims, uppercases, deduplicates, and validates severity filter values.
func NormalizeSeverityFilter(raw []public.Severity) ([]string, error) {
	return normalizeFilterList(raw, func(idx int, s public.Severity) (string, error) {
		norm := public.Severity(strings.ToUpper(strings.TrimSpace(string(s))))
		if !norm.Valid() {
			return "", apperr.FieldError(
				public.CodeInvalidInput,
				"invalid severity filter",
				"severities["+strconv.Itoa(idx)+"]",
				apperr.ViolationInvalidEnum,
				"must be a valid severity",
			)
		}
		return string(norm), nil
	})
}

// NormalizeCategoryFilter trims, uppercases, deduplicates, and validates category filter values.
func NormalizeCategoryFilter(raw []public.Category) ([]string, error) {
	return normalizeFilterList(raw, func(idx int, c public.Category) (string, error) {
		norm := public.Category(strings.ToUpper(strings.TrimSpace(string(c))))
		if !norm.Valid() {
			return "", apperr.FieldError(
				public.CodeInvalidInput,
				"invalid category filter",
				"categories["+strconv.Itoa(idx)+"]",
				apperr.ViolationInvalidEnum,
				"must be a valid category",
			)
		}
		return string(norm), nil
	})
}

func validateInboxCategory(v *apperr.Validator, raw public.Category) public.Category {
	cat := public.Category(strings.ToUpper(strings.TrimSpace(string(raw))))
	if cat == "" {
		v.Add("category", apperr.ViolationRequired, "category is required")
		return ""
	}
	if !cat.Valid() {
		v.Add("category", apperr.ViolationInvalidEnum, "invalid inbox category")
	}
	return cat
}

func validateInboxSeverity(v *apperr.Validator, raw public.Severity) public.Severity {
	sev := public.Severity(strings.ToUpper(strings.TrimSpace(string(raw))))
	if sev == "" {
		v.Add("severity", apperr.ViolationRequired, "severity is required")
		return ""
	}
	if !sev.Valid() {
		v.Add("severity", apperr.ViolationInvalidEnum, "invalid inbox severity")
	}
	return sev
}

func appendFieldViolations(v *apperr.Validator, err error) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok || len(ae.Violations) == 0 {
		return false
	}
	for _, fv := range ae.Violations {
		v.AddViolation(fv)
	}
	return true
}

func normalizeFilterList[T any](items []T, fn func(int, T) (string, error)) ([]string, error) {
	if len(items) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for i, item := range items {
		norm, err := fn(i, item)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out, nil
}
