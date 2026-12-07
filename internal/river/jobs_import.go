package riverjobs

import (
	"context"
	"errors"
	"time"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/pspimport"
)

const (
	KindImport     = pspimport.JobKind
	QueuePSPImport = pspimport.JobQueue
)

// PSPImportWorker runs roster import steps on their own queue. A step waiting for
// its PSP's next request slot snoozes until it opens. A failing step
// retries, waiting attempt⁴ seconds and at most an hour: one a provider, Vault
// or the database did not answer for, up to the step's attempts; any other
// failure RetryBudget times. A step that cannot succeed (the provider refused
// the credentials, the PSP or a credential is not declared), or is out of
// attempts, marks the import failed with why.
type PSPImportWorker struct {
	WorkerDefaults[pspimport.JobArgs]
	Importer func() *pspimport.Importer
}

func (PSPImportWorker) Kind() string { return KindImport }

// NextRetry waits pspimport.RetryDelay after a failed attempt.
func (PSPImportWorker) NextRetry(job *river.Job[pspimport.JobArgs]) time.Time {
	return time.Now().Add(pspimport.RetryDelay(job.Attempt)) //openrails:clock River schedules on its own wall clock
}

func (w *PSPImportWorker) Work(ctx context.Context, job *river.Job[pspimport.JobArgs]) error {
	if w.Importer == nil {
		return river.JobCancel(errors.New("psp import: importer not wired"))
	}
	im := w.Importer()
	if im == nil {
		return river.JobCancel(errors.New("psp import: importer not wired"))
	}
	mid, id := billing.MerchantID(job.Args.MerchantID), billing.PSPImportID(job.Args.ImportID)
	err := im.Run(ctx, mid, id, job.Args.Step)
	if wait, paced := pspimport.Paced(err); paced {
		return river.JobSnooze(wait)
	}
	var permanent pspimport.PermanentError
	if err == nil || !errors.As(err, &permanent) && job.Attempt < job.MaxAttempts && (pspimport.Transient(err) || job.Attempt < pspimport.RetryBudget) {
		return err
	}
	if ferr := im.DB.RunInMerchantScope(ctx, mid, "psp import failure", func(ctx context.Context) error { return im.Fail(ctx, id, job.Args.Step, err) }); ferr != nil {
		return errors.Join(err, ferr)
	}
	return river.JobCancel(err)
}
