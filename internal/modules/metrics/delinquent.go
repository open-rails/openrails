package metrics

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/modules/delinquency"
)

// delinquentSet is the customers delinquent at a plan's instant, in each
// currency, with their onsets: the delinquency module's one answer, bound
// as parallel arrays.
type delinquentSet struct {
	customers  []uuid.UUID
	currencies []string
	since      []time.Time
}

// delinquent is the set a plan reads: at-risk MRR's delinquent reason and
// members' at_risk state; none for a plan that reads neither.
func (s *Service) delinquent(ctx context.Context, plan *Plan) (delinquentSet, error) {
	reads := false
	for _, m := range plan.Measures {
		for _, leaf := range m.components() {
			switch families[leaf.Family].Kind {
			case "risk", "members", "member_moves":
				reads = true
			}
		}
	}
	if !reads {
		return delinquentSet{}, nil
	}
	statuses, err := delinquency.Read(ctx, s.db, nil, plan.AsOf)
	if err != nil {
		return delinquentSet{}, err
	}
	var out delinquentSet
	out.customers, out.currencies, out.since = delinquency.Delinquent(statuses)
	return out, nil
}
