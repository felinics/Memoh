package process

import (
	"context"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// SpawnContext forwards identity and cancellation during admission without
// letting a long-lived process retain the HTTP request's other values.
func SpawnContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, nil, err
	}
	base := authctx.WithContext(context.Background(), ac)
	var start context.Context
	var cancel context.CancelFunc
	if deadline, ok := ctx.Deadline(); ok {
		start, cancel = context.WithDeadline(base, deadline)
	} else {
		start, cancel = context.WithCancel(base)
	}
	stop := context.AfterFunc(ctx, cancel)
	// AfterFunc runs asynchronously, even for an already canceled request.
	if err = ctx.Err(); err != nil {
		stop()
		cancel()
		return nil, nil, err
	}
	return start, func() { stop(); cancel() }, nil
}
