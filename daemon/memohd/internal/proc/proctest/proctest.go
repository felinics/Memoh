//go:build linux || darwin || windows

// Package proctest provides helpers for tests that start real processes.
package proctest

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
)

const pollInterval = 20 * time.Millisecond

// Output collects everything read from a reader in the background.
type Output struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// RequireStartError fails the test unless err carries a *proc.StartError
// with the wanted reason.
func RequireStartError(tb testing.TB, err error, want proc.StartReason) {
	tb.Helper()
	startErr, ok := errors.AsType[*proc.StartError](err)
	if !ok {
		tb.Fatalf("error = %v, want a start failure with reason %q", err, want)
	}
	if startErr.Reason != want {
		tb.Fatalf("start failure reason = %q (%v), want %q", startErr.Reason, startErr.Err, want)
	}
}

// ExitsWithin reports whether p exits within d.
func ExitsWithin(p *proc.Process, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		_ = p.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// Eventually polls cond until it returns true or timeout elapses and reports
// whether cond returned true.
func Eventually(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(pollInterval)
	}
}

// Exists reports whether path exists.
func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// WaitForPID waits until path holds a decimal PID followed by a newline and
// returns it. Writers should create the file by rename so it appears whole.
func WaitForPID(tb testing.TB, path string, timeout time.Duration) int {
	tb.Helper()
	var pid int
	ok := Eventually(timeout, func() bool {
		data, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			return false
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			return false
		}
		pid = n
		return true
	})
	if !ok {
		tb.Fatalf("no PID written to %s within %s", path, timeout)
	}
	return pid
}

// Collect starts copying r into a new Output until r returns an error.
func Collect(r io.Reader) *Output {
	o := &Output{}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				o.mu.Lock()
				o.buf.Write(buf[:n])
				o.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	return o
}

// WaitFor reports whether the collected output contains substr within timeout.
func (o *Output) WaitFor(substr string, timeout time.Duration) bool {
	return Eventually(timeout, func() bool {
		return strings.Contains(o.String(), substr)
	})
}

// String returns the output collected so far.
func (o *Output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}
