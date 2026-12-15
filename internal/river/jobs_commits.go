package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/commits"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

const (
	KindCommits  = "openrails.commits"
	commitsBatch = 200
)

// CommitsWorker scans scheduled commit installments whose due_at has elapsed,
// invoicing prepaid tranches (and minting credit grants when grant_on =
// 'invoiced') and evaluating postpaid MARC shortfall true-ups.
type CommitsWorker struct {
	DB      *db.DB
	Commits *commits.Service
	Clock   clockwork.Clock
	Log     *slog.Logger
}

func (w CommitsWorker) DueBy(ctx context.Context, at time.Time) (bool, error) {
	return w.DB.GenDirectory().CommitInstallmentsDueBy(ctx, at)
}

func (w CommitsWorker) Pass(ctx context.Context) error {
	if w.Commits == nil {
		return nil
	}
	now := workerNow(w.Clock)
	args := gen.ListDueCommitInstallmentsParams{Now: now, RowLimit: commitsBatch}
	failed := apperr.NewTally("commits")
	for {
		due, err := w.DB.GenDirectory().ListDueCommitInstallments(ctx, args)
		if err != nil {
			return errors.Join(failed.Err(), err)
		}
		for _, row := range due {
			if err := ctx.Err(); err != nil {
				return errors.Join(failed.Err(), err)
			}
			err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(row.MerchantID), "commit installment", func(ctx context.Context) error {
				return w.Commits.ProcessDueInstallment(ctx, row.MerchantID, row.ID)
			})
			failed.Add(fmt.Sprintf("%s/%s", row.MerchantID, row.ID), err)
		}
		if len(due) < commitsBatch {
			return failed.Err()
		}
		last := due[len(due)-1]
		args.AfterAt, args.AfterMerchantID, args.AfterID = &last.DueAt, &last.MerchantID, &last.ID
	}
}
