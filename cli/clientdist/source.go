// Package clientdist defines the flat release manifest and HTTPS fetch contract
// for native memoh client distribution.
package clientdist

import (
	"cmp"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/felinics/memoh/v2/cli/clikit"
)

const (
	// SchemaVersion is the sole supported manifest schema version.
	SchemaVersion = 1
	// ProductName identifies the native memoh client product in release metadata.
	ProductName = "memoh"
	// ChannelStable identifies canonical MAJOR.MINOR.PATCH releases.
	ChannelStable = "stable"
	// ChannelSnapshot identifies SemVer prerelease builds.
	ChannelSnapshot = "snapshot"

	posixBinaryName   = "memoh"
	windowsBinaryName = "memoh.exe"
	installPOSIXName  = "install.sh"
	installPSName     = "install.ps1"
	latestFileName    = "latest.json"

	versionBase         uint64 = 1_000_000
	maxVersionComponent uint64 = 999_999
	maxClientRelease    uint64 = 999_999_999_999_999_999
	sha256HexLength            = 64
	commitHexLength            = 40
	maxPortNumber              = 65535
	httpRequestTimeout         = 30 * time.Second
)

// DefaultPublicBaseURL holds the build-time injectable public HTTPS base URL.
// It defaults to empty until configured.
var DefaultPublicBaseURL = ""

// NormalizeBaseURL validates and canonicalizes a distribution base URL.
// HTTPS URLs are accepted for any valid host; plain HTTP is restricted to
// loopback development hosts.
func NormalizeBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.IndexFunc(trimmed, invalidURLRune) >= 0 {
		return "", errInvalidBaseURL
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", errInvalidBaseURL
	}
	scheme := strings.ToLower(u.Scheme)
	host, err := normalizeHost(scheme, u.Host)
	if err != nil {
		return "", err
	}
	cleanPath, err := normalizeBasePath(u)
	if err != nil {
		return "", err
	}
	return scheme + "://" + host + cleanPath, nil
}

// IsValidPlatform reports whether platform is one of the six canonical GOOS-GOARCH targets.
func IsValidPlatform(platform string) bool {
	_, ok := ExpectedBinaryName(platform)
	return ok
}

// ExpectedBinaryName returns the native executable filename for a canonical platform ID.
func ExpectedBinaryName(platform string) (string, bool) {
	switch platform {
	case "darwin-amd64", "darwin-arm64", "linux-amd64", "linux-arm64":
		return posixBinaryName, true
	case "windows-amd64", "windows-arm64":
		return windowsBinaryName, true
	default:
		return "", false
	}
}

// ValidateVersion parses a canonical release or SemVer 2.0.0 prerelease version
// and returns its channel and fixed-base client release number.
func ValidateVersion(version string) (string, uint64, error) {
	core, pre, hasPre := strings.Cut(version, "-")
	release, err := encodeCoreVersion(core)
	if err != nil {
		return "", 0, errInvalidVersion
	}
	if !hasPre {
		return ChannelStable, release, nil
	}
	if pre == "" {
		return "", 0, errInvalidVersion
	}
	for id := range strings.SplitSeq(pre, ".") {
		if !validPrereleaseIdentifier(id) {
			return "", 0, errInvalidVersion
		}
	}
	return ChannelSnapshot, 0, nil
}

// ValidateSHA256Hex reports whether raw is a 64-character lowercase hexadecimal digest.
func ValidateSHA256Hex(raw string) bool {
	return isLowerHex(raw, sha256HexLength)
}

// ReleaseURL maps an internal logical release path (install.sh, install.ps1,
// or <platform>/memoh[.exe]) to its immutable flat URL under baseURL.
func ReleaseURL(baseURL, version, relPath string) (string, error) {
	base, err := NormalizeBaseURL(baseURL)
	if err != nil {
		return "", err
	}
	if _, _, err = ValidateVersion(version); err != nil {
		return "", err
	}
	flatFile, ok := flatArtifactFile(version, relPath)
	if !ok {
		return "", errInvalidPath
	}
	return base + "/" + flatFile, nil
}

