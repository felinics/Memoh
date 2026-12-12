package template_test

import (
	"strings"
	"testing"

	template "github.com/felinics/memoh/v2/server/domains/_template"
)

func TestConfigDefaultAndValidate(t *testing.T) {
	t.Parallel()

	cfg := template.DefaultConfig()
	if cfg.MaxItemsPerTeam <= 0 {
		t.Fatalf("DefaultConfig().MaxItemsPerTeam = %d, want > 0", cfg.MaxItemsPerTeam)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() unexpected error: %v", err)
	}

	for _, bad := range []int{0, -1, -100} {
		invalid := template.Config{MaxItemsPerTeam: bad}
		err := invalid.Validate()
		if err == nil {
			t.Fatalf("Config{MaxItemsPerTeam: %d}.Validate() expected error, got nil", bad)
		}
		if !strings.Contains(err.Error(), "max_items_per_team") {
			t.Fatalf("unexpected validation error for %d: %v", bad, err)
		}
	}
}
