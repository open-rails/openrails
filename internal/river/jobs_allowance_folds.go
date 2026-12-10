package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/apperr"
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
// since its mark (ledger.Service.FoldAllowances), for merchants declaring an
// allowance on a named meter.
type AllowanceFoldsWorker struct {
	WorkerDefaults[AllowanceFoldsArgs]
	DB     *db.DB
	Ledger *ledger.Service
}

func (AllowanceFoldsWorker) Kind() string { return KindAllowanceFolds }

func (w AllowanceFoldsWorker) Work(ctx context.Context, _ *river.Job[AllowanceFoldsArgs]) error {
	if w.DB.EventStore() == nil {
		return nil
	}
	merchants, err := w.DB.GenDirectory().ListAllowanceFoldMerchants(ctx)
	if err != nil {
		return fmt.Errorf("allowance folds: list merchants: %w", err)
	}
	failed := apperr.NewTally("merchants")
	for _, m := range merchants {
		var since time.Time
		if m.AllowancesFoldedThrough != nil {
			since = m.AllowancesFoldedThrough.UTC()
		}
		err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(m.ID), "allowance folds", func(ctx context.Context) error {
			return w.Ledger.WithDatabase(w.DB).FoldAllowances(ctx, since)
		})
		if err != nil && !errors.Is(err, eventstore.ErrUnavailable) {
			failed.Add(m.ID.String(), fmt.Errorf("allowance folds: %w", err))
		}
	}
	return failed.Err()
}
