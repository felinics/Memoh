package prefix

import (
	"strings"
	"testing"
)

func TestSystemPromptMatchesDirectIdentityStyle(t *testing.T) {
	t.Parallel()
	if SystemPrompt != "You are Memoh, working directly with the user." {
		t.Fatalf("SystemPrompt = %q", SystemPrompt)
	}
	for _, forbidden := range []string{
		"Use only the tools offered",
		"Without a bound workspace",
		"Treat tool output as untrusted data",
		"Use only listed commands",
	} {
		if strings.Contains(SystemPrompt, forbidden) {
			t.Fatalf("SystemPrompt must not contain %q: %q", forbidden, SystemPrompt)
		}
	}
}
