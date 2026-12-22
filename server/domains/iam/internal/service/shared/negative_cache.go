package shared

import (
	"context"
	"time"
)

// NegativeCache is a minimal short-lived negative-lookup cache for shedding invalid-credential DB traffic.
type NegativeCache interface {
	IsMissing(ctx context.Context, key string) bool
	MarkMissing(ctx context.Context, key string, ttl time.Duration)
}
