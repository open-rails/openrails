package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/erasure"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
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

// CustomerErasureCleanupWorker runs the retryable consequences of a committed
// erasure outside the core transaction.
type CustomerErasureCleanupWorker struct {
	WorkerDefaults[erasure.CleanupArgs]
	DB               *db.DB
	OnCustomerErased func(context.Context, billing.MerchantID, billing.CustomerID) error
}

const cleanupAlertAttempt = 3

func (w *CustomerErasureCleanupWorker) Work(ctx context.Context, job *river.Job[erasure.CleanupArgs]) error {
	args := job.Args
	mid, customer := billing.MerchantID(args.MerchantID), billing.CustomerID(args.CustomerID)
	ctx = merchant.WithID(ctx, mid)
	key := args.ErasureID.String()
	if err := w.OnCustomerErased(ctx, mid, customer); err != nil {
		if job.Attempt < cleanupAlertAttempt {
			return err
		}
		body, _ := json.Marshal(map[string]string{"erasure_id": key, "customer_id": customer.String()})
		if err := incidents.RaiseOn(ctx, w.DB, incidents.Incident{Type: incidents.ErasuresCleanup}, incidents.Item{Key: key, Body: body}); err != nil {
			return err
		}
		return river.JobSnooze(erasureRecheck)
	}
	return incidents.ClearOn(ctx, w.DB, incidents.ErasuresCleanup, "", key)
}
