package workspace_test

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace"
)

func TestConfigDefaultAndValidate(t *testing.T) {
	t.Parallel()
	if err := workspace.DefaultConfig().Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate(): %v", err)
	}
	for _, valid := range []string{
		"",
		"   ",
		"https://releases.example.test/cli",
		"https://releases.example.test/cli/",
		"http://127.0.0.1:19000/cli",
		"http://localhost:19000",
	} {
		cfg := workspace.Config{ClientDownloadBaseURL: valid}
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate(%q) failed: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"http://releases.example.test/cli",
		"ftp://releases.example.test/cli",
		"https://user:pass@releases.example.test/cli",
		"https://releases.example.test/cli?a=1",
		"https://releases.example.test/cli#frag",
		"https://releases.example.test/memoh/../cli",
	} {
		cfg := workspace.Config{ClientDownloadBaseURL: invalid}
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate(%q) succeeded, want error", invalid)
		}
	}
}
