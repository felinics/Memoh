package domain

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// SignupTicketInvalid constructs a generic permission-denied error for missing, malformed,
// expired, canceled, or already-consumed pre-signup confirmation tickets.
func SignupTicketInvalid() error {
	return apperr.New(apperr.KindPermissionDenied, public.CodeSignupTicketInvalid, "invalid or expired signup confirmation ticket")
}

// ValidateDisplayName trims and validates a required display name or tenant display name.
func ValidateDisplayName(raw, field string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", FieldError(field, apperr.ViolationRequired, field+" is required")
	}
	if !utf8.ValidString(trimmed) || len(trimmed) > maxDisplayNameLen || strings.ContainsFunc(trimmed, unicode.IsControl) {
		return "", FieldError(field, apperr.ViolationInvalidFormat, "valid "+field+" is required")
	}
	return trimmed, nil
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
