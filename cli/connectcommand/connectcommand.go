// Package connectcommand formats and verifies secret-free native installer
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

	"github.com/felinics/memoh/v2/cli/clientdist"
)

const (
	// MaxWorkdirLen caps the optional local working directory passed to memoh setup.
	MaxWorkdirLen = 4096
	maxOriginLen  = 2048
	maxDNSNameLen = 253
	maxDNSLabel   = 63

	// CLINextStep explains how to obtain and supply a one-time code outside interactive TTY output.
	CLINextStep = "Get a one-time connection code from Workspaces and paste it at the terminal prompt, then sign in on this machine and approve native session binding to bring the workspace online."
	// AgentNextStep tells the user to run the command outside a managed session and never share the code in chat.
	AgentNextStep = "Run the command outside a managed session. Open Settings → Workspaces → Connect workspace to generate a one-time code. Paste it only into the hidden terminal prompt, then sign in and approve native session binding on the target machine to bring the workspace online. Never send the code in chat."

	posixScriptName = "install.sh"
	psScriptName    = "install.ps1"
	protoHTTPS      = "=https"
	protoHTTP       = "=http"

	posixHead    = "(set -eu; umask 077; d=$(mktemp -d); trap 'rm -rf \"$d\"' EXIT; curl -q -fsS --proto '"
	posixURLSep  = "' --max-redirs 0 '"
	posixHashMid = "' -o \"$d/install.sh\"; got=$( (command -v sha256sum >/dev/null 2>&1 && sha256sum \"$d/install.sh\" || shasum -a 256 \"$d/install.sh\") | awk '{print $1}' ); [ \"$got\" = '"
	posixExecMid = "' ] || { echo 'installer verification failed' >&2; exit 1; }; sh \"$d/install.sh\" --server "
	posixScope   = " --scope tenant"
	posixSuffix  = ")"

	psHead        = "& { $ErrorActionPreference = 'Stop'; $d = Join-Path ([IO.Path]::GetTempPath()) ('memoh-' + [Guid]::NewGuid().ToString('N')); New-Item -ItemType Directory -Path $d -Force | Out-Null; try { $s = Join-Path $d 'install.ps1'; Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -Uri '"
	psHashMid     = "' -OutFile $s; if ((Get-FileHash -LiteralPath $s -Algorithm SHA256).Hash.ToLowerInvariant() -ne '"
	psExecMid     = "') { throw 'Installer verification failed' }; & $s -Server "
	psWorkdirHead = " -Workdir ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('"
	psWorkdirTail = "')))"
	psScope       = " -Scope 'tenant'"
	psSuffix      = " } finally { Remove-Item -LiteralPath $d -Recurse -Force -ErrorAction SilentlyContinue } }"
)

var (
	errInvalidOrigin  = errors.New("connectcommand: server origin must use HTTPS or local loopback HTTP")
	errInvalidWorkdir = errors.New("connectcommand: workdir is invalid")
	errInvalidTarget  = errors.New("connectcommand: install target is invalid")
)

type parsedCommand struct {
	powerShell  bool
	baseURL     string
	version     string
	scriptSHA   string
	origin      string
	workdir     string
	tenantScope bool
}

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

// Format builds a secret-free installer download-and-setup command for POSIX shells or Windows PowerShell.
func Format(target clientdist.InstallTarget, origin, workdir string, tenantScope, powerShell bool) (string, error) {
	if powerShell {
		return FormatPowerShell(target, origin, workdir, tenantScope)
	}
	return FormatPOSIX(target, origin, workdir, tenantScope)
}

// FormatPOSIX builds a secret-free POSIX command that downloads an immutable install-<version>.sh,
// verifies its SHA-256 digest, and runs it with the given server origin and optional flags.
func FormatPOSIX(target clientdist.InstallTarget, origin, workdir string, tenantScope bool) (string, error) {
	normBase, scriptURL, sha, proto, err := prepareInstaller(target, posixScriptName, target.POSIXScriptSHA)
	if err != nil {
		return "", err
	}
	if normBase == "" {
		return "", errInvalidTarget
	}
	normOrigin, ok := NormalizeOrigin(origin)
	if !ok {
		return "", errInvalidOrigin
	}
	cleanWorkdir, err := ValidateWorkdir(workdir)
	if err != nil {
		return "", err
	}
	cmd := posixHead + proto + posixURLSep + scriptURL + posixHashMid + sha + posixExecMid + posixSingleQuote(normOrigin)
	if cleanWorkdir != "" {
		cmd += " --workdir " + posixSingleQuote(cleanWorkdir)
	}
	if tenantScope {
		cmd += posixScope
	}
	return cmd + posixSuffix, nil
}

