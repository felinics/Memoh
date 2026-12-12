package crypto_test

import (
	"bytes"
	"crypto/sha256"
	"flag"
	"runtime"
	"strconv"
	"testing"

	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	benchCryptoSampleRuns = 32

	// Deterministic hardware-independent allocation ceilings (verified under standard and -race builds).
	maxKeyringRoundTripAllocs int64 = 64
	maxKeyringRoundTripBytes  int64 = 9 * 1024
	maxTokenGenVerifyAllocs   int64 = 20
	maxTokenGenVerifyBytes    int64 = 768
	maxSHA256SumAllocs        int64 = 2
	maxSHA256SumBytes         int64 = 96
)

func BenchmarkKeyringEncryptDecrypt(b *testing.B) {
	rootKey := []byte("0123456789abcdef0123456789abcdef")
	kr, err := kcrypto.NewKeyring("k1", rootKey, nil)
	if err != nil {
		b.Fatalf("NewKeyring failed: %v", err)
	}
	const (
		purpose = "jobs.sealed.v1"
		aad     = "tenant:01950000-0000-7000-8000-000000000001"
	)
	plaintext := []byte(`{"code":"048291","recipient":"user@example.com","locale":"en-US","action_path":"/verify/01950000-0000-7000-8000-000000000001","valid_minutes":10}`)

	env, err := kr.Encrypt(purpose, plaintext, aad)
	if err != nil {
		b.Fatalf("Encrypt warmup failed: %v", err)
	}
	got, err := kr.Decrypt(purpose, env, aad)
	if err != nil || !bytes.Equal(got, plaintext) {
		b.Fatalf("Decrypt warmup mismatch: err=%v", err)
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(plaintext)))
	for b.Loop() {
		env, err = kr.Encrypt(purpose, plaintext, aad)
		if err != nil {
			b.Fatalf("Encrypt failed: %v", err)
		}
		got, err = kr.Decrypt(purpose, env, aad)
		if err != nil {
			b.Fatalf("Decrypt failed: %v", err)
		}
	}
	if !bytes.Equal(got, plaintext) {
		b.Fatal("decrypted plaintext mismatch")
	}
	b.ReportMetric(float64(len(plaintext)), "payload_bytes/op")
}

func BenchmarkStructuredTokenGenerateVerify(b *testing.B) {
	const prefix = "org_pat"

	tok, display, sum, err := kcrypto.GenerateStructuredToken(prefix, 0)
	if err != nil {
		b.Fatalf("GenerateStructuredToken warmup failed: %v", err)
	}
	gotPrefix, ok := kcrypto.VerifyStructuredTokenCRC32(tok)
	if !ok || gotPrefix != prefix || display == "" || sum == ([sha256.Size]byte{}) {
		b.Fatalf("VerifyStructuredTokenCRC32 warmup failed: prefix=%q ok=%v", gotPrefix, ok)
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(tok)))
	for b.Loop() {
		tok, display, sum, err = kcrypto.GenerateStructuredToken(prefix, 0)
		if err != nil {
			b.Fatalf("GenerateStructuredToken failed: %v", err)
		}
		gotPrefix, ok = kcrypto.VerifyStructuredTokenCRC32(tok)
		if !ok || gotPrefix != prefix {
			b.Fatalf("VerifyStructuredTokenCRC32 failed: prefix=%q ok=%v", gotPrefix, ok)
		}
	}
	if display == "" || sum == ([sha256.Size]byte{}) {
		b.Fatal("unexpected empty display prefix or digest")
	}
	b.ReportMetric(float64(len(tok)), "token_bytes/op")
}

func BenchmarkSHA256Sum(b *testing.B) {
	const token = "org_pat_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567ABCDEF"
	sum := kcrypto.SHA256Sum(token)
	if sum == ([sha256.Size]byte{}) {
		b.Fatal("unexpected zero sha256 digest")
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(token)))
	for b.Loop() {
		sum = kcrypto.SHA256Sum(token)
	}
	if sum == ([sha256.Size]byte{}) {
		b.Fatal("unexpected zero sha256 digest")
	}
	b.ReportMetric(float64(len(token)), "hashed_bytes/op")
}

func TestCryptoAllocBudget(t *testing.T) {
	cases := []struct {
		name      string
		benchFn   func(*testing.B)
		iters     int
		maxAllocs int64
		maxBytes  int64
	}{
		{
			name:      "keyring_encrypt_decrypt",
			benchFn:   BenchmarkKeyringEncryptDecrypt,
			iters:     benchCryptoSampleRuns,
			maxAllocs: maxKeyringRoundTripAllocs,
			maxBytes:  maxKeyringRoundTripBytes,
		},
		{
			name:      "structured_token_generate_verify",
			benchFn:   BenchmarkStructuredTokenGenerateVerify,
			iters:     benchCryptoSampleRuns,
			maxAllocs: maxTokenGenVerifyAllocs,
			maxBytes:  maxTokenGenVerifyBytes,
		},
		{
			name:      "sha256_sum",
			benchFn:   BenchmarkSHA256Sum,
			iters:     benchCryptoSampleRuns,
			maxAllocs: maxSHA256SumAllocs,
			maxBytes:  maxSHA256SumBytes,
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
