package sweep_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sweep"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type reader struct{}

func (reader) WithinSystemRead(ctx context.Context, read func(context.Context, db.GlobalReader) error) error {
	return read(ctx, nil)
}

func TestDeliveryReadBudgetOnlyYieldsAfterProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pos sweep.Cursor[int]
		var at []time.Time
		pass := sweep.New(reader{}, func(ctx context.Context, _ db.GlobalReader, cutoff time.Time, after *int) ([]int, *int, error) {
			at = append(at, cutoff)
			switch len(at) {
			case 1, 3, 4:
				<-ctx.Done()
				return nil, nil, ctx.Err()
			case 2:
				return []int{1}, new(1), nil
			default:
				if after == nil || *after != 1 {
					t.Fatal("lost page position")
				}
				return []int{2}, nil, nil
			}
		})
		run := func() (sweep.Report, error) {
			return pass.Resume(t.Context(), &pos, time.Now, 2, time.Second, time.Minute,
				func(_ context.Context, _ time.Time, page []int, _ bool) *int { return &page[0] })
		}
		if r, err := run(); !errors.Is(err, context.DeadlineExceeded) || r.PausedAtCursor || !pos.Cutoff.IsZero() || pos.After != nil {
			t.Fatalf("first read: %+v %+v %v", r, pos, err)
		}
		if r, err := run(); err != nil || !r.PausedAtCursor || r.Pages != 1 || pos.After == nil || *pos.After != 1 || !at[1].After(at[0]) {
			t.Fatalf("late read: %+v %+v %v", r, pos, err)
		}
		saved := pos
		if r, err := run(); !errors.Is(err, context.DeadlineExceeded) || r.PausedAtCursor || pos != saved {
			t.Fatalf("failed resume: %+v %+v %v", r, pos, err)
		}
		if r, err := run(); err != nil || r.PausedAtCursor || pos.After != nil || !pos.Cutoff.IsZero() || !at[4].Equal(saved.Cutoff) {
			t.Fatalf("recovery: %+v %+v %v", r, pos, err)
		}
	})
}
