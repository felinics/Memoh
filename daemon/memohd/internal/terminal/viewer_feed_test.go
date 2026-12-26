//go:build linux || darwin

package terminal_test

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/terminal"
)

func TestViewerFeedReplaysOutputAndEffectiveSizesInOneOrder(t *testing.T) {
	t.Parallel()
	m, feed := startFeed(t, `stty -echo; printf 'ready!'; while read -r line; do printf '%s=' "$line"; stty size; done`)
	ctx, cancel := context.WithTimeout(t.Context(), settleTimeout)
	defer cancel()
	first := nextDelta(ctx, t, feed, 0)
	if first.Size != (proc.Size{Rows: 24, Cols: 80}) || first.Output != "" {
		t.Fatalf("initial record: %+v", first)
	}
	seq := readBytes(ctx, t, feed, first.Seq, "ready!")
	for _, update := range []terminal.ViewerUpdate{
		attach("a", 1, 1, 40, 90), attach("a", 1, 1, 40, 90), attach("b", 1, 2, 30, 120), attach("b", 1, 1, 20, 60),
	} {
		if err := m.UpdateViewer(ctx, viewedTerminal, update); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.UpdateViewer(ctx, viewedTerminal, attach("a", 1, 2, 0, 90)); !errors.Is(err, terminal.ErrInvalidViewer) {
		t.Fatalf("invalid resize: %v", err)
	}
	for _, want := range []proc.Size{{Rows: 40, Cols: 90}, {Rows: 30, Cols: 90}} {
		d := nextDelta(ctx, t, feed, seq)
		if d.Size != want || d.Output != "" {
			t.Fatalf("got %+v, want resize to %+v", d, want)
		}
		seq = d.Seq
	}
	requireWrite(t, m, viewedTerminal, uuid.NewV7(), "size\n", terminal.WriteApplied)
	last := readBytes(ctx, t, feed, seq, "size=30 90\r\n")
	// The second viewer resumes after the size changes, even if the shell stays quiet.
	if got := readBytes(ctx, t, feed, seq, "size=30 90\r\n"); got != last {
		t.Fatalf("resumed at %d, want %d", got, last)
	}
}

func TestViewerFeedDrainsWithoutAReaderAndRequiresSnapshotAfterTrim(t *testing.T) {
	t.Parallel()
	finished := filepath.Join(t.TempDir(), "sent")
	_, feed := startFeed(t, `stty raw -echo; dd if=/dev/zero bs=65536 count=32 2>/dev/null; touch "$1"; exec sleep 60`, finished)
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(finished) }) {
		t.Fatal("a terminal with no active reader blocked on output")
	}
	ctx, cancel := context.WithTimeout(t.Context(), settleTimeout)
	defer cancel()
	if _, err := feed.Next(ctx, 0); !errors.Is(err, terminal.ErrSnapshotRequired) {
		t.Fatalf("trimmed cursor: %v, want a snapshot request", err)
	}
}

func TestViewerFeedWakesEveryReaderAndEndsAfterTheLastOutput(t *testing.T) {
	t.Parallel()
	m, feed := startFeed(t, `stty -echo; printf 'ready!'; read -r line; printf '\033[31m\377!\033[0m'`)
	ctx, cancel := context.WithTimeout(t.Context(), settleTimeout)
	defer cancel()
	seq := readBytes(ctx, t, feed, 1, "ready!")
	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, err := feed.Next(canceled, seq); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait: %v", err)
	}
	if _, err := feed.Next(ctx, seq+1); !errors.Is(err, terminal.ErrInvalidCursor) {
		t.Fatalf("future cursor: %v", err)
	}
	results := make(chan string, 2)
	for range 2 {
		go func() {
			var output strings.Builder
			for after := seq; ; {
				d, err := feed.Next(ctx, after)
				if errors.Is(err, io.EOF) {
					results <- output.String()
					return
				}
				if err != nil || d.Seq != after+1 {
					results <- "incomplete feed"
					return
				}
				output.WriteString(d.Output)
				after = d.Seq
			}
		}()
	}
	requireWrite(t, m, viewedTerminal, uuid.NewV7(), "go\n", terminal.WriteApplied)
	for range 2 {
		if got := <-results; got != "\x1b[31m\xff!\x1b[0m" {
			t.Fatalf("final output = %q", got)
		}
	}
}

