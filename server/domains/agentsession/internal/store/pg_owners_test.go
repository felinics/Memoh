package store

import (
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestConversationTitleRespectsSessionType(t *testing.T) {
	t.Parallel()
	const child = domain.SessionTypeSubagent
	for _, name := range []string{" ", "first\nsecond", "first\rsecond", "bad\x00", "\xff", strings.Repeat("x", 201)} {
		_, err := normalizeConversationTitle(child, name)
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	}
	name := strings.Repeat("\u00e9", 200)
	if got, err := normalizeConversationTitle(child, " "+name+" "); err != nil || got != name {
		t.Fatalf("child name: %q, %v", got, err)
	}
	for _, title := range []string{"", "first\nsecond"} {
		if got, err := normalizeConversationTitle(domain.SessionTypeRoot, " "+title+" "); err != nil || got != title {
			t.Fatalf("root title: %q, %v", got, err)
		}
	}
}
