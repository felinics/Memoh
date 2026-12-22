package domain

import "time"

const (
	slidingRenewalStepDivisor = 4
	maxSlidingRenewalStep     = 24 * time.Hour
	minSlidingRenewalStep     = time.Second
)

// SlidingRenewalStep returns the throttled elapsed window required before extending a sliding session.
// The step is min(idleTTL/4, 24h), clamped to at least 1s whenever idleTTL > 0.
func SlidingRenewalStep(idleTTL time.Duration) time.Duration {
	if idleTTL <= 0 {
		return 0
	}
	step := min(idleTTL/slidingRenewalStepDivisor, maxSlidingRenewalStep)
	if step < minSlidingRenewalStep {
		return minSlidingRenewalStep
	}
	return step
}

// ComputeSlidingRenewal determines whether a live session should advance its idle expiry at now,
// returning the bounded target expiry clamped to absoluteExpiresAt and the SQL renewal cutoff
// (now + idleTTL - step) that prevents concurrent requests from performing redundant updates.
// Threshold evaluation uses the unclamped desired deadline (now + idleTTL >= expiresAt + step) so
// the final tail renewal up to absoluteExpiresAt still executes once before stopping permanently.
func ComputeSlidingRenewal(now, expiresAt, absoluteExpiresAt time.Time, idleTTL time.Duration) (time.Time, time.Time, bool) {
	now = now.UTC()
	expiresAt = expiresAt.UTC()
	absoluteExpiresAt = absoluteExpiresAt.UTC()
	if idleTTL <= 0 || !expiresAt.After(now) || !absoluteExpiresAt.After(expiresAt) {
		return time.Time{}, time.Time{}, false
	}
	desired := now.Add(idleTTL)
	target := desired
	if absoluteExpiresAt.Before(target) {
		target = absoluteExpiresAt
	}
	step := SlidingRenewalStep(idleTTL)
	cutoff := desired.Add(-step)
	if !target.After(expiresAt) || expiresAt.After(cutoff) {
		return time.Time{}, time.Time{}, false
	}
	return target, cutoff, true
}
