package clientversion

import (
	"errors"
	"testing"
)

func TestEncodeAndDecode(t *testing.T) {
	cases := []struct {
		semver  string
		release uint64
	}{
		{"0.0.1", 1},
		{"0.1.0", 1_000_000},
		{"1.0.0", 1_000_000_000_000},
		{"2.0.0", 2_000_000_000_000},
		{"2.3.4", 2_000_003_000_004},
		{"2.10.0", 2_000_010_000_000},
		{"999999.999999.999999", MaxRelease},
	}
	for _, tc := range cases {
		got, err := Encode(tc.semver)
		if err != nil || got != tc.release {
			t.Fatalf("Encode(%q) = (%d, %v), want (%d, nil)", tc.semver, got, err, tc.release)
		}
		roundTrip, err := Decode(tc.release)
		if err != nil || roundTrip != tc.semver {
			t.Fatalf("Decode(%d) = (%q, %v), want (%q, nil)", tc.release, roundTrip, err, tc.semver)
		}
	}
}

func TestEncodeAndDecodeRejectInvalidInputs(t *testing.T) {
	for _, bad := range []string{
		"",
		"0.0.0",
		"01.0.0",
		"1.02.0",
		"1.0.03",
		"-1.0.0",
		"+1.0.0",
		" 1.0.0",
		"1.0.0 ",
		"1.0.0-alpha.1",
		"1.0.0+build.1",
		"1000000.0.0",
		"1.1000000.0",
		"1.0.1000000",
		"1.0",
		"1.0.0.0",
		"dev",
	} {
		if _, err := Encode(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("Encode(%q) expected ErrInvalid, got %v", bad, err)
		}
	}
	for _, bad := range []uint64{0, MaxRelease + 1, ^uint64(0)} {
		if _, err := Decode(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("Decode(%d) expected ErrInvalid, got %v", bad, err)
		}
	}
}

func TestBuildHelpers(t *testing.T) {
	prev := Build
	t.Cleanup(func() { Build = prev })

	Build = "dev"
	if Number() != 0 || SemVer() != "dev" {
		t.Fatalf("dev build = (%d, %q), want (0, dev)", Number(), SemVer())
	}

	Build = "2.3.4"
	if Number() != 2_000_003_000_004 || SemVer() != "2.3.4" {
		t.Fatalf("release build = (%d, %q), want (2000003000004, 2.3.4)", Number(), SemVer())
	}

	Build = "0.0.0"
	if Number() != 0 || SemVer() != "dev" {
		t.Fatalf("zero build = (%d, %q), want (0, dev)", Number(), SemVer())
	}

	for _, pre := range []string{"0.0.1-SNAPSHOT", "1.2.3-rc.1", "1.0.0-0", "1.0.0-0a", "1.0.0-a-b"} {
		if err := ValidateBuildVersion(pre); err != nil {
			t.Fatalf("ValidateBuildVersion(%q) unexpected error: %v", pre, err)
		}
		if _, err := Encode(pre); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Encode(%q) expected ErrInvalid, got %v", pre, err)
		}
		Build = pre
		if Number() != 0 || SemVer() != pre {
			t.Fatalf("prerelease build %q = (%d, %q), want (0, %q)", pre, Number(), SemVer(), pre)
		}
	}

	for _, bad := range []string{"0.0.0-SNAPSHOT", "1.0.0-01", "1.0.0-SNAPSHOT+meta", "1.0.0-", "1.0.0-a..b", "1.0.0-rc.01"} {
		if err := ValidateBuildVersion(bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("ValidateBuildVersion(%q) expected ErrInvalid, got %v", bad, err)
		}
		Build = bad
		if Number() != 0 || SemVer() != "dev" {
			t.Fatalf("invalid build %q = (%d, %q), want (0, dev)", bad, Number(), SemVer())
		}
	}
}
