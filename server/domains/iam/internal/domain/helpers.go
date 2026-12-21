// Package domain contains pure IAM aggregate roots, value objects, and domain invariants
// with zero SQL, HTTP, or Protobuf dependencies.
package domain

import (
	"crypto/rand"
	"encoding/base32"
	"net/mail"
	"net/netip"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/weburl"
)

// DefaultPersonalTenantName is the fallback display name for an initial personal team.
const DefaultPersonalTenantName = "Personal Team"

const (
	maxEmailLen               = 254
	minSlugLen                = 2
	maxSlugLen                = 63
	generatedSlugMaxBaseLen   = 40
	generatedSlugFallbackBase = "tenant"
	generatedSlugSuffixLen    = 6
	slugSuffixEntropyBytes    = 4
	slugSuffixAlphabet        = "0123456789abcdefghjkmnpqrstvwxyz"
	ipv6MaskPrefixBits        = 48
	ipv4MaskPrefixBits        = 24
	maxUserAgentSummaryLen    = 120
	maskedLiteral             = "***"
	rateLimitUnknownIP        = "unknown"
	paramMin                  = "min"
	paramMax                  = "max"
	paramMaxBytes             = "max_bytes"
	rightSingleQuotationMark  = '\u2019'
	modifierLetterApostrophe  = '\u02bc'
	personalTenantNameSuffix  = "'s Team"
	maxDisplayNameRunes       = 120
)

var slugSuffixEncoding = base32.NewEncoding(slugSuffixAlphabet).WithPadding(base32.NoPadding)

// NormalizeEmail trims and lowercases an email address and checks basic RFC syntax.
func NormalizeEmail(rawEmail string) (string, error) {
	return NormalizeEmailField(rawEmail, "email")
}

// NormalizeEmailField trims, lowercases, and validates basic email syntax for the specified field name.
func NormalizeEmailField(rawEmail, field string) (string, error) {
	cleaned := strings.ToLower(strings.TrimSpace(rawEmail))
	if cleaned == "" {
		return "", FieldError(field, apperr.ViolationRequired, "email address is required")
	}
	at := strings.IndexByte(cleaned, '@')
	if at <= 0 || at == len(cleaned)-1 || strings.ContainsAny(cleaned, " \t\r\n") {
		return "", FieldError(field, apperr.ViolationInvalidFormat, "valid email address is required")
	}
	return cleaned, nil
}

// NormalizeIdentityEmail enforces strict RFC 5322 address matching and length limits for customer identities.
func NormalizeIdentityEmail(raw string) (string, error) {
	return NormalizeIdentityEmailField(raw, "email")
}

// NormalizeIdentityEmailField enforces strict RFC 5322 address matching and length limits for a named email field.
func NormalizeIdentityEmailField(raw, field string) (string, error) {
	email, err := NormalizeEmailField(raw, field)
	if err != nil {
		return "", err
	}
	if len(email) > maxEmailLen {
		return "", FieldErrorWithParams(field, apperr.ViolationMaxLength, "email address exceeds maximum length", map[string]string{
			paramMax: strconv.Itoa(maxEmailLen),
		})
	}
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email {
		return "", FieldError(field, apperr.ViolationInvalidFormat, "valid email address is required")
	}
	return email, nil
}

// NormalizeSlug validates and canonicalizes a tenant slug.
func NormalizeSlug(rawSlug string) (string, error) {
	cleaned := strings.ToLower(strings.TrimSpace(rawSlug))
	if cleaned == "" {
		return "", FieldError("slug", apperr.ViolationRequired, "slug is required")
	}
	if len(cleaned) < minSlugLen {
		return "", FieldErrorWithParams("slug", apperr.ViolationMinLength, "slug must be 2 to 63 characters", map[string]string{
			paramMin: strconv.Itoa(minSlugLen),
			paramMax: strconv.Itoa(maxSlugLen),
		})
	}
	if len(cleaned) > maxSlugLen {
		return "", FieldErrorWithParams("slug", apperr.ViolationMaxLength, "slug must be 2 to 63 characters", map[string]string{
			paramMin: strconv.Itoa(minSlugLen),
			paramMax: strconv.Itoa(maxSlugLen),
		})
	}
	for i := range len(cleaned) {
		ch := cleaned[i]
		isLower := ch >= 'a' && ch <= 'z'
		isDigit := ch >= '0' && ch <= '9'
		isHyphen := ch == '-' && i > 0 && i < len(cleaned)-1
		if !isLower && !isDigit && !isHyphen {
			return "", FieldError("slug", apperr.ViolationInvalidFormat, "slug may contain only lowercase letters, digits, and interior hyphens")
		}
	}
	return cleaned, nil
}

