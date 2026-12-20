package redistest_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestFakeRateLimiterDecisionsErrorsAndConcurrency(t *testing.T) {
	t.Parallel()

	var _ redis.RateLimiter = (*redistest.FakeRateLimiter)(nil)

	rl := redistest.NewFakeRateLimiter(true)
	res, err := rl.Allow(t.Context(), "login:ip:1.2.3.4", 10, time.Minute)
	if err != nil || !res.Allowed || res.Remaining != 10 || res.RetryAfter != 0 {
		t.Fatalf("Allow(allowed=true) = (%+v, %v), want allowed=true remaining=10 retryAfter=0", res, err)
	}
	if rl.Calls() != 1 || rl.LastKey() != "login:ip:1.2.3.4" {
		t.Fatalf("Calls=%d LastKey=%q, want 1 and login:ip:1.2.3.4", rl.Calls(), rl.LastKey())
	}

	rl.RetryAfter = 35 * time.Second
	rl.SetAllow(false)
	res, err = rl.Allow(t.Context(), "invite:tenant:1", 5, time.Minute)
	if err != nil || res.Allowed || res.Remaining != 0 || res.RetryAfter != 35*time.Second {
		t.Fatalf("Allow(allowed=false) = (%+v, %v), want denied with RetryAfter=35s", res, err)
	}
	if rl.Calls() != 2 || rl.LastKey() != "invite:tenant:1" {
		t.Fatalf("Calls=%d LastKey=%q, want 2 and invite:tenant:1", rl.Calls(), rl.LastKey())
	}

	injected := errors.New("redis down")
	rl.SetErr(injected)
	if _, err := rl.Allow(t.Context(), "err:key", 5, time.Minute); !errors.Is(err, injected) {
		t.Fatalf("Allow(err) err = %v, want %v", err, injected)
	}
	if rl.Calls() != 3 || rl.LastKey() != "err:key" {
		t.Fatalf("Calls=%d LastKey=%q, want 3 and err:key", rl.Calls(), rl.LastKey())
	}

	rl.SetErr(nil)
	rl.Reset()
	if rl.Calls() != 0 || rl.LastKey() != "" {
		t.Fatalf("Reset did not clear state: calls=%d lastKey=%q", rl.Calls(), rl.LastKey())
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			rl.SetAllow(true)
			_, _ = rl.Allow(t.Context(), "concurrent:key", 4, time.Second)
			_ = rl.Calls()
			_ = rl.LastKey()
		})
	}
	wg.Wait()
	if rl.Calls() != 8 || rl.LastKey() != "concurrent:key" {
		t.Fatalf("concurrent calls=%d lastKey=%q, want 8 and concurrent:key", rl.Calls(), rl.LastKey())
	}
}

func TestStartRedisProvidesIsolatedPrefixesOnOneContainer(t *testing.T) {
	t.Parallel()
	redistest.RequireRedis(t)

	tr, err := redistest.StartRedis(t.Context())
	if err != nil {
		t.Fatalf("StartRedis: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := tr.Close(context.WithoutCancel(t.Context())); closeErr != nil {
			t.Errorf("tr.Close: %v", closeErr)
		}
	})

	clientA := tr.NewClient(t)
	clientB := tr.NewClient(t)

	if setErr := clientA.Raw().Set(t.Context(), clientA.Key("shared_key"), "value_a", time.Minute).Err(); setErr != nil {
		t.Fatalf("clientA Set: %v", setErr)
	}
	valA, err := clientA.Raw().Get(t.Context(), clientA.Key("shared_key")).Result()
	if err != nil || valA != "value_a" {
		t.Fatalf("clientA Get = (%q, %v), want (value_a, nil)", valA, err)
	}
	_, errB := clientB.Raw().Get(t.Context(), clientB.Key("shared_key")).Result()
	if !errors.Is(errB, goredis.Nil) {
		t.Fatalf("clientB Get err = %v, want redis.Nil (full KeyPrefix isolation)", errB)
	}
}
