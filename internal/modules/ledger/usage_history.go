package ledger

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// UsageHistory reads the usage history a filter selects, by day of f.Zone,
// the merchant's accounting zone when nil (ClickHouse groups the quarter
// hours as it reads, so a zone change regroups all of it). Each charge row
// is priced as read (priceBuckets); a volume tier's fall is its Discount.
func (s *Service) UsageHistory(ctx context.Context, f eventstore.HistoryFilter) ([]eventstore.UsageBucket, error) {
	if f.Zone == nil {
		zone, err := s.AccountingZone(ctx)
		if err != nil {
			return nil, err
		}
		f.Zone = zone
	}
	return s.history(ctx, false, f)
}

// UsageBuckets is UsageHistory by the history's own quarter hours.
func (s *Service) UsageBuckets(ctx context.Context, f eventstore.HistoryFilter) ([]eventstore.UsageBucket, error) {
	f.Zone = nil
	return s.history(ctx, false, f)
}

// UsageEvents reads raw usage by invoker as UsageHistory reads history, by
// f.Zone's days or by quarter hour when nil: back Store.EventsKept.
func (s *Service) UsageEvents(ctx context.Context, f eventstore.HistoryFilter) ([]eventstore.UsageBucket, error) {
	return s.history(ctx, true, f)
}

func (s *Service) history(ctx context.Context, events bool, f eventstore.HistoryFilter) ([]eventstore.UsageBucket, error) {
	if _, err := merchant.Require(ctx); err != nil {
		return nil, err
	}
	store := s.db.EventStore()
	if store == nil {
		return nil, eventstore.Required("usage history")
	}
	var rows []eventstore.UsageBucket
	var err error
	if events {
		rows, err = store.UsageEvents(ctx, f)
	} else {
		rows, err = store.UsageHistory(ctx, f)
	}
	if err != nil {
		return nil, err
	}
	return rows, s.priceBuckets(ctx, store, f, rows)
}

