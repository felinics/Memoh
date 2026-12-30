package execution

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

const (
	// ActiveOutputBytes bounds the circular byte buffer of one active execution,
	// shared by all of its streams.
	ActiveOutputBytes = 1 << 20
	outputReadSize    = 4096
	// maxReadSegments shortens a read whose sources alternate too often, so a
	// reply stays proportional to its data. The next offset continues it.
	maxReadSegments = 1024
	bitsPerWord     = 64
)

// ErrInvalidOffset reports a negative or out-of-range output offset.
var ErrInvalidOffset = errors.New("execution: invalid output offset")

// OutputRange is a contiguous slice of output addressed by absolute byte
// offset. Offset greater than requested reports a gap.
type OutputRange struct {
	Data   []byte
	Offset int64
	EOF    bool
	// Segments split Data by source; their lengths sum to len(Data).
	Segments []upstream.OutputSegment
}

// outputFeed is one source to drain. awaitDrain closes it.
type outputFeed struct {
	stream upstream.OutputStream
	source io.ReadCloser
}

// outputPipes carry the separate output streams of a command without a PTY.
type outputPipes struct {
	stdoutR, stdoutW *os.File
	stderrR, stderrW *os.File
}

// outputRing holds up to ActiveOutputBytes of output using absolute byte
// offsets. Streams share the offset in arrival order. Writes never block on
// readers.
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
	feeds      []outputFeed
	// stream is the source of every byte without a stderr mark.
	stream upstream.OutputStream
	// stderr marks buffer positions written by standard error, one bit per
	// byte. It grows only as far as the last such position.
	stderr []uint64
}

func newOutputRing() *outputRing {
	return &outputRing{drained: make(chan struct{}), stream: upstream.StreamStdout}
}

func newOutputPipes() (outputPipes, error) {
	var p outputPipes
	var err error
	if p.stdoutR, p.stdoutW, err = os.Pipe(); err != nil {
		return outputPipes{}, err
	}
	if p.stderrR, p.stderrW, err = os.Pipe(); err != nil {
		p.closeWriters()
		p.closeReaders()
		return outputPipes{}, err
	}
	return p, nil
}

func (p outputPipes) closeWriters() {
	closeFiles(p.stdoutW, p.stderrW)
}

func (p outputPipes) closeReaders() {
	closeFiles(p.stdoutR, p.stderrR)
}

func closeFiles(files ...*os.File) {
	for _, f := range files {
		if f != nil {
			_ = f.Close()
		}
	}
}

func outputFeeds(p Process, pipes outputPipes) []outputFeed {
	if pipes.stdoutR != nil {
		return []outputFeed{{upstream.StreamStdout, pipes.stdoutR}, {upstream.StreamStderr, pipes.stderrR}}
	}
	if pty := p.PTY(); pty != nil {
		return []outputFeed{{upstream.StreamTerminal, pty}}
	}
	return nil
}

// startDrain reads every feed until it ends. Output reaches its end only after
// all of them have.
func (r *outputRing) startDrain(feeds []outputFeed) {
	r.feeds = feeds
	var readers sync.WaitGroup
	for _, feed := range feeds {
		readers.Go(func() { r.drain(feed) })
	}
	go func() {
		readers.Wait()
		if len(feeds) != 0 {
			r.mu.Lock()
			r.eof = true
			r.mu.Unlock()
		}
		close(r.drained)
	}()
}

func (r *outputRing) drain(feed outputFeed) {
	buf := make([]byte, outputReadSize)
	for {
		n, err := feed.source.Read(buf)
		if n > 0 {
			r.append(feed.stream, buf[:n])
		}
		if err != nil {
			if !errors.Is(err, syscall.EIO) && !errors.Is(err, os.ErrClosed) && !errors.Is(err, io.EOF) {
				r.mu.Lock()
				r.incomplete = r.incomplete || !r.eof
				r.mu.Unlock()
			}
			return
		}
	}
}

