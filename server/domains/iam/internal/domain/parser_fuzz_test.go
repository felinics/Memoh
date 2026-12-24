package domain_test

import (
	"net/url"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	maxMachineTokenLen  = 256
	maxReturnPathLen    = 2048
	maxEmailLen         = 254
	minSlugLen          = 2
	maxSlugLen          = 63
	recoveryCodeNormLen = 16
)

func FuzzIAMCredentialAndReturnPath(f *testing.F) {
	validPAT, _, _, err := crypto.GenerateStructuredToken("mc_pat_live", 0)
	if err != nil {
		f.Fatalf("generate valid PAT seed: %v", err)
	}
	validTenantKey, _, _, err := crypto.GenerateStructuredToken("mc_tk_test", 0)
	if err != nil {
		f.Fatalf("generate valid tenant key seed: %v", err)
	}
	validStagingPAT, _, _, err := crypto.GenerateStructuredToken("mc_pat_staging", 0)
	if err != nil {
		f.Fatalf("generate valid staging PAT seed: %v", err)
	}
	validSession := strings.Repeat("aB3dE6gH", public.SessionTokenLength/8)

	// Sanity check generated valid seeds before fuzzing.
	if got := public.MachineCredentialKind(validPAT); got != authctx.CredentialPAT {
		f.Fatalf("seed PAT kind = %q, want %q", got, authctx.CredentialPAT)
	}
	if got := public.MachineCredentialKind(validTenantKey); got != authctx.CredentialTenantAPIKey {
		f.Fatalf("seed tenant key kind = %q, want %q", got, authctx.CredentialTenantAPIKey)
	}
	if !public.IsSessionTokenShape(validSession) {
		f.Fatalf("seed session token failed shape check: %q", validSession)
	}

	seeds := []struct {
		token      string
		returnTo   string
		identifier string
	}{
		{validPAT, "/", "alice@example.com"},
		{validTenantKey, "/dashboard", "  Alice.Smith+ops@Example.COM  "},
		{validStagingPAT, "/tenants/acme/settings?tab=keys#list", "acme-corp"},
		{validSession, "/auth/callback?step=2", "tenant-01"},
		{flipLastBase62(validPAT), "//evil.example", "invalid-email"},
		{flipLastBase62(validTenantKey), "/\\evil.example", "alice\r\n@example.com"},
		{validPAT[:len(validPAT)-1], "\\evil.example", "bad email@example.com"},
		{"Bearer " + validPAT, "///evil.example", `"quoted"@example.com`},
		{"bearer " + validSession, "/%2f/evil.example", "a"},
		{"__Host-memoh_sid=" + validSession, "/%2fevil.example", "-leading-hyphen"},
		{"memoh_pat_live_" + strings.Repeat("A", 38), "/%5cevil.example", "trailing-hyphen-"},
		{"memoh_key_live_" + strings.Repeat("B", 38), "javascript:alert(1)", "UPPER_CASE"},
		{"mc_pat_LIVE_" + strings.Repeat("C", 38), "https://evil.example/phish", "good-slug-99"},
		{"mc_unknown_live_" + strings.Repeat("D", 38), "http://localhost:3000/app", "198.51.100.42"},
		{"mc_pat_live_" + strings.Repeat("E", 300), "/path\r\nSet-Cookie: a=1", "2001:db8::1%eth0"},
		{validSession + "X", "/path\x00evil", "::ffff:192.0.2.1"},
		{validSession[:47], "/path with space", "not-an-ip"},
		{"BCDF-GHJK", "/path\twith\ttab", strings.Repeat("a", 300) + "@example.com"},
		{"ABCD-EFGH-JKMN-PQRS", "/%0d%0aheader", strings.Repeat("z", 80)},
		{"", "/" + strings.Repeat("a", maxReturnPathLen+64), ""},
		{"\x00\xff\xfe", "/" + strings.Repeat("\u00e9", 1023), "\x00\r\n\t"},
		{strings.Repeat("0", 512), "/safe/path?next=https%3A%2F%2Fexample.com", "Mozilla/5.0\r\nEvil"},
	}
	for _, s := range seeds {
		f.Add(s.token, s.returnTo, s.identifier)
	}

	f.Fuzz(func(t *testing.T, rawToken, rawReturnTo, rawIdentifier string) {
		assertCredentialTokenInvariants(t, rawToken)
		assertReturnPathInvariants(t, rawReturnTo)
		assertIAMIdentifierInvariants(t, rawToken, rawIdentifier)
	})
}

