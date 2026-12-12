package redis

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/go-redis/redis_rate/v10"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	maxRateLimitTrackedKeys  = 4096
	maxExpiredPrunePerInsert = 4
	redisScopeName           = "github.com/felinics/memoh/v2/server/kernel/redis"
	metricRateLimitDecision  = "ratelimit.decisions"
	metricUnitDecision       = "{decision}"
	attrBucket               = "bucket"
	attrOutcome              = "outcome"
	outcomeAllowed           = "allowed"
	outcomeThrottled         = "throttled"
	outcomeError             = "error"
	unknownBucket            = "unknown"
)

// RateLimitResult reports the outcome of a single rate-limit evaluation.
type RateLimitResult struct {
	// Allowed reports whether the request is permitted within the rate limit.
	Allowed bool
	// Remaining estimates the remaining request allowance in the current window.
	Remaining int64
	// RetryAfter advises how long a rejected caller should wait before retrying.
	RetryAfter time.Duration
}

// RateLimiter evaluates per-key GCRA rate limits over a sliding period.
type RateLimiter interface {
	// Allow consumes one token from key under the limit per window quota.
	Allow(ctx context.Context, key string, limit int64, window time.Duration) (RateLimitResult, error)
}

type memoryRateLimitEntry struct {
	key   string
	tat   time.Time
	index int
}

type memoryRateLimitHeap []*memoryRateLimitEntry

// MemoryRateLimiter is a bounded, thread-safe in-memory GCRA RateLimiter for single-node
// deployments without Redis and offline unit tests.
type MemoryRateLimiter struct {
	mu         sync.Mutex
	entries    map[string]*memoryRateLimitEntry
	expiryHeap memoryRateLimitHeap
	maxKeys    int
	nowFunc    func() time.Time
	decisions  metric.Int64Counter
}

type redisRateLimiter struct {
	client    *Client
	limiter   *redis_rate.Limiter
	decisions metric.Int64Counter
	logger    *slog.Logger
}

// NewRateLimiter constructs a Redis GCRA RateLimiter backed by go-redis/redis_rate/v10 and prefixed via client.Key.
// When client is nil (such as in offline unit tests), an in-memory GCRA fallback limiter is returned.
func NewRateLimiter(client *Client) RateLimiter {
	var mp metric.MeterProvider
	if client != nil {
		mp = client.meterProvider
	}
	return NewRateLimiterWithMeterProvider(client, mp)
}

// NewRateLimiterWithMeterProvider constructs a RateLimiter with an explicit OTel MeterProvider for ratelimit.decisions.
func NewRateLimiterWithMeterProvider(client *Client, mp metric.MeterProvider) RateLimiter {
	if client == nil || client.Raw() == nil {
		return NewMemoryRateLimiterWithMeterProvider(mp)
	}
	return &redisRateLimiter{
		client:    client,
		limiter:   redis_rate.NewLimiter(client.Raw()),
		decisions: newRateLimitDecisionCounter(mp),
		logger:    client.logger,
	}
}

// NewMemoryRateLimiter constructs an in-memory GCRA RateLimiter using wall-clock time.
func NewMemoryRateLimiter() *MemoryRateLimiter {
	return NewMemoryRateLimiterWithClock(time.Now)
}

// NewMemoryRateLimiterWithMeterProvider constructs an in-memory GCRA RateLimiter wired to mp.
func NewMemoryRateLimiterWithMeterProvider(mp metric.MeterProvider) *MemoryRateLimiter {
	return &MemoryRateLimiter{
		entries:   make(map[string]*memoryRateLimitEntry),
		maxKeys:   maxRateLimitTrackedKeys,
		nowFunc:   time.Now,
		decisions: newRateLimitDecisionCounter(mp),
	}
}

// NewMemoryRateLimiterWithClock constructs an in-memory GCRA RateLimiter with an injectable clock for deterministic tests.
func NewMemoryRateLimiterWithClock(nowFunc func() time.Time) *MemoryRateLimiter {
	if nowFunc == nil {
		nowFunc = time.Now
	}
	return &MemoryRateLimiter{
		entries:   make(map[string]*memoryRateLimitEntry),
		maxKeys:   maxRateLimitTrackedKeys,
		nowFunc:   nowFunc,
		decisions: newRateLimitDecisionCounter(nil),
	}
}

