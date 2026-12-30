// Package clientversion encodes canonical MAJOR.MINOR.PATCH client versions
// into fixed-base uint64 release numbers used by Link admission control.
package clientversion

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	// Base is the fixed decimal radix allocated to each SemVer component.
	Base uint64 = 1_000_000
	// MaxComponent is the largest accepted value for major, minor, or patch.
	MaxComponent uint64 = 999_999
	// MaxRelease is the largest encodable client release (999999.999999.999999).
	MaxRelease uint64 = 999_999_999_999_999_999
)

var (
	// Build holds the canonical SemVer string injected by release builds.
	// Development builds leave this as "dev", which encodes to release 0.
	Build = "dev"

	// ErrInvalid indicates a non-canonical or out-of-range version or release value.
	ErrInvalid = errors.New("invalid client version")
)

// RequiredError signals that the server requires a client release greater than
// the currently running binary.
type RequiredError struct {
	Minimum uint64
}

// Error implements error.
func (*RequiredError) Error() string { return "client upgrade required" }

// Encode converts a canonical MAJOR.MINOR.PATCH string (excluding 0.0.0) into
// its fixed-base uint64 release number.
func Encode(version string) (uint64, error) {
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return 0, ErrInvalid
	}
	var values [3]uint64
	for i, part := range parts {
		n, err := parseComponent(part)
		if err != nil {
			return 0, err
		}
		values[i] = n
	}
	release := values[0]*Base*Base + values[1]*Base + values[2]
	if release == 0 || release > MaxRelease {
		return 0, ErrInvalid
	}
	return release, nil
}

// Decode converts a positive fixed-base release number back into its canonical
// MAJOR.MINOR.PATCH string.
func Decode(release uint64) (string, error) {
	if release == 0 || release > MaxRelease {
		return "", ErrInvalid
	}
	major := release / (Base * Base)
	minor := (release / Base) % Base
	patch := release % Base
	return fmt.Sprintf("%d.%d.%d", major, minor, patch), nil
}

// Number returns the encoded release number for Build, or 0 for dev builds.
func Number() uint64 {
	n, err := Encode(Build)
	if err != nil {
		return 0
	}
	return n
}

// ValidateBuildVersion accepts canonical MAJOR.MINOR.PATCH releases and
// SemVer 2.0.0 prereleases (excluding 0.0.0 cores and +build metadata).
func ValidateBuildVersion(version string) error {
	core, pre, hasPre := strings.Cut(version, "-")
	if _, err := Encode(core); err != nil {
		return ErrInvalid
	}
	if !hasPre {
		return nil
	}
	if pre == "" {
		return ErrInvalid
	}
	for id := range strings.SplitSeq(pre, ".") {
		if !validPrereleaseIdentifier(id) {
			return ErrInvalid
		}
	}
	return nil
}

// SemVer returns Build when it is a canonical release or prerelease version, or "dev".
func SemVer() string {
	if err := ValidateBuildVersion(Build); err != nil {
		return "dev"
	}
	return Build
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

func parseComponent(part string) (uint64, error) {
	if part == "" || len(part) > 6 {
		return 0, ErrInvalid
	}
	if len(part) > 1 && part[0] == '0' {
		return 0, ErrInvalid
	}
	for i := range len(part) {
		if part[i] < '0' || part[i] > '9' {
			return 0, ErrInvalid
		}
	}
	n, err := strconv.ParseUint(part, 10, 64)
	if err != nil || n > MaxComponent {
		return 0, ErrInvalid
	}
	return n, nil
}