func TestViewerFeedKeepsTheLastBytesOfAShortCommand(t *testing.T) {
	t.Parallel()
	_, feed := startFeed(t, `stty raw -echo; dd if=/dev/zero bs=65536 count=2 2>/dev/null; printf 'end'`)
	ctx, cancel := context.WithTimeout(t.Context(), settleTimeout)
	defer cancel()
	seq := readBytes(ctx, t, feed, 1, strings.Repeat("\x00", 128<<10)+"end")
	if _, err := feed.Next(ctx, seq); !errors.Is(err, io.EOF) {
		t.Fatalf("short command: %v", err)
	}
}

func TestViewerFeedContinuesAcrossWrapWithoutSkippingAResize(t *testing.T) {
	t.Parallel()
	m, feed := startFeed(t, `printf 'ready!'; exec sleep 60`)
	ctx, cancel := context.WithTimeout(t.Context(), settleTimeout)
	defer cancel()
	seq := readBytes(ctx, t, feed, 1, "ready!")
	for n := int64(1); n <= 300; n++ {
		u := attach("a", 1, n, 30+uint16(n%2), 85)
		if err := m.UpdateViewer(ctx, viewedTerminal, u); err != nil {
			t.Fatal(err)
		}
		d := nextDelta(ctx, t, feed, seq)
		if d.Size != u.Size || d.Output != "" {
			t.Fatalf("record %d: %+v, want %+v", d.Seq, d, u.Size)
		}
		seq = d.Seq
	}
	if _, err := feed.Next(ctx, 0); !errors.Is(err, terminal.ErrSnapshotRequired) {
		t.Fatalf("old cursor after resizes: %v", err)
	}
	if d := nextDelta(ctx, t, feed, seq-2); d.Size.Rows != 31 {
		t.Fatalf("resume: %+v, want 31 rows", d)
	}
}

func TestViewerFeedStopsOnKillAndRefusesFileOutput(t *testing.T) {
	t.Parallel()
	m, feed := startFeed(t, `printf 'ready!'; exec sleep 60`)
	ctx, cancel := context.WithTimeout(t.Context(), settleTimeout)
	defer cancel()
	seq := readBytes(ctx, t, feed, 1, "ready!")
	if err := m.Kill(ctx, viewedTerminal, true); err != nil {
		t.Fatal(err)
	}
	if _, err := feed.Next(ctx, seq); !errors.Is(err, io.EOF) {
		t.Fatalf("killed terminal: %v", err)
	}
	if _, err := m.StartWithFeed(ctx, terminal.Request{TerminalID: "trm_files", StartSeq: 1, Spec: proctest.Success()}); !errors.Is(err, terminal.ErrNotInteractive) {
		t.Fatalf("non-interactive command: %v", err)
	}
}

func startFeed(t *testing.T, script string, args ...string) (*terminal.Manager, *terminal.ViewerFeed) {
	t.Helper()
	m := newManager(t, openStore(t, statePath(t)), terminal.StartProcess)
	spec := proctest.Shell(script, args...)
	spec.TTY = &proc.Size{Rows: 24, Cols: 80}
	feed, err := m.StartWithFeed(t.Context(), terminal.Request{TerminalID: viewedTerminal, StartSeq: 1, Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		if err := m.Kill(ctx, viewedTerminal, true); err != nil {
			t.Error(err)
		}
	})
	return m, feed
}

func nextDelta(ctx context.Context, t *testing.T, feed *terminal.ViewerFeed, after uint64) terminal.ViewerDelta {
	t.Helper()
	d, err := feed.Next(ctx, after)
	if err != nil || d.Seq != after+1 {
		t.Fatalf("after %d: %+v, %v", after, d, err)
	}
	return d
}

func readBytes(ctx context.Context, t *testing.T, feed *terminal.ViewerFeed, after uint64, want string) uint64 {
	t.Helper()
	var got strings.Builder
	for got.Len() < len(want) {
		d := nextDelta(ctx, t, feed, after)
		if d.Output == "" || d.Size != (proc.Size{}) {
			t.Fatalf("unexpected resize: %+v", d)
		}
		got.WriteString(d.Output)
		after = d.Seq
	}
	if got.String() != want {
		t.Fatalf("output length %d, want %d, first bytes %q", got.Len(), len(want), got.String()[:min(64, got.Len())])
	}
	return after
}
