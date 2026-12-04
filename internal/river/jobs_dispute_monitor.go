package riverjobs

import (
	"context"
	"fmt"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/disputes"
)

// DisputeMonitorWorker evaluates one PSP's dispute monitoring programs after
// a chargeback, a fraud warning or a sale while a finding is open, raising,
// alerting and resolving the findings at their warning and excessive levels.
type DisputeMonitorWorker struct {
	WorkerDefaults[jobargs.DisputeMonitorArgs]
	DB       *db.DB
	Disputes *disputes.Service
}

func (DisputeMonitorWorker) Kind() string { return jobargs.KindDisputeMonitor }

func (w DisputeMonitorWorker) Work(ctx context.Context, job *river.Job[jobargs.DisputeMonitorArgs]) error {
	if w.Disputes == nil {
		return nil
	}
	mid := billing.MerchantID(job.Args.MerchantID)
	return w.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		if err := w.Disputes.Evaluate(ctx, job.Args.PSPID); err != nil {
			return fmt.Errorf("evaluate dispute programs of PSP %s: %w", billing.PSPID(job.Args.PSPID), err)
		}
		return nil
	})
}

// PaymentProtectionWorker applies protection for a chargeback or a fraud warning.
// A held step waits with its finding until the condition holding it changes.
type PaymentProtectionWorker struct {
	WorkerDefaults[jobargs.DisputeResponseArgs]
	DB       *db.DB
	Disputes *disputes.Service
}

func (PaymentProtectionWorker) Kind() string { return jobargs.KindDisputeResponse }

func (w PaymentProtectionWorker) Work(ctx context.Context, job *river.Job[jobargs.DisputeResponseArgs]) error {
	if w.Disputes == nil {
		return nil
	}
	mid := billing.MerchantID(job.Args.MerchantID)
	return w.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		return w.Disputes.ApplyProtection(ctx, job.Args)
	})
}
