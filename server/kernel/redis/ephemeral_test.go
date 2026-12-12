package redis_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	kredis "github.com/felinics/memoh/v2/server/kernel/redis"
)

type fakeEphemeralRESPServer struct {
	addr string

	mu            sync.Mutex
	kv            map[string][]byte
	ttls          map[string]int64
	expireNXCalls int
	failGetErr    string
	failIncrErr   string
	abortNextExec bool
	forceDelZero  bool
}

func startFakeEphemeralRESPServer(t *testing.T) *fakeEphemeralRESPServer {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake ephemeral RESP server: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	srv := &fakeEphemeralRESPServer{
		addr: ln.Addr().String(),
		kv:   make(map[string][]byte),
		ttls: make(map[string]int64),
	}
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go srv.serveConn(conn)
		}
	}()
	return srv
}

func (s *fakeEphemeralRESPServer) serveConn(c net.Conn) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)
	inMulti := false
	var queued [][]string

	for {
		args, err := readRESPCommand(r)
		if err != nil || len(args) == 0 {
			return
		}
		cmd := strings.ToUpper(args[0])
		if inMulti && cmd != "EXEC" && cmd != "DISCARD" {
			queued = append(queued, args)
			if _, wErr := c.Write([]byte("+QUEUED\r\n")); wErr != nil {
				return
			}
			continue
		}
		var reply string
		switch cmd {
		case "MULTI":
			inMulti = true
			queued = nil
			reply = "+OK\r\n"
		case "DISCARD":
			inMulti = false
			queued = nil
			reply = "+OK\r\n"
		case "EXEC":
			inMulti = false
			reply = s.execQueued(queued)
			queued = nil
		default:
			reply = s.evalCmd(cmd, args)
		}
		if _, wErr := c.Write([]byte(reply)); wErr != nil {
			return
		}
	}
}

