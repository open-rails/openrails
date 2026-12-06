package riverjobs

import (
	"context"
	"errors"
	"time"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/eventstore"
)

const KindUsageRollup = "openrails.usage_rollup"

// UsageRollupInterval is how often the event store's rollups take the ingest
// windows that became due: well inside eventstore.RollupWindow.
const UsageRollupInterval = 10 * time.Second

type UsageRollupArgs struct{}

func (UsageRollupArgs) Kind() string { return KindUsageRollup }

// InsertOpts: one pass at a time; a long catch-up delays the next.
func (UsageRollupArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: QueueBilling, MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByState: outstanding}}
}

// UsageRollupWorker rolls the event store's raw usage up into its rollups,
// window by window (eventstore.Store.RollUp). Reads never wait for it: they
// add the raw events after its mark.
type UsageRollupWorker struct {
	WorkerDefaults[UsageRollupArgs]
	DB *db.DB
}

func (UsageRollupWorker) Kind() string { return KindUsageRollup }

func (w UsageRollupWorker) Work(ctx context.Context, _ *river.Job[UsageRollupArgs]) error {
	store := w.DB.EventStore()
	if store == nil {
		return nil
	}
	if err := store.RollUp(ctx); err != nil && !errors.Is(err, eventstore.ErrUnavailable) {
		return err
	}
	return nil
}
