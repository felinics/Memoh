package redis_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	kredis "github.com/felinics/memoh/v2/server/kernel/redis"
)

type fakeEphemeralRESPServer struct {
	addr string

	mu            sync.Mutex
	kv            map[string][]byte
	ttls          map[string]int64
	expireNXCalls int
	failEvalErr   string
}

func startFakeEphemeralRESPServer(t *testing.T) *fakeEphemeralRESPServer {
	t.Helper()
	srv := &fakeEphemeralRESPServer{
		kv:   make(map[string][]byte),
		ttls: make(map[string]int64),
	}
	srv.addr = startRESPHandlerServer(t, func(args []string) string {
		return srv.evalCmd(strings.ToUpper(args[0]), args)
	})
	return srv
}

func (s *fakeEphemeralRESPServer) evalCmd(cmd string, args []string) string {
	switch cmd {
	case "HELLO":
		return "-ERR unknown command 'HELLO'\r\n"
	case "SET":
		return s.evalSet(args)
	case "GET":
		return s.evalGet(args)
	case "GETDEL":
		return s.evalGetDel(args)
	case "DEL":
		return s.evalDel(args)
	case "EVALSHA":
		return "-NOSCRIPT No matching script. Please use EVAL.\r\n"
	case "EVAL":
		return s.evalScript(args)
	default:
		return ""
	}
}