// priceBuckets prices the charge rows read, in place: each meter cell of a
// pricing period bucket by bucket in time order, from what of the period
// occurred before f.From (history's quarter hours before it), each bucket
// the price of the cell's total after it less before it (every version's),
// shared across the bucket's rows by quantity. A positive part
// is the row's Amount, a negative one (a volume tier's fall) its Discount,
// so a period's rows less their discounts sum to the price of its total.
// Of a meter allowances with overage charge include, each bucket prices
// what they leave of the line through its end, so a period's rows sum to
// what posts.
func (s *Service) priceBuckets(ctx context.Context, store *eventstore.Store, f eventstore.HistoryFilter, rows []eventstore.UsageBucket) error {
	type cell struct {
		customer         billing.CustomerID
		currency, period string
		meter, cell      string
	}
	cells := map[cell][]int{}
	periods := map[cell]time.Time{}
	var customers []uuid.UUID
	var from time.Time
	var ids []uuid.UUID
	for i, r := range rows {
		if r.Meter == "" {
			continue
		}
		k := cell{r.CustomerID, r.Currency, r.PeriodStartsAt.Format(time.RFC3339Nano), r.Meter, r.Cell}
		cells[k] = append(cells[k], i)
		periods[k] = r.PeriodStartsAt.UTC()
		if c := r.CustomerID.UUID(); !slices.Contains(customers, c) {
			customers = append(customers, c)
		}
		ids = append(ids, r.PriceID)
		if from.IsZero() || r.PeriodStartsAt.Before(from) {
			from = r.PeriodStartsAt
		}
	}
	if len(cells) == 0 {
		return nil
	}
	before, err := store.UsagePositions(ctx, f.CustomerID, f.Currency, from, f.From.UTC().Truncate(eventstore.HistoryBucket))
	if err != nil {
		return err
	}
	start := map[cell]map[uuid.UUID]*versionQuantity{}
	for _, p := range before {
		k := cell{p.CustomerID, p.Currency, p.PeriodStartsAt.Format(time.RFC3339Nano), p.Meter, p.Cell}
		if cells[k] == nil {
			continue
		}
		if start[k] == nil {
			start[k] = map[uuid.UUID]*versionQuantity{}
		}
		start[k][p.PriceID] = &versionQuantity{version: p.PriceID, quantity: p.Quantity, stated: p.Stated}
		ids = append(ids, p.PriceID)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	versions, err := loadVersions(ctx, s.db.Gen(ctx), mid.UUID(), ids)
	if err != nil {
		return err
	}
	left, err := s.walkCharged(ctx, s.db.Gen(ctx), mid.UUID(), customers, s.now(), chargeRead{})
	if err != nil {
		return err
	}
	for k, idx := range cells {
		cum := start[k]
		if cum == nil {
			cum = map[uuid.UUID]*versionQuantity{}
		}
		charged := left.charged[k.meter]
		lines := left.of(k.customer.UUID(), k.currency)
		// price prices the cell's usage so far: of a charged meter, what its
		// allowances leave of each version's through through.
		price := func(through time.Time) (map[uuid.UUID]int64, error) {
			qs := make([]versionQuantity, 0, len(cum))
			for _, v := range cum {
				q := *v
				if charged {
					billable := int64(0)
					for _, l := range lines {
						if l.line.period.Equal(periods[k]) && l.line.key == (lineKey{k.meter, k.cell, q.version}) && !l.end.After(through) {
							billable = addSat(billable, l.units)
						}
					}
					billable = min(billable, q.quantity)
					q.quantity, q.stated = billable, proRata(q.stated, billable, q.quantity)
				}
				qs = append(qs, q)
			}
			amounts, err := versions.cellPrice(k.cell, qs)
			if err != nil {
				return nil, err
			}
			out := make(map[uuid.UUID]int64, len(qs))
			for i, q := range qs {
				out[q.version] = amounts[i]
			}
			return out, nil
		}
		slices.SortStableFunc(idx, func(a, b int) int {
			x, y := rows[a], rows[b]
			return cmp.Or(x.BucketAt.Compare(y.BucketAt), strings.Compare(x.EventType, y.EventType), strings.Compare(x.Invoker, y.Invoker),
				compareUUID(x.PriceID, y.PriceID))
		})
		for i := 0; i < len(idx); {
			j := i
			for j < len(idx) && rows[idx[j]].BucketAt.Equal(rows[idx[i]].BucketAt) {
				j++
			}
			at := rows[idx[i]].BucketAt
			was, err := price(at)
			if err != nil {
				return err
			}
			for _, n := range idx[i:j] {
				r := rows[n]
				v := cum[r.PriceID]
				if v == nil {
					v = &versionQuantity{version: r.PriceID}
					cum[r.PriceID] = v
				}
				v.quantity, v.stated = addSat(v.quantity, r.Quantity), addSat(v.stated, r.Stated)
			}
			now, err := price(historyBucketEnd(f, at))
			if err != nil {
				return err
			}
			// Each version's rows share what its price moved, by quantity (by
			// stated amount under a dynamic price); what moved of a version
			// with no row in the bucket (a later version's tiers, as an
			// earlier one grew) is shared across all of them.
			bucket := idx[i:j]
			byVersion := map[uuid.UUID][]int{}
			for _, n := range bucket {
				byVersion[rows[n].PriceID] = append(byVersion[rows[n].PriceID], n)
			}
			parts := make(map[int]int64, len(bucket))
			for _, v := range slices.SortedFunc(maps.Keys(now), compareUUID) {
				members := byVersion[v]
				if members == nil {
					members = bucket
				}
				weights := make([]int64, len(members))
				for m, n := range members {
					weights[m] = rows[n].Quantity
					if versions.dynamic(rows[n].PriceID) {
						weights[m] = rows[n].Stated
					}
				}
				for m, part := range share(now[v]-was[v], weights) {
					parts[members[m]] = addSat(parts[members[m]], part)
				}
			}
			for _, n := range bucket {
				rows[n].Amount, rows[n].Discount = max(parts[n], 0), max(-parts[n], 0)
			}
			i = j
		}
	}
	return nil
}

// historyBucketEnd is where a history bucket starting at at ends: a quarter
// hour on, or with a zone the next day's start there.
func historyBucketEnd(f eventstore.HistoryFilter, at time.Time) time.Time {
	if f.Zone == nil {
		return at.Add(eventstore.HistoryBucket)
	}
	day := at.In(f.Zone).AddDate(0, 0, 1)
	return calendarutil.DayStart(day.Year(), day.Month(), day.Day(), f.Zone).UTC()
}

// UsageForgiveness is what the usage invoices issued ending in (from, to]
// forgave of usage in a merchant's unit, as rows of the bucket each ended in,
// from each line's forgiven: by event type (the meter's) and meter cell, with
// no invoker. Forgiven, and the same taken out of Amount, what was charged. A
// period whose price fell takes forgiveness back: negative.
func (s *Service) UsageForgiveness(ctx context.Context, from, to time.Time) ([]eventstore.UsageBucket, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Gen(ctx).ListForgivenUsageLines(ctx, gen.ListForgivenUsageLinesParams{MerchantID: mid.UUID(), After: from, Through: to})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	out := make([]eventstore.UsageBucket, 0, len(rows))
	for _, r := range rows {
		cell := ""
		if r.Cell != nil {
			cell = *r.Cell
		}
		out = append(out, eventstore.UsageBucket{CustomerID: billing.CustomerID(r.CustomerID), BucketAt: r.PeriodEndsAt.Add(-time.Microsecond).UTC().Truncate(eventstore.HistoryBucket),
			Currency: r.Currency, EventType: r.EventType, Meter: r.MeterKey, Cell: cell, Amount: -r.Forgiven, Forgiven: r.Forgiven})
	}
	return out, nil
}

// FailedUsageCharges is what the usage invoices issued ending in (from, to]
// charged of failed usage beyond its grace windows, as rows of the bucket
// each ended in (Amount), with no event type, meter or invoker: a grace
// window knows none.
func (s *Service) FailedUsageCharges(ctx context.Context, from, to time.Time) ([]eventstore.UsageBucket, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Gen(ctx).ListFailedUsageLines(ctx, gen.ListFailedUsageLinesParams{MerchantID: mid.UUID(), After: from, Through: to})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	out := make([]eventstore.UsageBucket, 0, len(rows))
	for _, r := range rows {
		out = append(out, eventstore.UsageBucket{CustomerID: billing.CustomerID(r.CustomerID), BucketAt: r.PeriodEndsAt.Add(-time.Microsecond).UTC().Truncate(eventstore.HistoryBucket),
			Currency: r.Currency, Amount: r.Amount})
	}
	return out, nil
}

// largestRemainder splits a nonnegative amount across positive weights: each
// part is its exact share's floor, and what the floors leave goes one at a
// time to the largest fractions, earlier first on a tie.
func largestRemainder(amount int64, weights []int64) []int64 {
	out := make([]int64, len(weights))
	var total big.Int
	for _, w := range weights {
		total.Add(&total, big.NewInt(w))
	}
	if total.Sign() <= 0 {
		return out
	}
	a := big.NewInt(amount)
	fractions := make([]*big.Int, len(weights))
	left := amount
	for i, w := range weights {
		q, r := new(big.Int).QuoRem(new(big.Int).Mul(a, big.NewInt(w)), &total, new(big.Int))
		out[i], fractions[i] = q.Int64(), r
		left -= out[i]
	}
	order := make([]int, len(weights))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(x, y int) int { return fractions[y].Cmp(fractions[x]) })
	for _, i := range order[:left] {
		out[i]++
	}
	return out
}

