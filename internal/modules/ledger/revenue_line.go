package ledger

import (
	"slices"
	"time"
)

// Account is where recognised revenue lands: a revenue account, or a contra
// account that reduces it.
type Account string

const (
	SubscriptionRevenue Account = "subscription_revenue"
	OneTimeRevenue      Account = "one_time_revenue"
	UsageRevenue        Account = "usage_revenue"
	BreakageRevenue     Account = "breakage_revenue"
	Refunds             Account = "refunds"
	Chargebacks         Account = "chargebacks"
	RevenueAdjustments  Account = "revenue_adjustments"
)

// Accounts is every account, revenue first, then contra.
var Accounts = []Account{SubscriptionRevenue, OneTimeRevenue, UsageRevenue, BreakageRevenue, Refunds, Chargebacks, RevenueAdjustments}

// Posting is revenue recognised into an account, dated At.
type Posting struct {
	At      time.Time
	Account Account
	Amount  int64
}

// Line is one paid invoice line's revenue: the service it sells and the money
// that funds it over time.
type RevenueLine struct {
	// Account is the revenue account the service earns into.
	Account Account
	Service ServicePeriod
	// Ended is an early end (invoice_lines.service_ended_at).
	Ended *time.Time
	// Paid is when the bill's money was applied: nothing is earned before.
	Paid time.Time
	// Moves change the line's money: its funding at Paid, then reversals and
	// won disputes, in time order (Of counts in this order).
	Moves []Move
}

// Move changes a line's money by Amount at At. Funding (Account empty)
// recognises into the line's account; a reversal's share of what the line
// had earned goes to Account (refunds or chargebacks), the rest out of
// deferral. A won dispute (Of naming the chargeback it restores, from 1)
// returns to Account while the service runs; after it ended, at most the
// share its chargeback took of earned revenue, the rest earned at once.
type Move struct {
	At      time.Time
	Amount  int64
	Account Account
	Of      int
}

// end is where the line stops earning: its service's end, or an early end.
func (l RevenueLine) end() time.Time {
	end := l.Service.Ends
	if l.Ended != nil && l.Ended.Before(end) {
		end = *l.Ended
		if end.Before(l.Service.Starts) {
			end = l.Service.Starts
		}
	}
	return end
}

// Postings is every recognition of the line dated before until that the
// clock has reached by now: what its service earned at payment and at each
// change to its money, at each accounting-month boundary in loc (dated the
// instant before it) and at its end, where an early end earns the rest. A
// reversal while the service runs reduces its price with catch-up: the
// earned share of the reduction goes to its account, the rest out of
// deferral. From the end, one takes what the line had not earned first; at
// the end's own instant it comes before the early end's forfeit. A won
// dispute after the end returns its chargeback's earned share to its account
// and earns the rest at once.
func (l RevenueLine) Postings(loc *time.Location, until, now time.Time) []Posting {
	end := l.end()
	svc := l.Service.Calendar()
	// A line paid after its service ended earns everything at payment.
	forfeited := !end.After(l.Paid)
	earned := func(net int64, t time.Time) int64 {
		if forfeited {
			return net
		}
		if t.After(end) {
			t = end
		}
		return svc.Earned(net, t)
	}
	moves := slices.Clone(l.Moves)
	for i := range moves {
		if moves[i].At.Before(l.Paid) {
			moves[i].At = l.Paid
		}
	}

	var out []Posting
	emit := func(at time.Time, account Account, amount int64) {
		if amount != 0 && at.Before(until) {
			out = append(out, Posting{At: at, Account: account, Amount: amount})
		}
	}
	var net, rec int64
	// What each reversal took of earned revenue, and what recoveries brought
	// back of it, for its won disputes.
	contra, brought := make([]int64, len(moves)), make([]int64, len(moves))
	catchUp := func(asOf, dated time.Time) {
		e := earned(net, asOf)
		emit(dated, l.Account, e-rec)
		rec = e
	}
	// A recognition is posted once the clock reaches it, dated before until.
	due := func(asOf time.Time) bool {
		return !asOf.After(now) && asOf.Add(-time.Microsecond).Before(until)
	}
	b := MonthStart(l.Paid, loc)
	for i := 0; ; {
		next := until.Add(time.Microsecond)
		if i < len(moves) && moves[i].At.Before(next) {
			next = moves[i].At
		}
		for b.Before(end) && !b.After(next) && due(b) {
			catchUp(b, b.Add(-time.Microsecond))
			b = MonthStart(b, loc)
		}
		if !forfeited && end.Before(next) && due(end) {
			forfeited = true
			catchUp(end, end.Add(-time.Microsecond))
		}
		if i >= len(moves) || !moves[i].At.Before(until) {
			return out
		}
		m := moves[i]
		catchUp(m.At, m.At)
		ended := !m.At.Before(end)
		switch {
		case m.Account == "":
			net += m.Amount
			e := earned(net, m.At)
			emit(m.At, l.Account, e-rec)
			rec = e
		case m.Amount < 0 && ended && !forfeited:
			// Unearned revenue goes first, then the contra.
			x := -m.Amount
			c := x - min(x, max(net-rec, 0))
			net -= x
			rec -= c
			contra[i] = c
			emit(m.At, m.Account, -c)
		case m.Amount < 0:
			net += m.Amount
			e := earned(net, m.At)
			contra[i] = rec - e
			emit(m.At, m.Account, e-rec)
			rec = e
		case m.Of > 0 && m.Of <= i && ended:
			// What the chargeback took of earned revenue comes back to its
			// account, in what earlier recoveries left of its split; the
			// rest is earned now.
			k := m.Of - 1
			rest := max(-moves[k].Amount-brought[k], 0)
			back := min(Share(m.Amount, Share(rest, contra[k], -moves[k].Amount), rest), m.Amount)
			brought[k] += m.Amount
			net += m.Amount
			emit(m.At, m.Account, back)
			rec += back
			e := net
			if !forfeited {
				e = max(earned(net, end), rec)
			}
			emit(m.At, l.Account, e-rec)
			rec = e
		default:
			if m.Of > 0 && m.Of <= i {
				brought[m.Of-1] += m.Amount
			}
			net += m.Amount
			e := earned(net, m.At)
			emit(m.At, m.Account, e-rec)
			rec = e
		}
		i++
	}
}

// Net is the line's money as of t: its moves before t, once it was paid.
func (l RevenueLine) Net(t time.Time) int64 {
	if !l.Paid.Before(t) {
		return 0
	}
	var net int64
	for _, m := range l.Moves {
		if m.At.Before(t) {
			net += m.Amount
		}
	}
	return net
}

// Deferred is what of the line's money it had not earned as of t, with the
// clock at now: its deferred revenue then.
func (l RevenueLine) Deferred(loc *time.Location, t, now time.Time) int64 {
	net := l.Net(t)
	if net == 0 {
		return 0
	}
	var rec int64
	for _, p := range l.Postings(loc, t, now) {
		rec += p.Amount
	}
	return net - rec
}