// DeriveSlugBase derives a URL-safe ASCII slug prefix from displayName using NFKD
// decomposition and RFC 1123 label sanitization, falling back to "tenant" when no
// ASCII alphanumeric characters remain.
func DeriveSlugBase(displayName string) string {
	decomposed := norm.NFKD.String(displayName)
	var out strings.Builder
	out.Grow(min(len(decomposed), generatedSlugMaxBaseLen))
	pendingHyphen := false

	for _, r := range decomposed {
		if isIgnoredSlugRune(r) {
			continue
		}
		if ch, ok := asciiSlugRune(r); ok {
			if !appendSlugRune(&out, ch, pendingHyphen) {
				break
			}
			pendingHyphen = false
			continue
		}
		if out.Len() > 0 {
			pendingHyphen = true
		}
	}

	base := strings.TrimRight(out.String(), "-")
	if base == "" {
		return generatedSlugFallbackBase
	}
	return base
}

func isIgnoredSlugRune(r rune) bool {
	return unicode.Is(unicode.Mn, r) || r == '\'' || r == rightSingleQuotationMark || r == modifierLetterApostrophe
}

func asciiSlugRune(r rune) (rune, bool) {
	if r >= 'A' && r <= 'Z' {
		return r + ('a' - 'A'), true
	}
	if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
		return r, true
	}
	return 0, false
}

func appendSlugRune(out *strings.Builder, ch rune, pendingHyphen bool) bool {
	if pendingHyphen && out.Len() > 0 {
		if out.Len() >= generatedSlugMaxBaseLen-1 {
			return false
		}
		out.WriteByte('-')
	}
	if out.Len() >= generatedSlugMaxBaseLen {
		return false
	}
	out.WriteRune(ch)
	return true
}

// GenerateTenantSlug derives an RFC 1123-compliant tenant slug from displayName with
// a 6-character cryptographic Crockford Base32 suffix for collision resistance.
func GenerateTenantSlug(displayName string) (string, error) {
	var entropy [slugSuffixEntropyBytes]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate tenant slug")
	}
	suffix := slugSuffixEncoding.EncodeToString(entropy[:])[:generatedSlugSuffixLen]
	return DeriveSlugBase(displayName) + "-" + suffix, nil
}

// DerivePersonalTenantDisplayName derives a language-agnostic initial personal team display name
// from userDisplayName, falling back to the email local part before "@", and finally fallback
// (or DefaultPersonalTenantName if fallback is blank or invalid). The output is always valid UTF-8,
// free of control characters, non-empty, and bounded to both 120 Unicode runes and maxDisplayNameLen bytes.
func DerivePersonalTenantDisplayName(userDisplayName, userEmail, fallback string) string {
	displayName, _ := derivePersonalTenantNaming(userDisplayName, userEmail, fallback)
	return displayName
}

// GeneratePersonalTenantSlug derives an RFC 1123-compliant tenant slug for an initial personal team.
// When the derived display-name base contains no ASCII alphanumeric characters (for example CJK or emoji),
// it falls back to the email local part or fallback instead of producing an orphaned "s-team-<suffix>" slug.
func GeneratePersonalTenantSlug(userDisplayName, userEmail, fallback string) (string, error) {
	_, slugSource := derivePersonalTenantNaming(userDisplayName, userEmail, fallback)
	return GenerateTenantSlug(slugSource)
}

