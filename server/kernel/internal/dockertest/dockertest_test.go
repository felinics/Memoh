package dockertest

import (
	"strings"
	"testing"
)

func TestIsHexContainerID(t *testing.T) {
	t.Parallel()

	for _, valid := range []string{"0", "deadbeef", "0123456789abcdef0123456789abcdef"} {
		if !IsHexContainerID(valid) {
			t.Errorf("IsHexContainerID(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"", "DEADBEEF", "abc-123", "xyz", "deadbeef\n", "dead beef"} {
		if IsHexContainerID(invalid) {
			t.Errorf("IsHexContainerID(%q) = true, want false", invalid)
		}
	}
}

func TestParseLoopbackHostPort(t *testing.T) {
	t.Parallel()

	got, err := parseLoopbackHostPort("[::]:54321\n127.0.0.1:54321\n")
	if err != nil || got != "127.0.0.1:54321" {
		t.Fatalf("parseLoopbackHostPort() = (%q, %v), want (127.0.0.1:54321, nil)", got, err)
	}

	if _, err := parseLoopbackHostPort("0.0.0.0:54321\n"); err == nil {
		t.Fatal("expected error when docker port output has no 127.0.0.1 binding")
	}
}

func TestDiscoverPublishedPortRejectsInvalidContainerID(t *testing.T) {
	t.Parallel()

	_, err := DiscoverPublishedPort(t.Context(), "not-a-hex-id", "5432/tcp")
	if err == nil || !strings.Contains(err.Error(), "invalid container ID") {
		t.Fatalf("DiscoverPublishedPort invalid ID err = %v, want invalid container ID error", err)
	}
}

func TestIsIntegrationRequired(t *testing.T) {
	const (
		legacyEnv = "REQUIRE_INTEGRATION"
		customEnv = "CUSTOM_REQUIRE_INTEGRATION"
	)

	cases := []struct {
		name        string
		env         map[string]string
		extraEnvVar string
		want        bool
	}{
		{
			name: "unset_returns_false",
			want: false,
		},
		{
			name: "canonical_env_enables_forced_mode",
			env:  map[string]string{RequireIntegrationEnv: "1"},
			want: true,
		},
		{
			name: "canonical_env_non_one_returns_false",
			env:  map[string]string{RequireIntegrationEnv: "0"},
			want: false,
		},
		{
			name: "legacy_env_does_not_enable_forced_mode",
			env:  map[string]string{legacyEnv: "1"},
			want: false,
		},
		{
			name:        "custom_extra_env_enables_forced_mode",
			env:         map[string]string{customEnv: "1"},
			extraEnvVar: customEnv,
			want:        true,
		},
		{
			name:        "custom_extra_env_unset_returns_false",
			extraEnvVar: customEnv,
			want:        false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(RequireIntegrationEnv, "")
			t.Setenv(legacyEnv, "")
			t.Setenv(customEnv, "")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			if got := IsIntegrationRequired(tc.extraEnvVar); got != tc.want {
				t.Fatalf("IsIntegrationRequired(%q) = %v, want %v", tc.extraEnvVar, got, tc.want)
			}
		})
	}
}
