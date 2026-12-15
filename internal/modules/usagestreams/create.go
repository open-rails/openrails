package usagestreams

import (
	"context"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
)

// Create takes one batch of usage events from the endpoint, all of them or
// none. Every event is looked up first, by its id, over all the raw events
// the store keeps: one an earlier copy stored is answered as that copy was
// and not taken again. One with no copy found that is dated longer ago than
// the store keeps raw events, less expiryMargin, is refused usage_expired:
// an earlier copy may have been stored and dropped since. While the store
// is out of reach nothing is taken.
func (s Syncer) Create(ctx context.Context, p billing.CreateUsageEventsParams) (*billing.CreateUsageEventsResult, error) {
	switch {
	case len(p.Events) == 0:
		return nil, invalid("events", "a batch carries at least one event")
	case len(p.Events) > billing.MaxUsageEvents:
		return nil, invalid("events", "a batch carries at most %d events", billing.MaxUsageEvents)
	}
	store := s.DB.EventStore()
	if store == nil {
		return nil, eventstore.Required("usage")
	}
	if err := store.Availability(); err != nil {
		return nil, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	b, err := s.prepare(ctx, mid.UUID(), uuid.Nil, p.Events)
	if err != nil {
		return nil, err
	}
	var out *billing.CreateUsageEventsResult
	txCtx, cancel := context.WithTimeoutCause(ctx, allowances.SyncTimeout-commitMargin, errIntakeTimeout)
	defer cancel()
	err = s.DB.MerchantTx(txCtx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: "transaction_timeout", Value: strconv.Itoa(int(allowances.SyncTimeout / time.Millisecond)), IsLocal: true}); err != nil {
			return err
		}
		if err := setLockTimeout(ctx, q, lockBudget); err != nil {
			return err
		}
		if _, err := q.ReadMerchantSettingsLock(ctx, mid.UUID()); err != nil {
			return err
		}
		run := s.newIntake(ctx, q, tx, mid.UUID(), s.Now(), b, uuid.Nil, EventsFailpointKind)
		now := time.Now() //openrails:clock the store keeps raw events by real time
		run.expiresBefore = now.Add(-(store.EventsKept() - expiryMargin)).UTC()
		if err := run.settle(true, now.Add(-store.EventsKept()).UTC(), nil); err != nil {
			return err
		}
		if err := run.store(); err != nil {
			return err
		}
		out = &billing.CreateUsageEventsResult{Refused: run.refused}
		return run.withinTimeout()
	})
	if err != nil {
		return nil, intakeTxError(txCtx, err)
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.Committed, Kind: EventsFailpointKind}); err != nil {
		return nil, err
	}
	return out, nil
}
