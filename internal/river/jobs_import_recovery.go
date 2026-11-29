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
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/reconcile"
)

// ImportRecoveryWorker reads from their providers what one import did not
// know: its subscriptions' price and start, its Solana sales' amount. The
// import queues it; a failed read is retried with River's backoff.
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
	err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(mid), "import recovery", func(ctx context.Context) error {
		now := w.Clock.Now().UTC()
		errs := reconcile.RecoverUnknowns(ctx, w.DB, mid, job.Args.Subscriptions, func(ctx context.Context, psp uuid.UUID) (*nmi.NMIClient, error) {
			client, ok, err := w.NMIResolver.ResolveNMIClient(ctx, mid, &psp)
			if err != nil || !ok || client == nil {
				return nil, fmt.Errorf("psp %s: nmi client unavailable: %v", psp, err)
			}
			return client, nil
		}, now)
		if len(job.Args.Purchases) > 0 {
			errs = errors.Join(errs, billingimport.RecoverUnpricedPurchases(ctx, w.DB, mid, job.Args.Purchases, w.Solana, now))
		}
		return errs
	})
	if err != nil {
		return fmt.Errorf("import recovery: merchant %s: %w", mid, err)
	}
	return nil
}