func assertCredentialTokenInvariants(t *testing.T, rawToken string) {
	t.Helper()

	kind := public.MachineCredentialKind(rawToken)
	env := domain.MachineCredentialEnvironment(rawToken)
	isSession := public.IsSessionTokenShape(rawToken)

	if len(rawToken) > maxMachineTokenLen && kind != "" {
		t.Fatalf("MachineCredentialKind accepted oversized token of length %d", len(rawToken))
	}
	if kind != "" && isSession {
		t.Fatalf("token %q matched both machine credential (%q) and session token", rawToken, kind)
	}
	if kind != "" {
		if kind != authctx.CredentialPAT && kind != authctx.CredentialTenantAPIKey {
			t.Fatalf("MachineCredentialKind(%q) returned unexpected kind %q", rawToken, kind)
		}
		if env == "" || !public.ValidEnvironment(env) {
			t.Fatalf("MachineCredentialKind(%q)=%q but MachineCredentialEnvironment=%q", rawToken, kind, env)
		}
		wantPrefix := "mc_pat_" + env + "_"
		if kind == authctx.CredentialTenantAPIKey {
			wantPrefix = "mc_tk_" + env + "_"
		}
		if !strings.HasPrefix(rawToken, wantPrefix) {
			t.Fatalf("accepted token %q missing expected prefix %q", rawToken, wantPrefix)
		}
		if tampered := flipLastBase62(rawToken); public.MachineCredentialKind(tampered) != "" {
			t.Fatalf("tampered CRC32 token %q unexpectedly accepted", tampered)
		}
	}
	if isSession {
		if len(rawToken) != public.SessionTokenLength {
			t.Fatalf("IsSessionTokenShape accepted length %d, want %d", len(rawToken), public.SessionTokenLength)
		}
		for i := range len(rawToken) {
			b := rawToken[i]
			if (b < '0' || b > '9') && (b < 'A' || b > 'Z') && (b < 'a' || b > 'z') {
				t.Fatalf("IsSessionTokenShape accepted non-base62 byte 0x%02x", b)
			}
		}
		if env != "" {
			t.Fatalf("session token %q unexpectedly parsed machine env %q", rawToken, env)
		}
	}

	// Raw HTTP Authorization framing must never be accepted directly as a bare token.
	bearerFramed := "Bearer " + rawToken
	if public.MachineCredentialKind(bearerFramed) != "" {
		t.Fatalf("MachineCredentialKind unexpectedly accepted Bearer-framed value %q", bearerFramed)
	}
	if public.IsSessionTokenShape(bearerFramed) {
		t.Fatalf("IsSessionTokenShape unexpectedly accepted Bearer-framed value %q", bearerFramed)
	}
}

func assertReturnPathInvariants(t *testing.T, rawReturnTo string) {
	t.Helper()

	safe := domain.SafeReturnPath(rawReturnTo)
	if safe == "" || !strings.HasPrefix(safe, "/") {
		t.Fatalf("SafeReturnPath(%q) = %q must start with '/'", rawReturnTo, safe)
	}
	if len(rawReturnTo) > maxReturnPathLen && safe != "/" {
		t.Fatalf("SafeReturnPath accepted oversized input (%d bytes) as %q", len(rawReturnTo), safe)
	}
	if len(safe) > maxReturnPathLen {
		t.Fatalf("SafeReturnPath(%q) expanded output to %d bytes (> %d)", rawReturnTo, len(safe), maxReturnPathLen)
	}
	if strings.HasPrefix(safe, "//") || strings.HasPrefix(safe, "/\\") {
		t.Fatalf("SafeReturnPath(%q) = %q is protocol-relative or backslash-prefixed", rawReturnTo, safe)
	}
	if strings.ContainsFunc(safe, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		t.Fatalf("SafeReturnPath(%q) = %q contains whitespace or control rune", rawReturnTo, safe)
	}
	parsed, err := url.Parse(safe)
	if err != nil {
		t.Fatalf("SafeReturnPath(%q) = %q failed url.Parse: %v", rawReturnTo, safe, err)
	}
	if parsed.IsAbs() || parsed.Host != "" || parsed.User != nil ||
		strings.HasPrefix(parsed.Path, "//") ||
		strings.ContainsRune(parsed.Path, '\\') ||
		strings.ContainsFunc(parsed.Path, unicode.IsControl) {
		t.Fatalf("SafeReturnPath(%q) = %q violated relative URL invariants: %+v", rawReturnTo, safe, parsed)
	}
	if again := domain.SafeReturnPath(safe); again != safe {
		t.Fatalf("SafeReturnPath not idempotent: %q -> %q -> %q", rawReturnTo, safe, again)
	}
}

