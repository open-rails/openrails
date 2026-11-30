package metrics

import (
	"context"
	"fmt"
	"slices"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// markReported marks each measure column that reads renewal outcomes with how
// many of the renewals behind it rest on attempts a host reported (evidence
// host_reported): one count of rebills by evidence per window the columns
// read, under the query's filters that rebills takes.
func (s *Service) markReported(ctx context.Context, plan *Plan, cols []Column) error {
	rebills := measureByName["rebills"]
	counted := map[bool]*billing.MetricsReported{}
	offset := len(plan.Dims)
	if plan.HasTime {
		offset++
	}
	for i, m := range plan.Measures {
		if readsRisk(m) {
			mark, err := s.reportedRisk(ctx, plan)
			if err != nil {
				return err
			}
			cols[offset+i].Reported = mark
			continue
		}
		if !readsCycles(m) && !m.forecast() {
			continue
		}
		prior := m.prior() || m.forecast()
		mark, ok := counted[prior]
		if !ok {
			sub := Plan{Measures: []*Measure{rebills}, Dims: []string{"evidence"}, From: plan.From, To: plan.To, Zone: plan.Zone, AsOf: plan.AsOf,
				Filters: map[string][]string{}, Limit: 2}
			if prior {
				sub.From, sub.To = priorWindow(plan)
			}
			for dim, values := range plan.Filters {
				if slices.Contains(rebills.Dims, dim) {
					sub.Filters[dim] = values
				}
			}
			rows, err := s.run(ctx, &sub)
			if err != nil {
				return fmt.Errorf("metrics: renewals by evidence: %w", err)
			}
			var reported, all int64
			for _, row := range rows {
				n, _ := row[len(row)-1].(int64)
				all += n
				if row[0] == "host_reported" {
					reported += n
				}
			}
			if reported > 0 {
				mark = &billing.MetricsReported{Renewals: reported, All: all}
			}
			counted[prior] = mark
		}
		cols[offset+i].Reported = mark
	}
	return nil
}

// readsCycles reports whether a measure reads the rebill cycles.
func readsCycles(m *Measure) bool {
	for _, leaf := range m.components() {
		if leaf.Family == FamRebillCycles {
			return true
		}
	}
	return false
}

// readsRisk reports whether a measure reads MRR at risk now.
func readsRisk(m *Measure) bool {
	for _, leaf := range m.components() {
		if leaf.Family == FamRisk {
			return true
		}
	}
	return false
}

// reportedRisk is how many subscriptions are at risk at the plan's end (its
// instant, when earlier) for a renewal a host reported declined, of all at
// risk, in its one filtered currency; nil when none is.
func (s *Service) reportedRisk(ctx context.Context, plan *Plan) (*billing.MetricsReported, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	at := plan.To
	if !plan.AsOf.IsZero() && plan.AsOf.Before(at) {
		at = plan.AsOf
	}
	var currency *string
	if c := plan.Filters["currency"]; len(c) == 1 {
		currency = &c[0]
	}
	n, err := s.db.Gen(ctx).CountMRRRiskNow(ctx, gen.CountMRRRiskNowParams{MerchantID: mid.UUID(), At: at, Currency: currency})
	if err != nil {
		return nil, fmt.Errorf("metrics: risk by evidence: %w", err)
	}
	if n.Reported == 0 {
		return nil, nil
	}
	return &billing.MetricsReported{Renewals: n.Reported, All: n.Total}, nil
}