// Allow evaluates a single GCRA cell arrival in memory with identical burst/recovery semantics to redis_rate/v10.
func (m *MemoryRateLimiter) Allow(ctx context.Context, key string, limit int64, window time.Duration) (RateLimitResult, error) {
	if err := validateRateLimitArgs(key, limit, window); err != nil {
		return RateLimitResult{}, err
	}

	emissionInterval := time.Duration(float64(window) / float64(limit))
	if emissionInterval <= 0 {
		emissionInterval = time.Nanosecond
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.nowFunc()
	var tat time.Time
	if entry, ok := m.entries[key]; ok {
		tat = entry.tat
	}
	if now.After(tat) {
		tat = now
	}

	newTAT := tat.Add(emissionInterval)
	allowAt := newTAT.Add(-window)
	if now.Before(allowAt) {
		recordRateLimitDecision(ctx, m.decisions, key, outcomeThrottled)
		return RateLimitResult{
			Allowed:    false,
			Remaining:  0,
			RetryAfter: allowAt.Sub(now),
		}, nil
	}

	m.setEntryLocked(key, newTAT, now)
	remaining := max(int64(window-newTAT.Sub(now))/int64(emissionInterval), 0)
	recordRateLimitDecision(ctx, m.decisions, key, outcomeAllowed)
	return RateLimitResult{
		Allowed:    true,
		Remaining:  remaining,
		RetryAfter: 0,
	}, nil
}

func (m *MemoryRateLimiter) setEntryLocked(key string, newTAT, now time.Time) {
	if m.entries == nil {
		m.entries = make(map[string]*memoryRateLimitEntry)
	}
	if entry, exists := m.entries[key]; exists {
		entry.tat = newTAT
		heap.Fix(&m.expiryHeap, entry.index)
		return
	}
	m.pruneExpiredLocked(now, maxExpiredPrunePerInsert)
	capKeys := m.maxKeys
	if capKeys <= 0 {
		capKeys = maxRateLimitTrackedKeys
	}
	for len(m.entries) >= capKeys && len(m.expiryHeap) > 0 {
		m.popRootLocked()
	}
	entry := &memoryRateLimitEntry{key: key, tat: newTAT}
	heap.Push(&m.expiryHeap, entry)
	m.entries[key] = entry
}

func (m *MemoryRateLimiter) pruneExpiredLocked(now time.Time, budget int) {
	for range budget {
		if len(m.expiryHeap) == 0 || m.expiryHeap[0].tat.After(now) {
			return
		}
		m.popRootLocked()
	}
}

func (m *MemoryRateLimiter) popRootLocked() {
	raw := heap.Pop(&m.expiryHeap)
	if evicted, ok := raw.(*memoryRateLimitEntry); ok && evicted != nil {
		delete(m.entries, evicted.key)
	}
}

func (h *memoryRateLimitHeap) Len() int           { return len(*h) }
func (h *memoryRateLimitHeap) Less(i, j int) bool { return (*h)[i].tat.Before((*h)[j].tat) }
func (h *memoryRateLimitHeap) Swap(i, j int) {
	(*h)[i], (*h)[j] = (*h)[j], (*h)[i]
	(*h)[i].index = i
	(*h)[j].index = j
}

func (h *memoryRateLimitHeap) Push(x any) {
	entry, ok := x.(*memoryRateLimitEntry)
	if !ok || entry == nil {
		return
	}
	entry.index = len(*h)
	*h = append(*h, entry)
}

func (h *memoryRateLimitHeap) Pop() any {
	old := *h
	n := len(old)
	entry := old[n-1]
	old[n-1] = nil
	entry.index = -1
	*h = old[:n-1]
	return entry
}

func (r *redisRateLimiter) Allow(ctx context.Context, key string, limit int64, window time.Duration) (RateLimitResult, error) {
	if err := validateRateLimitArgs(key, limit, window); err != nil {
		return RateLimitResult{}, err
	}
	bounded := int(min(limit, int64(math.MaxInt32)))
	res, err := r.limiter.Allow(ctx, r.client.Key(key), redis_rate.Limit{
		Rate:   bounded,
		Burst:  bounded,
		Period: window,
	})
	if err != nil {
		recordRateLimitDecision(ctx, r.decisions, key, outcomeError)
		if r.logger != nil {
			r.logger.WarnContext(ctx, "redis_ratelimit_fallback",
				slog.String("bucket", rateLimitBucket(key)),
				slog.String("error", err.Error()),
			)
		}
		return RateLimitResult{}, err
	}
	retryAfter := max(res.RetryAfter, 0)
	allowed := res.Allowed > 0
	outcome := outcomeThrottled
	if allowed {
		outcome = outcomeAllowed
	}
	recordRateLimitDecision(ctx, r.decisions, key, outcome)
	return RateLimitResult{
		Allowed:    allowed,
		Remaining:  max(int64(res.Remaining), 0),
		RetryAfter: retryAfter,
	}, nil
}

func newRateLimitDecisionCounter(mp metric.MeterProvider) metric.Int64Counter {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	c, err := mp.Meter(redisScopeName).Int64Counter(
		metricRateLimitDecision,
		metric.WithUnit(metricUnitDecision),
		metric.WithDescription("Count of rate-limit evaluations by bucket and outcome."),
	)
	if err != nil {
		otel.Handle(fmt.Errorf("redis: create ratelimit decisions counter: %w", err))
		return nil
	}
	return c
}

func recordRateLimitDecision(ctx context.Context, counter metric.Int64Counter, key, outcome string) {
	if counter == nil || ctx == nil {
		return
	}
	counter.Add(
		ctx,
		1,
		metric.WithAttributes(
			attribute.String(attrBucket, rateLimitBucket(key)),
			attribute.String(attrOutcome, outcome),
		),
	)
}

func rateLimitBucket(key string) string {
	bucket, _, _ := strings.Cut(strings.TrimSpace(key), ":")
	if bucket == "" {
		return unknownBucket
	}
	return bucket
}

func validateRateLimitArgs(key string, limit int64, window time.Duration) error {
	if strings.TrimSpace(key) == "" {
		return errors.New("redis: rate limit key must not be empty")
	}
	if limit <= 0 {
		return errors.New("redis: rate limit must be positive")
	}
	if window <= 0 {
		return errors.New("redis: rate limit window must be positive")
	}
	return nil
}