func assertIAMIdentifierInvariants(t *testing.T, rawToken, rawIdentifier string) {
	t.Helper()

	if email, err := domain.NormalizeIdentityEmail(rawIdentifier); err == nil {
		if email == "" || len(email) > maxEmailLen || !strings.Contains(email, "@") || strings.ContainsAny(email, " \t\r\n") {
			t.Fatalf("NormalizeIdentityEmail(%q) = %q violated invariants", rawIdentifier, email)
		}
		if strings.ToLower(email) != email {
			t.Fatalf("NormalizeIdentityEmail(%q) = %q is not lowercase", rawIdentifier, email)
		}
		if again, err2 := domain.NormalizeIdentityEmail(email); err2 != nil || again != email {
			t.Fatalf("NormalizeIdentityEmail not idempotent: %q -> (%q, %v)", email, again, err2)
		}
	}

	if slug, err := domain.NormalizeSlug(rawIdentifier); err == nil {
		if len(slug) < minSlugLen || len(slug) > maxSlugLen || slug[0] == '-' || slug[len(slug)-1] == '-' {
			t.Fatalf("NormalizeSlug(%q) = %q violated length/edge invariants", rawIdentifier, slug)
		}
		for i := range len(slug) {
			ch := slug[i]
			if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '-' {
				t.Fatalf("NormalizeSlug(%q) = %q contains invalid byte 0x%02x", rawIdentifier, slug, ch)
			}
		}
		if again, err2 := domain.NormalizeSlug(slug); err2 != nil || again != slug {
			t.Fatalf("NormalizeSlug not idempotent: %q -> (%q, %v)", slug, again, err2)
		}
	}

	if derived, err := domain.GenerateTenantSlug(rawIdentifier); err != nil {
		t.Fatalf("GenerateTenantSlug(%q) failed: %v", rawIdentifier, err)
	} else if norm, normErr := domain.NormalizeSlug(derived); normErr != nil || norm != derived {
		t.Fatalf("GenerateTenantSlug(%q) = %q failed NormalizeSlug: (%q, %v)", rawIdentifier, derived, norm, normErr)
	}

	if handle, err := domain.NormalizeHandle(rawIdentifier); err == nil {
		if len(handle) < 3 || len(handle) > 32 || domain.IsReservedHandle(handle) {
			t.Fatalf("NormalizeHandle(%q) = %q violated invariants", rawIdentifier, handle)
		}
		if again, err2 := domain.NormalizeHandle(handle); err2 != nil || again != handle {
			t.Fatalf("NormalizeHandle not idempotent: %q -> (%q, %v)", handle, again, err2)
		}
	}

	for attempt := range 2 {
		derivedHandle, err := domain.GenerateUserHandle(rawIdentifier, rawToken, attempt)
		if err != nil {
			t.Fatalf("GenerateUserHandle(%q, %q, %d) failed: %v", rawIdentifier, rawToken, attempt, err)
		}
		if norm, normErr := domain.NormalizeHandle(derivedHandle); normErr != nil || norm != derivedHandle {
			t.Fatalf("GenerateUserHandle(%q, %q, %d) = %q failed NormalizeHandle: (%q, %v)", rawIdentifier, rawToken, attempt, derivedHandle, norm, normErr)
		}
	}

	if code, err := domain.NormalizeUserCode(rawToken); err == nil {
		if len(code) != domain.UserCodeLen {
			t.Fatalf("NormalizeUserCode(%q) = %q has length %d", rawToken, code, len(code))
		}
		if again, err2 := domain.NormalizeUserCode(code); err2 != nil || again != code {
			t.Fatalf("NormalizeUserCode not idempotent: %q -> (%q, %v)", code, again, err2)
		}
	}

	if rec, ok := domain.NormalizeRecoveryCode(rawToken); ok {
		if len(rec) != recoveryCodeNormLen || strings.ContainsAny(rec, "- ") {
			t.Fatalf("NormalizeRecoveryCode(%q) = %q violated invariants", rawToken, rec)
		}
		if again, ok2 := domain.NormalizeRecoveryCode(rec); !ok2 || again != rec {
			t.Fatalf("NormalizeRecoveryCode not idempotent: %q -> (%q, %v)", rec, again, ok2)
		}
	}

	ua := authctx.SummarizeUserAgent(rawIdentifier)
	if strings.ContainsFunc(ua, unicode.IsControl) {
		t.Fatalf("SummarizeUserAgent(%q) = %q retained control rune", rawIdentifier, ua)
	}
	if len(ua) > 120 || !utf8.ValidString(ua) {
		t.Fatalf("SummarizeUserAgent(%q) = %q violated UTF-8 or 120-byte bound", rawIdentifier, ua)
	}
	if key := public.RateIPKey(rawIdentifier); key == "" {
		t.Fatalf("RateIPKey(%q) returned empty key", rawIdentifier)
	}
	_ = authctx.MaskIP(rawIdentifier)
}

func flipLastBase62(s string) string {
	if s == "" {
		return "A"
	}
	b := []byte(s)
	if b[len(b)-1] == 'A' {
		b[len(b)-1] = 'B'
	} else {
		b[len(b)-1] = 'A'
	}
	return string(b)
}