// LocalDays are the instants that bound zone's days overlapping [from, to),
// each day from its first instant (the transition where clocks skip its
// midnight): history read between them is the quarter hours of those days.
func LocalDays(zone *time.Location, from, to time.Time) (time.Time, time.Time) {
	l := to.Add(-time.Microsecond).In(zone)
	return calendarutil.DateStart(from, zone).UTC(), calendarutil.DayStart(l.Year(), l.Month(), l.Day()+1, zone).UTC()
}

// CurrencyConverter converts minor units from one currency to another.
type CurrencyConverter func(ctx context.Context, from, to string, amount int64) (int64, error)

// RatedSpend prices a customer's usage for its rated-spend allowances: what its
// charges that occurred in each span between consecutive edges cost, each
// currency converted into the allowance's by convert. A merchant's unit is
// never rated spend.
func (s *Service) RatedSpend(customer uuid.UUID, convert CurrencyConverter) allowances.SpendFunc {
	return func(ctx context.Context, unit string, edges []time.Time) ([]int64, error) {
		spent, err := s.spendSpans(ctx, billing.CustomerID(customer), edges)
		if err != nil {
			return nil, err
		}
		out := make([]int64, len(edges)-1)
		for currency, amounts := range spent {
			for i, amount := range amounts {
				if amount != 0 && currency != unit {
					if convert == nil {
						return nil, fmt.Errorf("FX conversion required for %s -> %s", currency, unit)
					}
					if amount, err = convert(ctx, currency, unit, amount); err != nil {
						return nil, err
					}
				}
				out[i] = addSat(out[i], amount)
			}
		}
		return out, nil
	}
}

