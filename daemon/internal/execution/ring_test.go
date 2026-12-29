package execution

import (
	"bytes"
	"errors"
	"sync"
	"testing"
)

func TestOutputRingAbsoluteOffsetsAndGaps(t *testing.T) {
	t.Parallel()
	r := newOutputRing()
	r.append([]byte("hello "))
	r.append([]byte("world"))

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
	r.append(chunk)
	tail := []byte("END")
	r.append(tail)
	wantTotal := int64(len("hello world") + len(chunk) + len(tail))
	wantBase := wantTotal - ActiveOutputBytes

	gapped, err := r.read(0, 10)
	if err != nil || gapped.Offset != wantBase || !bytes.Equal(gapped.Data, bytes.Repeat([]byte("A"), 10)) || gapped.EOF {
		t.Fatalf("gapped read = (offset=%d len=%d eof=%t err=%v), want base=%d", gapped.Offset, len(gapped.Data), gapped.EOF, err, wantBase)
	}
	r.markFinalWithoutPTY()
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
	r.append(big)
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
			r.append([]byte("0123456789abcdef"))
		}
	})
	wg.Go(func() {
		for range 200 {
			_, _ = r.read(500, 64)
		}
	})
	wg.Wait()
}
