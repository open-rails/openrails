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

// sharedAnswer is a line's answer as the shared view keeps it.
func sharedAnswer(l *lineState, standing int64) gateview.Answer {
	a := gateview.Answer{Standing: standing, AsOf: l.answeredAt}
	if l.key == catalog.BalanceLimit {
		a.Drain = l.line.DrainPerHour
	}
	if r := l.line.Reset; r != nil && r.Kind == catalog.ResetRate {
		a.Rate = gateview.Rate{Used: l.line.Used, Capacity: l.line.Capacity, WindowMS: int64(r.WindowSeconds) * 1000}
	}
	return a
}
