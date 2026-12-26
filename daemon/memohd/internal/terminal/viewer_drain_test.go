package terminal

import (
	"errors"
	"testing"
)

func TestForcedDrainPreservesPrefixAndReportsGap(t *testing.T) {
	feed := &ViewerFeed{drained: make(chan struct{})}
	feed.append(ViewerDelta{Output: "prefix"})
	feed.awaitDrain(0)
	feed.append(ViewerDelta{Output: "late"})
	d, err := feed.Next(t.Context(), 0)
	if err != nil || d.Output != "prefix" || d.Seq != 1 {
		t.Fatal(d, err)
	}
	if _, err = feed.Next(t.Context(), d.Seq); !errors.Is(err, ErrSnapshotRequired) {
		t.Fatalf("forced close returned %v instead of a gap", err)
	}
}
