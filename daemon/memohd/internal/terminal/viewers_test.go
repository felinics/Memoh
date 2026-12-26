//go:build linux || darwin

package terminal_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/terminal"
)

const (
	viewedTerminal = "trm_viewed"
	// shortLease leaves room for several renewals on a busy machine.
	shortLease = time.Second
	renewEvery = 50 * time.Millisecond
)

// viewed is an interactive terminal whose process keeps printing the size it
// sees.
type viewed struct {
	m   *terminal.Manager
	out *proctest.Output
}

func TestTerminalTakesTheSmallestRowsAndColumnsOfItsViewers(t *testing.T) {
	t.Parallel()

	v := startViewed(t, 0)
	v.requireSize(t, "24 80")
	v.update(t, attach("a", 1, 1, 50, 100))
	v.requireSize(t, "50 100")
	v.update(t, attach("b", 1, 1, 30, 140))
	v.requireSize(t, "30 100")
	v.update(t, attach("b", 1, 2, 60, 140))
	v.requireSize(t, "50 100")
	v.update(t, detach("a", 1, 2))
	v.requireSize(t, "60 140")
	// Nobody is left whose window the size could follow.
	v.update(t, detach("b", 1, 3))
	v.requireSize(t, "60 140")
}

// Updates of one viewer can arrive out of order after it reconnects through
// another server instance.
func TestOutdatedViewerUpdatesAreIgnored(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		updates []terminal.ViewerUpdate
		want    string
	}{
		"earlier resize": {
			[]terminal.ViewerUpdate{attach("a", 1, 2, 40, 90), attach("a", 1, 1, 20, 30)}, "40 90",
		},
		"new session starts counting again": {
			[]terminal.ViewerUpdate{attach("a", 1, 7, 40, 90), attach("a", 2, 1, 50, 95)}, "50 95",
		},
		"resize of the previous session": {
			[]terminal.ViewerUpdate{attach("a", 2, 1, 50, 95), attach("a", 1, 8, 20, 30)}, "50 95",
		},
		"detach of the previous session": {
			[]terminal.ViewerUpdate{attach("a", 1, 1, 40, 90), attach("a", 2, 1, 50, 95), detach("a", 1, 9)}, "50 95",
		},
		"resize after the detach that followed it": {
			[]terminal.ViewerUpdate{attach("a", 1, 1, 40, 90), detach("a", 1, 3), attach("a", 1, 2, 20, 30)}, "100 200",
		},
		"attach after the detach that followed it": {
			[]terminal.ViewerUpdate{attach("a", 1, 1, 40, 90), detach("a", 2, 2), attach("a", 2, 1, 20, 30)}, "100 200",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			v := startViewed(t, 0)
			// The other viewer makes the removal of a visible.
			v.update(t, attach("other", 1, 1, 100, 200))
			for _, u := range tc.updates {
				v.update(t, u)
			}
			v.requireSize(t, tc.want)
		})
	}
}

// A closed browser tab sends no detach.
func TestViewerThatStopsRenewingIsRemovedUntilItReturns(t *testing.T) {
	t.Parallel()

	v := startViewed(t, shortLease)
	gone, stays := attach("gone", 1, 1, 30, 140), attach("stays", 1, 1, 50, 100)
	v.requireSizeWhile(t, "30 100", gone, stays)
	v.requireSizeWhile(t, "50 100", stays)
	// The server sends the latest update again once the viewer is reachable.
	v.requireSizeWhile(t, "30 100", gone, stays)
}

// The size follows the remaining viewer even if no further update arrives.
func TestExpiredViewerIsRemovedWithoutAnotherUpdate(t *testing.T) {
	t.Parallel()

	v := startViewed(t, 2*shortLease)
	v.update(t, attach("gone", 1, 1, 30, 140))
	time.Sleep(shortLease)
	v.update(t, attach("stays", 1, 1, 50, 100))
	v.requireSize(t, "30 100")
	if !proctest.Eventually(settleTimeout, func() bool { return v.size(t) == "50 100" }) {
		t.Fatalf("the process sees %q, want %q", v.size(t), "50 100")
	}
}

