package benchlib

import (
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
)

const (
	// DefaultZipfExponent is the default Zipfian skew exponent (alpha = 1.0).
	DefaultZipfExponent = 1.0
	// DefaultZipfSeed is the default deterministic seed for Zipfian generators.
	DefaultZipfSeed = uint64(0x5a1f_b3ec_1234_5678)
)

// Zipfian samples discrete indices in [0, N) following a Zipfian power-law distribution
// with probability proportional to 1/(k+1)^s for any non-negative exponent s (including s = 1.0).
// The cumulative distribution table is immutable after construction, allowing lock-free worker
// sampling via Intn(workerRNG).
type Zipfian struct {
	n   int
	s   float64
	cdf []float64
	rng *rand.Rand
}

// NewZipfian constructs a deterministic Zipfian generator over n items with exponent s and seed.
// When s < 0 or n <= 0, NewZipfian returns an error.
func NewZipfian(n int, s float64, seed uint64) (*Zipfian, error) {
	if n <= 0 {
		return nil, fmt.Errorf("benchlib: zipfian item count must be positive, got %d", n)
	}
	if s < 0 || math.IsNaN(s) || math.IsInf(s, 0) {
		return nil, fmt.Errorf("benchlib: zipfian exponent must be finite and >= 0, got %v", s)
	}
	cdf := make([]float64, n)
	var sum float64
	for i := range n {
		w := 1.0 / math.Pow(float64(i+1), s)
		sum += w
		cdf[i] = sum
	}
	for i := range n {
		cdf[i] /= sum
	}
	cdf[n-1] = 1.0
	if seed == 0 {
		seed = DefaultZipfSeed
	}
	return &Zipfian{
		n:   n,
		s:   s,
		cdf: cdf,
		rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), //nolint:gosec // G404: deterministic non-cryptographic benchmark traffic distribution.
	}, nil
}

// Next returns the next Zipfian-distributed index in [0, N) using the generator's internal PRNG.
// For concurrent use across multiple worker goroutines, prefer Intn with a per-worker *rand.Rand.
func (z *Zipfian) Next() int {
	return z.Intn(z.rng)
}

// Intn returns a Zipfian-distributed index in [0, N) using the caller-provided PRNG without locking.
func (z *Zipfian) Intn(r *rand.Rand) int {
	if z.n <= 1 {
		return 0
	}
	u := r.Float64()
	idx := sort.SearchFloat64s(z.cdf, u)
	if idx >= z.n {
		return z.n - 1
	}
	return idx
}

// Len returns the number of items N in the generator domain.
func (z *Zipfian) Len() int {
	return z.n
}

// Exponent returns the configured Zipfian skew exponent s.
func (z *Zipfian) Exponent() float64 {
	return z.s
}

// TopKShare returns the theoretical cumulative probability mass held by the top k items [0, k).
func (z *Zipfian) TopKShare(k int) float64 {
	if k <= 0 || z.n == 0 {
		return 0
	}
	if k >= z.n {
		return 1
	}
	return z.cdf[k-1]
}
