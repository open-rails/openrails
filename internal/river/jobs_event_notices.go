package riverjobs

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventnotice"
)

// EventNoticeWorker tells a merchant's host that its event log moved
// (eventnotice.Deliver), queued under the stream's lock by the transaction
// that numbered the facts. While the merchant's writes are readonly it waits,
// snoozed eventnotice.Hold at a time, and at once when writes come back
// (blocks.Release).
type EventNoticeWorker struct {
	WorkerDefaults[eventnotice.Args]
	DB     *db.DB
	Client *http.Client
	Log    *slog.Logger
}

// NextRetry backs off for about a day of attempts before River gives up.
func (EventNoticeWorker) NextRetry(job *river.Job[eventnotice.Args]) time.Time {
	return time.Now().Add(eventnotice.RetryDelay(job.Attempt)) //openrails:clock River schedules on its own wall clock
}

func (w *EventNoticeWorker) Work(ctx context.Context, job *river.Job[eventnotice.Args]) error {
	if w.DB == nil || w.Client == nil {
		return river.JobCancel(errors.New("event notice worker is not wired"))
	}
	if job == nil || job.Args.MerchantID == uuid.Nil {
		return river.JobCancel(errors.New("event notice: merchant_id is required"))
	}
	err := eventnotice.Deliver(ctx, w.DB, w.Client, readOnlyWrites, job)
	if errors.Is(err, eventnotice.ErrReadOnly) {
		return river.JobSnooze(eventnotice.Hold)
	}
	switch {
	case errors.Is(err, eventnotice.ErrInvalidConfig):
		w.logTerminalFailure(ctx, job, "invalid_destination")
		return river.JobCancel(err)
	case err != nil && job.Attempt >= job.MaxAttempts:
		w.logTerminalFailure(ctx, job, "retry_exhausted")
	}
	return err
}

func (w *EventNoticeWorker) logTerminalFailure(ctx context.Context, job *river.Job[eventnotice.Args], cause string) {
	w.Log.WarnContext(ctx, "event notice delivery failed", "job_kind", job.Kind, "job_id", job.ID,
		"merchant_id", billing.MerchantID(job.Args.MerchantID).String(), "cause", cause)
}

func readOnlyWrites(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) (bool, error) {
	c, err := controls.Load(ctx, q, merchantID)
	return c.Posture().ReadOnly(), err
}
