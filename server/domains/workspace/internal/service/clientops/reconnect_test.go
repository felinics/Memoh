package clientops

import (
	"context"
	"errors"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestCheckClientPatchMarksPostClaimFailureOutcomeUnknown(t *testing.T) {
	t.Parallel()
	a, p, req := pendingPatch()
	h := a.holder(t)
	calls := 0
	err := h.CheckClientPatch(t.Context(), p.call, p.access, p.workspace, req, func(context.Context) error {
		calls++
		if calls == 2 {
			return public.ErrWorkspaceOffline
		}
		return nil
	})
	if !errors.Is(err, public.ErrOutcomeUnknown) || a.claims != 1 {
		t.Fatalf("post-claim check failure = %v (claims=%d), want ErrOutcomeUnknown", err, a.claims)
	}
}
