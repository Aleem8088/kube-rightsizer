// Package recommend holds the pure recommendation math: percentiles,
// headroom, floors, rounding, limit policy, confidence and cost. It has no
// Kubernetes or Prometheus dependencies so it can be tested exhaustively.
package recommend

import (
	"math"
	"sort"
)

// Percentile returns the p-th percentile (0 < p <= 100) of samples using
// linear interpolation between the closest ranks (the same definition as
// numpy's default "linear" method). p == 100 is the maximum.
//
// NaN and ±Inf samples are ignored. It returns NaN when there are no usable
// samples or p is out of range. The input slice is not modified.
func Percentile(samples []float64, p float64) float64 {
	if math.IsNaN(p) || p <= 0 || p > 100 {
		return math.NaN()
	}
	s := make([]float64, 0, len(samples))
	for _, v := range samples {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		s = append(s, v)
	}
	if len(s) == 0 {
		return math.NaN()
	}
	sort.Float64s(s)
	rank := p / 100 * float64(len(s)-1)
	lo := int(math.Floor(rank))
	hi := int(math.Ceil(rank))
	if lo == hi {
		return s[lo]
	}
	return s[lo] + (s[hi]-s[lo])*(rank-float64(lo))
}

// roundUp rounds v up to the next multiple of step. A tiny epsilon keeps
// values that are already a multiple (modulo float noise) where they are.
func roundUp(v float64, step int64) int64 {
	if step <= 1 {
		return int64(math.Ceil(v - 1e-9))
	}
	n := math.Ceil(v/float64(step) - 1e-9)
	return int64(n) * step
}
