package store

import (
	"math/rand/v2"
	"testing"
)

// dotInt8Naive is the reference the unrolled loop is checked against: the same
// arithmetic, one element at a time, with no reslice and no accumulator chains.
func dotInt8Naive(a, b []int8) int32 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	var sum int32
	for i := 0; i < n; i++ {
		sum += int32(a[i]) * int32(b[i])
	}
	return sum
}

// TestDotInt8MatchesNaiveReference pins bit-identical results across every length
// where the eight-wide body, the four-way tail and the empty case change over,
// with the full int8 range including -127/127 so no intermediate sum is biased.
func TestDotInt8MatchesNaiveReference(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x5eed, 0xd07))
	lengths := []int{0, 1, 2, 7, 8, 9, 15, 16, 31, 32, 511, 512, 513, 768}
	for _, n := range lengths {
		for trial := 0; trial < 8; trial++ {
			a := make([]int8, n)
			b := make([]int8, n)
			for i := 0; i < n; i++ {
				a[i] = int8(rng.IntN(256) - 128)
				b[i] = int8(rng.IntN(256) - 128)
			}
			want := dotInt8Naive(a, b)
			if got := dotInt8(a, b); got != want {
				t.Fatalf("len %d trial %d: dotInt8 = %d, want %d", n, trial, got, want)
			}
		}
		// The extremes on their own carry the overflow question.
		a := make([]int8, n)
		b := make([]int8, n)
		for i := range a {
			if i%2 == 0 {
				a[i], b[i] = -128, 127
			} else {
				a[i], b[i] = 127, -128
			}
		}
		if got, want := dotInt8(a, b), dotInt8Naive(a, b); got != want {
			t.Fatalf("len %d extremes: dotInt8 = %d, want %d", n, got, want)
		}
	}
}

// TestDotInt8UsesShortestSlice keeps the truncating contract: vectors are compared
// over the shorter length, and a nil side makes the result zero.
func TestDotInt8UsesShortestSlice(t *testing.T) {
	a := []int8{1, 2, 3, 4, 5, 6, 7, 8, 9}
	b := []int8{1, 1, 1}
	if got, want := dotInt8(a, b), int32(6); got != want {
		t.Fatalf("dotInt8(short b) = %d, want %d", got, want)
	}
	if got := dotInt8(nil, nil); got != 0 {
		t.Fatalf("dotInt8(nil, nil) = %d, want 0", got)
	}
	if got := dotInt8(a, nil); got != 0 {
		t.Fatalf("dotInt8(a, nil) = %d, want 0", got)
	}
}

// dotSink keeps the benchmark results observable so the compiler cannot fold the
// calls away.
var dotSink int32

func benchVectors() ([]int8, []int8) {
	rng := rand.New(rand.NewPCG(0xc11b, 0x512))
	a := make([]int8, 512)
	b := make([]int8, 512)
	for i := 0; i < 512; i++ {
		a[i] = int8(rng.IntN(256) - 128)
		b[i] = int8(rng.IntN(256) - 128)
	}
	return a, b
}

func BenchmarkDotInt8Naive(b *testing.B) {
	a, v := benchVectors()
	b.ResetTimer()
	var sum int32
	for i := 0; i < b.N; i++ {
		sum = dotInt8Naive(a, v)
	}
	dotSink = sum
}

func BenchmarkDotInt8(b *testing.B) {
	a, v := benchVectors()
	b.ResetTimer()
	var sum int32
	for i := 0; i < b.N; i++ {
		sum = dotInt8(a, v)
	}
	dotSink = sum
}
