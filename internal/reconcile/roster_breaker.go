package reconcile

import "fmt"

const (
	// DefaultBreakerRatio: a roster reporting less than this share of the local
	// live book is more likely truncated/broken than true.
	DefaultBreakerRatio = 0.10
	// DefaultBreakerMinLocal is 1, NOT 10: a merchant with nine subscribers can
	// lose all nine, so small books need MORE protection, not an exemption.
	DefaultBreakerMinLocal = 1
)

// RosterBreaker is the ratio guard on absence-as-truth: when a provider's
// exhaustive roster reports implausibly few live subscriptions against local
// state, refuse to treat absence as cancellation at all.
type RosterBreaker struct {
	// MinLocal is the smallest local live book the breaker applies to
	// (<=0 → DefaultBreakerMinLocal = 1: no small-merchant blind spot).
	MinLocal int
	// Ratio (<=0 → DefaultBreakerRatio).
	Ratio float64
}

func (r RosterBreaker) minLocal() int {
	if r.MinLocal > 0 {
		return r.MinLocal
	}
	return DefaultBreakerMinLocal
}

func (r RosterBreaker) ratio() float64 {
	if r.Ratio > 0 {
		return r.Ratio
	}
	return DefaultBreakerRatio
}

// Implausible reports whether the roster is too small to be believed, with the
// operator-facing explanation.
func (r RosterBreaker) Implausible(provider Provider, remoteLive, localLive int) (bool, string) {
	if localLive < r.minLocal() {
		return false, ""
	}
	if float64(remoteLive) >= float64(localLive)*r.ratio() {
		return false, ""
	}
	return true, fmt.Sprintf(
		"circuit breaker: %s reports only %d live subscriptions against %d locally-live linked subscriptions (< %.0f%%); refusing to treat absence as cancellation — the report is more likely truncated/broken than %d users all canceled. No findings were generated; investigate the provider report before re-running",
		provider, remoteLive, localLive, r.ratio()*100, localLive)
}

// ratioOf is the breaker's own quantity — remote live over local live — as a
// number an alert rule can threshold. Zero local live has no ratio; report 1
// (perfectly plausible) rather than a division by zero.
func ratioOf(remoteLive, localLive int) float64 {
	if localLive <= 0 {
		return 1
	}
	return float64(remoteLive) / float64(localLive)
}
