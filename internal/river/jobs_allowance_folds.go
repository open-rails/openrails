package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

const KindAllowanceFolds = "openrails.allowance_folds"

// AllowanceFoldsInterval is how often closed allowance windows are folded
// into their customers' grants.
const AllowanceFoldsInterval = time.Minute

type AllowanceFoldsArgs struct{}

func (AllowanceFoldsArgs) Kind() string { return KindAllowanceFolds }

// InsertOpts: one pass at a time; a long one delays the next.
func (AllowanceFoldsArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: QueueBilling, MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByState: outstanding}}
}

// AllowanceFoldsWorker folds each merchant's allowance windows that closed
// since its last pass (ledger.Service.FoldAllowances), for merchants
// declaring an allowance on a named meter. Its marks are this process's: a
// pass another process ran is read again, and folds nothing twice.
type AllowanceFoldsWorker struct {
	WorkerDefaults[AllowanceFoldsArgs]
	DB     *db.DB
	Ledger *ledger.Service
	marks  sync.Map
}

func (*AllowanceFoldsWorker) Kind() string { return KindAllowanceFolds }

func (w *AllowanceFoldsWorker) Work(ctx context.Context, _ *river.Job[AllowanceFoldsArgs]) error {
	if w.DB.EventStore() == nil {
		return nil
	}
	merchants, err := w.DB.GenDirectory().ListMerchantsWithMeterAllowances(ctx)
	if err != nil {
		return fmt.Errorf("allowance folds: list merchants: %w", err)
	}
	failed := failures.New("merchants")
	for _, mid := range merchants {
		var since time.Time
		if mark, ok := w.marks.Load(mid); ok {
			since = mark.(time.Time)
		}
		err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(mid), "allowance folds", func(ctx context.Context) error {
			through, err := w.Ledger.WithDatabase(w.DB).FoldAllowances(ctx, since)
			if err == nil {
				w.marks.Store(uuid.UUID(mid), through)
			}
			return err
		})
		if err != nil && !errors.Is(err, eventstore.ErrUnavailable) {
			failed.Add(mid.String(), fmt.Errorf("allowance folds: %w", err))
		}
	}
	return failed.Err()
}
