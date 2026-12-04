package ledger

import (
	"context"
	"math/big"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/retention"
)

// Allowances with overage charge include usage: a metered price rates only
// what of its meter's usage they leave (allowances.Excess), judged in time
// order over the meter's charged usage in the event store, each use at its
// own instant, in the window its allowance places it in, against the amount
// the customer held then. Nothing is kept: pending usage, postings, history
// and views compute it alike, so when a fold or a posting ran never changes
// what a period bills. A posting's positions are what it billed, and a
// line's billable never falls below them.

// excessLine is what allowances leave billable of one priced line's usage in
// one bucket of its meter's charge grid, which ends at end.
type excessLine struct {
	currency string
	end      time.Time
	line     periodLine
	units    int64
}

// excess is what allowances with overage charge leave billable of customers'
// usage: the meters they include, and by customer each priced line's
// billable usage bucket by bucket.
type excess struct {
	charged map[string]bool
	lines   map[uuid.UUID][]excessLine
}

// of is a customer's billable lines in a currency.
func (e *excess) of(customer uuid.UUID, currency string) []excessLine {
	var out []excessLine
	for _, l := range e.lines[customer] {
		if l.currency == currency {
			out = append(out, l)
		}
	}
	return out
}

// chargeAllowances are the allowances among defs with overage charge.
func chargeAllowances(defs []allowances.Definition) []allowances.Definition {
	var out []allowances.Definition
	for _, d := range defs {
		if d.Charge() && d.Balanced() {
			out = append(out, d)
		}
	}
	return out
}

// chargedMeters are the meters charge allowances count, sorted.
func chargedMeters(charged []allowances.Definition) []string {
	var out []string
	for _, d := range charged {
		if !slices.Contains(out, d.Meter) {
			out = append(out, d.Meter)
		}
	}
	slices.Sort(out)
	return out
}

// chargeLookback is how far before the oldest period read a walk starts: the
// longest window of a charge allowance, so the one holding the period's
// start is whole, at most a pricing period's longest.
func chargeLookback(charged []allowances.Definition) time.Duration {
	out := time.Duration(0)
	for _, d := range charged {
		p := d.UsagePeriod
		switch {
		case p.Seconds() > 0:
			out = max(out, time.Duration(p.Seconds())*time.Second)
		case p.Months() > 0:
			out = max(out, time.Duration(p.Months())*31*retention.Day)
		default:
			out = retention.MaxPricingPeriod
		}
	}
	return min(out, retention.MaxPricingPeriod)
}

// readExcess reads what allowances with overage charge leave billable of
// customers' usage in the pricing periods still read: each charged meter's
// usage from the event store, walked from the windows holding the oldest
// period's start, under the amounts the customers' levels gave them as the
// entitlements they held changed, and the first-use windows folds closed.
// Without such an allowance it reads nothing more.
func (s *Service) readExcess(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, now time.Time) (*excess, error) {
	out := &excess{charged: map[string]bool{}, lines: map[uuid.UUID][]excessLine{}}
	if len(customers) == 0 {
		return out, nil
	}
	defs, err := allowances.Definitions(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}
	charged := chargeAllowances(defs)
	if len(charged) == 0 {
		return out, nil
	}
	for _, d := range charged {
		out.charged[d.Meter] = true
	}
	store := s.eventStore(q)
	if store == nil {
		return out, nil
	}
	floor := usageOpenSince(now).Add(-chargeLookback(charged))
	readers, err := s.allowanceReaders(ctx, q, merchantID, customers, charged, now)
	if err != nil {
		return nil, err
	}
	held, err := levelsHeld(ctx, q, merchantID, customers, readers, floor)
	if err != nil {
		return nil, err
	}
	stored, err := allowances.LoadBalances(ctx, q, merchantID, customers)
	if err != nil {
		return nil, err
	}
	closed, err := allowances.ClosedWindows(ctx, q, merchantID, customers, floor)
	if err != nil {
		return nil, err
	}
	floors := make(map[billing.CustomerID]time.Time, len(customers))
	for _, c := range customers {
		floors[billing.CustomerID(c)] = floor
	}
	rows, err := store.ChargeUsage(merchant.WithID(ctx, billing.MerchantID(merchantID)), floors, chargedMeters(charged))
	if err != nil {
		return nil, err
	}
	for len(rows) > 0 {
		n := 1
		for n < len(rows) && rows[n].CustomerID == rows[0].CustomerID && rows[n].Meter == rows[0].Meter {
			n++
		}
		meterRows := rows[:n]
		rows = rows[n:]
		c, meter := meterRows[0].CustomerID.UUID(), meterRows[0].Meter
		reader, ok := readers[c]
		if !ok {
			continue
		}
		var charging []allowances.Charging
		for _, d := range charged {
			if d.Meter != meter {
				continue
			}
			anchors, err := reader.Anchors(ctx, d)
			if err != nil {
				return nil, err
			}
			ch := allowances.Charging{Def: d, Anchors: anchors, Amounts: reader.Steps(d, held[c], floor, now), Closed: closed[c][d.Key]}
			if g, ok := stored[c][d.Key]; ok {
				ch.Stored = &g
			}
			charging = append(charging, ch)
		}
		uses := make([]allowances.ChargeUse, len(meterRows))
		for i, r := range meterRows {
			uses[i] = allowances.ChargeUse{At: r.At, Line: r.Line, Units: r.Units}
		}
		grid := allowances.ChargeGrid(defs, meter)
		left, err := allowances.Excess(charging, uses, grid, now)
		if err != nil {
			return nil, err
		}
		for _, e := range left {
			out.lines[c] = append(out.lines[c], excessLine{currency: e.Line.Currency, end: e.At.Add(grid),
				line: periodLine{e.Line.PeriodStartsAt.UTC(), lineKey{meter, e.Line.Cell, e.Line.PriceID}}, units: e.Units})
		}
	}
	return out, nil
}

