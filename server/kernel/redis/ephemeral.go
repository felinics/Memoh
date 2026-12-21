package redis

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/redis/rueidis"
)

const defaultMaxInMemoryEphemeral = 4096

var (
	// ErrInvalidTTL indicates a non-positive TTL was supplied to EphemeralStore.
	ErrInvalidTTL = errors.New("redis: ephemeral ttl must be positive")
	// ErrInvalidKey indicates an empty key was supplied to EphemeralStore.
	ErrInvalidKey = errors.New("redis: ephemeral key must be non-empty")
	// ErrEphemeralStoreNotConfigured indicates a nil *EphemeralStore receiver was invoked.
	ErrEphemeralStoreNotConfigured = errors.New("redis: ephemeral store is nil")

	// deleteIfEqualScript atomically deletes KEYS[1] only when its current byte value equals ARGV[1].
	deleteIfEqualScript = rueidis.NewLuaScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("DEL", KEYS[1])
end
return 0
`)

	// incrWithTTLScript atomically increments KEYS[1] and ensures a millisecond TTL exists without extending an existing one.
	incrWithTTLScript = rueidis.NewLuaScript(`
local n = redis.call("INCR", KEYS[1])
redis.call("PEXPIRE", KEYS[1], ARGV[1], "NX")
return n
`)
)

// EphemeralStoreOption customizes EphemeralStore construction.
type EphemeralStoreOption func(*EphemeralStore)

type inMemEntry struct {
	key       string
	value     []byte
	expiresAt time.Time
	index     int
}

type inMemExpiryHeap []*inMemEntry

// EphemeralStore is a thin, domain-agnostic short-TTL KV wrapper over Redis commands
// (SET, SET NX, GET, GETDEL, DEL, and single-key atomic Lua scripts for INCR+PEXPIRE NX and
// compare-and-delete), falling back to a bounded in-process map when Redis is unconfigured
// in single-node OSS deployments.
type EphemeralStore struct {
	client      *Client
	nowFn       func() time.Time
	maxInMemory int

	mu         sync.Mutex
	items      map[string]*inMemEntry
	expiryHeap inMemExpiryHeap
}

// WithEphemeralClock overrides the clock used for in-memory TTL expiry.
func WithEphemeralClock(nowFn func() time.Time) EphemeralStoreOption {
	return func(s *EphemeralStore) {
		if nowFn != nil {
			s.nowFn = nowFn
		}
	}
}

// WithEphemeralMaxInMemory bounds the number of entries retained in the zero-Redis in-process fallback map.
func WithEphemeralMaxInMemory(maxEntries int) EphemeralStoreOption {
	return func(s *EphemeralStore) {
		if maxEntries > 0 {
			s.maxInMemory = maxEntries
		}
	}
}

// NewEphemeralStore constructs an EphemeralStore backed by client (falling back to a bounded
// in-memory map when client is nil or uninitialized).
func NewEphemeralStore(client *Client, opts ...EphemeralStoreOption) *EphemeralStore {
	s := &EphemeralStore{
		client:      client,
		nowFn:       func() time.Time { return time.Now().UTC() },
		maxInMemory: defaultMaxInMemoryEphemeral,
		items:       make(map[string]*inMemEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Set writes value at key with ttl, overwriting any existing entry.
// On Redis, sub-millisecond positive TTLs are clamped to 1ms.
func (s *EphemeralStore) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if s == nil {
		return ErrEphemeralStoreNotConfigured
	}
	if err := validateKeyTTL(key, ttl); err != nil {
		return err
	}
	if s.useRedis() {
		rc, err := s.client.ensureClient(ctx)
		if err != nil {
			return err
		}
		return rc.Do(ctx, rc.B().Set().Key(s.client.Key(key)).Value(string(value)).Px(max(ttl, time.Millisecond)).Build()).Error()
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setInMemLocked(key, bytes.Clone(value), now.Add(ttl), now)
	return nil
}

// SetNX atomically writes value at key with ttl only if key does not currently exist.
// On Redis, sub-millisecond positive TTLs are clamped to 1ms.
func (s *EphemeralStore) SetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error) {
	if s == nil {
		return false, ErrEphemeralStoreNotConfigured
	}
	if err := validateKeyTTL(key, ttl); err != nil {
		return false, err
	}
	if s.useRedis() {
		rc, err := s.client.ensureClient(ctx)
		if err != nil {
			return false, err
		}
		err = rc.Do(ctx, rc.B().Set().Key(s.client.Key(key)).Value(string(value)).Nx().Px(max(ttl, time.Millisecond)).Build()).Error()
		if rueidis.IsRedisNil(err) {
			return false, nil
		}
		return err == nil, err
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.items[key]; ok && cur.expiresAt.After(now) {
		return false, nil
	}
	s.setInMemLocked(key, bytes.Clone(value), now.Add(ttl), now)
	return true, nil
}

// Get reads the live value stored at key without consuming it.
func (s *EphemeralStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if s == nil {
		return nil, false, ErrEphemeralStoreNotConfigured
	}
	if key == "" {
		return nil, false, ErrInvalidKey
	}
	if s.useRedis() {
		rc, err := s.client.ensureClient(ctx)
		if err != nil {
			return nil, false, err
		}
		val, err := rc.Do(ctx, rc.B().Get().Key(s.client.Key(key)).Build()).AsBytes()
		if rueidis.IsRedisNil(err) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		return val, true, nil
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.items[key]
	if !ok || !e.expiresAt.After(now) {
		if ok {
			s.deleteInMemLocked(e)
		}
		return nil, false, nil
	}
	return bytes.Clone(e.value), true, nil
}

// GetDel atomically reads and deletes key for single-use ceremonies.
func (s *EphemeralStore) GetDel(ctx context.Context, key string) ([]byte, bool, error) {
	if s == nil {
		return nil, false, ErrEphemeralStoreNotConfigured
	}
	if key == "" {
		return nil, false, ErrInvalidKey
	}
	if s.useRedis() {
		rc, err := s.client.ensureClient(ctx)
		if err != nil {
			return nil, false, err
		}
		val, err := rc.Do(ctx, rc.B().Getdel().Key(s.client.Key(key)).Build()).AsBytes()
		if rueidis.IsRedisNil(err) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		return val, true, nil
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.items[key]
	if !ok {
		return nil, false, nil
	}
	s.deleteInMemLocked(e)
	if !e.expiresAt.After(now) {
		return nil, false, nil
	}
	return bytes.Clone(e.value), true, nil
}

// Delete unconditionally removes key.
func (s *EphemeralStore) Delete(ctx context.Context, key string) error {
	if s == nil {
		return ErrEphemeralStoreNotConfigured
	}
	if key == "" {
		return ErrInvalidKey
	}
	if s.useRedis() {
		rc, err := s.client.ensureClient(ctx)
		if err != nil {
			return err
		}
		return rc.Do(ctx, rc.B().Del().Key(s.client.Key(key)).Build()).Error()
	}
	s.mu.Lock()
	if e, ok := s.items[key]; ok {
		s.deleteInMemLocked(e)
	}
	s.mu.Unlock()
	return nil
}

// IncrWithTTL atomically increments an integer counter at key and attaches ttl if none exists
// using a single-key Lua script (INCR + PEXPIRE NX, clamped to at least 1ms on Redis).
func (s *EphemeralStore) IncrWithTTL(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	if s == nil {
		return 0, ErrEphemeralStoreNotConfigured
	}
	if err := validateKeyTTL(key, ttl); err != nil {
		return 0, err
	}
	if s.useRedis() {
		return s.incrWithTTLRedis(ctx, key, ttl)
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.items[key]; ok && cur.expiresAt.After(now) {
		val, err := strconv.ParseInt(string(cur.value), 10, 64)
		if err != nil {
			return 0, errors.New("redis: value is not an integer or out of range")
		}
		next := val + 1
		cur.value = strconv.AppendInt(nil, next, 10)
		return next, nil
	}
	s.setInMemLocked(key, []byte("1"), now.Add(ttl), now)
	return 1, nil
}

// DeleteIfEqual atomically deletes key only when its current byte value equals expected.
// Returns true when key matched and was deleted.
func (s *EphemeralStore) DeleteIfEqual(ctx context.Context, key string, expected []byte) (bool, error) {
	if s == nil {
		return false, ErrEphemeralStoreNotConfigured
	}
	if key == "" {
		return false, ErrInvalidKey
	}
	if s.useRedis() {
		return s.deleteIfEqualRedis(ctx, key, expected)
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.items[key]
	if !ok || !e.expiresAt.After(now) {
		if ok {
			s.deleteInMemLocked(e)
		}
		return false, nil
	}
	if !bytes.Equal(e.value, expected) {
		return false, nil
	}
	s.deleteInMemLocked(e)
	return true, nil
}

func (s *EphemeralStore) incrWithTTLRedis(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	rc, err := s.client.ensureClient(ctx)
	if err != nil {
		return 0, err
	}
	ttlMs := strconv.FormatInt(max(ttl, time.Millisecond).Milliseconds(), 10)
	return incrWithTTLScript.Exec(
		ctx,
		rc,
		[]string{s.client.Key(key)},
		[]string{ttlMs},
	).AsInt64()
}

func (s *EphemeralStore) deleteIfEqualRedis(ctx context.Context, key string, expected []byte) (bool, error) {
	rc, err := s.client.ensureClient(ctx)
	if err != nil {
		return false, err
	}
	n, err := deleteIfEqualScript.Exec(
		ctx,
		rc,
		[]string{s.client.Key(key)},
		[]string{string(expected)},
	).AsInt64()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *EphemeralStore) useRedis() bool {
	return s != nil && s.client.Enabled()
}

func (s *EphemeralStore) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (s *EphemeralStore) effectiveMaxInMemory() int {
	if s.maxInMemory > 0 {
		return s.maxInMemory
	}
	return defaultMaxInMemoryEphemeral
}

func (s *EphemeralStore) setInMemLocked(key string, value []byte, expiresAt, now time.Time) {
	if s.items == nil {
		s.items = make(map[string]*inMemEntry)
	}
	if cur, exists := s.items[key]; exists {
		cur.value = value
		cur.expiresAt = expiresAt
		heap.Fix(&s.expiryHeap, cur.index)
		return
	}
	s.evictLocked(now)
	entry := &inMemEntry{
		key:       key,
		value:     value,
		expiresAt: expiresAt,
	}
	heap.Push(&s.expiryHeap, entry)
	s.items[key] = entry
}

func (s *EphemeralStore) deleteInMemLocked(entry *inMemEntry) {
	delete(s.items, entry.key)
	if entry.index >= 0 && entry.index < len(s.expiryHeap) {
		heap.Remove(&s.expiryHeap, entry.index)
	}
}

func (s *EphemeralStore) evictLocked(now time.Time) {
	for len(s.expiryHeap) > 0 && !s.expiryHeap[0].expiresAt.After(now) {
		s.popOldestLocked()
	}
	maxEntries := s.effectiveMaxInMemory()
	for len(s.items) >= maxEntries && len(s.expiryHeap) > 0 {
		s.popOldestLocked()
	}
}

func (s *EphemeralStore) popOldestLocked() {
	if evicted, ok := heap.Pop(&s.expiryHeap).(*inMemEntry); ok && evicted != nil {
		delete(s.items, evicted.key)
	}
}

func (h *inMemExpiryHeap) Len() int           { return len(*h) }
func (h *inMemExpiryHeap) Less(i, j int) bool { return (*h)[i].expiresAt.Before((*h)[j].expiresAt) }
func (h *inMemExpiryHeap) Swap(i, j int) {
	(*h)[i], (*h)[j] = (*h)[j], (*h)[i]
	(*h)[i].index = i
	(*h)[j].index = j
}

func (h *inMemExpiryHeap) Push(x any) {
	entry, ok := x.(*inMemEntry)
	if !ok || entry == nil {
		return
	}
	entry.index = len(*h)
	*h = append(*h, entry)
}

func (h *inMemExpiryHeap) Pop() any {
	old := *h
	n := len(old)
	entry := old[n-1]
	old[n-1] = nil
	entry.index = -1
	*h = old[:n-1]
	return entry
}

func validateKeyTTL(key string, ttl time.Duration) error {
	if key == "" {
		return ErrInvalidKey
	}
	if ttl <= 0 {
		return ErrInvalidTTL
	}
	return nil
}