func TestRenewedViewerIsKeptBeyondItsLease(t *testing.T) {
	t.Parallel()

	v := startViewed(t, shortLease)
	stop := v.renew(t, attach("a", 1, 1, 30, 140), attach("b", 1, 1, 50, 100))
	defer stop()
	v.requireSize(t, "30 100")
	for end := time.Now().Add(3 * shortLease); time.Now().Before(end); {
		v.requireSize(t, "30 100")
	}
}

func TestOutdatedUpdatesDoNotRenewAViewer(t *testing.T) {
	t.Parallel()

	v := startViewed(t, shortLease)
	stays := attach("stays", 1, 1, 50, 100)
	v.requireSizeWhile(t, "30 100", attach("gone", 2, 2, 30, 140), stays)
	v.requireSizeWhile(t, "50 100", attach("gone", 1, 9, 30, 140), attach("gone", 2, 1, 30, 140), stays)
}

func TestTerminalKeepsItsSizeWhenTheLastViewerExpires(t *testing.T) {
	t.Parallel()

	v := startViewed(t, shortLease)
	v.update(t, attach("a", 1, 1, 30, 100))
	v.requireSize(t, "30 100")
	time.Sleep(2 * shortLease)
	v.requireSize(t, "30 100")
	// The expired viewer no longer limits the size.
	v.requireSizeWhile(t, "60 160", attach("b", 1, 1, 60, 160))
}

func TestInvalidViewerUpdatesAreRejected(t *testing.T) {
	t.Parallel()

	v := startViewed(t, 0)
	v.update(t, attach("a", 1, 1, 40, 90))
	for name, u := range map[string]terminal.ViewerUpdate{
		"no viewer":        attach("", 1, 2, 10, 10),
		"long viewer ID":   attach(strings.Repeat("v", 129), 1, 2, 10, 10),
		"no session":       attach("a", 0, 2, 10, 10),
		"no sequence":      attach("a", 1, 0, 10, 10),
		"no rows":          attach("a", 1, 2, 0, 10),
		"no columns":       attach("a", 1, 2, 10, 0),
		"too many rows":    attach("a", 1, 2, 32768, 10),
		"too many columns": attach("a", 1, 2, 10, 32768),
	} {
		if err := v.m.UpdateViewer(t.Context(), viewedTerminal, u); !errors.Is(err, terminal.ErrInvalidViewer) {
			t.Errorf("%s: UpdateViewer = %v, want ErrInvalidViewer", name, err)
		}
	}
	v.requireSize(t, "40 90")
	v.update(t, attach("a", 1, 2, 45, 95))
	v.requireSize(t, "45 95")
}

func TestOnlyRunningInteractiveTerminalsHaveViewers(t *testing.T) {
	t.Parallel()

	v := startViewed(t, 0)
	startTerminal(t, v.m, terminal.Request{TerminalID: "trm_command", StartSeq: 1, Spec: proctest.Shell("exec sleep 60")})
	if err := v.m.Kill(t.Context(), viewedTerminal, true); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	for _, id := range []string{viewedTerminal, "trm_command", "trm_unknown"} {
		if err := v.m.UpdateViewer(t.Context(), id, attach("a", 1, 1, 40, 90)); !errors.Is(err, terminal.ErrNotInteractive) {
			t.Errorf("UpdateViewer(%s) = %v, want ErrNotInteractive", id, err)
		}
	}
}