// levelsHeld reads, in one statement, when customers held the boolean
// entitlements allowances' levels name, from from on.
func levelsHeld(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, readers map[uuid.UUID]allowances.Customer, from time.Time) (map[uuid.UUID][]allowances.Held, error) {
	p := gen.ListCustomersLevelEntitlementIntervalsParams{MerchantID: merchantID, CustomerIds: customers, HeldFrom: from, TierCustomerIds: []uuid.UUID{}, Tiers: []string{}}
	for _, c := range customers {
		for _, t := range readers[c].Tiers {
			p.TierCustomerIds, p.Tiers = append(p.TierCustomerIds, c), append(p.Tiers, t)
		}
	}
	rows, err := q.ListCustomersLevelEntitlementIntervals(ctx, p)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID][]allowances.Held, len(customers))
	for _, r := range rows {
		h := allowances.Held{Entitlement: r.Entitlement, From: r.StartsAt.UTC()}
		if r.EndsAt != nil {
			end := r.EndsAt.UTC()
			h.To = &end
		}
		out[r.CustomerID] = append(out[r.CustomerID], h)
	}
	return out, nil
}

// allowanceReaders are customers' allowance readers at at, their trust
// tiers, levels' entitlements and subscriptions read once for all of them:
// what resolves defs' amounts and windows for each.
func (s *Service) allowanceReaders(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, defs []allowances.Definition, at time.Time) (map[uuid.UUID]allowances.Customer, error) {
	svc := s.WithDatabase(s.db.InTx(q))
	tiers := make(map[uuid.UUID][]string, len(customers))
	currencyTiers := make(map[uuid.UUID]map[string][]string, len(customers))
	for _, c := range customers {
		tiers[c], currencyTiers[c] = []string{merchantconfig.DefaultTrustLevel}, map[string][]string{}
	}
	var order []string
	if allowances.Leveled(defs) {
		qualifying, err := svc.CustomersQualifyingTiers(ctx, customers)
		if err != nil {
			return nil, err
		}
		for _, c := range customers {
			currencyTiers[c] = qualifying[c]
			for _, set := range qualifying[c] {
				for _, tier := range set {
					if !slices.Contains(tiers[c], tier) {
						tiers[c] = append(tiers[c], tier)
					}
				}
			}
		}
		if order, err = svc.TierOrder(ctx); err != nil {
			return nil, err
		}
	}
	var subscriptions map[uuid.UUID][]allowances.Subscription
	if allowances.SubscriptionAnchored(defs) {
		var err error
		if subscriptions, err = allowances.LoadSubscriptions(ctx, q, merchantID, customers); err != nil {
			return nil, err
		}
	}
	out := make(map[uuid.UUID]allowances.Customer, len(customers))
	for _, c := range customers {
		periods := map[string]pricingPeriod{}
		out[c] = allowances.Customer{Q: q, MerchantID: merchantID, CustomerID: c, Now: at, Tiers: tiers[c], CurrencyTiers: currencyTiers[c], TierOrder: order,
			Entitled: &allowances.Entitled{Entitlements: map[string]bool{}}, Subscriptions: subscriptions[c],
			Period: func(ctx context.Context, unit string, when time.Time) (time.Time, time.Time, error) {
				// A walk locates its windows in time order: the period it
				// read last holds most.
				if p, ok := periods[unit]; ok && !when.Before(p.start) && when.Before(p.end) {
					return p.start, p.end, nil
				}
				start, end, err := svc.PricingPeriod(ctx, q, merchantID, c, unit, when)
				if err == nil {
					periods[unit] = pricingPeriod{start, end}
				}
				return start, end, err
			}}
	}
	return out, nil
}

type pricingPeriod struct{ start, end time.Time }

// proRata is part's share of amount out of whole: amount × part ÷ whole,
// toward zero.
func proRata(amount, part, whole int64) int64 {
	if whole <= 0 || part >= whole {
		return amount
	}
	n := new(big.Int).Mul(big.NewInt(amount), big.NewInt(part))
	return n.Quo(n, big.NewInt(whole)).Int64()
}
