package wire

import (
	"errors"
	"io"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type blockingReadCloser struct {
	mu       sync.Mutex
	closed   bool
	closedCh chan struct{}
	chunks   chan []byte
}

func newBlockingReadCloser() *blockingReadCloser {
	return &blockingReadCloser{
		closedCh: make(chan struct{}),
		chunks:   make(chan []byte, 4),
	}
}

func (b *blockingReadCloser) Read(p []byte) (int, error) {
	select {
	case chunk := <-b.chunks:
		return copy(p, chunk), nil
	case <-b.closedCh:
		return 0, io.ErrClosedPipe
	}
}

func (b *blockingReadCloser) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed {
		b.closed = true
		close(b.closedCh)
	}
	return nil
}

func TestIdleTimeoutReaderSynctest(t *testing.T) {
	t.Parallel()

	t.Run("stalled read times out and closes body", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			body := newBlockingReadCloser()
			r := newIdleTimeoutReader(body, 2*time.Second)
			t.Cleanup(func() { _ = r.Close() })

			readErrCh := make(chan error, 1)
			go func() {
				buf := make([]byte, 16)
				_, err := r.Read(buf)
				readErrCh <- err
			}()

			synctest.Wait()
			time.Sleep(2*time.Second - time.Millisecond)
			synctest.Wait()
			if r.timedOut.Load() {
				t.Fatal("timedOut became true before idle timeout elapsed")
			}

			time.Sleep(time.Millisecond)
			synctest.Wait()
			err := <-readErrCh
			if !errors.Is(err, io.ErrClosedPipe) || !r.timedOut.Load() {
				t.Fatalf("after timeout: err=%v timedOut=%v, want io.ErrClosedPipe and true", err, r.timedOut.Load())
			}
		})
	})

	t.Run("active reads reset timeout and disarm cleanly", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			body := newBlockingReadCloser()
			r := newIdleTimeoutReader(body, 2*time.Second)
			t.Cleanup(func() { _ = r.Close() })

			done := make(chan string, 1)
			go func() {
				buf := make([]byte, 32)
				n1, err1 := r.Read(buf)
				if err1 != nil {
					done <- "err1:" + err1.Error()
					return
				}
				n2, err2 := r.Read(buf[n1:])
				if err2 != nil {
					done <- "err2:" + err2.Error()
					return
				}
				done <- string(buf[:n1+n2])
			}()

			synctest.Wait()
			time.Sleep(1500 * time.Millisecond)
			body.chunks <- []byte("part1-")
			synctest.Wait()

			time.Sleep(1500 * time.Millisecond)
			body.chunks <- []byte("part2")
			synctest.Wait()

			if got := <-done; got != "part1-part2" {
				t.Fatalf("got %q, want part1-part2", got)
			}

			// Advancing past multiple timeouts after disarm must never trip timedOut.
			time.Sleep(5 * time.Second)
			synctest.Wait()
			if r.timedOut.Load() {
				t.Fatal("timedOut tripped after reads completed and disarmed")
			}
		})
	})

	t.Run("close before timeout never sets timedOut", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			body := newBlockingReadCloser()
			r := newIdleTimeoutReader(body, 2*time.Second)

			readErrCh := make(chan error, 1)
			go func() {
				buf := make([]byte, 16)
				_, err := r.Read(buf)
				readErrCh <- err
			}()

			synctest.Wait()
			time.Sleep(time.Second)
			if err := r.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			synctest.Wait()
			if err := <-readErrCh; !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("after Close: read err=%v, want io.ErrClosedPipe", err)
			}

			time.Sleep(5 * time.Second)
			synctest.Wait()
			if r.timedOut.Load() {
				t.Fatal("timedOut tripped after explicit Close")
			}
		})
	})
}
