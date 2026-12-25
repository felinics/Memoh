package linkhub

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type outputCacheUnderTest interface {
	Append(context.Context, domain.Terminal, domain.Channel, int64, []byte) (accepted bool, length int64, err error)
	Read(context.Context, domain.Terminal, domain.Channel, int64, int64) []byte
}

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

func TestMemoryOutput(t *testing.T) {
	t.Parallel()
	checkOutputCache(t, NewMemoryOutput())
}

func checkOutputCache(t *testing.T, cache outputCacheUnderTest) {
	t.Helper()
	const stdout = domain.ChannelStdout
	const first = "abc"
	term := domain.Terminal{TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(), ID: domain.NewTerminalID()}
	for _, step := range []struct {
		offset   int64
		data     string
		accepted bool
		want     string
	}{
		{1, "b", false, ""},
		{0, first, true, first},
		{3, "", false, first},
		{0, first, false, first},
		{2, "cdef", false, first},
		{4, "ef", false, first},
		{3, "def", true, "abcdef"},
	} {
		data := []byte(step.data)
		ok, n, err := cache.Append(t.Context(), term, stdout, step.offset, data)
		if len(data) > 0 {
			data[0] = 'x'
		}
		got := cache.Read(t.Context(), term, stdout, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		if ok != step.accepted || n != int64(len(step.want)) || string(got) != step.want {
			t.Fatalf("append %q at %d = (%t, %d), prefix %q, want (%t, %d), %q", step.data, step.offset, ok, n, got, step.accepted, len(step.want), step.want)
		}
	}
	checkOutputReads(t, cache, term)
	checkOutputRace(t, cache, term)
	checkChannelCapacity(t, cache, term)
}

func checkOutputReads(t *testing.T, cache outputCacheUnderTest, term domain.Terminal) {
	t.Helper()
	const stdout = domain.ChannelStdout
	part := cache.Read(t.Context(), term, stdout, 2, 3)
	if string(part) != "cde" {
		t.Fatalf("read at 2 = %q, want cde", part)
	}
	part[0] = 'x'
	if got := cache.Read(t.Context(), term, stdout, 2, 20); string(got) != "cdef" {
		t.Fatalf("another reader changed the prefix: %q", got)
	}
	if got := cache.Read(t.Context(), term, stdout, 6, 1); got != nil {
		t.Fatalf("read past prefix = %q, want miss", got)
	}
	otherTenant, otherWorkspace, otherTerminal := term, term, term
	otherTenant.TenantID = uuid.NewV7()
	otherWorkspace.WorkspaceID = public.NewWorkspaceID()
	otherTerminal.ID = domain.NewTerminalID()
	for _, other := range []domain.Terminal{otherTenant, otherWorkspace, otherTerminal} {
		if got := cache.Read(t.Context(), other, stdout, 0, 1); got != nil {
			t.Fatalf("output escaped its owner: %q", got)
		}
	}
	for _, span := range [][2]int64{{-1, 3}, {0, 0}, {0, -1}, {math.MaxInt64, 1}} {
		if got := cache.Read(t.Context(), term, stdout, span[0], span[1]); got != nil {
			t.Fatalf("read %v = %q, want miss", span, got)
		}
	}
}

func checkOutputRace(t *testing.T, cache outputCacheUnderTest, term domain.Terminal) {
	t.Helper()
	const stdout = domain.ChannelStdout
	type result struct {
		accepted bool
		length   int64
		err      error
	}
	replies := make(chan result, 2)
	for range 2 {
		go func() {
			ok, n, err := cache.Append(t.Context(), term, stdout, 6, []byte("gh"))
			replies <- result{ok, n, err}
		}()
	}
	a, b := <-replies, <-replies
	if a.err != nil || b.err != nil || a.accepted == b.accepted || a.length != 8 || b.length != 8 || string(cache.Read(t.Context(), term, stdout, 0, 16)) != "abcdefgh" {
		t.Fatalf("racing append results = %+v, %+v, want one copy", a, b)
	}
}

func checkChannelCapacity(t *testing.T, cache outputCacheUnderTest, term domain.Terminal) {
	t.Helper()
	const stderr = domain.ChannelStderr
	const limit = 1 << 20
	data := bytes.Repeat([]byte{'z'}, limit)
	if ok, n, err := cache.Append(t.Context(), term, stderr, 0, append(data, 'x')); err != nil || ok || n != 0 {
		t.Fatalf("oversized first chunk = (%t, %d, %v), want no prefix", ok, n, err)
	}
	if ok, n, err := cache.Append(t.Context(), term, domain.ChannelStdout, 8, data); err != nil || ok || n != 8 {
		t.Fatalf("chunk straddling the limit = (%t, %d, %v), want original eight bytes", ok, n, err)
	}
	if ok, n, err := cache.Append(t.Context(), term, stderr, 0, data); err != nil || !ok || n != limit {
		t.Fatalf("fill stderr = (%t, %d, %v), want full channel", ok, n, err)
	}
	if ok, n, err := cache.Append(t.Context(), term, stderr, limit, []byte("x")); err != nil || ok || n != limit {
		t.Fatalf("append past limit = (%t, %d, %v), want rejection at %d", ok, n, err, limit)
	}
	if got := cache.Read(t.Context(), term, stderr, 0, math.MaxInt64); !bytes.Equal(got, data) {
		t.Fatalf("full stderr differs from prefix, length %d", len(got))
	}
}
