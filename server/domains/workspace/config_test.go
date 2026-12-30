package workspace_test

import (
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace"
)

func TestConfigDefaultAndValidate(t *testing.T) {
	if err := workspace.DefaultConfig().Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate(): %v", err)
	}
}

func TestConfigValidateCLIReleaseBaseURL(t *testing.T) {
	valid := []string{
		"",
		"   ",
		"https://releases.example.com",
		"https://releases.example.com/cli",
		"https://releases.example.com:8443/cli/",
		"http://localhost",
		"http://localhost:8080/releases",
		"http://LOCALHOST:8080/releases",
		"http://127.0.0.1:18080",
		"http://127.0.0.1:18080/client-releases",
		"http://[::1]:18080/cli",
		"http://[::ffff:127.0.0.1]:8080/cli",
	}
	for _, raw := range valid {
		t.Run("valid/"+raw, func(t *testing.T) {
			cfg := workspace.Config{CLIReleaseBaseURL: raw}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Validate(%q) unexpected error: %v", raw, err)
			}
		})
	}

	invalid := []string{
		"http://example.com/releases",
		"http://127.0.0.1.example.com/releases",
		"http://192.0.2.1/releases",
		"http://[::1%25lo0]:8080/cli",
		"ftp://releases.example.com/cli",
		"https://user:pass@releases.example.com/cli",
		"https://user@releases.example.com/cli",
		"https://releases.example.com/cli?token=1",
		"https://releases.example.com/cli?",
		"https://releases.example.com/cli#frag",
		"https://releases.example.com/cli#",
		"https://",
		"https:///missing-host",
		"https:releases.example.com",
		"https://releases.example.com/my releases",
		"https://releases.example.com/cli\nfoo",
		"https://releases.example.com/cli\x00",
		"https://releases.example.com\\cli",
	}
	for _, raw := range invalid {
		t.Run("invalid/"+raw, func(t *testing.T) {
			cfg := workspace.Config{CLIReleaseBaseURL: raw}
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("Validate(%q) succeeded, want error", raw)
			}
			if !strings.HasPrefix(err.Error(), "workspace.cli_release_base_url: ") {
				t.Fatalf("Validate(%q) error = %q, want workspace.cli_release_base_url prefix", raw, err.Error())
			}
		})
	}
}
