package riverjobs

import (
	"context"
	"time"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
)

const KindMRRProjector = "openrails.mrr_projector"

// MRRProjectorInterval is how often the background MRR projector advances
// unbackfilled merchants, drains billing.mrr_recompute_queue, and rolls
// billing.mrr_checkpoint_daily forward.
const MRRProjectorInterval = 15 * time.Second

type MRRProjectorArgs struct{}

func (MRRProjectorArgs) Kind() string { return KindMRRProjector }

// InsertOpts: one pass at a time at highest priority on the billing queue; a
// long catch-up delays the next.
func (MRRProjectorArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: QueueBilling, Priority: 1, MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByState: outstanding}}
}

// MRRProjectorWorker maintains persisted Layer-2 MRR derived tables and
// Layer-3 rollups in bounded per-merchant slices. Reads never block on it:
// they drain small queues inline or fall back cleanly to the SQL CTE path.
type MRRProjectorWorker struct {
	WorkerDefaults[MRRProjectorArgs]
	DB *db.DB
}

func (MRRProjectorWorker) Kind() string { return KindMRRProjector }

func (w MRRProjectorWorker) Work(ctx context.Context, _ *river.Job[MRRProjectorArgs]) error {
	if w.DB == nil || w.DB.DataPool() == nil {
		return nil
	}
	_, err := mrrhistory.RunProjectorPass(ctx, w.DB.DataPool(), 100, mrrhistory.DefaultProjectorBatchSize)
	return err
}
