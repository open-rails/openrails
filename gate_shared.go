package openrails

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/gateview"
)

// sharedDecide is how one decision uses the shared view (GateDeps.Redis):
// lines in their answered window get their key there, and with claim the
// shared view decides them.
type sharedDecide struct {
	sv       *gateview.Store
	customer billing.CustomerID
	claim    bool
}

func (sh *sharedDecide) claiming() bool { return sh == nil || sh.claim }

// sharedClaim is a claim on the shared view and the line it takes from.
type sharedClaim struct {
	gateview.Claim
	line *lineState
	span *span
}

// sharedKey names a line's window in the shared view.
func sharedKey(sv *gateview.Store, customer billing.CustomerID, l *lineState, s *span) string {
	return sv.Key(customer.String(), l.key, l.unit, l.meter, s.start)
}

// sharedAnswer is a line's window answer as the shared view keeps it.
func sharedAnswer(l *lineState, s *span) gateview.Answer {
	a := gateview.Answer{
		Standing:   s.remaining,
		AsOf:       l.answeredAt,
		Version:    l.version,
		CoveredSeq: l.coveredSeq,
		OwnSeq:     l.ownSeq,
		Epoch:      l.epoch,
	}
	if s == l.cur {
		if l.key == catalog.BalanceAllowance {
			a.Drain = l.line.DrainPerHour
		}
		if p := l.line.UsagePeriod; p != nil && p.Rate() {
			a.Rate = gateview.Rate{Used: l.line.Used, Capacity: l.line.Capacity, WindowMS: int64(p.Seconds()) * 1000}
		}
	}
	return a
}
