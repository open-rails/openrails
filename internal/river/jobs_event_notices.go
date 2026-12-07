package riverjobs

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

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
}

// eventNoticeWait caps the wait between a failing destination's attempts.
const eventNoticeWait = time.Hour

// NextRetry waits attempt⁴ seconds, capped at eventNoticeWait: about a day of
// attempts before River gives up; the next fact queues a new notice.
func (EventNoticeWorker) NextRetry(job *river.Job[eventnotice.Args]) time.Time {
	attempt := min(job.Attempt, 8)
	delay := min(time.Duration(attempt*attempt*attempt*attempt)*time.Second, eventNoticeWait)
	return time.Now().Add(delay) //openrails:clock River schedules on its own wall clock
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
	if errors.Is(err, eventnotice.ErrInvalidConfig) {
		return river.JobCancel(err)
	}
	return err
}

func readOnlyWrites(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) (bool, error) {
	c, err := controls.Load(ctx, q, merchantID)
	return c.Posture().ReadOnly(), err
}
