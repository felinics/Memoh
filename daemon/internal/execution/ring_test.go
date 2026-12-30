package execution

import (
	"bytes"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

func TestOutputRingAbsoluteOffsetsAndGaps(t *testing.T) {
	t.Parallel()
	r := newOutputRing()
	r.append(upstream.StreamTerminal, []byte("hello "))
	r.append(upstream.StreamTerminal, []byte("world"))

	got, err := r.read(0, 5)
	if err != nil || got.Offset != 0 || string(got.Data) != "hello" || got.EOF {
		t.Fatalf("first read = %+v, %v", got, err)
	}
	// Repeat read at offset 0 returns identical bytes.
	got2, err := r.read(0, 5)
	if err != nil || got2.Offset != 0 || string(got2.Data) != "hello" || got2.EOF {
		t.Fatalf("repeat read = %+v, %v", got2, err)
	}
	// Caught-up read returns empty slice at total offset.
	caught, err := r.read(11, 64)
	if err != nil || caught.Offset != 11 || len(caught.Data) != 0 || caught.EOF {
		t.Fatalf("caught-up read = %+v, %v", caught, err)
	}
	if _, readErr := r.read(-1, 64); !errors.Is(readErr, ErrInvalidOffset) {
		t.Fatalf("negative offset error = %v", readErr)
	}
	if _, readErr := r.read(12, 64); !errors.Is(readErr, ErrInvalidOffset) {
		t.Fatalf("ahead offset error = %v", readErr)
	}

	// Overflow 1 MiB across multiple writes and verify explicit gap.
	chunk := bytes.Repeat([]byte("A"), ActiveOutputBytes)
	r.append(upstream.StreamTerminal, chunk)
	tail := []byte("END")
	r.append(upstream.StreamTerminal, tail)
	wantTotal := int64(len("hello world") + len(chunk) + len(tail))
	wantBase := wantTotal - ActiveOutputBytes

	gapped, err := r.read(0, 10)
	if err != nil || gapped.Offset != wantBase || !bytes.Equal(gapped.Data, bytes.Repeat([]byte("A"), 10)) || gapped.EOF {
		t.Fatalf("gapped read = (offset=%d len=%d eof=%t err=%v), want base=%d", gapped.Offset, len(gapped.Data), gapped.EOF, err, wantBase)
	}
	r.startDrain(nil)
	r.awaitDrain(time.Minute)
	endSlice, err := r.read(wantTotal-3, 10)
	if err != nil || endSlice.Offset != wantTotal-3 || string(endSlice.Data) != "END" || !endSlice.EOF {
		t.Fatalf("tail read = %+v, %v", endSlice, err)
	}
	emptyEOF, err := r.read(wantTotal, 10)
	if err != nil || emptyEOF.Offset != wantTotal || len(emptyEOF.Data) != 0 || !emptyEOF.EOF {
		t.Fatalf("empty eof read = %+v, %v", emptyEOF, err)
	}
}

func TestOutputRingOversizeSingleWriteAndRace(t *testing.T) {
	t.Parallel()
	r := newOutputRing()
	big := make([]byte, ActiveOutputBytes+500)
	for i := range big {
		big[i] = byte(i % 251)
	}
	r.append(upstream.StreamTerminal, big)
	if gotBytes := r.retainedBytes(); gotBytes != ActiveOutputBytes {
		t.Fatalf("retained = %d, want %d", gotBytes, ActiveOutputBytes)
	}
	got, err := r.read(0, 16)
	if err != nil || got.Offset != 500 || !bytes.Equal(got.Data, big[500:516]) {
		t.Fatalf("oversize read = (offset=%d err=%v)", got.Offset, err)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 200 {
			r.append(upstream.StreamTerminal, []byte("0123456789abcdef"))
		}
	})
	wg.Go(func() {
		for range 200 {
			_, _ = r.read(500, 64)
		}
	})
	wg.Wait()
}

func TestOutputRingKeepsSourcesAcrossWrapAround(t *testing.T) {
	t.Parallel()
	r := newOutputRing()
	r.append(upstream.StreamStderr, bytes.Repeat([]byte("e"), 100))
	r.append(upstream.StreamStdout, bytes.Repeat([]byte("o"), ActiveOutputBytes-50))
	r.append(upstream.StreamStderr, []byte("EE"))

	got, err := r.read(0, ActiveOutputBytes)
	want := []upstream.OutputSegment{{Stream: upstream.StreamStderr, Length: 48}, {Stream: upstream.StreamStdout, Length: ActiveOutputBytes - 50}, {Stream: upstream.StreamStderr, Length: 2}}
	if err != nil || got.Offset != 52 || !slices.Equal(got.Segments, want) {
		t.Fatalf("offset=%d segments=%v err=%v, want offset 52 and %v", got.Offset, got.Segments, err, want)
	}
	if string(got.Data[:48]) != string(bytes.Repeat([]byte("e"), 48)) || string(got.Data[len(got.Data)-3:]) != "oEE" {
		t.Fatal("segments do not match the data")
	}
}

func TestOutputRingBoundsAlternatingSegments(t *testing.T) {
	t.Parallel()
	r := newOutputRing()
	for range maxReadSegments {
		r.append(upstream.StreamStdout, []byte("o"))
		r.append(upstream.StreamStderr, []byte("e"))
	}
	r.startDrain(nil)
	r.awaitDrain(time.Minute)
	first, err := r.read(0, ActiveOutputBytes)
	if err != nil || len(first.Data) != maxReadSegments || len(first.Segments) != maxReadSegments || first.EOF {
		t.Fatalf("first read = %d bytes, %d segments, eof=%t, %v", len(first.Data), len(first.Segments), first.EOF, err)
	}
	rest, err := r.read(int64(len(first.Data)), ActiveOutputBytes)
	if err != nil || len(rest.Data) != maxReadSegments || !rest.EOF {
		t.Fatalf("second read = %d bytes, eof=%t, %v", len(rest.Data), rest.EOF, err)
	}
}
