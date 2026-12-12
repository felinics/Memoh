package redistest

import (
	"context"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/redis"
)

var _ redis.RateLimiter = (*FakeRateLimiter)(nil)

// FakeRateLimiter is a thread-safe in-memory redis.RateLimiter fake for deterministic tests.
type FakeRateLimiter struct {
	mu      sync.Mutex
	calls   int
	lastKey string
	// Allowed reports whether Allow permits requests when Err is nil.
	Allowed bool
	// RetryAfter is returned on denied decisions when Allowed is false.
	RetryAfter time.Duration
	// Err optionally causes Allow to return an error instead of a rate-limit decision.
	Err error
}

// NewFakeRateLimiter constructs a FakeRateLimiter with its initial Allowed decision set to allow.
func NewFakeRateLimiter(allow bool) *FakeRateLimiter {
	return &FakeRateLimiter{Allowed: allow}
}

// Allow records the evaluation key and returns either the configured Err or a RateLimitResult.
func (f *FakeRateLimiter) Allow(_ context.Context, key string, limit int64, _ time.Duration) (redis.RateLimitResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++
	f.lastKey = key
	if f.Err != nil {
		return redis.RateLimitResult{}, f.Err
	}
	if f.Allowed {
		return redis.RateLimitResult{
			Allowed:   true,
			Remaining: max(limit, 0),
		}, nil
	}
	return redis.RateLimitResult{
		Allowed:    false,
		Remaining:  0,
		RetryAfter: f.RetryAfter,
	}, nil
}

// SetAllow updates the Allowed decision in a concurrency-safe manner.
func (f *FakeRateLimiter) SetAllow(allow bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Allowed = allow
}

// SetErr updates the injected error in a concurrency-safe manner.
func (f *FakeRateLimiter) SetErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Err = err
}

// Calls returns the total number of Allow invocations recorded since construction or Reset.
func (f *FakeRateLimiter) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// LastKey returns the most recent rate-limit key passed to Allow.
func (f *FakeRateLimiter) LastKey() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastKey
}

// Reset clears the recorded call count and last key without modifying Allowed, RetryAfter, or Err.
func (f *FakeRateLimiter) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = 0
	f.lastKey = ""
}
