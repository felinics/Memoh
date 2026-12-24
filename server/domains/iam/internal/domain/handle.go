package domain

import (
	"crypto/rand"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	minHandleLen              = 3
	maxHandleLen              = 32
	generatedHandleSuffixLen  = 6
	handleSuffixEntropyBytes  = 4
	generatedHandleMaxBaseLen = maxHandleLen - 1 - generatedHandleSuffixLen
	generatedHandleFallback   = "user"
)

var reservedHandles = map[string]struct{}{
	"memoh":         {},
	"official":      {},
	"admin":         {},
	"administrator": {},
	"staff":         {},
	"root":          {},
	"system":        {},
	"sys":           {},
	"sysadmin":      {},
	"ops":           {},
	"operator":      {},
	"mod":           {},
	"moderator":     {},
	"owner":         {},
	"security":      {},
	"postmaster":    {},
	"hostmaster":    {},
	"webmaster":     {},
	"abuse":         {},
	"noreply":       {},
	"no-reply":      {},
	"mailer":        {},
	"bot":           {},
	"bots":          {},
	"agent":         {},
	"agents":        {},
	"service":       {},
	"services":      {},
	"api":           {},
	"app":           {},
	"auth":          {},
	"account":       {},
	"accounts":      {},
	"avatar":        {},
	"avatars":       {},
	"callback":      {},
	"device":        {},
	"docs":          {},
	"email":         {},
	"health":        {},
	"healthz":       {},
	"help":          {},
	"home":          {},
	"iam":           {},
	"inbox":         {},
	"invite":        {},
	"invites":       {},
	"join":          {},
	"login":         {},
	"logout":        {},
	"magic":         {},
	"mail":          {},
	"mfa":           {},
	"notifications": {},
	"oauth":         {},
	"passkey":       {},
	"passkeys":      {},
	"password":      {},
	"portal":        {},
	"profile":       {},
	"profiles":      {},
	"public":        {},
	"readyz":        {},
	"recovery":      {},
	"register":      {},
	"reset":         {},
	"search":        {},
	"session":       {},
	"sessions":      {},
	"settings":      {},
	"setup":         {},
	"signin":        {},
	"signout":       {},
	"signup":        {},
	"sso":           {},
	"static":        {},
	"status":        {},
	"team":          {},
	"teams":         {},
	"tenant":        {},
	"tenants":       {},
	"token":         {},
	"tokens":        {},
	"user":          {},
	"users":         {},
	"verify":        {},
	"web":           {},
	"well-known":    {},
	"www":           {},
}

// IsReservedHandle reports whether a canonical lowercase handle is reserved and cannot be claimed.
func IsReservedHandle(handle string) bool {
	_, ok := reservedHandles[handle]
	return ok
}

// NormalizeHandle trims whitespace, strips a single optional leading "@", lowercases, and validates
// a required customer handle against length, syntax, punctuation, and reserved-word rules.
func NormalizeHandle(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", FieldError("handle", apperr.ViolationRequired, "handle is required")
	}
	if trimmed == "@" {
		return "", FieldError("handle", apperr.ViolationInvalidFormat, "handle must be 3 to 32 lowercase letters, digits, dots, underscores, or hyphens")
	}
	cleaned := strings.ToLower(strings.TrimPrefix(trimmed, "@"))
	runeCount := utf8.RuneCountInString(cleaned)
	if runeCount < minHandleLen {
		return "", FieldErrorWithParams("handle", apperr.ViolationMinLength, "handle must be 3 to 32 characters", map[string]string{
			paramMin: strconv.Itoa(minHandleLen),
			paramMax: strconv.Itoa(maxHandleLen),
		})
	}
	if runeCount > maxHandleLen {
		return "", FieldErrorWithParams("handle", apperr.ViolationMaxLength, "handle must be 3 to 32 characters", map[string]string{
			paramMin: strconv.Itoa(minHandleLen),
			paramMax: strconv.Itoa(maxHandleLen),
		})
	}
	if !isValidHandleSyntax(cleaned) {
		return "", FieldError(
			"handle",
			apperr.ViolationInvalidFormat,
			"handle may contain only lowercase letters, digits, dots, underscores, and hyphens, start and end with a letter or digit, and have no consecutive punctuation",
		)
	}
	if IsReservedHandle(cleaned) {
		return "", apperr.FieldError(
			public.CodeHandleReserved,
			"handle is reserved and cannot be claimed",
			"handle",
			apperr.ViolationNotAllowed,
			"handle is reserved",
		)
	}
	return cleaned, nil
}

// DeriveHandleBase derives a sanitized lowercase handle base from displayName, falling back to
// the email local part before "@", and finally "user" when neither yields ASCII alphanumeric characters.
func DeriveHandleBase(displayName, email string) string {
	if base := sanitizeHandleSource(displayName); base != "" {
		return base
	}
	if base := sanitizeHandleSource(extractEmailLocalPart(email)); base != "" {
		return base
	}
	return generatedHandleFallback
}

// GenerateUserHandle derives a valid, non-reserved customer handle from displayName and email.
// Attempt 0 returns a clean derived base directly when it satisfies length and reserved-word rules;
// short bases (< 3 chars), reserved words, and collision retries (attempt > 0) append a 6-character
// cryptographic Crockford Base32 suffix separated by "-".
func GenerateUserHandle(displayName, email string, attempt int) (string, error) {
	base := DeriveHandleBase(displayName, email)
	if attempt <= 0 && len(base) >= minHandleLen && !IsReservedHandle(base) {
		return base, nil
	}
	prefix := base
	if len(prefix) > generatedHandleMaxBaseLen {
		prefix = strings.TrimRight(prefix[:generatedHandleMaxBaseLen], "._-")
		if prefix == "" {
			prefix = generatedHandleFallback
		}
	}
	var entropy [handleSuffixEntropyBytes]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate user handle")
	}
	suffix := slugSuffixEncoding.EncodeToString(entropy[:])[:generatedHandleSuffixLen]
	return prefix + "-" + suffix, nil
}

func sanitizeHandleSource(raw string) string {
	decomposed := norm.NFKD.String(raw)
	var out strings.Builder
	out.Grow(min(len(decomposed), maxHandleLen))
	var pendingSep byte

	for _, r := range decomposed {
		if isIgnoredSlugRune(r) {
			continue
		}
		if ch, ok := asciiSlugRune(r); ok {
			if pendingSep != 0 && out.Len() > 0 {
				if out.Len() >= maxHandleLen-1 {
					break
				}
				out.WriteByte(pendingSep)
			}
			if out.Len() >= maxHandleLen {
				break
			}
			out.WriteRune(ch)
			pendingSep = 0
			continue
		}
		if out.Len() == 0 || pendingSep != 0 {
			continue
		}
		switch {
		case r == '.' || r == '_' || r == '-':
			pendingSep = byte(r)
		case unicode.IsSpace(r):
			pendingSep = '-'
		}
	}

	return strings.TrimRight(out.String(), "._-")
}

func isValidHandleSyntax(s string) bool {
	if len(s) < minHandleLen || len(s) > maxHandleLen {
		return false
	}
	if !isHandleAlnum(s[0]) || !isHandleAlnum(s[len(s)-1]) {
		return false
	}
	prevPunct := false
	for i := range len(s) {
		ch := s[i]
		if isHandleAlnum(ch) {
			prevPunct = false
			continue
		}
		if !isHandlePunct(ch) || prevPunct {
			return false
		}
		prevPunct = true
	}
	return true
}

func isHandleAlnum(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')
}

func isHandlePunct(ch byte) bool {
	return ch == '.' || ch == '_' || ch == '-'
}