// FormatPowerShell builds a secret-free Windows PowerShell command that downloads an immutable
// install-<version>.ps1, verifies its SHA-256 digest, and runs it without bypassing ExecutionPolicy.
// Free-text workdir values are passed as UTF-8 bytes encoded in standard base64.
func FormatPowerShell(target clientdist.InstallTarget, origin, workdir string, tenantScope bool) (string, error) {
	normBase, scriptURL, sha, _, err := prepareInstaller(target, psScriptName, target.WindowsScriptSHA)
	if err != nil {
		return "", err
	}
	if normBase == "" {
		return "", errInvalidTarget
	}
	normOrigin, ok := NormalizeOrigin(origin)
	if !ok {
		return "", errInvalidOrigin
	}
	cleanWorkdir, err := ValidateWorkdir(workdir)
	if err != nil {
		return "", err
	}
	cmd := psHead + scriptURL + psHashMid + sha + psExecMid + "'" + normOrigin + "'"
	if cleanWorkdir != "" {
		cmd += psWorkdirHead + base64.StdEncoding.EncodeToString([]byte(cleanWorkdir)) + psWorkdirTail
	}
	if tenantScope {
		cmd += psScope
	}
	return cmd + psSuffix, nil
}

// VerifyExact parses command, confirms it matches the exact target release and installer hash,
// and verifies byte-for-byte equality with the shared formatter without extra shell fragments.
func VerifyExact(target clientdist.InstallTarget, origin, command string, allowTenantScope bool) bool {
	normBase, err := clientdist.NormalizeBaseURL(target.BaseURL)
	if err != nil || containsRetiredPath(normBase) {
		return false
	}
	parsed, ok := parseCanonical(normBase, origin, command, allowTenantScope)
	if !ok || parsed.version != target.Version {
		return false
	}
	wantSHA := target.POSIXScriptSHA
	if parsed.powerShell {
		wantSHA = target.WindowsScriptSHA
	}
	return isCanonicalSHA256(wantSHA) && parsed.scriptSHA == wantSHA
}

// VerifyCanonical parses command, confirms it uses a canonical HTTPS (or loopback HTTP)
// release URL, valid SemVer, and lowercase SHA-256 digest, checks allowedBaseURL when non-empty,
// and confirms byte-for-byte equality with the shared formatter.
func VerifyCanonical(allowedBaseURL, origin, command string, allowTenantScope bool) bool {
	_, ok := parseCanonical(allowedBaseURL, origin, command, allowTenantScope)
	return ok
}

// VerifyCanonicalForIntent checks canonical command validity and confirms that the command's
// shell and optional working directory match the authorized intent.
func VerifyCanonicalForIntent(allowedBaseURL, origin, workdir string, allowTenantScope, powerShell bool, command string) bool {
	cleanWorkdir, err := ValidateWorkdir(workdir)
	if err != nil {
		return false
	}
	parsed, ok := parseCanonical(allowedBaseURL, origin, command, allowTenantScope)
	return ok && parsed.powerShell == powerShell && parsed.workdir == cleanWorkdir
}

func parseCanonical(allowedBaseURL, origin, command string, allowTenantScope bool) (parsedCommand, bool) {
	normOrigin, ok := NormalizeOrigin(origin)
	if !ok || normOrigin != origin || command == "" || HasDisallowedControl(command) || ContainsSecretMarker(command) {
		return parsedCommand{}, false
	}
	normAllowed := ""
	if allowedBaseURL != "" {
		var err error
		normAllowed, err = clientdist.NormalizeBaseURL(allowedBaseURL)
		if err != nil || containsRetiredPath(normAllowed) {
			return parsedCommand{}, false
		}
	}
	var parsed parsedCommand
	switch {
	case strings.HasPrefix(command, posixHead):
		parsed, ok = parsePOSIX(normOrigin, command, allowTenantScope)
	case strings.HasPrefix(command, psHead):
		parsed, ok = parsePowerShell(normOrigin, command, allowTenantScope)
	default:
		return parsedCommand{}, false
	}
	if !ok {
		return parsedCommand{}, false
	}
	if normAllowed != "" && parsed.baseURL != normAllowed {
		return parsedCommand{}, false
	}
	return parsed, true
}