// LatestURL returns the canonical flat latest.json manifest URL under baseURL.
func LatestURL(baseURL string) (string, error) {
	base, err := NormalizeBaseURL(baseURL)
	if err != nil {
		return "", err
	}
	return base + "/" + latestFileName, nil
}

// SupportsSessionOnlyEnrollment accepts versions above 0.0.2. Within the
// 0.0.2 line only numbered snapshots starting at 11 support this flow.
func SupportsSessionOnlyEnrollment(version string) bool {
	order, err := CompareVersions(version, "0.0.2")
	if err != nil {
		return false
	}
	if order > 0 {
		return true
	}
	number, snapshot := strings.CutPrefix(version, "0.0.2-SNAPSHOT.")
	return snapshot && isAllASCIIDigits(number) && comparePrereleaseID(number, "11") >= 0
}

// SupportsPortalEnrollmentApproval requires an explicitly configured minimum
// release. Both inputs must use the canonical client distribution format.
func SupportsPortalEnrollmentApproval(version, minVersion string) bool {
	if minVersion == "" {
		return false
	}
	order, err := CompareVersions(version, minVersion)
	return err == nil && order >= 0
}

// CompareVersions compares two canonical SemVer versions using SemVer 2.0.0
// precedence. It returns -1 if a < b, 0 if a == b, and 1 if a > b.
func CompareVersions(a, b string) (int, error) {
	if _, _, err := ValidateVersion(a); err != nil {
		return 0, err
	}
	if _, _, err := ValidateVersion(b); err != nil {
		return 0, err
	}
	coreA, preA, hasPreA := strings.Cut(a, "-")
	coreB, preB, hasPreB := strings.Cut(b, "-")
	relA, _ := encodeCoreVersion(coreA)
	relB, _ := encodeCoreVersion(coreB)
	if relA != relB {
		return cmp.Compare(relA, relB), nil
	}
	if !hasPreA || !hasPreB {
		return compareReleasePresence(hasPreA, hasPreB), nil
	}
	return comparePrerelease(preA, preB), nil
}

func compareReleasePresence(hasPreA, hasPreB bool) int {
	if hasPreA == hasPreB {
		return 0
	}
	if hasPreA {
		return -1
	}
	return 1
}

