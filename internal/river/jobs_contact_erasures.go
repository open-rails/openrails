package riverjobs

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/erasure"
)

// erasureRecheck is how soon a drain whose erasures still wait, on the
// budget or a hold, looks again; clearing the hold brings it forward.
const erasureRecheck = 10 * time.Minute

// ContactErasureWorker drains a merchant's waiting contact erasures within
// its erasure budget, and comes back while any wait or the customer
// directory did not answer one (erasure.Eraser.Drain).
type ContactErasureWorker struct {
	WorkerDefaults[destructive.DrainErasuresArgs]
	Eraser erasure.Eraser
}

func (w *ContactErasureWorker) Work(ctx context.Context, job *river.Job[destructive.DrainErasuresArgs]) error {
	if w.Eraser.DB == nil || w.Eraser.Admissions == nil {
		return river.JobCancel(errors.New("contact erasure worker is not wired"))
	}
	if job == nil || job.Args.MerchantID == uuid.Nil {
		return river.JobCancel(errors.New("contact erasure: merchant_id is required"))
	}
	waiting, held, err := w.Eraser.Drain(ctx, billing.MerchantID(job.Args.MerchantID))
	if err != nil {
		return err
	}
	// An erasure the directory did not answer is tried again, spending no
	// attempt; a recovery drain leaves the waiting erasures to the drain
	// queued when they began to wait.
	if held || waiting && job.Args.Recovers == "" {
		return river.JobSnooze(erasureRecheck)
	}
	return nil
}
