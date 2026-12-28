package clientops

import (
	"context"
	"errors"
	"slices"
	"testing"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
)

type claimRecordingAuthority struct {
	sessionpub.ClientAuthority
	order    []string
	claimErr error
	claims   int
}

type combinedStartAuthority struct {
	*startAuthority
	claims *claimRecordingAuthority
}

func (a *claimRecordingAuthority) ClaimDispatch(_ context.Context, _ sessionpub.Invocation) error {
	a.claims++
	a.order = append(a.order, "claim")
	return a.claimErr
}

func TestClaimOnceVerifiesBeforeClaimingAndStopsOnVerifyFailure(t *testing.T) {
	t.Parallel()
	auth := &claimRecordingAuthority{}
	h := New(nil, nil, auth)
	defer h.Drain()

	a, _, _ := pendingStart()
	reqInv := a.request.Invocation
	verifyOK := func(context.Context) error {
		auth.order = append(auth.order, "verify")
		return nil
	}
	if err := h.claimOnce(reqInv, verifyOK)(t.Context()); err != nil {
		t.Fatalf("claimOnce: %v", err)
	}
	if !slices.Equal(auth.order, []string{"verify", "claim"}) || auth.claims != 1 {
		t.Fatalf("order=%v claims=%d, want [verify claim] and 1", auth.order, auth.claims)
	}

	auth.order = nil
	auth.claims = 0
	verifyErr := errors.New("stale invocation")
	verifyFail := func(context.Context) error {
		auth.order = append(auth.order, "verify")
		return verifyErr
	}
	if err := h.claimOnce(reqInv, verifyFail)(t.Context()); !errors.Is(err, verifyErr) {
		t.Fatalf("claimOnce error = %v, want %v", err, verifyErr)
	}
	if !slices.Equal(auth.order, []string{"verify"}) || auth.claims != 0 {
		t.Fatalf("verify failure must not claim: order=%v claims=%d", auth.order, auth.claims)
	}
}

func TestCheckClientStartVerifiesWithoutClaiming(t *testing.T) {
	t.Parallel()
	a, cmd, attempt := pendingStart()
	auth := &claimRecordingAuthority{}
	h := New(nil, nil, &combinedStartAuthority{startAuthority: a, claims: auth})
	defer h.Drain()
	err := h.CheckClientStart(t.Context(), a.request, cmd, func(context.Context) (domain.Execution, error) {
		return attempt, nil
	})
	if err != nil {
		t.Fatalf("CheckClientStart: %v", err)
	}
	if auth.claims != 0 {
		t.Fatalf("holder CheckClientStart claimed %d times, want 0", auth.claims)
	}
}

func (c *combinedStartAuthority) ClaimDispatch(ctx context.Context, inv sessionpub.Invocation) error {
	return c.claims.ClaimDispatch(ctx, inv)
}
