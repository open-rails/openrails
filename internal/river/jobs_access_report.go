package riverjobs

import (
	"context"
	"errors"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/accessreport"
)

// AccessReportWorker reads a merchant's access report for RunBudget, then
// queues its continuation. A report that cannot finish within its attempts
// is marked failed with why.
type AccessReportWorker struct {
	WorkerDefaults[accessreport.JobArgs]
	Reports func() *accessreport.Reports
}

func (AccessReportWorker) Kind() string { return accessreport.JobKind }

func (w *AccessReportWorker) Work(ctx context.Context, job *river.Job[accessreport.JobArgs]) error {
	reports := w.Reports()
	if reports == nil {
		return errors.New("access report: not wired")
	}
	mid := billing.MerchantID(job.Args.MerchantID)
	var done bool
	err := reports.DB.RunInMerchantScope(ctx, mid, "access report", func(ctx context.Context) error {
		var err error
		done, err = reports.Run(ctx, job.Args.ReportID, accessreport.RunBudget)
		return err
	})
	switch {
	case err != nil && job.Attempt >= job.MaxAttempts:
		if ferr := reports.DB.RunInMerchantScope(ctx, mid, "access report failure", func(ctx context.Context) error {
			return reports.Fail(ctx, job.Args.ReportID, err)
		}); ferr != nil {
			return errors.Join(err, ferr)
		}
		return river.JobCancel(err)
	case err != nil:
		return err
	case !done:
		return continuePass(ctx, job.Args)
	}
	return nil
}
