package riverjobs

import (
	"context"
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
// queued by a change of its controls. It holds the billing pass's lease, so
// it never runs beside a pass: while one runs, it looks again in a minute.
type MerchantDueWorker struct {
	WorkerDefaults[blocks.DueArgs]
	Dunning *DunningWorker
	// Leases holds the pass's lease; nil is the dunning's database.
	Leases *db.DB
}

func (MerchantDueWorker) Kind() string { return blocks.DueKind }

func (w MerchantDueWorker) Work(ctx context.Context, job *river.Job[blocks.DueArgs]) error {
	if w.Dunning == nil {
		return nil
	}
	leases := w.Leases
	if leases == nil {
		leases = w.Dunning.DB
	}
	lease, err := leases.TryPassLease(ctx, KindBillingPass, db.RunLeaseTTL)
	if err != nil {
		return fmt.Errorf("merchant due work: lease: %w", err)
	}
	if lease == nil {
		return river.JobSnooze(time.Minute)
	}
	defer lease.Release()
	return w.Dunning.DueMerchant(lease.Context(), job.Args.MerchantID)
}