// spendSpans is what a customer's charges cost in each span between
// consecutive edges, by currency. History prices whole quarter hours; a
// quarter hour an edge falls inside is priced from its raw events, span by
// span, while they are kept (Store.EventsKept). An older edge falls back to
// its quarter hour's start.
func (s *Service) spendSpans(ctx context.Context, customer billing.CustomerID, edges []time.Time) (map[string][]int64, error) {
	if len(edges) < 2 {
		return nil, fmt.Errorf("rated spend needs a span: %d edges", len(edges))
	}
	if _, err := merchant.Require(ctx); err != nil {
		return nil, err
	}
	store := s.db.EventStore()
	if store == nil {
		return nil, eventstore.Required("rated spend")
	}
	kept := s.now().Add(-store.EventsKept())
	edges = slices.Clone(edges)
	var quarters []time.Time
	for i, e := range edges {
		e = e.UTC()
		switch q := e.Truncate(eventstore.HistoryBucket); {
		case q.Equal(e):
		case q.Before(kept):
			e = q
		case len(quarters) == 0 || !quarters[len(quarters)-1].Equal(q):
			quarters = append(quarters, q)
		}
		edges[i] = e
	}
	f := eventstore.HistoryFilter{CustomerID: customer, From: edges[0].Truncate(eventstore.HistoryBucket), To: ceilQuarter(edges[len(edges)-1])}
	rows, err := store.UsageHistory(ctx, f)
	if err != nil {
		return nil, err
	}
	inside := func(at time.Time) bool { return slices.ContainsFunc(quarters, at.Equal) }
	rows = slices.DeleteFunc(rows, func(r eventstore.UsageBucket) bool { return inside(r.BucketAt) })
	raw, err := store.ChargeSpans(ctx, customer, quarters, edges)
	if err != nil {
		return nil, err
	}
	rows = append(rows, raw...)
	if err := s.priceBuckets(ctx, store, f, rows); err != nil {
		return nil, err
	}
	out := map[string][]int64{}
	for _, r := range rows {
		if r.Meter == "" || r.Amount == 0 || moneyutil.ValidateCurrency(r.Currency) != nil {
			continue
		}
		// The span a row falls in: the last edge at or before it.
		i, found := slices.BinarySearchFunc(edges, r.BucketAt, time.Time.Compare)
		if !found {
			i--
		}
		for found && i+1 < len(edges) && edges[i+1].Equal(r.BucketAt) {
			i++
		}
		if i < 0 || i >= len(edges)-1 {
			continue
		}
		if out[r.Currency] == nil {
			out[r.Currency] = make([]int64, len(edges)-1)
		}
		out[r.Currency][i] = addSat(out[r.Currency][i], r.Amount)
	}
	return out, nil
}

// ceilQuarter is the first quarter hour's start at or after at.
func ceilQuarter(at time.Time) time.Time {
	q := at.UTC().Truncate(eventstore.HistoryBucket)
	if q.Before(at) {
		q = q.Add(eventstore.HistoryBucket)
	}
	return q
}
