package agentsession

import (
	"context"
	"errors"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/db"
)

type preflightReader struct{ open bool }

func (p *preflightReader) WithinSystemRead(ctx context.Context, fn func(context.Context, db.GlobalReader) error) error {
	p.open = true
	defer func() { p.open = false }()
	return fn(ctx, nil)
}

func TestPreflightVisitsEachPageOutsideTransactionAndStopsOnFirstError(t *testing.T) {
	t.Parallel()
	pool := &preflightReader{}
	stop := errors.New("active dynamic wait")
	reads, visits := 0, 0
	scan := func(_ context.Context, _ db.GlobalReader, after *int, limit int32) ([]int, *int, error) {
		if !pool.open || reads != visits || reads >= 2 || limit != 128 {
			t.Fatalf("unexpected scan: open=%t reads=%d visits=%d limit=%d", pool.open, reads, visits, limit)
		}
		if (reads == 0 && after != nil) || (reads != 0 && (after == nil || *after != reads)) {
			t.Fatalf("invalid cursor after %d reads: %v", reads, after)
		}
		reads++
		next := reads
		return []int{reads}, &next, nil
	}
	err := visitPages(t.Context(), pool, scan, func(page []int) error {
		visits++
		if pool.open || len(page) != 1 || page[0] != visits {
			t.Fatalf("unexpected visit: open=%t visits=%d page=%v", pool.open, visits, page)
		}
		if visits == 2 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || reads != 2 || visits != 2 {
		t.Fatalf("expected immediate stop on page two: reads=%d visits=%d err=%v", reads, visits, err)
	}
}
