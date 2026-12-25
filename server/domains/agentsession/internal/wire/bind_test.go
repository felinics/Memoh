package wire

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestWireModelUsesBindingOrValidatesDirectRequest(t *testing.T) {
	t.Parallel()
	target := domain.ResolvedTarget{
		Endpoint: domain.ResolvedEndpoint{DefaultModel: "default"},
		Models:   []llm.ModelSpec{{ID: "default"}, {ID: "chosen"}},
	}
	if id, err := validateNonEmptyModel("", target); err != nil || id != "default" {
		t.Fatalf("direct default = %q, %v", id, err)
	}
	if _, err := validateNonEmptyModel("missing", target); err == nil {
		t.Fatal("direct request ignored the catalog")
	}
	if _, err := target.BindModel("chosen"); err != nil {
		t.Fatal(err)
	}
	target.Models = target.Models[:1]
	if id, err := validateNonEmptyModel("chosen", target); err != nil || id != "chosen" {
		t.Fatalf("wire reselected the bound model: %q, %v", id, err)
	}
	if _, err := validateNonEmptyModel("default", target); err == nil {
		t.Fatal("another catalog row replaced the bound model")
	}
}
