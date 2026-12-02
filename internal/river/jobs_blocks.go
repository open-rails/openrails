package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
)

// KindBlockRecheck rechecks the causes work waits on.
const KindBlockRecheck = "openrails.block_recheck"

// BlockRecheckInterval is its cadence: a cause that clears by itself (a trip
// past its hold, a PSP answering again) releases within it.
const BlockRecheckInterval = 5 * time.Minute

// BlockRecheckArgs is one recheck of every open cause.
type BlockRecheckArgs struct{}

func (BlockRecheckArgs) Kind() string { return KindBlockRecheck }

func (BlockRecheckArgs) InsertOpts() river.InsertOpts { return periodPass(BlockRecheckInterval) }

// BlockRecheckWorker releases the open causes that cleared by themselves
// (blocks.Truth.Recheck): its cost is the causes, not what waits on them.
type BlockRecheckWorker struct {
	WorkerDefaults[BlockRecheckArgs]
	DB    *db.DB
	Truth blocks.Truth
	Clock clockwork.Clock
	Log   *slog.Logger
}

func (BlockRecheckWorker) Kind() string { return KindBlockRecheck }

func (w BlockRecheckWorker) Work(ctx context.Context, _ *river.Job[BlockRecheckArgs]) error {
	released, err := w.Truth.Recheck(ctx, w.DB, workerNow(w.Clock))
	if released > 0 {
		w.Log.InfoContext(ctx, "causes cleared by themselves; what waited on them runs", "operations", released)
	}
	if err != nil {
		return fmt.Errorf("block recheck: %w", err)
	}
	return nil
}

// MerchantDueWorker runs one merchant's due work at once (blocks.DueArgs),
// queued by a change of its controls. It holds the merchant's due lease, as
// the hourly pass does for each merchant, so the two never run one
// merchant's due work together: while the pass holds it, this looks again in
// a minute, as the pass may have read before the change.
type MerchantDueWorker struct {
	WorkerDefaults[blocks.DueArgs]
	Dunning *DunningWorker
}

func (MerchantDueWorker) Kind() string { return blocks.DueKind }

func (w MerchantDueWorker) Work(ctx context.Context, job *river.Job[blocks.DueArgs]) error {
	if w.Dunning == nil {
		return nil
	}
	err := w.Dunning.DueMerchant(ctx, job.Args.MerchantID)
	if errors.Is(err, errDueBusy) {
		return river.JobSnooze(time.Minute)
	}
	return err
}
