package ledger

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/logx"
)

// UsageSettlement collects an intake's events, settled and refused, which
// the store takes before the intake commits.
type UsageSettlement struct {
	store  *eventstore.Store
	events []eventstore.UsageEvent
	// stored are the sync's events an earlier attempt already stored, as
	// their copies hold them.
	stored map[uuid.UUID]eventstore.UsageEvent
	// throttles are what the events count of rate allowances, by customer,
	// counted at now in merchant's admission store (CountThrottles).
	merchant  uuid.UUID
	now       time.Time
	throttles map[uuid.UUID][]admissionstate.Count
}

// NewUsageSettlement starts one attempt of an intake into store.
func NewUsageSettlement(store *eventstore.Store) *UsageSettlement {
	return &UsageSettlement{store: store}
}

// Events are the settled and refused events, in the order they settled.
func (u *UsageSettlement) Events() []eventstore.UsageEvent { return u.events }

// SetStored records the sync's events an earlier attempt already stored:
// intake answers them as their copies hold them and takes none again.
func (u *UsageSettlement) SetStored(stored map[uuid.UUID]eventstore.UsageEvent) { u.stored = stored }

// Stored are the sync's events an earlier attempt already stored.
func (u *UsageSettlement) Stored() map[uuid.UUID]eventstore.UsageEvent { return u.stored }

// Refuse records an item the sync refused: the store keeps it, with its
// code, and counts it nowhere.
func (u *UsageSettlement) Refuse(e eventstore.UsageEvent) {
	e.Outcome = eventstore.UsageRefused
	u.events = append(u.events, e)
}

// CountThrottles adds what the settlement's events count of rate allowances
// to the admission store. Intake calls it once the event store took them:
// the store holds that usage from then on, so it counts once the
// transaction q runs in ends, committed or not, and a resend that finds it
// stored counts nothing again.
func (s *Service) CountThrottles(ctx context.Context, q *gen.Queries, settled *UsageSettlement) {
	if s.admission == nil || len(settled.throttles) == 0 {
		return
	}
	store, merchant, now, counts := s.admission, settled.merchant, settled.now, settled.throttles
	var once sync.Once
	apply := func(ctx context.Context) {
		once.Do(func() {
			reqs := make([]admissionstate.CountRequest, 0, len(counts))
			for customer, cs := range counts {
				if len(cs) > 0 {
					reqs = append(reqs, admissionstate.CountRequest{Merchant: merchant, Customer: customer, Counts: cs})
				}
			}
			if err := store.CountBatch(ctx, now, reqs); err != nil && s.db.Log != nil {
				s.db.Log.WarnContext(ctx, "usage intake: rate-allowance counts were not written", "customers", len(reqs), logx.Err(err))
			}
		})
	}
	if db.AfterCommit(q, apply) {
		db.AfterRollback(q, apply)
		return
	}
	apply(ctx)
}
