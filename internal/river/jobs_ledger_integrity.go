package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/modules/money/books"
	"github.com/open-rails/openrails/internal/modules/money/ledger"
)

const KindLedgerIntegrity = "openrails.ledger_integrity"

// LedgerIntegrityInterval is the integrity pass's cadence.
const LedgerIntegrityInterval = 24 * time.Hour

// LedgerIntegrityArgs is the daily integrity pass over every merchant.
type LedgerIntegrityArgs struct{}

func (LedgerIntegrityArgs) Kind() string { return KindLedgerIntegrity }

func (LedgerIntegrityArgs) InsertOpts() river.InsertOpts { return periodPass(LedgerIntegrityInterval) }

// LedgerIntegrityWorker runs what openrails ledger-audit runs for every
// merchant: ledger.CheckIntegrity, recording books.entry.missing and
// books.reversal.misbalanced as findings. A merchant whose books fail any
// other check fails the pass, which the job's health shows.
type LedgerIntegrityWorker struct {
	WorkerDefaults[LedgerIntegrityArgs]
	DB *db.DB
}

func (LedgerIntegrityWorker) Kind() string { return KindLedgerIntegrity }

func (w LedgerIntegrityWorker) Work(ctx context.Context, _ *river.Job[LedgerIntegrityArgs]) error {
	rows, err := w.DB.GenDirectory().ListLedgerAuditMerchants(ctx)
	if err != nil {
		return fmt.Errorf("ledger integrity: list merchants: %w", err)
	}
	failed := failures.New("merchants")
	for _, row := range rows {
		id := row.ID
		err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(id), "ledger integrity", func(ctx context.Context) error {
			rep, err := ledger.CheckIntegrity(ctx, w.DB.Qx(ctx), id)
			if err != nil {
				return err
			}
			if err := books.SyncPostingFindings(ctx, gen.New(w.DB.Qx(ctx)), id, rep.Unposted, rep.Misbalanced); err != nil {
				return err
			}
			// Those two are findings now; anything else fails the pass.
			rep.Unposted, rep.Misbalanced = nil, nil
			if !rep.OK() {
				return errors.New("the books fail their integrity check; run openrails ledger-audit for the merchant")
			}
			return nil
		})
		failed.Add(id.String(), err)
	}
	return failed.Err()
}
