package reconcile

import "time"

// TimePtrIfSet returns a UTC pointer to t, or nil when t is zero.
func TimePtrIfSet(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	tt := t.UTC()
	return &tt
}

// AppliedCoverage is the financial verdict on one observed provider window.
type AppliedCoverage int

const (
	// CoverageIncomplete: the read failed, aborted or fell short of the
	// window. Reading it again can complete it.
	CoverageIncomplete AppliedCoverage = iota
	// CoverageHeld: the window was read in full, but receipts in it await an
	// operator (open financial findings). Reading it again changes nothing.
	CoverageHeld
	// CoverageApplied: every receipt in the window is in the book.
	CoverageApplied
)

// AppliedEventCoverage judges the financial part of an observed provider
// window. Policy-held lifecycle transitions do not prevent receipt recovery;
// this does not authorize those transitions or prove provider finality. A
// chain link that lists what changed in it is complete when read in full:
// the watermark it advances is a cursor.
func (r *RunResult) AppliedEventCoverage(provider Provider, since, until time.Time, chain Chain) AppliedCoverage {
	if r == nil || r.Mode != ModeEnforce || r.Summary == nil {
		return CoverageIncomplete
	}
	rep := r.Summary.Providers[string(provider)]
	if rep == nil || rep.Aborted || rep.Error != "" || len(rep.ApplyErrors) != 0 {
		return CoverageIncomplete
	}
	cov := rep.Coverage
	if !(cov.TransactionsExhaustive || chain == ChainLink) || !cov.TransactionsPaginatedComplete ||
		cov.TransactionWindowSince == nil || cov.TransactionWindowSince.After(since) ||
		cov.TransactionWindowUntil == nil || cov.TransactionWindowUntil.Before(until) {
		return CoverageIncomplete
	}
	if r.hasUnapplied(string(provider)) {
		return CoverageHeld
	}
	return CoverageApplied
}

// hasUnapplied reports an open financial finding of provider's. Lifecycle
// findings stay visible for the destructive policy: an intentionally held
// cancellation is not a missing receipt and must not deadlock catching up.
func (r *RunResult) hasUnapplied(provider string) bool {
	for _, finding := range r.Findings {
		if string(finding.Provider) != provider || (finding.Status != FindingStatusReconcileRequired && finding.Status != FindingStatusRequiresReview && finding.Status != FindingStatusIgnored) || finding.Quiet() {
			continue
		}
		switch finding.Type {
		case FindingLocalActiveRemoteDead, FindingOrphanedSchedule, FindingPaymentMethodMismatch, FindingEvidenceStale, FindingType(FindingBillUnresolved):
			continue
		case FindingStatusMismatch:
			if finding.Status == FindingStatusReconcileRequired {
				continue
			}
		}
		return true
	}
	return false
}
