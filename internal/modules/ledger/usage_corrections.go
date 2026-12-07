package ledger

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
)

// StampUsageItemTx validates and stamps a single usage event inside the
// caller's transaction using the exact same pricing, period, meter-cell, and
// allowance-window logic as normal usage intake, without writing to ClickHouse.
func (s *Service) StampUsageItemTx(ctx context.Context, q *gen.Queries, item UsageItem) (*eventstore.UsageEvent, error) {
	settled := NewUsageSettlement(s.eventStore(q))
	in, err := s.PrepareUsageTx(ctx, q, settled, []UsageItem{item})
	if err != nil {
		return nil, err
	}
	if len(in.Results) > 0 && in.Results[0].Err != nil {
		return nil, in.Results[0].Err
	}
	return in.events[0], nil
}

// PeriodEndFor resolves the end instant of the pricing period containing at
// for (customer, currency).
func (s *Service) PeriodEndFor(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string, at time.Time) (time.Time, error) {
	anchor, err := s.periodAnchorFor(ctx, q, merchantID, customerID, currency)
	if err != nil {
		return time.Time{}, err
	}
	_, end, err := anchor.period(at)
	return end, err
}

// InvalidateViewPending forces this replica's in-memory pending usage view
// cache to reload (customer, currency) after q's transaction commits.
func (s *Service) InvalidateViewPending(q *gen.Queries, merchantID, customerID uuid.UUID, currency string) {
	s.viewPendingPosted(q, merchantID, customerID, currency)
}

// FilterEvents invokes check for each prepared event in b; when check returns
// a non-nil error, the event is excluded from CommitUsageTx and its error is
// recorded in b.Results[i].Err.
func (b *UsageIntake) FilterEvents(check func(i int, ev *eventstore.UsageEvent) error) {
	if b == nil {
		return
	}
	dropped := false
	for i, ev := range b.events {
		if ev == nil || b.Results[i].Err != nil {
			continue
		}
		if err := check(i, ev); err != nil {
			b.events[i] = nil
			b.Results[i].Err = err
			dropped = true
		}
	}
	if dropped && len(b.throttled) > 0 {
		// Rebuild throttled counts excluding dropped items.
		b.throttled = map[uuid.UUID][]admissionstate.Count{}
		for i, it := range b.items {
			if b.Results[i].Err == nil && len(b.stamped[i].throttles) > 0 {
				b.throttled[it.Customer.UUID()] = append(b.throttled[it.Customer.UUID()], b.stamped[i].throttles...)
			}
		}
	}
}
