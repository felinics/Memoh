// Package connectcommand formats and verifies secret-free npm install-and-setup
// commands shared across the pairing service, CLI, agent connector, and worker.
package connectcommand

import (
	"encoding/base64"
	"errors"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// PackageSpec is the immutable npm package specification installed on user machines.
	PackageSpec = "@felinics/memoh@latest"
	// MaxWorkdirLen caps the optional local working directory passed to memoh setup.
	MaxWorkdirLen = 4096
	maxOriginLen  = 2048
	maxDNSNameLen = 253
	maxDNSLabel   = 63

	// CLINextStep explains how to obtain and supply a one-time code outside interactive TTY output.
	CLINextStep = "Get a one-time connection code from Workspaces and paste it at the terminal prompt."
	// AgentNextStep tells the user to run the command outside a managed session and never share the code in chat.
	AgentNextStep = "Run the command outside a managed session. Open Settings → Workspaces → Connect device to generate a one-time code. Paste it only into the hidden terminal prompt. Never send it in chat."

	posixPrefix   = "npm install -g --include=optional --ignore-scripts " + PackageSpec + " && memoh setup --server "
	psPrefix      = "npm.cmd install -g --include=optional --ignore-scripts '" + PackageSpec + "'; if ($LASTEXITCODE -eq 0) { memoh.cmd setup --server "
	psWorkdirHead = " --workdir ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('"
	psWorkdirTail = "')))"
	scopeFlag     = " --scope tenant"
	psSuffix      = " }"
)

var (
	errInvalidOrigin  = errors.New("connectcommand: server origin must use HTTPS or local loopback HTTP")
	errInvalidWorkdir = errors.New("connectcommand: workdir is invalid")
)

// ContainsSecretMarker reports whether raw contains an enrollment token or machine credential prefix.
func ContainsSecretMarker(raw string) bool {
	return strings.Contains(raw, "mc_enr_") || strings.Contains(raw, "mc_wk_")
}

