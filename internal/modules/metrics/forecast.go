package metrics

import (
	"context"
	"fmt"
	"math"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/merchant"
)

// runForecast folds the plan's forecast into groups: each renewal ahead in
// the range at what it is expected to bring, at the rates of the three
// months before the range, read first by currency. A currency without a
// rate's history is unknown.
func (s *Service) runForecast(ctx context.Context, plan *Plan, groups map[string]*group) error {
	var leaves []*Measure
	for _, m := range plan.Measures {
		for _, l := range m.components() {
			if l.Family == FamForecast && !slices.Contains(leaves, l) {
				leaves = append(leaves, l)
			}
		}
	}
	if len(leaves) == 0 {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	currencies, cancel, paid, err := s.forecastRates(ctx, plan)
	if err != nil {
		return err
	}
	st, err := compileFlow(plan, mid.UUID(), FamForecast, families[FamForecast], leaves)
	if err != nil {
		return err
	}
	n := len(st.args)
	st.args = append(st.args, currencies, cancel, paid)
	st.sql = fmt.Sprintf("WITH forecast_rates AS (SELECT * FROM unnest($%d::text[], $%d::float8[], $%d::float8[]) AS r(currency, cancel, paid))\n", n+1, n+2, n+3) + st.sql
	st.unknownNull = true
	// The renewals no one has dated count from their MRR: read beside.
	undated, err := compileFlow(plan, mid.UUID(), FamUndated, families[FamUndated], []*Measure{measureByName["undated_renewal_mrr"]})
	if err != nil {
		return err
	}
	mrr := map[string]*group{}
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := scanStmt(ctx, tx, plan, st, groups); err != nil {
			return fmt.Errorf("metrics %s: %w", st.family, err)
		}
		if err := scanStmt(ctx, tx, plan, undated, mrr); err != nil {
			return fmt.Errorf("metrics %s: %w", undated.family, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Months of the range still ahead of the query's instant.
	start := plan.From
	if plan.AsOf.After(start) {
		start = plan.AsOf
	}
	months := math.Max(plan.To.Sub(start).Seconds(), 0) / monthSecs
	cur := slices.Index(plan.Dims, "currency")
	for _, u := range mrr {
		amount := u.vals["undated_renewal_mrr"].n
		if amount == 0 {
			continue
		}
		currency := ""
		if cur >= 0 {
			currency = u.dims[cur]
		} else if f := plan.Filters["currency"]; len(f) == 1 {
			currency = f[0]
		}
		i := slices.Index(currencies, currency)
		g := ensureGroup(groups, u.bucket, u.dims)
		for _, leaf := range leaves {
			v := g.vals[leaf.Name]
			if i < 0 || cancel[i] == nil || paid[i] == nil {
				v.unknown = true
			} else if !v.unknown {
				v.n += int64(math.Round(float64(amount) * undatedShare(months, *cancel[i], *paid[i])))
			}
			g.vals[leaf.Name] = v
		}
	}
	return nil
}

// monthSecs is a forecast's month, 30.4375 days (monthSeconds).
const monthSecs = 2629800.0

// undatedShare is what a month's MRR of a subscription no one has dated is
// expected to bring over months ahead: a renewal at each month's middle,
// the last month's in proportion, each kept at (1 - cancel) to the months
// until it and paid at paid to the power of its number.
func undatedShare(months, cancel, paid float64) float64 {
	n := math.Floor(months)
	share := 0.0
	for k := 0.0; k < n; k++ {
		share += math.Pow(1-cancel, k+0.5) * math.Pow(paid, k+1)
	}
	if r := months - n; r > 0 {
		share += r * math.Pow(1-cancel, n+r/2) * math.Pow(paid, n+1)
	}
	return share
}

// forecastRates is each currency's monthly cancel rate and the share of its
// renewals expected paid: expected_rebill_rate, else one less
// expected_involuntary_rate; nil where the months before the range hold no
// history for it.
func (s *Service) forecastRates(ctx context.Context, plan *Plan) (currencies []string, cancel, paid []*float64, err error) {
	sub := Plan{
		Measures: []*Measure{measureByName["expected_cancel_rate"], measureByName["expected_rebill_rate"], measureByName["expected_involuntary_rate"]},
		Dims:     []string{"currency"}, From: plan.From, To: plan.To, Zone: plan.Zone, AsOf: plan.AsOf, Limit: MaxLimit,
		Filters: map[string][]string{},
	}
	for _, d := range []string{"currency", "product_id", "product_group"} {
		if f := plan.Filters[d]; f != nil {
			sub.Filters[d] = f
		}
	}
	rows, err := s.run(ctx, &sub)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("metrics: forecast rates: %w", err)
	}
	rate := func(v any) *float64 {
		if f, ok := v.(float64); ok {
			return &f
		}
		return nil
	}
	for _, row := range rows {
		currency, _ := row[0].(string)
		c, p := rate(row[1]), rate(row[2])
		if p == nil {
			if lost := rate(row[3]); lost != nil {
				kept := 1 - *lost
				p = &kept
			}
		}
		currencies, cancel, paid = append(currencies, currency), append(cancel, c), append(paid, p)
	}
	return currencies, cancel, paid, nil
}
