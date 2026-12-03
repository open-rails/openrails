package money

import (
	"cmp"
	"context"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/integrations/fx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// UsageHistory reads the usage history a filter selects, by day of f.Zone,
// the merchant's accounting zone when nil (ClickHouse groups the quarter
// hours as it reads, so a zone change regroups all of it). Each charge row
// is priced as read (priceBuckets); a volume tier's fall is its Discount.
func (s *MoneyService) UsageHistory(ctx context.Context, f eventstore.HistoryFilter) ([]eventstore.UsageBucket, error) {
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
func (s *MoneyService) UsageBuckets(ctx context.Context, f eventstore.HistoryFilter) ([]eventstore.UsageBucket, error) {
	f.Zone = nil
	return s.history(ctx, false, f)
}

// UsageEvents reads raw usage by invoker as UsageHistory reads history, by
// f.Zone's days or by quarter hour when nil: back Store.EventsKept.
func (s *MoneyService) UsageEvents(ctx context.Context, f eventstore.HistoryFilter) ([]eventstore.UsageBucket, error) {
	return s.history(ctx, true, f)
}

func (s *MoneyService) history(ctx context.Context, events bool, f eventstore.HistoryFilter) ([]eventstore.UsageBucket, error) {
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
func (s *MoneyService) priceBuckets(ctx context.Context, store *eventstore.Store, f eventstore.HistoryFilter, rows []eventstore.UsageBucket) error {
	type cell struct {
		customer         billing.CustomerID
		currency, period string
		meter, cell      string
	}
	cells := map[cell][]int{}
	var from time.Time
	var ids []uuid.UUID
	for i, r := range rows {
		if r.Meter == "" {
			continue
		}
		k := cell{r.CustomerID, r.Currency, r.PeriodStartsAt.Format(time.RFC3339Nano), r.Meter, r.Cell}
		cells[k] = append(cells[k], i)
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
	for k, idx := range cells {
		cum := start[k]
		if cum == nil {
			cum = map[uuid.UUID]*versionQuantity{}
		}
		price := func() (map[uuid.UUID]int64, error) {
			qs := make([]versionQuantity, 0, len(cum))
			for _, v := range cum {
				qs = append(qs, *v)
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
			was, err := price()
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
			now, err := price()
			if err != nil {
				return err
			}
			var delta int64
			for v, amount := range now {
				delta = addSat(delta, amount-was[v])
			}
			members := idx[i:j]
			weights := make([]int64, len(members))
			for m, n := range members {
				weights[m] = max(rows[n].Quantity, rows[n].Stated)
			}
			for m, part := range share(delta, weights) {
				r := &rows[members[m]]
				r.Amount, r.Discount = max(part, 0), max(-part, 0)
			}
			i = j
		}
	}
	return nil
}

// UsageForgiveness is what the usage invoices issued ending in (from, to]
// forgave of usage in a merchant's unit, as rows of the bucket each ended in,
// from each line's forgiven: by event type (the meter's) and meter cell, with
// no invoker. Forgiven, and the same taken out of Amount, what was charged. A
// period whose price fell takes forgiveness back: negative.
func (s *MoneyService) UsageForgiveness(ctx context.Context, from, to time.Time) ([]eventstore.UsageBucket, error) {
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

// RatedSpend prices a customer's usage for its rated-spend limits: what its
// charges that occurred in [from, to) cost (priced from history by quarter
// hour, the quarter hour from falls in included), each currency converted
// into the limit's at rates' quote. A merchant's unit is never rated spend.
func (s *MoneyService) RatedSpend(customer uuid.UUID, rates *fx.Rates) limits.SpendFunc {
	type span struct{ from, to time.Time }
	read := map[span]map[string]int64{}
	return func(ctx context.Context, unit string, from, to time.Time) (int64, error) {
		k := span{from.UTC().Truncate(eventstore.HistoryBucket), to.UTC()}
		spent, ok := read[k]
		if !ok {
			rows, err := s.UsageBuckets(ctx, eventstore.HistoryFilter{CustomerID: billing.CustomerID(customer), From: k.from, To: k.to})
			if err != nil {
				return 0, err
			}
			spent = map[string]int64{}
			for _, r := range rows {
				if r.Meter != "" && moneyutil.ValidateCurrency(r.Currency) == nil {
					spent[r.Currency] = addSat(spent[r.Currency], r.Amount)
				}
			}
			read[k] = spent
		}
		var out int64
		for currency, amount := range spent {
			if currency != unit {
				if rates == nil {
					return 0, fmt.Errorf("FX conversion required for %s -> %s", currency, unit)
				}
				quote, err := rates.Quote(ctx, currency, unit)
				if err != nil {
					return 0, err
				}
				if amount, err = fx.ConvertAtRate(currency, unit, amount, quote.Rate); err != nil {
					return 0, err
				}
			}
			out = addSat(out, amount)
		}
		return out, nil
	}
}