func prepareInstaller(target clientdist.InstallTarget, scriptName, scriptSHA string) (string, string, string, string, error) {
	normBase, err := clientdist.NormalizeBaseURL(target.BaseURL)
	if err != nil || containsRetiredPath(normBase) || !isSafeURLFragment(normBase) {
		return "", "", "", "", errInvalidTarget
	}
	if _, _, verErr := clientdist.ValidateVersion(target.Version); verErr != nil {
		return "", "", "", "", errInvalidTarget
	}
	if !isCanonicalSHA256(scriptSHA) {
		return "", "", "", "", errInvalidTarget
	}
	scriptURL, err := clientdist.ReleaseURL(normBase, target.Version, scriptName)
	if err != nil || containsRetiredPath(scriptURL) || !isSafeURLFragment(scriptURL) {
		return "", "", "", "", errInvalidTarget
	}
	proto := protoHTTPS
	if strings.HasPrefix(normBase, "http://") {
		proto = protoHTTP
	}
	return normBase, scriptURL, scriptSHA, proto, nil
}

func parsePOSIX(origin, command string, allowTenantScope bool) (parsedCommand, bool) {
	if !strings.HasSuffix(command, posixSuffix) {
		return parsedCommand{}, false
	}
	body := strings.TrimSuffix(strings.TrimPrefix(command, posixHead), posixSuffix)
	proto, rest, ok := strings.Cut(body, posixURLSep)
	if !ok || (proto != protoHTTPS && proto != protoHTTP) {
		return parsedCommand{}, false
	}
	scriptURL, rest, ok := strings.Cut(rest, posixHashMid)
	if !ok {
		return parsedCommand{}, false
	}
	normBase, version, ok := splitReleaseScriptURL(scriptURL, posixScriptName)
	if !ok {
		return parsedCommand{}, false
	}
	if strings.HasPrefix(normBase, "http://") != (proto == protoHTTP) {
		return parsedCommand{}, false
	}
	sha, rest, ok := strings.Cut(rest, posixExecMid)
	if !ok || !isCanonicalSHA256(sha) {
		return parsedCommand{}, false
	}
	gotOrigin, rest, ok := unquotePOSIXPrefix(rest)
	if !ok || gotOrigin != origin {
		return parsedCommand{}, false
	}
	workdir, tenantScope, ok := parsePOSIXTail(rest, allowTenantScope)
	if !ok {
		return parsedCommand{}, false
	}
	rebuilt, err := FormatPOSIX(clientdist.InstallTarget{
		BaseURL:        normBase,
		Version:        version,
		POSIXScriptSHA: sha,
	}, origin, workdir, tenantScope)
	if err != nil || rebuilt != command {
		return parsedCommand{}, false
	}
	return parsedCommand{
		powerShell:  false,
		baseURL:     normBase,
		version:     version,
		scriptSHA:   sha,
		origin:      origin,
		workdir:     workdir,
		tenantScope: tenantScope,
	}, true
}

func parsePowerShell(origin, command string, allowTenantScope bool) (parsedCommand, bool) {
	if !strings.HasSuffix(command, psSuffix) {
		return parsedCommand{}, false
	}
	body := strings.TrimSuffix(strings.TrimPrefix(command, psHead), psSuffix)
	scriptURL, rest, ok := strings.Cut(body, psHashMid)
	if !ok {
		return parsedCommand{}, false
	}
	normBase, version, ok := splitReleaseScriptURL(scriptURL, psScriptName)
	if !ok {
		return parsedCommand{}, false
	}
	sha, rest, ok := strings.Cut(rest, psExecMid)
	if !ok || !isCanonicalSHA256(sha) {
		return parsedCommand{}, false
	}
	quotedOrigin := "'" + origin + "'"
	rest, ok = strings.CutPrefix(rest, quotedOrigin)
	if !ok {
		return parsedCommand{}, false
	}
	workdir, tenantScope, ok := parsePowerShellTail(rest, allowTenantScope)
	if !ok {
		return parsedCommand{}, false
	}
	rebuilt, err := FormatPowerShell(clientdist.InstallTarget{
		BaseURL:          normBase,
		Version:          version,
		WindowsScriptSHA: sha,
	}, origin, workdir, tenantScope)
	if err != nil || rebuilt != command {
		return parsedCommand{}, false
	}
	return parsedCommand{
		powerShell:  true,
		baseURL:     normBase,
		version:     version,
		scriptSHA:   sha,
		origin:      origin,
		workdir:     workdir,
		tenantScope: tenantScope,
	}, true
}