func (s *fakeEphemeralRESPServer) evalScript(args []string) string {
	if len(args) < 5 {
		return "-ERR wrong number of arguments for 'eval'\r\n"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failEvalErr != "" {
		return "-" + s.failEvalErr + "\r\n"
	}
	script, key, arg1 := args[1], args[3], args[4]
	if strings.Contains(script, `"INCR"`) {
		ms, err := strconv.ParseInt(arg1, 10, 64)
		if err != nil || ms <= 0 {
			return "-ERR invalid expire time in 'pexpire' command\r\n"
		}
		var n int64
		if cur, ok := s.kv[key]; ok {
			parsed, pErr := strconv.ParseInt(string(cur), 10, 64)
			if pErr != nil {
				return "-ERR value is not an integer or out of range\r\n"
			}
			n = parsed
		}
		n++
		s.kv[key] = strconv.AppendInt(nil, n, 10)
		if strings.Contains(script, `"NX"`) {
			s.expireNXCalls++
			if _, hasTTL := s.ttls[key]; !hasTTL {
				s.ttls[key] = ms
			}
		} else {
			s.ttls[key] = ms
		}
		return fmt.Sprintf(":%d\r\n", n)
	}
	if cur, ok := s.kv[key]; ok && bytes.Equal(cur, []byte(arg1)) {
		delete(s.kv, key)
		delete(s.ttls, key)
		return ":1\r\n"
	}
	return ":0\r\n"
}

func (s *fakeEphemeralRESPServer) evalSet(args []string) string {
	if len(args) < 3 {
		return "-ERR wrong number of arguments for 'set'\r\n"
	}
	nx := false
	for i := 3; i < len(args); i++ {
		if strings.EqualFold(args[i], "NX") {
			nx = true
		}
		if strings.EqualFold(args[i], "PX") && i+1 < len(args) {
			ms, err := strconv.ParseInt(args[i+1], 10, 64)
			if err != nil || ms <= 0 {
				return "-ERR invalid expire time in 'set' command\r\n"
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if nx {
		if _, exists := s.kv[args[1]]; exists {
			return "$-1\r\n"
		}
	}
	s.kv[args[1]] = []byte(args[2])
	return "+OK\r\n"
}

func (s *fakeEphemeralRESPServer) evalGet(args []string) string {
	if len(args) < 2 {
		return "-ERR wrong number of arguments for 'get'\r\n"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.kv[args[1]]
	if !ok {
		return "$-1\r\n"
	}
	return fmt.Sprintf("$%d\r\n%s\r\n", len(v), v)
}

func (s *fakeEphemeralRESPServer) evalGetDel(args []string) string {
	if len(args) < 2 {
		return "-ERR wrong number of arguments for 'getdel'\r\n"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.kv[args[1]]
	if !ok {
		return "$-1\r\n"
	}
	delete(s.kv, args[1])
	return fmt.Sprintf("$%d\r\n%s\r\n", len(v), v)
}

func (s *fakeEphemeralRESPServer) evalDel(args []string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var removed int
	for _, k := range args[1:] {
		if _, ok := s.kv[k]; ok {
			delete(s.kv, k)
			delete(s.ttls, k)
			removed++
		}
	}
	return fmt.Sprintf(":%d\r\n", removed)
}

func TestEphemeralStore_InMemoryBasicAndTTL(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := kredis.NewEphemeralStore(nil)

		ctx := t.Context()
		if err := store.Set(ctx, "ceremony:a", []byte("payload-1"), 5*time.Minute); err != nil {
			t.Fatalf("Set: %v", err)
		}
		got, ok, err := store.Get(ctx, "ceremony:a")
		if err != nil || !ok || !bytes.Equal(got, []byte("payload-1")) {
			t.Fatalf("Get = (%q, %v, %v), want (payload-1, true, nil)", got, ok, err)
		}

		// Mutating returned slice must not corrupt stored value.
		got[0] = 'X'
		got2, ok, err := store.GetDel(ctx, "ceremony:a")
		if err != nil || !ok || !bytes.Equal(got2, []byte("payload-1")) {
			t.Fatalf("GetDel = (%q, %v, %v), want (payload-1, true, nil)", got2, ok, err)
		}
		if _, ok, err = store.Get(ctx, "ceremony:a"); err != nil || ok {
			t.Fatalf("expected key deleted after GetDel, got ok=%v err=%v", ok, err)
		}

		// Verify TTL expiration via the fake bubble clock.
		if err := store.Set(ctx, "ceremony:exp", []byte("v"), time.Minute); err != nil {
			t.Fatalf("Set exp: %v", err)
		}
		time.Sleep(time.Minute)
		if _, ok, err := store.Get(ctx, "ceremony:exp"); err != nil || ok {
			t.Fatalf("expected expired key miss, got ok=%v err=%v", ok, err)
		}
	})
}

func TestEphemeralStore_SetNXAndDeleteIfEqual(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	store := kredis.NewEphemeralStore(nil, kredis.WithEphemeralClock(func() time.Time { return now }))
	ctx := t.Context()

	acquired, err := store.SetNX(ctx, "lock:1", []byte("tok-a"), time.Minute)
	if err != nil || !acquired {
		t.Fatalf("first SetNX = (%v, %v), want (true, nil)", acquired, err)
	}
	acquired2, err := store.SetNX(ctx, "lock:1", []byte("tok-b"), time.Minute)
	if err != nil || acquired2 {
		t.Fatalf("second SetNX = (%v, %v), want (false, nil)", acquired2, err)
	}

	// Wrong token must not delete lock.
	deleted, err := store.DeleteIfEqual(ctx, "lock:1", []byte("tok-b"))
	if err != nil || deleted {
		t.Fatalf("DeleteIfEqual(wrong) = (%v, %v), want (false, nil)", deleted, err)
	}
	// Matching token deletes lock.
	deleted, err = store.DeleteIfEqual(ctx, "lock:1", []byte("tok-a"))
	if err != nil || !deleted {
		t.Fatalf("DeleteIfEqual(match) = (%v, %v), want (true, nil)", deleted, err)
	}
	// Re-acquire succeeds after delete.
	acquired3, err := store.SetNX(ctx, "lock:1", []byte("tok-c"), time.Minute)
	if err != nil || !acquired3 {
		t.Fatalf("re-acquire SetNX = (%v, %v), want (true, nil)", acquired3, err)
	}
}

func TestEphemeralStore_GetDelSingleUseConcurrency(t *testing.T) {
	t.Parallel()
	store := kredis.NewEphemeralStore(nil)
	ctx := t.Context()

	if err := store.Set(ctx, "once:1", []byte("secret"), 5*time.Minute); err != nil {
		t.Fatalf("Set: %v", err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if p, won, cErr := store.GetDel(ctx, "once:1"); cErr == nil && won && string(p) == "secret" {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("concurrent GetDel wins = %d, want 1", wins.Load())
	}
}

func TestEphemeralStore_InMemoryBoundedEvictionAndOverwriteAtCapacity(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	store := kredis.NewEphemeralStore(
		nil,
		kredis.WithEphemeralClock(func() time.Time { return now }),
		kredis.WithEphemeralMaxInMemory(2),
	)
	ctx := t.Context()

	if err := store.Set(ctx, "k1", []byte("1"), time.Minute); err != nil {
		t.Fatalf("Set k1: %v", err)
	}
	if err := store.Set(ctx, "k2", []byte("2"), 2*time.Minute); err != nil {
		t.Fatalf("Set k2: %v", err)
	}

	// Overwriting an existing key at full capacity must NOT evict any unrelated live key.
	if err := store.Set(ctx, "k2", []byte("2-updated"), 5*time.Minute); err != nil {
		t.Fatalf("Set k2 overwrite: %v", err)
	}
	if got1, ok1, err1 := store.Get(ctx, "k1"); err1 != nil || !ok1 || string(got1) != "1" {
		t.Fatalf("expected k1 preserved when overwriting k2 at capacity, got (%q, %v, %v)", got1, ok1, err1)
	}
	if got2, ok2, err2 := store.Get(ctx, "k2"); err2 != nil || !ok2 || string(got2) != "2-updated" {
		t.Fatalf("expected k2 updated in place, got (%q, %v, %v)", got2, ok2, err2)
	}

	// Inserting a distinct third key evicts earliest-expiring k1.
	if err := store.Set(ctx, "k3", []byte("3"), 3*time.Minute); err != nil {
		t.Fatalf("Set k3: %v", err)
	}
	if _, ok, _ := store.Get(ctx, "k1"); ok {
		t.Fatal("expected earliest-expiring k1 to be evicted when capacity exceeded")
	}
	if _, ok, _ := store.Get(ctx, "k2"); !ok {
		t.Fatal("expected k2 to remain")
	}
	if _, ok, _ := store.Get(ctx, "k3"); !ok {
		t.Fatal("expected k3 to remain")
	}
}

func TestEphemeralStore_ValidationNilAndZeroValue(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Nil receiver must fail closed with ErrEphemeralStoreNotConfigured across all methods.
	var nilStore *kredis.EphemeralStore
	if err := nilStore.Set(ctx, "k", []byte("v"), time.Minute); !errors.Is(err, kredis.ErrEphemeralStoreNotConfigured) {
		t.Fatalf("nil.Set err = %v, want ErrEphemeralStoreNotConfigured", err)
	}
	if _, err := nilStore.SetNX(ctx, "k", []byte("v"), time.Minute); !errors.Is(err, kredis.ErrEphemeralStoreNotConfigured) {
		t.Fatalf("nil.SetNX err = %v, want ErrEphemeralStoreNotConfigured", err)
	}
	if _, _, err := nilStore.Get(ctx, "k"); !errors.Is(err, kredis.ErrEphemeralStoreNotConfigured) {
		t.Fatalf("nil.Get err = %v, want ErrEphemeralStoreNotConfigured", err)
	}
	if _, _, err := nilStore.GetDel(ctx, "k"); !errors.Is(err, kredis.ErrEphemeralStoreNotConfigured) {
		t.Fatalf("nil.GetDel err = %v, want ErrEphemeralStoreNotConfigured", err)
	}
	if err := nilStore.Delete(ctx, "k"); !errors.Is(err, kredis.ErrEphemeralStoreNotConfigured) {
		t.Fatalf("nil.Delete err = %v, want ErrEphemeralStoreNotConfigured", err)
	}
	if _, err := nilStore.DeleteIfEqual(ctx, "k", []byte("v")); !errors.Is(err, kredis.ErrEphemeralStoreNotConfigured) {
		t.Fatalf("nil.DeleteIfEqual err = %v, want ErrEphemeralStoreNotConfigured", err)
	}
	if _, err := nilStore.IncrWithTTL(ctx, "k", time.Minute); !errors.Is(err, kredis.ErrEphemeralStoreNotConfigured) {
		t.Fatalf("nil.IncrWithTTL err = %v, want ErrEphemeralStoreNotConfigured", err)
	}

	// 2. Empty key and non-positive TTL return ErrInvalidKey / ErrInvalidTTL.
	store := kredis.NewEphemeralStore(nil)
	if err := store.Set(ctx, "", []byte("v"), time.Minute); !errors.Is(err, kredis.ErrInvalidKey) {
		t.Fatalf("Set empty key err = %v, want ErrInvalidKey", err)
	}
	if err := store.Set(ctx, "k", []byte("v"), 0); !errors.Is(err, kredis.ErrInvalidTTL) {
		t.Fatalf("Set zero ttl err = %v, want ErrInvalidTTL", err)
	}
	if _, err := store.SetNX(ctx, "", []byte("v"), time.Minute); !errors.Is(err, kredis.ErrInvalidKey) {
		t.Fatalf("SetNX empty key err = %v, want ErrInvalidKey", err)
	}
	if _, err := store.SetNX(ctx, "k", []byte("v"), -time.Second); !errors.Is(err, kredis.ErrInvalidTTL) {
		t.Fatalf("SetNX negative ttl err = %v, want ErrInvalidTTL", err)
	}
	if _, _, err := store.Get(ctx, ""); !errors.Is(err, kredis.ErrInvalidKey) {
		t.Fatalf("Get empty key err = %v, want ErrInvalidKey", err)
	}
	if _, _, err := store.GetDel(ctx, ""); !errors.Is(err, kredis.ErrInvalidKey) {
		t.Fatalf("GetDel empty key err = %v, want ErrInvalidKey", err)
	}
	if err := store.Delete(ctx, ""); !errors.Is(err, kredis.ErrInvalidKey) {
		t.Fatalf("Delete empty key err = %v, want ErrInvalidKey", err)
	}
	if _, err := store.DeleteIfEqual(ctx, "", []byte("v")); !errors.Is(err, kredis.ErrInvalidKey) {
		t.Fatalf("DeleteIfEqual empty key err = %v, want ErrInvalidKey", err)
	}
	if _, err := store.IncrWithTTL(ctx, "", time.Minute); !errors.Is(err, kredis.ErrInvalidKey) {
		t.Fatalf("IncrWithTTL empty key err = %v, want ErrInvalidKey", err)
	}
	if _, err := store.IncrWithTTL(ctx, "k", 0); !errors.Is(err, kredis.ErrInvalidTTL) {
		t.Fatalf("IncrWithTTL zero ttl err = %v, want ErrInvalidTTL", err)
	}
	if _, err := store.IncrWithTTL(ctx, "k", -time.Second); !errors.Is(err, kredis.ErrInvalidTTL) {
		t.Fatalf("IncrWithTTL negative ttl err = %v, want ErrInvalidTTL", err)
	}

	// 3. Zero-value EphemeralStore works safely without panicking on nil items map or zero maxInMemory.
	var zero kredis.EphemeralStore
	if _, ok, err := zero.Get(ctx, "missing"); err != nil || ok {
		t.Fatalf("zero.Get(missing) = (%v, %v), want (false, nil)", ok, err)
	}
	if err := zero.Delete(ctx, "missing"); err != nil {
		t.Fatalf("zero.Delete(missing) = %v", err)
	}
	if err := zero.Set(ctx, "z1", []byte("val"), time.Minute); err != nil {
		t.Fatalf("zero.Set = %v", err)
	}
	if got, ok, err := zero.GetDel(ctx, "z1"); err != nil || !ok || string(got) != "val" {
		t.Fatalf("zero.GetDel = (%q, %v, %v), want (val, true, nil)", got, ok, err)
	}
	if ok, err := zero.SetNX(ctx, "z2", []byte("v2"), time.Minute); err != nil || !ok {
		t.Fatalf("zero.SetNX = (%v, %v), want (true, nil)", ok, err)
	}
	if del, err := zero.DeleteIfEqual(ctx, "z2", []byte("v2")); err != nil || !del {
		t.Fatalf("zero.DeleteIfEqual = (%v, %v), want (true, nil)", del, err)
	}
	if n, err := zero.IncrWithTTL(ctx, "z3", time.Minute); err != nil || n != 1 {
		t.Fatalf("zero.IncrWithTTL = (%d, %v), want (1, nil)", n, err)
	}
}

func TestEphemeralStore_IncrWithTTLInMemoryConcurrencyAndExpiry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := kredis.NewEphemeralStore(nil)
		ctx := t.Context()

		// Concurrent increments must be strictly monotonic and unique 1..16.
		var seen [17]atomic.Int32
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				n, err := store.IncrWithTTL(ctx, "mfa:tries:1", 5*time.Minute)
				if err != nil {
					t.Errorf("IncrWithTTL: %v", err)
					return
				}
				if n < 1 || n > 16 {
					t.Errorf("unexpected count %d", n)
					return
				}
				seen[n].Add(1)
			})
		}
		wg.Wait()
		for i := 1; i <= 16; i++ {
			if seen[i].Load() != 1 {
				t.Fatalf("count %d observed %d times, want 1", i, seen[i].Load())
			}
		}

		// Advancing time inside TTL window keeps original TTL (EXPIRE NX semantics), not sliding.
		time.Sleep(4 * time.Minute)
		if n, err := store.IncrWithTTL(ctx, "mfa:tries:1", 5*time.Minute); err != nil || n != 17 {
			t.Fatalf("IncrWithTTL at +4m = (%d, %v), want (17, nil)", n, err)
		}
		// Passing original 5m boundary resets the counter even though we incremented at +4m.
		time.Sleep(time.Minute)
		if n, err := store.IncrWithTTL(ctx, "mfa:tries:1", 5*time.Minute); err != nil || n != 1 {
			t.Fatalf("IncrWithTTL after original 5m expiry = (%d, %v), want (1, nil)", n, err)
		}

		// Non-integer value returns an error.
		if err := store.Set(ctx, "mfa:tries:bad", []byte("not-a-number"), time.Minute); err != nil {
			t.Fatalf("Set non-int: %v", err)
		}
		if _, err := store.IncrWithTTL(ctx, "mfa:tries:bad", time.Minute); err == nil {
			t.Fatal("expected error when incrementing non-integer value")
		}
	})
}