func derivePersonalTenantNaming(userDisplayName, userEmail, fallback string) (string, string) {
	maxBaseBytes := maxDisplayNameLen - len(personalTenantNameSuffix)
	maxBaseRunes := maxDisplayNameRunes - utf8.RuneCountInString(personalTenantNameSuffix)

	cleanFallback, hasFallback := sanitizeDisplayNameCandidate(fallback, maxDisplayNameLen, maxDisplayNameRunes)
	if !hasFallback {
		cleanFallback = DefaultPersonalTenantName
	}
	fallbackSlugSource := DefaultPersonalTenantName
	if hasASCIISlugRune(cleanFallback) {
		fallbackSlugSource = cleanFallback
	}

	emailLocal, hasEmailLocal := sanitizeDisplayNameCandidate(extractEmailLocalPart(userEmail), maxBaseBytes, maxBaseRunes)

	if nameBase, ok := sanitizeDisplayNameCandidate(userDisplayName, maxBaseBytes, maxBaseRunes); ok {
		displayName := nameBase + personalTenantNameSuffix
		switch {
		case hasASCIISlugRune(nameBase):
			return displayName, displayName
		case hasEmailLocal && hasASCIISlugRune(emailLocal):
			return displayName, emailLocal
		default:
			return displayName, fallbackSlugSource
		}
	}
	if hasEmailLocal {
		displayName := emailLocal + personalTenantNameSuffix
		if hasASCIISlugRune(emailLocal) {
			return displayName, displayName
		}
		return displayName, fallbackSlugSource
	}
	return cleanFallback, fallbackSlugSource
}

func hasASCIISlugRune(s string) bool {
	for _, r := range norm.NFKD.String(s) {
		if isIgnoredSlugRune(r) {
			continue
		}
		if _, ok := asciiSlugRune(r); ok {
			return true
		}
	}
	return false
}

func sanitizeDisplayNameCandidate(raw string, maxBytes, maxRunes int) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !isValidDisplayNameText(trimmed) {
		return "", false
	}
	bounded := strings.TrimSpace(strings.TrimRight(truncateUTF8(trimmed, maxBytes, maxRunes), string(zeroWidthJoinerRune)))
	if bounded == "" || !hasVisibleDisplayNameRune(bounded) {
		return "", false
	}
	return bounded, true
}

func extractEmailLocalPart(rawEmail string) string {
	trimmed := strings.TrimSpace(rawEmail)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n") {
		return ""
	}
	local, domainPart, ok := strings.Cut(trimmed, "@")
	if !ok || local == "" || domainPart == "" || strings.Contains(domainPart, "@") {
		return ""
	}
	return local
}

func truncateUTF8(s string, maxBytes, maxRunes int) string {
	if maxBytes <= 0 || maxRunes <= 0 {
		return ""
	}
	cut := 0
	runes := 0
	for i, r := range s {
		end := i + utf8.RuneLen(r)
		if end > maxBytes || runes >= maxRunes {
			break
		}
		cut = end
		runes++
	}
	return s[:cut]
}

// OrdinaryRole reports whether role is assignable via normal membership or invitation flows
// (any valid non-OWNER tenant role, including extension-registered roles).
func OrdinaryRole(role public.Role) bool {
	return role.Valid() && role != public.RoleOwner
}

// MaskEmail masks the local part of an email address for non-PII security notifications.
func MaskEmail(email string) string {
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" {
		return maskedLiteral
	}
	for _, first := range local {
		return string(first) + maskedLiteral + "@" + domain
	}
	return maskedLiteral
}

// RateIPKey normalizes a client IP for rate-limit bucketing.
func RateIPKey(ip string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return rateLimitUnknownIP
	}
	return addr.Unmap().WithZone("").String()
}

// MaskIP masks an IP address to /24 (IPv4) or /48 (IPv6) for audit trails.
func MaskIP(ip string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return ""
	}
	addr = addr.Unmap().WithZone("")
	bits := ipv6MaskPrefixBits
	if addr.Is4() {
		bits = ipv4MaskPrefixBits
	}
	return netip.PrefixFrom(addr, bits).Masked().String()
}

