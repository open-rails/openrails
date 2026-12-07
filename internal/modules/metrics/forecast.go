package metrics

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/merchant"
)

// runForecast folds the plan's forecast into groups: each renewal ahead in
// the range at what it is expected to bring, at the rates of the three
// months before the range, read first by currency. A currency without a
// rate's history is unknown.
func (s *Service) runForecast(ctx context.Context, plan *Plan, groups map[string]*group) error {
	return s.runForecastInSession(ctx, nil, plan, groups)
}

func (s *Service) runForecastInSession(ctx context.Context, sess *mrrSession, plan *Plan, groups map[string]*group) error {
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
	currencies, cancel, paid, err := s.forecastRatesInSession(ctx, sess, plan)
	if err != nil {
		return err
	}
	st, err := compileFlow(plan, mid.UUID(), FamForecast, families[FamForecast], leaves)
	if err != nil {
		return err
	}
	n := len(st.args)
	st.args = append(st.args, currencies, cancel, paid)
	cte := fmt.Sprintf("forecast_rates AS (SELECT * FROM unnest($%d::text[], $%d::float8[], $%d::float8[]) AS r(currency, cancel, paid))", n+1, n+2, n+3)
	if rest, ok := strings.CutPrefix(st.sql, "WITH "); ok {
		st.sql = "WITH " + cte + ",\n" + rest
	} else {
		st.sql = "WITH " + cte + "\n" + st.sql
	}
	st.unknownNull = true
	if sess.matches(mid.UUID(), plan.AsOf) {
		st, err = sess.wrap(ctx, st)
		if err != nil {
			return fmt.Errorf("metrics %s: %w", st.family, err)
		}
		if err := scanStmt(ctx, sess.tx, plan, st, groups); err != nil {
			return fmt.Errorf("metrics %s: %w", st.family, err)
		}
		return nil
	}
	st = onLog(st, mid.UUID(), plan.AsOf)
	return s.readTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := scanStmt(ctx, tx, plan, st, groups); err != nil {
			return fmt.Errorf("metrics %s: %w", st.family, err)
		}
		return nil
	})
}

// forecastRatesInSession is each currency's monthly cancel rate and the share
// of its renewals expected paid: expected_rebill_rate, else one less
// expected_involuntary_rate; nil where the months before the range hold no
// history for it.
func (s *Service) forecastRatesInSession(ctx context.Context, sess *mrrSession, plan *Plan) (currencies []string, cancel, paid []*float64, err error) {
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
	var rows [][]any
	if sess != nil {
		rows, _, err = s.runCutInSession(ctx, sess, &sub)
	} else {
		rows, err = s.run(ctx, &sub)
	}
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
