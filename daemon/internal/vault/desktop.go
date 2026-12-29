//go:build darwin || windows

package vault

import (
	"context"
	"crypto/rand"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const credentialService = "ai.memoh.client.workspace"

// Exercise the real add, read and delete operations before spending a one-time
// code. This random test value has no server-side registration or authority.
func available(ctx context.Context) error {
	probe := Target{key: "probe-" + rand.Text()}
	token, _, _, err := crypto.GenerateStructuredToken("mc_wk_probe", 0)
	if err != nil || probe.Store(ctx, token) != nil {
		return ErrUnavailable
	}
	got, err := probe.Load(ctx)
	if probe.Remove(context.WithoutCancel(ctx)) != nil || err != nil || got != token || ctx.Err() != nil {
		return ErrUnavailable
	}
	return nil
}
