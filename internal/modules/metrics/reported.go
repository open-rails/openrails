package metrics

import (
	"context"
	"fmt"
	"slices"

	"github.com/open-rails/openrails/billing"
)

// markReported marks each measure column that reads renewal outcomes with how
// many of the renewals behind it rest on attempts a host reported (evidence
// host_reported): one count of rebills by evidence per window the columns
// read, under the query's filters that rebills takes.
func (s *Service) markReported(ctx context.Context, plan *Plan, cols []Column) error {
	rebills := measureByName["rebills"]
	counted := map[bool]*billing.MetricsReported{}
	for i, m := range plan.Measures {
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
		offset := len(plan.Dims)
		if plan.HasTime {
			offset++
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
