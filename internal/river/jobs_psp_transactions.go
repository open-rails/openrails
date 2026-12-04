package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

// pspTransactionsMerchantBatch bounds each page of the daily pass: the armed
// NMI merchants, not the directory.
const pspTransactionsMerchantBatch = 1000

// PSPTransactionsWorker reads one PSP's new transactions
// (reconcile.Verifier.ReadNewTransactions); with no PSP it is the daily pass
// that queues every armed NMI PSP's read. A held PSP (psphold) parks its read
// until its configuration changes.
type PSPTransactionsWorker struct {
	WorkerDefaults[reconcile.PSPTransactionsArgs]
	Verifier *reconcile.Verifier
	// Rails tells a held NMI PSP.
	Rails *rails.Registry
}

func (PSPTransactionsWorker) Kind() string { return reconcile.KindPSPTransactions }

func (w *PSPTransactionsWorker) Work(ctx context.Context, job *river.Job[reconcile.PSPTransactionsArgs]) error {
	if w.Verifier == nil {
		return river.JobCancel(errors.New("psp transactions: verifier not wired"))
	}
	if job.Args.MerchantID == uuid.Nil {
		return w.daily(ctx)
	}
	mid, psp := billing.MerchantID(job.Args.MerchantID), job.Args.PSPID
	if checker, ok := rails.As[rails.WriteReadinessChecker](w.Rails, models.RailNMI); ok {
		var held *psphold.Held
		if err := w.Verifier.DB.RunInMerchantScope(ctx, mid, "psp transactions", func(ctx context.Context) error {
			_, err := checker.CheckArmed(ctx, rails.PSPTarget{MerchantID: mid, ID: psp, Rail: models.RailNMI})
			held, _ = psphold.As(err)
			return nil
		}); err != nil {
			return err
		}
		if held != nil {
			// The PSP's catch-up reports the hold; this sleeps until a
			// change of its configuration wakes it.
			return psphold.Sleep(ctx, job.JobRow)
		}
	}
	var err error
	if job.Args.From.IsZero() {
		err = w.Verifier.ReadNewTransactions(ctx, mid, psp)
	} else {
		err = w.Verifier.ReadTransactionsWindow(ctx, mid, psp, job.Args.From, job.Args.To)
	}
	if until, ok := reconcile.BackoffUntil(err); ok {
		// The provider's pacing holds the account: read again once it may.
		return river.JobSnooze(max(time.Until(until), time.Second))
	}
	return err
}

// daily queues the read of every armed PSP on a rail with a registered
// TransactionsProvider capability, a page of merchants at a time.
func (w *PSPTransactionsWorker) daily(ctx context.Context) error {
	services := w.Verifier.Builder.Merchants
	if services == nil {
		return nil
	}
	providers := rails.WithCapability[reconcile.TransactionsProvider](w.Verifier.Builder.Rails)
	if len(providers) == 0 {
		return nil
	}
	railNames := make([]string, 0, len(providers))
	for _, tp := range providers {
		railNames = append(railNames, string(tp.ID()))
	}
	var after *uuid.UUID
	var errs error
	for {
		merchants, err := w.Verifier.DB.GenDirectory().ListRailArmedMerchants(ctx, gen.ListRailArmedMerchantsParams{
			Rails: railNames, MerchantLimit: pspTransactionsMerchantBatch, AfterMerchantID: after,
		})
		if err != nil {
			return errors.Join(errs, fmt.Errorf("psp transactions: list armed merchants: %w", err))
		}
		for _, id := range merchants {
			after = &id
			mid := billing.MerchantID(id)
			var psps []uuid.UUID
			for _, railName := range railNames {
				scopes, serr := services.ActivePSPScopesForRail(merchant.WithID(ctx, mid), mid, railName)
				if serr != nil {
					errs = errors.Join(errs, fmt.Errorf("psp transactions: merchant %s rail %s: %w", mid, railName, serr))
					continue
				}
				for _, s := range scopes {
					psps = append(psps, s.ID)
				}
			}
			if len(psps) > 0 {
				if err := w.Verifier.DB.MerchantTx(merchant.WithID(ctx, mid), func(ctx context.Context, tx pgx.Tx) error {
					return reconcile.QueuePSPTransactions(ctx, w.Verifier.DB.NewWithPgxTx(tx), mid.UUID(), psps)
				}); err != nil {
					errs = errors.Join(errs, fmt.Errorf("psp transactions: merchant %s: %w", mid, err))
				}
			}
		}
		if len(merchants) < pspTransactionsMerchantBatch {
			return errs
		}
	}
}