func (s *fakeEphemeralRESPServer) execQueued(queued [][]string) string {
	s.mu.Lock()
	abort := s.abortNextExec
	s.abortNextExec = false
	s.mu.Unlock()
	if abort {
		return "*-1\r\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(queued))
	for _, q := range queued {
		b.WriteString(s.evalCmd(strings.ToUpper(q[0]), q))
	}
	return b.String()
}

func (s *fakeEphemeralRESPServer) evalCmd(cmd string, args []string) string {
	switch cmd {
	case "HELLO":
		return "-ERR unknown command 'HELLO'\r\n"
	case "PING":
		return "+PONG\r\n"
	case "CLIENT", "WATCH", "UNWATCH":
		return "+OK\r\n"
	case "SET":
		return s.evalSet(args)
	case "GET":
		return s.evalGet(args)
	case "GETDEL":
		return s.evalGetDel(args)
	case "DEL":
		return s.evalDel(args)
	case "INCR":
		return s.evalIncr(args)
	case "EXPIRE":
		return s.evalExpire(args)
	default:
		return "+OK\r\n"
	}
}

func (s *fakeEphemeralRESPServer) evalSet(args []string) string {
	if len(args) < 3 {
		return "-ERR wrong number of arguments for 'set'\r\n"
	}
	nx := false
	for _, opt := range args[3:] {
		if strings.EqualFold(opt, "NX") {
			nx = true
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
	if s.failGetErr != "" {
		return "-" + s.failGetErr + "\r\n"
	}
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
	if s.forceDelZero {
		return ":0\r\n"
	}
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

func (s *fakeEphemeralRESPServer) evalIncr(args []string) string {
	if len(args) < 2 {
		return "-ERR wrong number of arguments for 'incr'\r\n"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failIncrErr != "" {
		return "-" + s.failIncrErr + "\r\n"
	}
	var cur int64
	if raw, ok := s.kv[args[1]]; ok {
		parsed, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil {
			return "-ERR value is not an integer or out of range\r\n"
		}
		cur = parsed
	}
	next := cur + 1
	s.kv[args[1]] = strconv.AppendInt(nil, next, 10)
	return fmt.Sprintf(":%d\r\n", next)
}

func (s *fakeEphemeralRESPServer) evalExpire(args []string) string {
	if len(args) < 3 {
		return "-ERR wrong number of arguments for 'expire'\r\n"
	}
	secs, err := strconv.ParseInt(args[2], 10, 64)
	if err != nil {
		return "-ERR value is not an integer or out of range\r\n"
	}
	nx := len(args) >= 4 && strings.EqualFold(args[3], "NX")
	s.mu.Lock()
	defer s.mu.Unlock()
	if nx {
		s.expireNXCalls++
	}
	if _, ok := s.kv[args[1]]; !ok {
		return ":0\r\n"
	}
	if nx {
		if _, hasTTL := s.ttls[args[1]]; hasTTL {
			return ":0\r\n"
		}
	}
	s.ttls[args[1]] = secs
	return ":1\r\n"
}

func TestEphemeralStore_InMemoryBasicAndTTL(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	store := kredis.NewEphemeralStore(nil, kredis.WithEphemeralClock(func() time.Time { return now }))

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

	// Verify TTL expiration.
	if err := store.Set(ctx, "ceremony:exp", []byte("v"), time.Minute); err != nil {
		t.Fatalf("Set exp: %v", err)
	}
	now = now.Add(time.Minute)
	if _, ok, err := store.Get(ctx, "ceremony:exp"); err != nil || ok {
		t.Fatalf("expected expired key miss, got ok=%v err=%v", ok, err)
	}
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
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	store := kredis.NewEphemeralStore(nil, kredis.WithEphemeralClock(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}))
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
	mu.Lock()
	now = now.Add(4 * time.Minute)
	mu.Unlock()
	if n, err := store.IncrWithTTL(ctx, "mfa:tries:1", 5*time.Minute); err != nil || n != 17 {
		t.Fatalf("IncrWithTTL at +4m = (%d, %v), want (17, nil)", n, err)
	}
	// Passing original 5m boundary resets the counter even though we incremented at +4m.
	mu.Lock()
	now = now.Add(time.Minute)
	mu.Unlock()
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

	// Set, Get, GetDel, Delete, SetNX round trips through go-redis/v9.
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

	// DeleteIfEqual: Redis GET error MUST propagate (never silently return false, nil).
	srv.mu.Lock()
	srv.failGetErr = "ERR READONLY You can't write against a read only replica."
	srv.mu.Unlock()
	if del, dErr := store.DeleteIfEqual(ctx, "lock:1", []byte("tok-a")); del || dErr == nil || !strings.Contains(dErr.Error(), "READONLY") {
		t.Fatalf("DeleteIfEqual(GET error) = (%v, %v), want (false, READONLY err)", del, dErr)
	}
	srv.mu.Lock()
	srv.failGetErr = ""
	srv.mu.Unlock()

	// DeleteIfEqual: canceled context MUST propagate error.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if del, dErr := store.DeleteIfEqual(canceledCtx, "lock:1", []byte("tok-a")); del || !errors.Is(dErr, context.Canceled) {
		t.Fatalf("DeleteIfEqual(canceled) = (%v, %v), want (false, context.Canceled)", del, dErr)
	}

	// DeleteIfEqual: WATCH/EXEC conflict (TxFailedErr) -> (false, nil).
	srv.mu.Lock()
	srv.abortNextExec = true
	srv.mu.Unlock()
	if del, dErr := store.DeleteIfEqual(ctx, "lock:1", []byte("tok-a")); dErr != nil || del {
		t.Fatalf("DeleteIfEqual(TxFailedErr) = (%v, %v), want (false, nil)", del, dErr)
	}

	// DeleteIfEqual: EXEC succeeds but DEL returns 0 -> (false, nil).
	srv.mu.Lock()
	srv.forceDelZero = true
	srv.mu.Unlock()
	if del, dErr := store.DeleteIfEqual(ctx, "lock:1", []byte("tok-a")); dErr != nil || del {
		t.Fatalf("DeleteIfEqual(DEL=0) = (%v, %v), want (false, nil)", del, dErr)
	}
	srv.mu.Lock()
	srv.forceDelZero = false
	srv.mu.Unlock()

	// DeleteIfEqual: matching value with DEL=1 -> (true, nil).
	if del, dErr := store.DeleteIfEqual(ctx, "lock:1", []byte("tok-a")); dErr != nil || !del {
		t.Fatalf("DeleteIfEqual(match) = (%v, %v), want (true, nil)", del, dErr)
	}
	if _, ok, err = store.Get(ctx, "lock:1"); err != nil || ok {
		t.Fatalf("expected lock:1 removed after DeleteIfEqual, got ok=%v err=%v", ok, err)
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

	// IncrWithTTL pipelines INCR + EXPIRE NX and preserves initial TTL on subsequent calls.
	n1, err := store.IncrWithTTL(ctx, "tries:1", 5*time.Minute)
	if err != nil || n1 != 1 {
		t.Fatalf("IncrWithTTL #1 = (%d, %v), want (1, nil)", n1, err)
	}
	n2, err := store.IncrWithTTL(ctx, "tries:1", 10*time.Minute)
	if err != nil || n2 != 2 {
		t.Fatalf("IncrWithTTL #2 = (%d, %v), want (2, nil)", n2, err)
	}
	srv.mu.Lock()
	gotTTL := srv.ttls["test:eph:tries:1"]
	gotNXCalls := srv.expireNXCalls
	srv.mu.Unlock()
	if gotTTL != 300 || gotNXCalls != 2 {
		t.Fatalf("expected EXPIRE NX to preserve initial 300s TTL across 2 calls, got ttl=%d nxCalls=%d", gotTTL, gotNXCalls)
	}

	// IncrWithTTL propagates Redis pipeline errors.
	srv.mu.Lock()
	srv.failIncrErr = "ERR READONLY You can't write against a read only replica."
	srv.mu.Unlock()
	if _, incrErr := store.IncrWithTTL(ctx, "tries:1", 5*time.Minute); incrErr == nil || !strings.Contains(incrErr.Error(), "READONLY") {
		t.Fatalf("IncrWithTTL(error) = %v, want READONLY error", incrErr)
	}
	srv.mu.Lock()
	srv.failIncrErr = ""
	srv.mu.Unlock()
}
