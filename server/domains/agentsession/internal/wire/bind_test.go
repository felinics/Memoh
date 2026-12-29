package wire

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestWireModelUsesBindingOrValidatesDirectRequest(t *testing.T) {
	t.Parallel()
	target := domain.ResolvedTarget{
		Endpoint: domain.ResolvedEndpoint{DefaultModel: "default"},
		Models:   []llm.ModelSpec{{ID: "default"}, {ID: "chosen", ContextWindow: new(int64(32768))}},
	}
	if id, err := validateNonEmptyModel("chosen", target); err != nil || id != "chosen" {
		t.Fatalf("direct probe of small model = %q, %v", id, err)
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

func TestSanitizeErrorMessageTruncatesByRune(t *testing.T) {
	t.Parallel()
	raw := "  " + strings.Repeat("世", maxErrorMessageLen+10) + "\n\tignored  "
	got := sanitizeErrorMessage(raw)
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) != maxErrorMessageLen {
		t.Fatalf("sanitizeErrorMessage rune count = %d (valid=%v), want %d", utf8.RuneCountInString(got), utf8.ValidString(got), maxErrorMessageLen)
	}
}
