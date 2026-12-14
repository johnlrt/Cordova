package antifraud

import (
	"math"
	"time"
)

// T01: CheckClaimDeviation returns true if node claimed tokens deviate by > max(2, ceil(2% * authoritative)).
func CheckClaimDeviation(claimed, authoritative int) bool {
	if claimed < 0 {
		return true
	}
	diff := claimed - authoritative
	if diff < 0 {
		diff = -diff
	}
	tol := int(math.Ceil(0.02 * float64(authoritative)))
	if tol < 2 {
		tol = 2
	}
	return diff > tol
}

const (
	SignalNone           = ""
	SignalT03InflatedTPS = "t03_inflated_tps"
	SignalT03Stalled     = "t03_stalled_quality"
)

// CheckThroughputAnomaly implements T03:
// - Flag > 2x benchmark throughput plus 20 token allowance -> fabricated speed signal.
// - Flag < 20% benchmark throughput for >= 32 output tokens and >= 10s -> quality/latency signal (never auto-confiscates alone).
func CheckThroughputAnomaly(observedTokens int, observedElapsed time.Duration, benchTPS float64) string {
	if benchTPS <= 0 || observedElapsed <= 0 {
		return SignalNone
	}
	obsTPS := float64(observedTokens) / observedElapsed.Seconds()
	upperBound := (2.0 * benchTPS) + (20.0 / observedElapsed.Seconds())
	if obsTPS > upperBound {
		return SignalT03InflatedTPS
	}
	if observedTokens >= 32 && observedElapsed >= 10*time.Second && obsTPS < (0.20*benchTPS) {
		return SignalT03Stalled
	}
	return SignalNone
}