func parsePOSIXTail(rest string, allowTenantScope bool) (string, bool, bool) {
	var workdir string
	if after, hasWorkdir := strings.CutPrefix(rest, " --workdir "); hasWorkdir {
		raw, tail, ok := unquotePOSIXPrefix(after)
		if !ok || raw == "" || raw != strings.TrimSpace(raw) {
			return "", false, false
		}
		workdir = raw
		rest = tail
	}
	tenantScope, ok := parseScopeTail(rest, posixScope, allowTenantScope)
	if !ok {
		return "", false, false
	}
	return workdir, tenantScope, true
}

func parsePowerShellTail(rest string, allowTenantScope bool) (string, bool, bool) {
	var workdir string
	if after, hasWorkdir := strings.CutPrefix(rest, psWorkdirHead); hasWorkdir {
		encoded, tail, found := strings.Cut(after, psWorkdirTail)
		if !found || encoded == "" {
			return "", false, false
		}
		decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil || !utf8.Valid(decoded) {
			return "", false, false
		}
		workdir = string(decoded)
		if workdir == "" || workdir != strings.TrimSpace(workdir) {
			return "", false, false
		}
		rest = tail
	}
	tenantScope, ok := parseScopeTail(rest, psScope, allowTenantScope)
	if !ok {
		return "", false, false
	}
	return workdir, tenantScope, true
}

func parseScopeTail(rest, scopePrefix string, allowTenantScope bool) (bool, bool) {
	tenantScope := false
	if after, hasScope := strings.CutPrefix(rest, scopePrefix); hasScope {
		if !allowTenantScope {
			return false, false
		}
		tenantScope = true
		rest = after
	}
	if rest != "" {
		return false, false
	}
	return tenantScope, true
}

func splitReleaseScriptURL(scriptURL, scriptName string) (string, string, bool) {
	if scriptURL == "" || containsRetiredPath(scriptURL) || !isSafeURLFragment(scriptURL) {
		return "", "", false
	}
	slash := strings.LastIndexByte(scriptURL, '/')
	if slash <= 0 {
		return "", "", false
	}
	rawBase, fileName := scriptURL[:slash], scriptURL[slash+1:]
	version, ok := extractInstallerVersion(fileName, scriptName)
	if !ok {
		return "", "", false
	}
	normBase, err := clientdist.NormalizeBaseURL(rawBase)
	if err != nil || normBase != rawBase || containsRetiredPath(normBase) {
		return "", "", false
	}
	if _, _, verErr := clientdist.ValidateVersion(version); verErr != nil {
		return "", "", false
	}
	rebuilt, err := clientdist.ReleaseURL(normBase, version, scriptName)
	if err != nil || rebuilt != scriptURL {
		return "", "", false
	}
	return normBase, version, true
}

func extractInstallerVersion(fileName, scriptName string) (string, bool) {
	var suffix string
	switch scriptName {
	case posixScriptName:
		suffix = ".sh"
	case psScriptName:
		suffix = ".ps1"
	default:
		return "", false
	}
	rest, ok := strings.CutPrefix(fileName, "install-")
	if !ok {
		return "", false
	}
	version, ok := strings.CutSuffix(rest, suffix)
	if !ok || version == "" {
		return "", false
	}
	return version, true
}

func isCanonicalSHA256(raw string) bool {
	return clientdist.ValidateSHA256Hex(raw) && strings.ToLower(raw) == raw
}

func containsRetiredPath(raw string) bool {
	lower := strings.ToLower(raw)
	return strings.Contains(lower, "/connect.sh") ||
		strings.Contains(lower, "/connect.ps1") ||
		strings.Contains(lower, "/downloads/") ||
		strings.Contains(lower, "/client-releases/") ||
		hasPathSegmentPrefix(lower, "/v1/releases") ||
		hasPathSegmentPrefix(lower, "/v1/channels") ||
		hasPathSegmentPrefix(lower, "/memoh/cli")
}

func hasPathSegmentPrefix(lower, segment string) bool {
	return strings.HasSuffix(lower, segment) || strings.Contains(lower, segment+"/")
}

func isSafeURLFragment(raw string) bool {
	if HasDisallowedControl(raw) || ContainsSecretMarker(raw) {
		return false
	}
	return !strings.ContainsAny(raw, "'\"`$;|<>\\ \t\r\n&?#")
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
