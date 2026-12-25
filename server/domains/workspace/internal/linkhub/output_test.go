package linkhub

import (
	"bytes"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestOutputExpiresAfterOneHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := NewMemoryOutput()
		term := domain.Terminal{TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(), ID: domain.NewTerminalID()}
		const ch = domain.ChannelStdout
		for _, step := range []struct {
			after    time.Duration
			offset   int64
			accepted bool
			want     string
		}{
			{0, 0, true, "a"},
			{59 * time.Minute, 1, true, "aa"},
			{59 * time.Minute, 0, false, "aa"}, // A duplicate does not refresh the deadline.
			{time.Minute, 2, false, ""},        // After expiry a late chunk must resync at zero.
			{0, 0, true, "a"},
		} {
			time.Sleep(step.after)
			ok, n, err := o.Append(t.Context(), term, ch, step.offset, []byte("a"))
			if err != nil || ok != step.accepted || n != int64(len(step.want)) {
				t.Fatalf("append at %d after %s = (%t, %d), want prefix %q", step.offset, step.after, ok, n, step.want)
			}
			if got := o.Read(t.Context(), term, ch, 0, 3); string(got) != step.want {
				t.Fatalf("prefix after %s = %q, want %q", step.after, got, step.want)
			}
		}
		time.Sleep(59 * time.Minute)
		o.Seal(t.Context(), term)
		time.Sleep(59 * time.Minute)
		if got := o.Read(t.Context(), term, ch, 0, 3); string(got) != "a" {
			t.Fatalf("before seal expiry = %q", got)
		}
		o.Seal(t.Context(), term) // Replaying the same final event must not pin the entry.
		time.Sleep(time.Minute)
		synctest.Wait()
		if o.allocated != 0 || len(o.channels) != 0 {
			t.Fatalf("idle cache retained %d bytes in %d channels after expiry", o.allocated, len(o.channels))
		}
		if got := o.Read(t.Context(), term, ch, 0, 3); got != nil {
			t.Fatalf("expired output = %q, want miss", got)
		}
	})
}

func TestOutputEvictsWholePrefixes(t *testing.T) {
	const ch = domain.ChannelStdout
	for _, budget := range []struct{ channels, bytes int }{{2, 4096}, {100, 128}} {
		o := NewMemoryOutput()
		o.maxChannels, o.maxBytes = budget.channels, budget.bytes
		add := func() domain.Terminal {
			term := domain.Terminal{ID: domain.NewTerminalID()}
			if ok, n, err := o.Append(t.Context(), term, ch, 0, make([]byte, 64)); err != nil || !ok || n != 64 {
				t.Fatalf("fill channel = (%t, %d)", ok, n)
			}
			return term
		}
		a, b := add(), add()
		o.Seal(t.Context(), a)
		c := add()
		if o.Read(t.Context(), b, ch, 0, 1) != nil || len(o.Read(t.Context(), a, ch, 0, 64)) != 64 || len(o.Read(t.Context(), c, ch, 0, 64)) != 64 {
			t.Fatalf("wrong prefix evicted for budget %+v", budget)
		}
		if ok, n, err := o.Append(t.Context(), b, ch, 64, []byte("stale")); err != nil || ok || n != 0 {
			t.Fatalf("late chunk after eviction = (%t, %d), want resync at 0", ok, n)
		}
	}
}

func TestOutputReadsRemainPrefixesDuringConcurrentEviction(t *testing.T) {
	cache := NewMemoryOutput()
	cache.maxChannels = 2
	const ch = domain.ChannelStdout
	var writers sync.WaitGroup
	for i := range 8 {
		writers.Go(func() {
			term := domain.Terminal{ID: domain.NewTerminalID()}
			file := []byte(fmt.Sprintf("%d:abcdefghijklmnop", i))
			var offset int64
			for range 128 {
				_, next, err := cache.Append(t.Context(), term, ch, offset, file[offset:offset+1])
				if err != nil {
					t.Error(err)
					return
				}
				offset = next
				got := cache.Read(t.Context(), term, ch, 0, 100)
				if !bytes.HasPrefix(file, got) {
					t.Errorf("read %q, want prefix of %q", got, file)
					return
				}
				if offset == int64(len(file)) {
					term.ID, offset = domain.NewTerminalID(), 0
				}
			}
		})
	}
	writers.Wait()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if len(cache.channels) > cache.maxChannels || cache.allocated > cache.maxBytes {
		t.Fatalf("cache retained %d channels and %d bytes", len(cache.channels), cache.allocated)
	}
}
