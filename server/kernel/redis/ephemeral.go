package redis

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

const defaultMaxInMemoryEphemeral = 4096

var (
	// ErrInvalidTTL indicates a non-positive TTL was supplied to EphemeralStore.
	ErrInvalidTTL = errors.New("redis: ephemeral ttl must be positive")
	// ErrInvalidKey indicates an empty key was supplied to EphemeralStore.
	ErrInvalidKey = errors.New("redis: ephemeral key must be non-empty")
	// ErrEphemeralStoreNotConfigured indicates a nil *EphemeralStore receiver was invoked.
	ErrEphemeralStoreNotConfigured = errors.New("redis: ephemeral store is nil")
)

// EphemeralStoreOption customizes EphemeralStore construction.
type EphemeralStoreOption func(*EphemeralStore)

type inMemEntry struct {
	value     []byte
	expiresAt time.Time
}

// EphemeralStore is a thin, domain-agnostic short-TTL KV wrapper over native go-redis commands
// (SET, SET NX, GET, GETDEL, DEL, INCR+EXPIRE NX, and optimistic WATCH delete), falling back to
// a bounded in-process map when Redis is unconfigured in single-node OSS deployments.
type EphemeralStore struct {
	client      *Client
	nowFn       func() time.Time
	maxInMemory int

	mu    sync.Mutex
	items map[string]inMemEntry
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
// in-memory map when client is nil or wraps a nil UniversalClient).
func NewEphemeralStore(client *Client, opts ...EphemeralStoreOption) *EphemeralStore {
	s := &EphemeralStore{
		client:      client,
		nowFn:       func() time.Time { return time.Now().UTC() },
		maxInMemory: defaultMaxInMemoryEphemeral,
		items:       make(map[string]inMemEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Set writes value at key with ttl, overwriting any existing entry.
func (s *EphemeralStore) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if s == nil {
		return ErrEphemeralStoreNotConfigured
	}
	if err := validateKeyTTL(key, ttl); err != nil {
		return err
	}
	if s.useRedis() {
		return s.client.Raw().Set(ctx, s.client.Key(key), value, ttl).Err()
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items == nil {
		s.items = make(map[string]inMemEntry)
	}
	delete(s.items, key)
	s.evictLocked(now)
	s.items[key] = inMemEntry{
		value:     bytes.Clone(value),
		expiresAt: now.Add(ttl),
	}
	return nil
}

// SetNX atomically writes value at key with ttl only if key does not currently exist.
func (s *EphemeralStore) SetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error) {
	if s == nil {
		return false, ErrEphemeralStoreNotConfigured
	}
	if err := validateKeyTTL(key, ttl); err != nil {
		return false, err
	}
	if s.useRedis() {
		return s.client.Raw().SetNX(ctx, s.client.Key(key), value, ttl).Result()
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.items[key]; ok && cur.expiresAt.After(now) {
		return false, nil
	}
	if s.items == nil {
		s.items = make(map[string]inMemEntry)
	}
	delete(s.items, key)
	s.evictLocked(now)
	s.items[key] = inMemEntry{
		value:     bytes.Clone(value),
		expiresAt: now.Add(ttl),
	}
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
		val, err := s.client.Raw().Get(ctx, s.client.Key(key)).Bytes()
		if errors.Is(err, goredis.Nil) {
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
		delete(s.items, key)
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
		val, err := s.client.Raw().GetDel(ctx, s.client.Key(key)).Bytes()
		if errors.Is(err, goredis.Nil) {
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
	delete(s.items, key)
	if !ok || !e.expiresAt.After(now) {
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
		return s.client.Raw().Del(ctx, s.client.Key(key)).Err()
	}
	s.mu.Lock()
	delete(s.items, key)
	s.mu.Unlock()
	return nil
}

// IncrWithTTL atomically increments an integer counter at key and attaches ttl on first creation
// using a zero-Lua Redis pipeline (INCR + EXPIRE NX, compatible with Redis 8 and Valkey).
func (s *EphemeralStore) IncrWithTTL(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	if s == nil {
		return 0, ErrEphemeralStoreNotConfigured
	}
	if err := validateKeyTTL(key, ttl); err != nil {
		return 0, err
	}
	if s.useRedis() {
		fullKey := s.client.Key(key)
		var incrCmd *goredis.IntCmd
		_, err := s.client.Raw().Pipelined(ctx, func(pipe goredis.Pipeliner) error {
			incrCmd = pipe.Incr(ctx, fullKey)
			pipe.ExpireNX(ctx, fullKey, ttl)
			return nil
		})
		if err != nil {
			return 0, err
		}
		return incrCmd.Val(), nil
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
		s.items[key] = inMemEntry{
			value:     strconv.AppendInt(nil, next, 10),
			expiresAt: cur.expiresAt,
		}
		return next, nil
	}
	if s.items == nil {
		s.items = make(map[string]inMemEntry)
	}
	delete(s.items, key)
	s.evictLocked(now)
	s.items[key] = inMemEntry{
		value:     []byte("1"),
		expiresAt: now.Add(ttl),
	}
	return 1, nil
}

// DeleteIfEqual deletes key only when its current byte value equals expected, using Redis WATCH
// (zero Lua, compatible with both Redis and Valkey). Returns true when key matched and was deleted.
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
		delete(s.items, key)
		return false, nil
	}
	if !bytes.Equal(e.value, expected) {
		return false, nil
	}
	delete(s.items, key)
	return true, nil
}

func (s *EphemeralStore) deleteIfEqualRedis(ctx context.Context, key string, expected []byte) (bool, error) {
	fullKey := s.client.Key(key)
	var deleted bool
	err := s.client.Raw().Watch(ctx, func(tx *goredis.Tx) error {
		cur, getErr := tx.Get(ctx, fullKey).Bytes()
		if errors.Is(getErr, goredis.Nil) {
			return nil
		}
		if getErr != nil {
			return getErr
		}
		if !bytes.Equal(cur, expected) {
			return nil
		}
		var delCmd *goredis.IntCmd
		_, pipeErr := tx.TxPipelined(ctx, func(pipe goredis.Pipeliner) error {
			delCmd = pipe.Del(ctx, fullKey)
			return nil
		})
		if pipeErr == nil && delCmd != nil && delCmd.Val() > 0 {
			deleted = true
		}
		return pipeErr
	}, fullKey)
	if errors.Is(err, goredis.TxFailedErr) {
		return false, nil
	}
	return deleted, err
}

func (s *EphemeralStore) useRedis() bool {
	return s != nil && s.client != nil && s.client.Raw() != nil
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

func (s *EphemeralStore) evictLocked(now time.Time) {
	for k, e := range s.items {
		if !e.expiresAt.After(now) {
			delete(s.items, k)
		}
	}
	maxEntries := s.effectiveMaxInMemory()
	for len(s.items) >= maxEntries {
		var oldestKey string
		var oldestExp time.Time
		first := true
		for k, e := range s.items {
			if first || e.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = e.expiresAt
				first = false
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.items, oldestKey)
	}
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
