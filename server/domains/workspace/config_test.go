package workspace_test

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace"
)

func TestConfigDefaultAndValidate(t *testing.T) {
	if err := workspace.DefaultConfig().Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate(): %v", err)
	}
}