// awaitDrain fixes the final length and releases the feeds. A process that left
// the session may still hold a stream open past limit; its output is dropped.
func (r *outputRing) awaitDrain(limit time.Duration) (int64, bool) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	timedOut := false
	select {
	case <-r.drained:
	case <-timer.C:
		timedOut = true
	}
	r.mu.Lock()
	r.eof = true
	r.incomplete = r.incomplete || timedOut
	total, incomplete := r.total, r.incomplete
	r.mu.Unlock()
	for _, feed := range r.feeds {
		_ = feed.source.Close()
	}
	return total, incomplete
}

func (r *outputRing) append(stream upstream.OutputStream, p []byte) {
	if len(p) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.eof {
		return
	}
	stderr := stream == upstream.StreamStderr
	if !stderr {
		r.stream = stream
	}
	if !r.ring && len(r.buf)+len(p) <= ActiveOutputBytes {
		r.markLocked(len(r.buf), len(p), stderr)
		r.buf = append(r.buf, p...)
		r.size = len(r.buf)
		r.total += int64(len(p))
		return
	}
	if !r.ring {
		r.promoteToRingLocked()
	}
	r.writeRingLocked(p, stderr)
}

// markLocked records the source of n bytes stored at buffer position pos.
func (r *outputRing) markLocked(pos, n int, stderr bool) {
	end := pos + n
	if stderr {
		if words := (end + bitsPerWord - 1) / bitsPerWord; words > len(r.stderr) {
			r.stderr = append(r.stderr, make([]uint64, words-len(r.stderr))...)
		}
	} else {
		end = min(end, len(r.stderr)*bitsPerWord)
	}
	for pos < end {
		first := pos % bitsPerWord
		width := min(bitsPerWord-first, end-pos)
		mask := (^uint64(0) >> (bitsPerWord - width)) << first
		if stderr {
			r.stderr[pos/bitsPerWord] |= mask
		} else {
			r.stderr[pos/bitsPerWord] &^= mask
		}
		pos += width
	}
}

func (r *outputRing) sourceLocked(pos int) upstream.OutputStream {
	if word := pos / bitsPerWord; word < len(r.stderr) && r.stderr[word]&(1<<(pos%bitsPerWord)) != 0 {
		return upstream.StreamStderr
	}
	return r.stream
}

// segmentsLocked splits up to n bytes from buffer position pos by source and
// returns how many of them the segments cover.
func (r *outputRing) segmentsLocked(pos, n int) ([]upstream.OutputSegment, int) {
	if len(r.stderr) == 0 {
		return []upstream.OutputSegment{{Stream: r.stream, Length: n}}, n
	}
	var segments []upstream.OutputSegment
	for i := range n {
		source := r.sourceLocked((pos + i) % ActiveOutputBytes)
		if last := len(segments) - 1; last >= 0 && segments[last].Stream == source {
			segments[last].Length++
			continue
		}
		if len(segments) == maxReadSegments {
			return segments, i
		}
		segments = append(segments, upstream.OutputSegment{Stream: source, Length: 1})
	}
	return segments, n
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

func (r *outputRing) writeRingLocked(p []byte, stderr bool) {
	if len(p) >= ActiveOutputBytes {
		copy(r.buf, p[len(p)-ActiveOutputBytes:])
		r.markLocked(0, ActiveOutputBytes, stderr)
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
			r.markLocked(writePos, n, stderr)
			copy(r.buf[writePos:writePos+n], p[:n])
			r.size += n
		} else {
			r.markLocked(writePos, n, stderr)
			copy(r.buf[writePos:writePos+n], p[:n])
			r.head = (r.head + n) % ActiveOutputBytes
		}
		r.total += int64(n)
		r.base = r.total - int64(r.size)
		p = p[n:]
	}
}

// retainedBytes counts the output and its source marks.
func (r *outputRing) retainedBytes() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return int64(r.size) + int64(len(r.stderr)*bitsPerWord/8)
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
	// Before the buffer wraps, head is zero and positions equal offsets.
	pos := (r.head + int(start-r.base)) % ActiveOutputBytes
	segments, n := r.segmentsLocked(pos, int(min(r.total-start, int64(limit))))
	data := make([]byte, n)
	first := copy(data, r.buf[pos:])
	copy(data[first:], r.buf)
	eof := r.eof && (start+int64(n) == r.total)
	return OutputRange{Data: data, Offset: start, EOF: eof, Segments: segments}, nil
}
