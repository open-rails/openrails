package jobargs

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

const (
	// KindUsageBackfill ingests an asynchronous batch of historical usage
	// events recorded in billing.usage_backfill_jobs.
	KindUsageBackfill = "openrails.usage_backfill"

	// UsageBackfillMaxAttempts bounds retries for asynchronous usage backfill jobs.
	UsageBackfillMaxAttempts = 5
)

// UsageBackfillItem pairs a pre-validated backfill event (with its ID assigned,
// CustomerID resolved, and CustomerKey cleared) with its original index in the
// submitted batch.
type UsageBackfillItem struct {
	Index int                `json:"index"`
	Event billing.UsageEvent `json:"event"`
}

// UsageBackfillArgs identifies one queued usage backfill job and carries its
// prepared items alongside any early decode/validation refusals captured at
// request time.
type UsageBackfillArgs struct {
	MerchantID    uuid.UUID                   `json:"merchant_id"`
	BackfillID    uuid.UUID                   `json:"backfill_id"`
	Items         []UsageBackfillItem         `json:"items"`
	EarlyRefusals []billing.UsageEventRefusal `json:"early_refusals,omitempty"`
}

func (UsageBackfillArgs) Kind() string { return KindUsageBackfill }

func (UsageBackfillArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       Queue,
		MaxAttempts: UsageBackfillMaxAttempts,
	}
}

// QueueUsageBackfill enqueues an openrails.usage_backfill job inside q's
// transaction. Returns db.ErrNoRiverProducer when no River producer is bound.
func QueueUsageBackfill(ctx context.Context, q *gen.Queries, args UsageBackfillArgs) error {
	_, err := db.InsertRiverJobWith(ctx, q, args, nil)
	if errors.Is(err, db.ErrNoRiverProducer) {
		return err
	}
	if err != nil {
		return fmt.Errorf("queue usage backfill %s: %w", args.BackfillID, err)
	}
	return nil
}
