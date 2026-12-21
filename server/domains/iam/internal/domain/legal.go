package domain

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	zeroWidthJoinerRune         = '\u200d'
	combiningGraphemeJoinerRune = '\u034f'
	hangulChoseongFillerRune    = '\u115f'
	hangulJungseongFillerRune   = '\u1160'
	braillePatternBlankRune     = '\u2800'
	hangulFillerRune            = '\u3164'
	halfwidthHangulFillerRune   = '\uffa0'
)

// SignupTicketInvalid constructs a generic permission-denied error for missing, malformed,
// expired, canceled, or already-consumed pre-signup confirmation tickets.
func SignupTicketInvalid() error {
	return apperr.New(apperr.KindPermissionDenied, public.CodeSignupTicketInvalid, "invalid or expired signup confirmation ticket")
}

// ValidateDisplayName trims and validates a required display name or tenant display name.
// It enforces valid UTF-8, rejects control, separator, BiDi, and invisible format characters
// (while preserving U+200D ZWJ for compound emoji when visible characters are present),
// requires at least one visible character, and bounds both rune count (120) and UTF-8 bytes (255).
func ValidateDisplayName(raw, field string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", FieldError(field, apperr.ViolationRequired, field+" is required")
	}
	if !isValidDisplayNameText(trimmed) {
		return "", FieldError(field, apperr.ViolationInvalidCharacters, field+" contains invalid or invisible characters")
	}
	if utf8.RuneCountInString(trimmed) > maxDisplayNameRunes {
		return "", FieldErrorWithParams(field, apperr.ViolationMaxLength, field+" exceeds maximum length", map[string]string{
			paramMax: strconv.Itoa(maxDisplayNameRunes),
		})
	}
	if len(trimmed) > maxDisplayNameLen {
		return "", FieldErrorWithParams(field, apperr.ViolationMaxLength, field+" exceeds maximum byte length", map[string]string{
			paramMaxBytes: strconv.Itoa(maxDisplayNameLen),
		})
	}
	return trimmed, nil
}

func isValidDisplayNameText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, isDisallowedDisplayNameRune) && hasVisibleDisplayNameRune(s)
}

// isDisallowedDisplayNameRune rejects Unicode control (Cc), line/paragraph separator (Zl/Zp),
// combining grapheme joiner (U+034F), and all format characters (Cf — including BiDi overrides/isolates,
// zero-width spaces, word joiners, BOM, and invisible tag characters) except U+200D (ZWJ), which is
// preserved so compound emoji sequences remain valid when paired with visible characters.
func isDisallowedDisplayNameRune(r rune) bool {
	if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) {
		return true
	}
	if r == combiningGraphemeJoinerRune {
		return true
	}
	return unicode.Is(unicode.Cf, r) && r != zeroWidthJoinerRune
}

// hasVisibleDisplayNameRune reports whether s contains at least one non-blank visible graphic rune
// (letter, number, punctuation, or symbol, excluding blank-rendering filler code points).
func hasVisibleDisplayNameRune(s string) bool {
	for _, r := range s {
		if isBlankFillerRune(r) {
			continue
		}
		if unicode.In(r, unicode.L, unicode.N, unicode.P, unicode.S) {
			return true
		}
	}
	return false
}

func isBlankFillerRune(r rune) bool {
	switch r {
	case hangulChoseongFillerRune, hangulJungseongFillerRune, braillePatternBlankRune, hangulFillerRune, halfwidthHangulFillerRune:
		return true
	default:
		return false
	}
}

// ValidateOptionalDisplayName trims and validates an optional display name or tenant display name.
func ValidateOptionalDisplayName(raw, field string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	return ValidateDisplayName(raw, field)
}

// ValidateAcceptedLegalDocuments verifies fail-closed that submitted agreements exactly cover every
// server-required legal document type and version with no duplicates or unknown types.
// On success it returns the authoritative server-configured documents (preserving server URLs).
func ValidateAcceptedLegalDocuments(
	required []public.LegalDocument,
	submitted []public.AcceptedLegalDocument,
) ([]public.LegalDocument, error) {
	if len(required) == 0 {
		return nil, nil
	}
	reqByType := indexRequiredLegalDocuments(required)
	v := apperr.NewValidator(public.CodeLegalAcceptanceRequired, "explicit acceptance of all required legal documents is required")
	seen := validateSubmittedLegalDocuments(v, reqByType, submitted)

	accepted := make([]public.LegalDocument, 0, len(required))
	for _, rawReq := range required {
		docType := strings.TrimSpace(rawReq.Type)
		if _, ok := seen[docType]; !ok {
			v.Add("accepted_agreements."+docType, apperr.ViolationRequired, "required legal document must be accepted")
			continue
		}
		accepted = append(accepted, reqByType[docType])
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	return accepted, nil
}

func indexRequiredLegalDocuments(required []public.LegalDocument) map[string]public.LegalDocument {
	reqByType := make(map[string]public.LegalDocument, len(required))
	for _, doc := range required {
		docType := strings.TrimSpace(doc.Type)
		reqByType[docType] = public.LegalDocument{
			Type:    docType,
			Version: strings.TrimSpace(doc.Version),
			URL:     strings.TrimSpace(doc.URL),
		}
	}
	return reqByType
}

func validateSubmittedLegalDocuments(
	v *apperr.Validator,
	reqByType map[string]public.LegalDocument,
	submitted []public.AcceptedLegalDocument,
) map[string]struct{} {
	seen := make(map[string]struct{}, len(submitted))
	for _, item := range submitted {
		docType := strings.TrimSpace(item.Type)
		version := strings.TrimSpace(item.Version)
		if docType == "" {
			v.Add("accepted_agreements", apperr.ViolationRequired, "document type is required")
			continue
		}
		if _, dup := seen[docType]; dup {
			v.Add("accepted_agreements."+docType, apperr.ViolationDuplicate, "duplicate legal document acceptance")
			continue
		}
		seen[docType] = struct{}{}
		req, ok := reqByType[docType]
		if !ok {
			v.Add("accepted_agreements."+docType, apperr.ViolationNotAllowed, "unrecognized legal document type")
			continue
		}
		if version == "" {
			v.Add("accepted_agreements."+docType, apperr.ViolationRequired, "document version is required")
			continue
		}
		if version != req.Version {
			v.Add("accepted_agreements."+docType, apperr.ViolationMismatch, "legal document version does not match current required version")
		}
	}
	return seen
}
