package reconcile

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Per-subscription provider probes are snapshot sources for the one decision
// core: a probe answers provider truth for one subscription as a narrow
// RemoteSnapshot and never decides. Read-only by construction.

// ProbeSubject identifies one `unknown` subscription for a per-sub probe.
type ProbeSubject struct {
	// LocalID is the OpenRails subscription id — stamped as the NMI order
	// reference (orderid/ponumber) at signup and inherited by every rebill,
	// which is what makes per-period charge lookups possible.
	LocalID uuid.UUID
	// RailSubscriptionID is the provider-side handle (required).
	RailSubscriptionID string
	// Subaccount is the cached CCBill subaccount (rail_state["client_subacc"]),
	// when known.
	Subaccount string
	// PeriodEnd bounds the charge probe; nil (legacy import with no local
	// period evidence) skips the charge lookup — the roster read alone answers.
	PeriodEnd *time.Time
	// PeriodStart, when known, bounds the renewal alignment slack to half
	// the period (AlignmentSlack).
	PeriodStart *time.Time
	// ObservedAt is the owning reconcile clock at the provider-read boundary.
	// A zero value preserves the standalone prober's physical-clock default.
	ObservedAt time.Time
}

// ProbeObservedAt returns the observation timestamp for subj, defaulting to
// the current UTC clock when unset.
func ProbeObservedAt(subj ProbeSubject) time.Time {
	if !subj.ObservedAt.IsZero() {
		return subj.ObservedAt.UTC()
	}
	return time.Now().UTC() //openrails:clock standalone default; reconcile passes the observation time
}

// SubscriptionProber resolves provider truth for ONE subscription when the
// windowed bulk fetch could not cover it (NULL period end, evidence outside the
// window, non-exhaustive roster). Implementations MUST be read-only.
type SubscriptionProber interface {
	ProbeSubscription(ctx context.Context, subj ProbeSubject) (*RemoteSnapshot, error)
}
