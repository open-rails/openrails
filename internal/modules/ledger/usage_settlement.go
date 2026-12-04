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

// UsageSettlement collects an intake's events, settled and refused, and the
// balances its failed items took from. Intake has the store take them before
// it commits. id is the attempt's own, minted when it starts.
type UsageSettlement struct {
	id      uuid.UUID
	store   *eventstore.Store
	events  []eventstore.UsageEvent
	changed []UsageAccount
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
	return &UsageSettlement{id: uuid.Must(uuid.NewV7()), store: store}
}

// Changed are the balances the settled usage took from.
func (u *UsageSettlement) Changed() []UsageAccount { return u.changed }

// Events are the settled and refused events, in the order they settled.
func (u *UsageSettlement) Events() []eventstore.UsageEvent { return u.events }

// SetStored records the sync's events an earlier attempt already stored:
// intake reckons a failed item's grace without them, and charges what their
// copy says.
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
			for customer, cs := range counts {
				if err := store.Count(ctx, merchant, customer, now, cs); err != nil && s.db.Log != nil {
					s.db.Log.WarnContext(ctx, "usage intake: rate-allowance counts were not written", "customer_id", customer, logx.Err(err))
				}
			}
		})
	}
	if db.AfterCommit(q, apply) {
		db.AfterRollback(q, apply)
		return
	}
	apply(ctx)
}
