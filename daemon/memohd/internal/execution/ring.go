package execution

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
)

const (
	// ActiveOutputBytes bounds the circular byte buffer of one active terminal.
	ActiveOutputBytes = 1 << 20
	ptyReadSize       = 4096
)

// ErrInvalidOffset reports a negative or out-of-range output offset.
var ErrInvalidOffset = errors.New("execution: invalid output offset")

// OutputRange is a contiguous slice of merged terminal output addressed by
// absolute byte offset. Offset greater than requested reports a gap.
type OutputRange struct {
	Data   []byte
	Offset int64
	EOF    bool
}

// outputRing holds up to ActiveOutputBytes of merged PTY output using absolute
// byte offsets. Writes never block on readers.
type outputRing struct {
	mu         sync.Mutex
	buf        []byte
	head       int
	size       int
	ring       bool
	base       int64
	total      int64
	eof        bool
	incomplete bool
	drained    chan struct{}
}

func newOutputRing() *outputRing {
	return &outputRing{drained: make(chan struct{})}
}

func (r *outputRing) startDrain(pty *proc.PTY) {
	go r.drain(pty)
}

func (r *outputRing) drain(pty *proc.PTY) {
	defer close(r.drained)
	buf := make([]byte, ptyReadSize)
	for {
		n, err := pty.Read(buf)
		if n > 0 {
			r.append(buf[:n])
		}
		if err != nil {
			incomplete := !errors.Is(err, syscall.EIO) && !errors.Is(err, os.ErrClosed) && !errors.Is(err, io.EOF)
			r.mu.Lock()
			if !r.eof {
				r.eof = true
				r.incomplete = r.incomplete || incomplete
			}
			r.mu.Unlock()
			return
		}
	}
}

func (r *outputRing) awaitDrain(limit time.Duration) (int64, bool) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-r.drained:
	case <-timer.C:
		r.mu.Lock()
		r.eof = true
		r.incomplete = true
		total, incomplete := r.total, r.incomplete
		r.mu.Unlock()
		return total, incomplete
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.eof = true
	return r.total, r.incomplete
}

func (r *outputRing) markFinalWithoutPTY() (int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.eof = true
	return r.total, r.incomplete
}

func (r *outputRing) append(p []byte) {
	if len(p) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.eof {
		return
	}
	if !r.ring && len(r.buf)+len(p) <= ActiveOutputBytes {
		r.buf = append(r.buf, p...)
		r.size = len(r.buf)
		r.total += int64(len(p))
		return
	}
	if !r.ring {
		r.promoteToRingLocked()
	}
	r.writeRingLocked(p)
}

func (r *outputRing) promoteToRingLocked() {
	ringBuf := make([]byte, ActiveOutputBytes)
	keep := min(len(r.buf), ActiveOutputBytes)
	copy(ringBuf, r.buf[len(r.buf)-keep:])
	r.buf = ringBuf
	r.head = 0
	r.size = keep
	r.ring = true
}

func (r *outputRing) writeRingLocked(p []byte) {
	if len(p) >= ActiveOutputBytes {
		copy(r.buf, p[len(p)-ActiveOutputBytes:])
		r.head = 0
		r.size = ActiveOutputBytes
		r.total += int64(len(p))
		r.base = r.total - int64(r.size)
		return
	}
	for len(p) > 0 {
		writePos := (r.head + r.size) % ActiveOutputBytes
		n := min(len(p), ActiveOutputBytes-writePos)
		if r.size < ActiveOutputBytes {
			n = min(n, ActiveOutputBytes-r.size)
			copy(r.buf[writePos:writePos+n], p[:n])
			r.size += n
		} else {
			copy(r.buf[writePos:writePos+n], p[:n])
			r.head = (r.head + n) % ActiveOutputBytes
		}
		r.total += int64(n)
		r.base = r.total - int64(r.size)
		p = p[n:]
	}
}

func (r *outputRing) retainedBytes() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return int64(r.size)
}

func (r *outputRing) read(reqOffset int64, limit int) (OutputRange, error) {
	if reqOffset < 0 {
		return OutputRange{}, fmt.Errorf("%w: negative offset %d", ErrInvalidOffset, reqOffset)
	}
	if limit <= 0 {
		limit = 64 << 10
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if reqOffset > r.total {
		return OutputRange{}, fmt.Errorf("%w: offset %d ahead of %d", ErrInvalidOffset, reqOffset, r.total)
	}
	if reqOffset == r.total {
		return OutputRange{Offset: r.total, EOF: r.eof}, nil
	}
	start := max(reqOffset, r.base)
	n := int(min(r.total-start, int64(limit)))
	data := make([]byte, n)
	if !r.ring {
		copy(data, r.buf[int(start):int(start)+n])
	} else {
		rel := int(start - r.base)
		pos := (r.head + rel) % ActiveOutputBytes
		first := min(n, ActiveOutputBytes-pos)
		copy(data[:first], r.buf[pos:pos+first])
		if first < n {
			copy(data[first:], r.buf[:n-first])
		}
	}
	eof := r.eof && (start+int64(n) == r.total)
	return OutputRange{Data: data, Offset: start, EOF: eof}, nil
}
