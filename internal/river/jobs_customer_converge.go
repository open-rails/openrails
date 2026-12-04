package riverjobs

import (
	"context"
	"fmt"

	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/reconcile/converge"
)

// CustomerConvergeWorker converges one customer after a mutation that changed
// it: its grant effects, references, duplicate charges and access-ended
// notice, closing the findings that cleared. Its job commits with the
// mutation (jobargs.QueueCustomerConverge).
type CustomerConvergeWorker struct {
	WorkerDefaults[jobargs.CustomerConvergeArgs]
	DB     *db.DB
	Config *billing.Config
	Clock  clockwork.Clock
}

func (CustomerConvergeWorker) Kind() string { return jobargs.KindCustomerConverge }

func (w CustomerConvergeWorker) Work(ctx context.Context, job *river.Job[jobargs.CustomerConvergeArgs]) error {
	mid, customer := billing.MerchantID(job.Args.MerchantID), job.Args.CustomerID
	engine := converge.NewConvergeEngine(w.DB, w.Clock)
	postures := controls.View{DB: w.DB}
	return w.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		// A readonly merchant is observed, never written.
		if postures.Posture(ctx, mid.UUID()).ReadOnly() {
			return nil
		}
		if _, err := engine.Converge(ctx, converge.Scope{Merchant: mid, Customer: &customer}); err != nil {
			return fmt.Errorf("converge customer %s: %w", customer, err)
		}
		return nil
	})
}