func comparePrerelease(preA, preB string) int {
	partsA := strings.Split(preA, ".")
	partsB := strings.Split(preB, ".")
	limit := min(len(partsA), len(partsB))
	for i := range limit {
		if c := comparePrereleaseID(partsA[i], partsB[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(partsA), len(partsB))
}

func comparePrereleaseID(a, b string) int {
	if a == b {
		return 0
	}
	numA := isAllASCIIDigits(a)
	numB := isAllASCIIDigits(b)
	if numA && numB {
		if len(a) != len(b) {
			return cmp.Compare(len(a), len(b))
		}
		return cmp.Compare(a, b)
	}
	if numA != numB {
		if numA {
			return -1
		}
		return 1
	}
	return cmp.Compare(a, b)
}

func isAllASCIIDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// NewHTTPClient returns an HTTPS client with the shared TLS policy and redirects disabled.
func NewHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   httpRequestTimeout,
		Transport: clikit.NewTransport("https://"),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func httpClientForBase(baseURL string) *http.Client {
	return &http.Client{
		Timeout:   httpRequestTimeout,
		Transport: clikit.NewTransport(baseURL),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func normalizeHost(scheme, rawHost string) (string, error) {
	if rawHost == "" || strings.HasSuffix(rawHost, ":") {
		return "", errInvalidBaseURL
	}
	u, err := url.Parse(scheme + "://" + rawHost)
	if err != nil {
		return "", errInvalidBaseURL
	}
	hostname := strings.ToLower(u.Hostname())
	if hostname == "" || strings.ContainsAny(hostname, " \t\r\n") {
		return "", errInvalidBaseURL
	}
	port := u.Port()
	if port != "" && !isValidPort(port) {
		return "", errInvalidBaseURL
	}
	if scheme == "http" {
		if !isLoopbackHost(hostname) {
			return "", errInvalidBaseURL
		}
	} else if scheme != "https" {
		return "", errInvalidBaseURL
	}
	if port != "" {
		if strings.Contains(hostname, ":") {
			return "[" + hostname + "]:" + port, nil
		}
		return hostname + ":" + port, nil
	}
	if strings.Contains(hostname, ":") {
		return "[" + hostname + "]", nil
	}
	return hostname, nil
}

func isValidPort(port string) bool {
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= maxPortNumber
}

func normalizeBasePath(u *url.URL) (string, error) {
	if u.RawPath != "" || strings.Contains(u.Path, `\`) {
		return "", errInvalidBaseURL
	}
	path := strings.TrimRight(u.Path, "/")
	if path == "" {
		return "", nil
	}
	if !strings.HasPrefix(path, "/") {
		return "", errInvalidBaseURL
	}
	for seg := range strings.SplitSeq(path[1:], "/") {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "%") {
			return "", errInvalidBaseURL
		}
	}
	return path, nil
}

func isLoopbackHost(host string) bool {
	trimmed := strings.TrimSuffix(strings.ToLower(host), ".")
	if trimmed == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(trimmed)
	return err == nil && addr.Unmap().IsLoopback()
}

func invalidURLRune(r rune) bool {
	return unicode.IsControl(r) || unicode.IsSpace(r)
}

func binaryArtifactFile(version, platform string) (string, bool) {
	localName, ok := ExpectedBinaryName(platform)
	if !ok {
		return "", false
	}
	return ProductName + "-" + version + "-" + platform + strings.TrimPrefix(localName, ProductName), true
}

func installerArtifactFile(version, relPath string) (string, bool) {
	switch relPath {
	case installPOSIXName:
		return "install-" + version + ".sh", true
	case installPSName:
		return "install-" + version + ".ps1", true
	default:
		return "", false
	}
}

func flatArtifactFile(version, relPath string) (string, bool) {
	if name, ok := installerArtifactFile(version, relPath); ok {
		return name, true
	}
	platform, file, ok := strings.Cut(relPath, "/")
	if !ok || strings.Contains(file, "/") {
		return "", false
	}
	wantBin, valid := ExpectedBinaryName(platform)
	if !valid || file != wantBin {
		return "", false
	}
	return binaryArtifactFile(version, platform)
}

func encodeCoreVersion(core string) (uint64, error) {
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return 0, errInvalidVersion
	}
	var values [3]uint64
	for i, part := range parts {
		n, err := parseVersionPart(part)
		if err != nil {
			return 0, err
		}
		values[i] = n
	}
	release := values[0]*versionBase*versionBase + values[1]*versionBase + values[2]
	if release == 0 || release > maxClientRelease {
		return 0, errInvalidVersion
	}
	return release, nil
}

func parseVersionPart(part string) (uint64, error) {
	if part == "" || len(part) > 6 {
		return 0, errInvalidVersion
	}
	if len(part) > 1 && part[0] == '0' {
		return 0, errInvalidVersion
	}
	for i := range len(part) {
		if part[i] < '0' || part[i] > '9' {
			return 0, errInvalidVersion
		}
	}
	n, err := strconv.ParseUint(part, 10, 64)
	if err != nil || n > maxVersionComponent {
		return 0, errInvalidVersion
	}
	return n, nil
}

func validPrereleaseIdentifier(id string) bool {
	if id == "" {
		return false
	}
	allDigits := true
	for i := range len(id) {
		ch := id[i]
		isDigit := ch >= '0' && ch <= '9'
		isLetter := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		if !isDigit && !isLetter && ch != '-' {
			return false
		}
		if !isDigit {
			allDigits = false
		}
	}
	return !allDigits || len(id) == 1 || id[0] != '0'
}

func isLowerHex(raw string, wantLen int) bool {
	if len(raw) != wantLen {
		return false
	}
	for i := range len(raw) {
		ch := raw[i]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}