// SummarizeUserAgent strips control characters and bounds length to 120 bytes.
func SummarizeUserAgent(raw string) string {
	var out strings.Builder
	for _, r := range raw {
		if out.Len() >= maxUserAgentSummaryLen {
			break
		}
		if !unicode.IsControl(r) {
			out.WriteRune(r)
		}
	}
	return out.String()
}

// DeviceFingerprint normalizes a user-agent summary into a coarse "Browser on OS" device label
// suitable for new-device sign-in comparisons and human-readable security alerts.
func DeviceFingerprint(userAgentSummary string) string {
	trimmed := strings.TrimSpace(userAgentSummary)
	if trimmed == "" {
		return "Unknown device"
	}
	lower := strings.ToLower(trimmed)
	browser := detectUserAgentBrowser(lower)
	osName := detectUserAgentOS(lower)
	switch {
	case browser != "" && osName != "":
		return browser + " on " + osName
	case browser != "":
		return browser
	case osName != "":
		return osName
	default:
		return trimmed
	}
}

func detectUserAgentBrowser(lower string) string {
	rules := []struct {
		tokens []string
		label  string
	}{
		{tokens: []string{"edg/", "edge/", "edgios/", "edga/"}, label: "Edge"},
		{tokens: []string{"opr/", "opera"}, label: "Opera"},
		{tokens: []string{"brave"}, label: "Brave"},
		{tokens: []string{"samsungbrowser"}, label: "Samsung Internet"},
		{tokens: []string{"firefox/", "fxios/"}, label: "Firefox"},
		{tokens: []string{"chrome/", "crios/", "chromium/"}, label: "Chrome"},
		{tokens: []string{"safari/"}, label: "Safari"},
	}
	for _, rule := range rules {
		for _, token := range rule.tokens {
			if strings.Contains(lower, token) {
				return rule.label
			}
		}
	}
	if strings.Contains(lower, "applewebkit/") && strings.Contains(lower, "version/") {
		return "Safari"
	}
	return ""
}

func detectUserAgentOS(lower string) string {
	switch {
	case strings.Contains(lower, "iphone") || strings.Contains(lower, "ipad") || strings.Contains(lower, "ipod") || strings.Contains(lower, "cpu os"):
		return "iOS"
	case strings.Contains(lower, "android"):
		return "Android"
	case strings.Contains(lower, "cros"):
		return "ChromeOS"
	case strings.Contains(lower, "windows"):
		return "Windows"
	case strings.Contains(lower, "mac os x") || strings.Contains(lower, "macintosh"):
		return "macOS"
	case strings.Contains(lower, "linux"):
		return "Linux"
	default:
		return ""
	}
}

// SafeReturnPath ensures an OAuth return_to target is a safe local relative path.
func SafeReturnPath(raw string) string {
	return weburl.SanitizeReturnTo(raw)
}

// FieldError constructs a KindInvalidInput domain error carrying a single structured FieldViolation.
func FieldError(field, violationCode, description string) error {
	return apperr.FieldError(public.CodeInvalidInput, description, field, violationCode, description)
}

// FieldErrorWithParams constructs a KindInvalidInput domain error carrying a FieldViolation and constraint parameters.
func FieldErrorWithParams(field, violationCode, description string, params map[string]string) error {
	return apperr.FieldErrorWithParams(public.CodeInvalidInput, description, field, violationCode, description, params)
}

// TenantNotFound constructs a KindNotFound tenant error.
func TenantNotFound() error {
	return apperr.New(apperr.KindNotFound, public.CodeTenantNotFound, "tenant not found")
}

// TenantForbidden constructs a KindPermissionDenied tenant error.
func TenantForbidden() error {
	return apperr.New(apperr.KindPermissionDenied, public.CodeTenantForbidden, "insufficient tenant permissions")
}

// OwnerChangeRequired constructs a KindPrecondition error when an operation would violate the sole-owner invariant.
func OwnerChangeRequired() error {
	return apperr.New(apperr.KindPrecondition, public.CodeLastOwner, "transfer tenant ownership or delete the tenant before removing an owner")
}