// HasDisallowedControl reports whether raw is invalid UTF-8 or contains control or line-separator characters.
func HasDisallowedControl(raw string) bool {
	if !utf8.ValidString(raw) {
		return true
	}
	for _, r := range raw {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	return false
}

// NormalizeOrigin validates and canonicalizes an HTTPS origin or a localhost/loopback HTTP origin.
func NormalizeOrigin(raw string) (string, bool) {
	if raw == "" || len(raw) > maxOriginLen || !isSafeOriginString(raw) {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || !validOriginURLShape(u) {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if !validOriginPort(port) {
		return "", false
	}
	host, ok := normalizeOriginHost(u.Host, u.Hostname(), port)
	if !ok {
		return "", false
	}
	defaultPort := "443"
	if scheme == "http" {
		ip, _ := netip.ParseAddr(u.Hostname())
		if host != "localhost" && !ip.IsLoopback() {
			return "", false
		}
		defaultPort = "80"
	}
	out := scheme + "://" + host
	if port != "" && port != defaultPort {
		out += ":" + port
	}
	return out, true
}

// ValidateWorkdir checks an optional working directory and returns its trimmed form.
func ValidateWorkdir(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > MaxWorkdirLen || HasDisallowedControl(trimmed) || ContainsSecretMarker(trimmed) {
		return "", errInvalidWorkdir
	}
	return trimmed, nil
}

// Format builds a secret-free npm install-and-setup command for POSIX shells or Windows PowerShell.
func Format(origin, workdir string, tenantScope, powerShell bool) (string, error) {
	if powerShell {
		return FormatPowerShell(origin, workdir, tenantScope)
	}
	return FormatPOSIX(origin, workdir, tenantScope)
}

// FormatPOSIX builds a secret-free POSIX npm install-and-setup command.
func FormatPOSIX(origin, workdir string, tenantScope bool) (string, error) {
	normOrigin, ok := NormalizeOrigin(origin)
	if !ok {
		return "", errInvalidOrigin
	}
	cleanWorkdir, err := ValidateWorkdir(workdir)
	if err != nil {
		return "", err
	}
	cmd := posixPrefix + posixSingleQuote(normOrigin)
	if cleanWorkdir != "" {
		cmd += " --workdir " + posixSingleQuote(cleanWorkdir)
	}
	if tenantScope {
		cmd += scopeFlag
	}
	return cmd, nil
}

// FormatPowerShell builds a secret-free Windows PowerShell npm install-and-setup command.
// PowerShell treats typographic apostrophes as delimiters, so free-text workdir values are
// passed as UTF-8 bytes encoded in standard base64 rather than interpolated directly.
func FormatPowerShell(origin, workdir string, tenantScope bool) (string, error) {
	normOrigin, ok := NormalizeOrigin(origin)
	if !ok {
		return "", errInvalidOrigin
	}
	cleanWorkdir, err := ValidateWorkdir(workdir)
	if err != nil {
		return "", err
	}
	cmd := psPrefix + "'" + normOrigin + "'"
	if cleanWorkdir != "" {
		cmd += psWorkdirHead + base64.StdEncoding.EncodeToString([]byte(cleanWorkdir)) + psWorkdirTail
	}
	if tenantScope {
		cmd += scopeFlag
	}
	return cmd + psSuffix, nil
}

// VerifyExact parses command, rebuilds it with the shared formatter using the canonical
// origin, and confirms byte-for-byte equality with no extra shell fragments or secret markers.
func VerifyExact(origin, command string, allowTenantScope bool) bool {
	normOrigin, ok := NormalizeOrigin(origin)
	if !ok || normOrigin != origin || command == "" || HasDisallowedControl(command) || ContainsSecretMarker(command) {
		return false
	}
	if strings.HasPrefix(command, posixPrefix) {
		return verifyPOSIX(normOrigin, command, allowTenantScope)
	}
	if strings.HasPrefix(command, psPrefix) {
		return verifyPowerShell(normOrigin, command, allowTenantScope)
	}
	return false
}

func verifyPOSIX(origin, command string, allowTenantScope bool) bool {
	rest := strings.TrimPrefix(command, posixPrefix)
	gotOrigin, rest, ok := unquotePOSIXPrefix(rest)
	if !ok || gotOrigin != origin {
		return false
	}
	var workdir string
	if after, hasWorkdir := strings.CutPrefix(rest, " --workdir "); hasWorkdir {
		var raw string
		raw, rest, ok = unquotePOSIXPrefix(after)
		if !ok || raw == "" || raw != strings.TrimSpace(raw) {
			return false
		}
		workdir = raw
	}
	tenantScope := false
	if after, hasScope := strings.CutPrefix(rest, scopeFlag); hasScope {
		if !allowTenantScope {
			return false
		}
		tenantScope = true
		rest = after
	}
	if rest != "" {
		return false
	}
	rebuilt, err := FormatPOSIX(origin, workdir, tenantScope)
	return err == nil && rebuilt == command
}

func verifyPowerShell(origin, command string, allowTenantScope bool) bool {
	if !strings.HasSuffix(command, psSuffix) {
		return false
	}
	rest := strings.TrimSuffix(strings.TrimPrefix(command, psPrefix), psSuffix)
	quotedOrigin := "'" + origin + "'"
	rest, ok := strings.CutPrefix(rest, quotedOrigin)
	if !ok {
		return false
	}
	var workdir string
	if after, hasWorkdir := strings.CutPrefix(rest, psWorkdirHead); hasWorkdir {
		encoded, tail, found := strings.Cut(after, psWorkdirTail)
		if !found || encoded == "" {
			return false
		}
		decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil || !utf8.Valid(decoded) {
			return false
		}
		workdir = string(decoded)
		if workdir == "" || workdir != strings.TrimSpace(workdir) {
			return false
		}
		rest = tail
	}
	tenantScope := false
	if after, hasScope := strings.CutPrefix(rest, scopeFlag); hasScope {
		if !allowTenantScope {
			return false
		}
		tenantScope = true
		rest = after
	}
	if rest != "" {
		return false
	}
	rebuilt, err := FormatPowerShell(origin, workdir, tenantScope)
	return err == nil && rebuilt == command
}

func posixSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func unquotePOSIXPrefix(s string) (string, string, bool) {
	if len(s) < 2 || s[0] != '\'' {
		return "", "", false
	}
	var b strings.Builder
	for i := 1; i < len(s); {
		if s[i] == '\'' {
			if strings.HasPrefix(s[i:], `'\''`) {
				b.WriteByte('\'')
				i += 4
				continue
			}
			return b.String(), s[i+1:], true
		}
		b.WriteByte(s[i])
		i++
	}
	return "", "", false
}

func isSafeOriginString(raw string) bool {
	for i := range len(raw) {
		c := raw[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && strings.IndexByte(".-:/[]", c) < 0 {
			return false
		}
	}
	return true
}

func validOriginURLShape(u *url.URL) bool {
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Opaque != "" || u.User != nil {
		return false
	}
	if u.Host == "" || strings.HasSuffix(u.Host, ":") || strings.Contains(u.Host, "][") {
		return false
	}
	if (u.Path != "" && u.Path != "/") || u.RawPath != "" {
		return false
	}
	return !u.ForceQuery && u.RawQuery == "" && u.Fragment == "" && u.RawFragment == ""
}

func validOriginPort(port string) bool {
	if port == "" {
		return true
	}
	if port[0] == '0' {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

func normalizeOriginHost(rawHost, hostname, port string) (string, bool) {
	bracketed := strings.HasPrefix(rawHost, "[")
	if bracketed && port == "" && !strings.HasSuffix(rawHost, "]") {
		return "", false
	}
	host := strings.ToLower(hostname)
	if host == "" {
		return "", false
	}
	if bracketed {
		addr, addrErr := netip.ParseAddr(host)
		if addrErr != nil || !addr.Is6() || addr.Zone() != "" || addr.Unmap().IsUnspecified() {
			return "", false
		}
		return "[" + addr.String() + "]", true
	}
	if addr, addrErr := netip.ParseAddr(host); addrErr == nil {
		if !addr.Is4() || addr.IsUnspecified() {
			return "", false
		}
		return addr.String(), true
	}
	if !isValidDNSName(host) {
		return "", false
	}
	return host, true
}

func isValidDNSName(host string) bool {
	if host == "" || len(host) > maxDNSNameLen || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if !isValidDNSLabel(label) {
			return false
		}
	}
	return strings.ContainsAny(labels[len(labels)-1], "abcdefghijklmnopqrstuvwxyz")
}

func isValidDNSLabel(label string) bool {
	if label == "" || len(label) > maxDNSLabel {
		return false
	}
	if !isLowerAlnum(label[0]) || !isLowerAlnum(label[len(label)-1]) {
		return false
	}
	for i := range len(label) {
		if !isLowerAlnum(label[i]) && label[i] != '-' {
			return false
		}
	}
	return true
}

func isLowerAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}