// Updates and expiring leases must not reach the pseudo-terminal once it is
// closed.
func TestViewersChangeWhileTheTerminalIsKilled(t *testing.T) {
	t.Parallel()

	v := startViewed(t, time.Millisecond)
	var wg sync.WaitGroup
	for _, viewer := range []string{"a", "b", "c"} {
		wg.Go(func() {
			for seq := int64(1); ; seq++ {
				err := v.m.UpdateViewer(t.Context(), viewedTerminal, attach(viewer, 1, seq, uint16(20+seq%50), 80))
				if errors.Is(err, terminal.ErrNotInteractive) {
					return
				}
				if err != nil {
					t.Errorf("UpdateViewer: %v", err)
					return
				}
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	if err := v.m.Kill(t.Context(), viewedTerminal, true); err != nil {
		t.Errorf("Kill: %v", err)
	}
	wg.Wait()
}

func attach(viewer string, session, seq int64, rows, cols uint16) terminal.ViewerUpdate {
	return terminal.ViewerUpdate{ViewerID: viewer, Session: session, Seq: seq, Size: proc.Size{Rows: rows, Cols: cols}}
}

func detach(viewer string, session, seq int64) terminal.ViewerUpdate {
	return terminal.ViewerUpdate{ViewerID: viewer, Session: session, Seq: seq, Detach: true}
}

// startViewed starts the terminal at 24 rows and 80 columns; a zero lease
// keeps the default.
func startViewed(t *testing.T, lease time.Duration) *viewed {
	t.Helper()
	m := newManager(t, openStore(t, statePath(t)), terminal.StartProcess)
	m.SetObserver(terminal.Observer{Error: func(id string, err error) { t.Errorf("%s: %v", id, err) }})
	if lease > 0 {
		terminal.SetViewerLease(m, lease)
	}
	spec := proctest.Shell(`while :; do echo "size=$(stty size)"; sleep 0.02; done`)
	spec.TTY = &proc.Size{Rows: 24, Cols: 80}
	p := startTerminal(t, m, terminal.Request{TerminalID: viewedTerminal, StartSeq: 1, Spec: spec})
	return &viewed{m: m, out: proctest.Collect(p.PTY())}
}

func (v *viewed) update(t *testing.T, u terminal.ViewerUpdate) {
	t.Helper()
	if err := v.m.UpdateViewer(t.Context(), viewedTerminal, u); err != nil {
		t.Fatalf("UpdateViewer(%+v): %v", u, err)
	}
}

// renew sends the updates repeatedly until the returned function is called.
func (v *viewed) renew(t *testing.T, updates ...terminal.ViewerUpdate) func() {
	t.Helper()
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			for _, u := range updates {
				if err := v.m.UpdateViewer(t.Context(), viewedTerminal, u); err != nil {
					t.Errorf("UpdateViewer(%+v): %v", u, err)
				}
			}
			select {
			case <-done:
				return
			case <-time.After(renewEvery):
			}
		}
	})
	return func() {
		close(done)
		wg.Wait()
	}
}

// requireSize fails unless the process now sees size.
func (v *viewed) requireSize(t *testing.T, size string) {
	t.Helper()
	if got := v.size(t); got != size {
		t.Fatalf("the process sees %q, want %q", got, size)
	}
}

// requireSizeWhile fails unless the process comes to see size while the
// updates are repeated.
func (v *viewed) requireSizeWhile(t *testing.T, size string, updates ...terminal.ViewerUpdate) {
	t.Helper()
	defer v.renew(t, updates...)()
	if !proctest.Eventually(settleTimeout, func() bool { return v.size(t) == size }) {
		t.Fatalf("the process sees %q, want %q", v.size(t), size)
	}
}

// size returns a size that the process read after the call.
func (v *viewed) size(t *testing.T) string {
	t.Helper()
	// The line being printed now may hold an older size; the one after the
	// next complete line does not.
	seen := len(v.sizes())
	if !proctest.Eventually(settleTimeout, func() bool { return len(v.sizes()) >= seen+2 }) {
		t.Fatalf("the process stopped printing its size; output:\n%s", v.out)
	}
	sizes := v.sizes()
	return sizes[len(sizes)-1]
}

// sizes returns the sizes on the complete lines printed so far.
func (v *viewed) sizes() []string {
	lines := strings.Split(v.out.String(), "\n")
	var sizes []string
	for _, line := range lines[:len(lines)-1] {
		if size, ok := strings.CutPrefix(strings.TrimSpace(line), "size="); ok {
			sizes = append(sizes, size)
		}
	}
	return sizes
}

func TestDetachRetryAppliesTheRemainingWindow(t *testing.T) {
	t.Parallel()
	v := startViewed(t, 0)
	v.update(t, attach("wide", 1, 1, 50, 120))
	v.update(t, attach("small", 1, 1, 20, 80))
	v.requireSize(t, "20 80")
	temporary := errors.New("temporary resize failure")
	terminal.FailNextResize(v.m, viewedTerminal, temporary)
	left := detach("small", 1, 2)
	if err := v.m.UpdateViewer(t.Context(), viewedTerminal, left); !errors.Is(err, temporary) {
		t.Fatal("lost resize error", err)
	}
	v.update(t, left)
	v.requireSize(t, "50 120")
	v.update(t, attach("small", 1, 1, 10, 30))
	v.requireSize(t, "50 120")
}
