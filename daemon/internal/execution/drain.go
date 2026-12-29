package execution

import "context"

// Drain waits for supervisors and local result writes without signaling the
// processes. The caller must stop dispatch and join all request handlers first.
// Only cancellation of the daemon itself invokes normal shutdown policy.
func (m *Manager) Drain(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { m.Close(ctx) })
	defer stop()
	m.work.Wait()
	return ctx.Err()
}
