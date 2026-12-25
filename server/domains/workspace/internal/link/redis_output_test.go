package link

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestRedisOutputExpiresAfterAppendOrFirstSeal(t *testing.T) {
	t.Parallel()
	client := redistest.Connect(t).NewClient(t)
	cache := NewRedisOutput(client)
	term := domain.Terminal{TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(), ID: domain.NewTerminalID()}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const ch = domain.ChannelStdout
	key := cache.key(term, ch)
	deadline := func() int64 {
		t.Helper()
		ms, queryErr := raw.Do(ctx, raw.B().Pexpiretime().Key(key).Build()).AsInt64()
		if queryErr != nil {
			t.Fatal(queryErr)
		}
		return ms
	}
	shorten := func(d time.Duration) {
		t.Helper()
		if changed, shortenErr := raw.Do(ctx, raw.B().Pexpire().Key(key).Milliseconds(d.Milliseconds()).Build()).AsInt64(); shortenErr != nil || changed != 1 {
			t.Fatalf("shorten TTL = %d, %v", changed, shortenErr)
		}
	}
	checkHour := func() {
		t.Helper()
		ms, queryErr := raw.Do(ctx, raw.B().Pttl().Key(key).Build()).AsInt64()
		if queryErr != nil || ms < (time.Hour-10*time.Second).Milliseconds() || ms > time.Hour.Milliseconds() {
			t.Fatalf("remaining lifetime = %dms, %v, want one hour", ms, queryErr)
		}
	}
	push := func(offset int64, want bool) {
		t.Helper()
		if ok, _, pushErr := cache.Append(ctx, term, ch, offset, []byte("a")); pushErr != nil || ok != want {
			t.Fatalf("append at %d = %v, %v, want accepted %v", offset, ok, pushErr, want)
		}
	}
	push(0, true)
	checkHour()
	shorten(time.Minute)
	expires := deadline()
	push(0, false)
	if got := cache.Read(ctx, term, ch, 0, 1); string(got) != "a" || deadline() != expires {
		t.Fatal("a read or duplicate extended the deadline or changed the prefix")
	}
	push(1, true)
	checkHour()
	shorten(time.Minute)
	cache.seal(ctx, term)
	checkHour()
	shorten(time.Minute)
	expires = deadline()
	cache.seal(ctx, term)
	if deadline() != expires {
		t.Fatal("a replayed final event extended the deadline")
	}
	if got := cache.Read(ctx, term, ch, 0, 10); string(got) != "aa" {
		t.Fatalf("sealing changed the prefix: %q", got)
	}
	push(2, true)
	checkHour()
	shorten(10 * time.Millisecond)
	// Only Redis observes the key while the cache adapter is idle.
	for deadline() != -2 {
		select {
		case <-ctx.Done():
			t.Fatal("the idle channel did not expire")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if ok, n, appendErr := cache.Append(ctx, term, ch, 3, []byte("late")); ok || n != 0 || appendErr != nil {
		t.Fatalf("late append = %v, %d, %v, want resync at zero", ok, n, appendErr)
	}
}

func TestRedisOutputSharedAcrossClientsAfterEviction(t *testing.T) {
	t.Parallel()
	cfg := redistest.Connect(t).NewConfig()
	open := func() *RedisOutput {
		t.Helper()
		client, err := redis.Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return NewRedisOutput(client)
	}
	a, b := open(), open()
	term := domain.Terminal{TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(), ID: domain.NewTerminalID()}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const ch = domain.ChannelStdout
	data := []byte{0, 255, 1, 0}
	var wg sync.WaitGroup
	accepted := make(chan bool, 16)
	for i := range cap(accepted) {
		cache := []*RedisOutput{a, b}[i%2]
		wg.Go(func() {
			ok, n, err := cache.Append(ctx, term, ch, 0, data)
			if err != nil || n != int64(len(data)) {
				t.Errorf("concurrent append length = %d, error = %v", n, err)
			}
			accepted <- ok
		})
	}
	wg.Wait()
	close(accepted)
	winners := 0
	for ok := range accepted {
		if ok {
			winners++
		}
	}
	if winners != 1 || !bytes.Equal(b.Read(ctx, term, ch, 0, 32), data) {
		t.Fatalf("%d writers advanced the shared prefix, want one exact copy", winners)
	}
	other := term
	other.TenantID = uuid.NewV7()
	if ok, _, err := b.Append(ctx, other, ch, 0, []byte("other")); err != nil || !ok {
		t.Fatalf("other tenant append = %t, %v", ok, err)
	}
	// Remove one complete key instead of changing the server's memory policy.
	raw, err := a.client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Del().Key(a.key(term, ch)).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if ok, n, pushErr := b.Append(ctx, term, ch, int64(len(data)), data); pushErr != nil || ok || n != 0 {
		t.Fatalf("after eviction = (%t, %d, %v), want resync", ok, n, pushErr)
	}
	if b.Read(ctx, term, ch, 0, 1) != nil || string(a.Read(ctx, other, ch, 0, 32)) != "other" {
		t.Fatal("eviction crossed a tenant boundary or retained a suffix")
	}
	if ok, n, pushErr := b.Append(ctx, term, ch, 0, data); pushErr != nil || !ok || n != int64(len(data)) {
		t.Fatalf("resync = (%t, %d, %v)", ok, n, pushErr)
	}
	if !bytes.Equal(a.Read(ctx, term, ch, 1, 2), data[1:3]) {
		t.Fatal("resynced bytes differ")
	}
	cancel()
	if ok, _, pushErr := b.Append(ctx, term, ch, 4, data); ok || !errors.Is(pushErr, context.Canceled) {
		t.Fatalf("canceled append = %t, %v", ok, pushErr)
	}
}
