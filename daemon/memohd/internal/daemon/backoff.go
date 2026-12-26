package daemon

import (
	"context"
	"math/rand/v2"
	"time"
)

const (
	// maxRetryDelay bounds the wait between attempts.
	maxRetryDelay = time.Minute
	// stableAfter is how many redial delays a connection must last to count
	// as accepted by the server.
	stableAfter = 10
	// maxReportedEvents bounds the pending and, separately, the quarantined
	// events in one Hello, because the server refuses an oversized one.
	maxReportedEvents = 10_000
)

// backoff doubles the wait after every attempt up to maxRetryDelay, and
// randomizes it so that daemons do not return to a restarted server at once.
type backoff struct {
	base     time.Duration
	attempts int
}

func (d *Daemon) newBackoff() *backoff { return &backoff{base: d.cfg.RedialDelay} }

// next returns a delay between half of and the whole current step.
func (b *backoff) next() time.Duration {
	step := b.base
	for range b.attempts {
		if step >= maxRetryDelay {
			break
		}
		step *= 2
	}
	b.attempts++
	step = min(step, maxRetryDelay)
	return step/2 + rand.N(step/2+1) //nolint:gosec // G404: jitter needs no unpredictable source.
}

func (b *backoff) reset() { b.attempts = 0 }

// wait sleeps for the next delay or until ctx ends.
func (b *backoff) wait(ctx context.Context) error {
	timer := time.NewTimer(b.next())
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