func TestEphemeralStore_RedisBackendAndWatchErrors(t *testing.T) {
	t.Parallel()
	srv := startFakeEphemeralRESPServer(t)

	cfg := kredis.DefaultConfig()
	cfg.Addrs = []string{srv.addr}
	cfg.KeyPrefix = "test:eph:"
	cfg.MaxRetries = 0
	client, err := kredis.Open(cfg)
	if err != nil {
		t.Fatalf("redis.Open: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	store := kredis.NewEphemeralStore(client)
	ctx := t.Context()

	// Set, Get, GetDel, Delete, SetNX round trips through rueidis.
	if setErr := store.Set(ctx, "k1", []byte("v1"), time.Minute); setErr != nil {
		t.Fatalf("Set: %v", setErr)
	}
	got, ok, err := store.Get(ctx, "k1")
	if err != nil || !ok || string(got) != "v1" {
		t.Fatalf("Get = (%q, %v, %v), want (v1, true, nil)", got, ok, err)
	}
	got, ok, err = store.GetDel(ctx, "k1")
	if err != nil || !ok || string(got) != "v1" {
		t.Fatalf("GetDel = (%q, %v, %v), want (v1, true, nil)", got, ok, err)
	}
	if _, ok, err = store.Get(ctx, "k1"); err != nil || ok {
		t.Fatalf("Get after GetDel = (%v, %v), want (false, nil)", ok, err)
	}

	acquired, err := store.SetNX(ctx, "lock:1", []byte("tok-a"), time.Minute)
	if err != nil || !acquired {
		t.Fatalf("first SetNX = (%v, %v), want (true, nil)", acquired, err)
	}
	acquired, err = store.SetNX(ctx, "lock:1", []byte("tok-b"), time.Minute)
	if err != nil || acquired {
		t.Fatalf("second SetNX = (%v, %v), want (false, nil)", acquired, err)
	}

	// DeleteIfEqual: missing key -> (false, nil).
	if del, dErr := store.DeleteIfEqual(ctx, "missing", []byte("tok-a")); dErr != nil || del {
		t.Fatalf("DeleteIfEqual(missing) = (%v, %v), want (false, nil)", del, dErr)
	}
	// DeleteIfEqual: mismatch -> (false, nil) and preserves key.
	if del, dErr := store.DeleteIfEqual(ctx, "lock:1", []byte("tok-wrong")); dErr != nil || del {
		t.Fatalf("DeleteIfEqual(wrong) = (%v, %v), want (false, nil)", del, dErr)
	}

	// DeleteIfEqual: Redis Lua error MUST propagate and leave key intact.
	srv.mu.Lock()
	srv.failEvalErr = "ERR READONLY You can't write against a read only replica."
	srv.mu.Unlock()
	if del, dErr := store.DeleteIfEqual(ctx, "lock:1", []byte("tok-a")); del || dErr == nil || !strings.Contains(dErr.Error(), "READONLY") {
		t.Fatalf("DeleteIfEqual(EVAL error) = (%v, %v), want (false, READONLY err)", del, dErr)
	}
	srv.mu.Lock()
	srv.failEvalErr = ""
	srv.mu.Unlock()

	// DeleteIfEqual: canceled context MUST propagate error.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if del, dErr := store.DeleteIfEqual(canceledCtx, "lock:1", []byte("tok-a")); del || !errors.Is(dErr, context.Canceled) {
		t.Fatalf("DeleteIfEqual(canceled) = (%v, %v), want (false, context.Canceled)", del, dErr)
	}

	// DeleteIfEqual: matching value -> (true, nil).
	if del, dErr := store.DeleteIfEqual(ctx, "lock:1", []byte("tok-a")); dErr != nil || !del {
		t.Fatalf("DeleteIfEqual(match) = (%v, %v), want (true, nil)", del, dErr)
	}
	if _, ok, err = store.Get(ctx, "lock:1"); err != nil || ok {
		t.Fatalf("expected lock:1 removed after DeleteIfEqual, got ok=%v err=%v", ok, err)
	}

	// Sub-millisecond positive TTLs clamp to 1ms (never encoding invalid PX 0).
	if setErr := store.Set(ctx, "subms:set", []byte("ok"), 500*time.Microsecond); setErr != nil {
		t.Fatalf("Set(500us): %v", setErr)
	}
	if okNX, nxErr := store.SetNX(ctx, "subms:nx", []byte("ok"), 500*time.Microsecond); nxErr != nil || !okNX {
		t.Fatalf("SetNX(500us) = (%v, %v), want (true, nil)", okNX, nxErr)
	}

	// Delete removes existing key cleanly.
	if setErr := store.Set(ctx, "k2", []byte("v2"), time.Minute); setErr != nil {
		t.Fatalf("Set k2: %v", setErr)
	}
	if delErr := store.Delete(ctx, "k2"); delErr != nil {
		t.Fatalf("Delete k2: %v", delErr)
	}
	if _, ok, err = store.Get(ctx, "k2"); err != nil || ok {
		t.Fatalf("expected k2 deleted, got ok=%v err=%v", ok, err)
	}

	// IncrWithTTL executes atomic Lua (INCR + PEXPIRE NX) and preserves initial TTL on subsequent calls.
	n1, err := store.IncrWithTTL(ctx, "tries:1", 5*time.Minute)
	if err != nil || n1 != 1 {
		t.Fatalf("IncrWithTTL #1 = (%d, %v), want (1, nil)", n1, err)
	}
	n2, err := store.IncrWithTTL(ctx, "tries:1", 10*time.Minute)
	if err != nil || n2 != 2 {
		t.Fatalf("IncrWithTTL #2 = (%d, %v), want (2, nil)", n2, err)
	}
	if nFrac, fracErr := store.IncrWithTTL(ctx, "tries:frac", 1500*time.Millisecond); fracErr != nil || nFrac != 1 {
		t.Fatalf("IncrWithTTL(1500ms) = (%d, %v), want (1, nil)", nFrac, fracErr)
	}
	if nSub, subErr := store.IncrWithTTL(ctx, "tries:subms", 500*time.Microsecond); subErr != nil || nSub != 1 {
		t.Fatalf("IncrWithTTL(500us) = (%d, %v), want (1, nil)", nSub, subErr)
	}
	srv.mu.Lock()
	gotTTL := srv.ttls["test:eph:tries:1"]
	gotFracTTL := srv.ttls["test:eph:tries:frac"]
	gotSubTTL := srv.ttls["test:eph:tries:subms"]
	gotNXCalls := srv.expireNXCalls
	srv.mu.Unlock()
	if gotTTL != 300_000 || gotFracTTL != 1500 || gotSubTTL != 1 || gotNXCalls != 4 {
		t.Fatalf("unexpected PEXPIRE NX TTLs: tries:1=%d tries:frac=%d tries:subms=%d nxCalls=%d, want 300000, 1500, 1, 4",
			gotTTL, gotFracTTL, gotSubTTL, gotNXCalls)
	}

	// IncrWithTTL propagates Redis Lua errors.
	srv.mu.Lock()
	srv.failEvalErr = "ERR READONLY You can't write against a read only replica."
	srv.mu.Unlock()
	if _, incrErr := store.IncrWithTTL(ctx, "tries:1", 5*time.Minute); incrErr == nil || !strings.Contains(incrErr.Error(), "READONLY") {
		t.Fatalf("IncrWithTTL(error) = %v, want READONLY error", incrErr)
	}
	srv.mu.Lock()
	srv.failEvalErr = ""
	srv.mu.Unlock()
}
