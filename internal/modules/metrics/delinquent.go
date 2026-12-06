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
	if !needsDelinquent(plan) {
		return delinquentSet{}, nil
	}
	return s.delinquentAt(ctx, plan.AsOf)
}

func (s *Service) delinquentAt(ctx context.Context, asOf time.Time) (delinquentSet, error) {
	statuses, err := delinquency.Read(ctx, s.db, nil, asOf)
	if err != nil {
		return delinquentSet{}, err
	}
	var out delinquentSet
	out.customers, out.currencies, out.since = delinquency.Delinquent(statuses)
	return out, nil
}
