package riverjobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingimport"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/reconcile"
)

// ImportRecoveryWorker reads from their providers what one import did not
// know: its subscriptions' price and start, its Solana sales' amount. The
// import queues it. A failed read is retried with River's backoff; rows of a
// held PSP (psphold) park the job a day, and a change of the PSP's
// configuration wakes it.
type ImportRecoveryWorker struct {
	WorkerDefaults[reconcile.ImportRecoveryArgs]
	DB          *db.DB
	Clock       clockwork.Clock
	NMIResolver railresolve.NMIClientResolver
	Solana      billingimport.SolanaReader
}

func (ImportRecoveryWorker) Kind() string { return reconcile.KindImportRecovery }

func (w *ImportRecoveryWorker) Work(ctx context.Context, job *river.Job[reconcile.ImportRecoveryArgs]) error {
	if w.NMIResolver == nil {
		return errors.New("import recovery: nmi resolver not wired")
	}
	mid := job.Args.MerchantID
	var held []*psphold.Held
	err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(mid), "import recovery", func(ctx context.Context) error {
		now := w.Clock.Now().UTC()
		var err error
		held, err = reconcile.RecoverUnknowns(ctx, w.DB, mid, job.Args.Subscriptions, func(ctx context.Context, psp uuid.UUID) (*nmi.NMIClient, error) {
			client, ok, err := w.NMIResolver.ResolveNMIClient(ctx, mid, &psp)
			switch {
			case err != nil:
				return nil, err
			case !ok || client == nil:
				return nil, errors.New("the merchant declares no NMI account")
			}
			return client, nil
		}, now)
		if len(job.Args.Purchases) > 0 {
			err = errors.Join(err, billingimport.RecoverUnpricedPurchases(ctx, w.DB, mid, job.Args.Purchases, w.Solana, now))
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("import recovery: merchant %s: %w", mid, err)
	}
	if len(held) > 0 {
		return psphold.Park(ctx, w.DB.Log, held...)
	}
	return nil
}
