package typeid_test

import (
	"flag"
	"runtime"
	"strconv"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

const (
	benchAllocSampleRuns = 64

	// Deterministic hardware-independent allocation ceilings (verified under standard and -race builds).
	maxTypeIDFormatAllocs     int64 = 4
	maxTypeIDFormatBytes      int64 = 128
	maxTypeIDAppendTextAllocs int64 = 0
	maxTypeIDAppendTextBytes  int64 = 0
	maxTypeIDParseAllocs      int64 = 2
	maxTypeIDParseBytes       int64 = 64
)

type benchEntityPrefix struct{}

func (benchEntityPrefix) Prefix() string { return "ent" }

func BenchmarkFormat(b *testing.B) {
	id := typeid.NewV7[benchEntityPrefix]()
	// Warm up once before timing.
	formatted := id.String()
	if formatted == "" {
		b.Fatal("empty formatted ID")
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(formatted)))
	for b.Loop() {
		formatted = id.String()
	}
	b.ReportMetric(float64(len(formatted)), "encoded_bytes/op")
}

func BenchmarkAppendText(b *testing.B) {
	id := typeid.NewV7[benchEntityPrefix]()
	buf := make([]byte, 0, 64)
	var err error
	buf, err = id.AppendText(buf[:0])
	if err != nil {
		b.Fatalf("AppendText warmup failed: %v", err)
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(buf)))
	for b.Loop() {
		buf, err = id.AppendText(buf[:0])
		if err != nil {
			b.Fatalf("AppendText failed: %v", err)
		}
	}
	b.ReportMetric(float64(len(buf)), "encoded_bytes/op")
}

func BenchmarkParse(b *testing.B) {
	want := typeid.NewV7[benchEntityPrefix]()
	encoded := want.String()
	got, err := typeid.Parse[benchEntityPrefix](encoded)
	if err != nil || got != want {
		b.Fatalf("Parse warmup failed: got=%v want=%v err=%v", got, want, err)
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(encoded)))
	for b.Loop() {
		got, err = typeid.Parse[benchEntityPrefix](encoded)
		if err != nil {
			b.Fatalf("Parse failed: %v", err)
		}
	}
	if got != want {
		b.Fatalf("parsed ID mismatch: got %v, want %v", got, want)
	}
	b.ReportMetric(float64(len(encoded)), "decoded_bytes/op")
}

func TestTypeIDAllocBudget(t *testing.T) {
	cases := []struct {
		name      string
		benchFn   func(*testing.B)
		iters     int
		maxAllocs int64
		maxBytes  int64
	}{
		{
			name:      "format",
			benchFn:   BenchmarkFormat,
			iters:     benchAllocSampleRuns,
			maxAllocs: maxTypeIDFormatAllocs,
			maxBytes:  maxTypeIDFormatBytes,
		},
		{
			name:      "append_text",
			benchFn:   BenchmarkAppendText,
			iters:     benchAllocSampleRuns,
			maxAllocs: maxTypeIDAppendTextAllocs,
			maxBytes:  maxTypeIDAppendTextBytes,
		},
		{
			name:      "parse",
			benchFn:   BenchmarkParse,
			iters:     benchAllocSampleRuns,
			maxAllocs: maxTypeIDParseAllocs,
			maxBytes:  maxTypeIDParseBytes,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runAllocBenchmark(t, tc.benchFn, tc.iters)
			allocs := res.AllocsPerOp()
			bytesPerOp := res.AllocedBytesPerOp()
			t.Logf("%s: %d allocs/op (budget <= %d), %d B/op (budget <= %d)", tc.name, allocs, tc.maxAllocs, bytesPerOp, tc.maxBytes)
			if allocs > tc.maxAllocs {
				t.Errorf("%s allocs/op = %d, exceeds budget %d", tc.name, allocs, tc.maxAllocs)
			}
			if bytesPerOp > tc.maxBytes {
				t.Errorf("%s B/op = %d, exceeds budget %d", tc.name, bytesPerOp, tc.maxBytes)
			}
		})
	}
}

func runAllocBenchmark(t *testing.T, benchFn func(*testing.B), iters int) testing.BenchmarkResult {
	t.Helper()

	prevProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prevProcs)

	btFlag := flag.Lookup("test.benchtime")
	if btFlag == nil {
		t.Fatal("missing test.benchtime flag")
	}
	prevBenchTime := btFlag.Value.String()
	if err := btFlag.Value.Set(strconv.Itoa(iters) + "x"); err != nil {
		t.Fatalf("set test.benchtime: %v", err)
	}
	defer func() {
		if err := btFlag.Value.Set(prevBenchTime); err != nil {
			t.Errorf("restore test.benchtime=%q: %v", prevBenchTime, err)
		}
	}()

	res := testing.Benchmark(benchFn)
	if res.N != iters {
		t.Fatalf("benchmark ran %d iterations, want %d", res.N, iters)
	}
	return res
}