// AntiLockout constructs a KindPrecondition error when removing a factor would leave no usable login method.
func AntiLockout() error {
	return apperr.New(apperr.KindPrecondition, public.CodeAntiLockout, "account must retain a usable login method")
}

// OTPInvalid constructs an unauthenticated generic OTP error.
func OTPInvalid() error {
	return apperr.New(apperr.KindUnauthenticated, public.CodeOTPInvalid, "invalid or expired verification challenge")
}

// MFAInvalid constructs an unauthenticated error for a wrong MFA factor proof.
func MFAInvalid() error {
	return apperr.New(apperr.KindUnauthenticated, public.CodeMFAInvalid, "invalid MFA verification proof")
}

// MFAExpired constructs an unauthenticated error for a missing, malformed, expired, exhausted, or revoked MFA ticket.
func MFAExpired() error {
	return apperr.New(apperr.KindUnauthenticated, public.CodeMFAExpired, "MFA verification session has expired")
}

// AdmissionDenied constructs a permission-denied admission error.
func AdmissionDenied() error {
	return apperr.New(apperr.KindPermissionDenied, public.CodeAdmissionDenied, "admission is not available for this email")
}

// InvitationUnavailable constructs a not-found invitation error.
func InvitationUnavailable() error {
	return apperr.New(apperr.KindNotFound, public.CodeTenantInvitationNotFound, "tenant invitation not found or no longer eligible")
}

// EmailChangeInvalid constructs an unauthenticated email change error.
func EmailChangeInvalid() error {
	return apperr.New(apperr.KindUnauthenticated, public.CodeEmailChangeInvalid, "invalid or expired email change challenge")
}

// PasskeyInvalid constructs an unauthenticated passkey error.
func PasskeyInvalid() error {
	return apperr.New(apperr.KindUnauthenticated, public.CodePasskeyInvalid, "invalid or expired passkey proof")
}

// PasskeyNotFound constructs a not-found passkey error.
func PasskeyNotFound() error {
	return apperr.New(apperr.KindNotFound, public.CodePasskeyNotFound, "passkey not found")
}

// PasskeyLimitExceeded constructs a resource-exhausted error when an account reaches the maximum passkey count.
func PasskeyLimitExceeded() error {
	return apperr.New(apperr.KindResourceExhausted, public.CodePasskeyLimitExceeded, "maximum number of passkeys reached")
}

// DeviceExpired constructs an invalid/expired device authorization error attributed to field.
func DeviceExpired(field string) error {
	return apperr.FieldError(public.CodeDeviceExpiredToken, "invalid or expired device code", field, apperr.ViolationInvalidReference, "invalid or expired device code")
}

// InvalidCredentials constructs an unauthenticated error for failed local email/password checks.
func InvalidCredentials() error {
	return apperr.New(apperr.KindUnauthenticated, public.CodeInvalidCredentials, "invalid email or password")
}

// AuthMethodDisabled constructs a precondition error when a disabled authentication method is invoked.
func AuthMethodDisabled(message string) error {
	return apperr.New(apperr.KindPrecondition, public.CodeAuthMethodDisabled, message)
}

// SingleTenantMode constructs a precondition error when a multi-tenant operation is called in single_tenant mode.
func SingleTenantMode(message string) error {
	return apperr.New(apperr.KindPrecondition, public.CodeSingleTenantMode, message)
}

// SignupInvitationInvalid constructs a structured invalid-input error when a signup invite code
// cannot be redeemed (unknown, expired, exhausted, revoked, or email-mismatched).
func SignupInvitationInvalid() error {
	return apperr.FieldError(
		public.CodeSignupInvitationInvalid,
		"signup invite code is invalid or no longer eligible",
		"signup_invite_code",
		apperr.ViolationInvalidReference,
		"signup invite code is invalid, expired, exhausted, or not eligible for this email",
	)
}

// TenantInviteSignupDisabled constructs a precondition error when new-user signup via tenant invitations is disabled.
func TenantInviteSignupDisabled() error {
	return apperr.New(apperr.KindPrecondition, public.CodeTenantInviteSignupDisabled, "tenant invitation signup for unregistered users is disabled")
}
