package money

import (
	"context"
	"math/big"
	"slices"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// UsageHistory reads the usage history a filter selects, by day of f.Zone,
// the merchant's accounting zone when nil (ClickHouse groups the quarter
// hours as it reads, so a zone change regroups all of it). Each charge row
// is at the price intake took it at; a volume tier's fall is its Discount.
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
	if events {
		return store.UsageEvents(ctx, f)
	}
	return store.UsageHistory(ctx, f)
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
