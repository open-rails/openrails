package psphealth

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/gatewaybackoff"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/rails"
)

// SkipReason explains why a candidate PSP was excluded before dispatch.
type SkipReason string

const (
	SkipReasonDisarmed           SkipReason = "disarmed"
	SkipReasonCredentialsMissing SkipReason = "credentials_missing"
	SkipReasonRateLimited        SkipReason = "rate_limited"
	SkipReasonCircuitOpen        SkipReason = "circuit_open"
)

// Candidate describes one PSP in priority order (index 0 is primary).
type Candidate struct {
	PSPID      uuid.UUID
	Key        string
	Rail       string
	BackoffKey string
}

// HealthyCandidate is a candidate cleared for dispatch.
type HealthyCandidate struct {
	Candidate
	BreakerState BreakerState
	ProbeToken   uint64
	FailSafe     bool
}

// SkippedCandidate records a candidate skipped before dispatch and why.
type SkippedCandidate struct {
	Candidate
	Reason       SkipReason
	Detail       string
	BreakerState BreakerState
}

// FilterResult partitions input candidates into dispatchable and skipped sets.
type FilterResult struct {
	Healthy         []HealthyCandidate
	Skipped         []SkippedCandidate
	AllOpenFailSafe bool
}

// HealthDeps bundles the health checks consulted by FilterHealthyCandidates.
// Any nil dependency disables only that check.
type HealthDeps struct {
	Posture         *providerposture.Tracked
	PostureRegistry *providerposture.Registry
	Backoff         gatewaybackoff.Store
	Breaker         *Breaker
	BreakerConfig   BreakerConfig
	// IsHeld overrides holds.NotedPSPHeld when non-nil (tests).
	IsHeld func(merchantID, pspID uuid.UUID) (*holds.PSPHeld, bool)
}

// FilterHealthyCandidates evaluates candidates in priority order against
// provider posture, missing-credential holds, gateway 429 backoff windows, and
// the per-PSP circuit breaker.
//
// All-open fail-safe: when no candidate is healthy and at least one candidate
// was excluded solely for SkipReasonCircuitOpen, the first circuit-open
// candidate is promoted into Healthy with FailSafe=true rather than stranding
// 100% of traffic. SkipReasonDisarmed, SkipReasonCredentialsMissing, and
// SkipReasonRateLimited are never bypassed.
func FilterHealthyCandidates(
	ctx context.Context,
	merchantID uuid.UUID,
	candidates []Candidate,
	deps HealthDeps,
) FilterResult {
	var res FilterResult
	if len(candidates) == 0 {
		return res
	}

	postureReg := deps.PostureRegistry
	if deps.Posture != nil && postureReg == nil {
		postureReg = providerposture.Process()
	}
	isHeld := deps.IsHeld
	if isHeld == nil {
		isHeld = holds.NotedPSPHeld
	}

	firstCircuitOpenIdx := -1

	for _, c := range candidates {
		if deps.Posture != nil && deps.Posture.PSPDisarmed(postureReg, c.PSPID) {
			res.Skipped = append(res.Skipped, SkippedCandidate{
				Candidate: c,
				Reason:    SkipReasonDisarmed,
			})
			continue
		}

		if held, ok := isHeld(merchantID, c.PSPID); ok {
			detail := ""
			if held != nil {
				detail = held.Detail
			}
			res.Skipped = append(res.Skipped, SkippedCandidate{
				Candidate: c,
				Reason:    SkipReasonCredentialsMissing,
				Detail:    detail,
			})
			continue
		}

		if deps.Backoff != nil && c.BackoffKey != "" {
			if until, ok := deps.Backoff.Read(ctx, c.BackoffKey); ok {
				res.Skipped = append(res.Skipped, SkippedCandidate{
					Candidate: c,
					Reason:    SkipReasonRateLimited,
					Detail:    until.UTC().Format(time.RFC3339),
				})
				continue
			}
		}

		state := StateClosed
		var probeToken uint64
		if deps.Breaker != nil {
			allowed, st, tok := deps.Breaker.Allow(ctx, merchantID, c.PSPID, deps.BreakerConfig)
			if !allowed {
				if firstCircuitOpenIdx < 0 {
					firstCircuitOpenIdx = len(res.Skipped)
				}
				res.Skipped = append(res.Skipped, SkippedCandidate{
					Candidate:    c,
					Reason:       SkipReasonCircuitOpen,
					BreakerState: st,
				})
				continue
			}
			state, probeToken = st, tok
		}

		res.Healthy = append(res.Healthy, HealthyCandidate{
			Candidate:    c,
			BreakerState: state,
			ProbeToken:   probeToken,
		})
	}

	if len(res.Healthy) == 0 && firstCircuitOpenIdx >= 0 {
		promoted := res.Skipped[firstCircuitOpenIdx]
		res.Skipped = append(res.Skipped[:firstCircuitOpenIdx], res.Skipped[firstCircuitOpenIdx+1:]...)
		res.Healthy = append(res.Healthy, HealthyCandidate{
			Candidate:    promoted.Candidate,
			BreakerState: promoted.BreakerState,
			FailSafe:     true,
		})
		res.AllOpenFailSafe = true
	}

	return res
}

// IsImmediateOpenError reports a provider error that proves the PSP cannot
// accept traffic and should open its circuit breaker immediately without
// waiting for MinSamples.
func IsImmediateOpenError(err error) bool {
	return errors.Is(err, rails.ErrCredentialsRejected) || errors.Is(err, rails.ErrKeyRefused)
}
