package linktest

import (
	"bytes"
	"context"
	"math"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// OutputCache is the behavior under test for an output cache or its test adapter.
type OutputCache interface {
	Append(context.Context, domain.Terminal, domain.Channel, int64, []byte) (accepted bool, length int64, err error)
	Read(context.Context, domain.Terminal, domain.Channel, int64, int64) []byte
}

// CheckOutputCache checks a fresh cache with room for two full channels.
func CheckOutputCache(t *testing.T, cache OutputCache) {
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

func checkOutputReads(t *testing.T, cache OutputCache, term domain.Terminal) {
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

func checkOutputRace(t *testing.T, cache OutputCache, term domain.Terminal) {
	t.Helper()
	const stdout = domain.ChannelStdout
	// Two copies of the same chunk, one read from the daemon and one
	// pushed by it, must advance the prefix exactly once.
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

func checkChannelCapacity(t *testing.T, cache OutputCache, term domain.Terminal) {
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
