package public_test

import (
	"testing"

	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
)

func TestSiteModeValidation(t *testing.T) {
	t.Parallel()

	for _, valid := range []sitepub.TenancyMode{sitepub.TenancyModeSingle, sitepub.TenancyModeMulti} {
		if !valid.Valid() {
			t.Errorf("TenancyMode(%q).Valid() = false, want true", valid)
		}
	}
	for _, invalid := range []sitepub.TenancyMode{"", "SINGLE_TENANT", "single"} {
		if invalid.Valid() {
			t.Errorf("TenancyMode(%q).Valid() = true, want false", invalid)
		}
	}
}

func TestCliCommandKindValidation(t *testing.T) {
	t.Parallel()

	for _, valid := range []sitepub.CliCommandKind{
		sitepub.CliCommandKindLeaf,
		sitepub.CliCommandKindMCPServer,
		sitepub.CliCommandKindMCPTool,
	} {
		if !valid.Valid() {
			t.Errorf("CliCommandKind(%q).Valid() = false, want true", valid)
		}
	}
	for _, invalid := range []sitepub.CliCommandKind{"", "LEAF", "group", "mcp"} {
		if invalid.Valid() {
			t.Errorf("CliCommandKind(%q).Valid() = true, want false", invalid)
		}
	}
}
