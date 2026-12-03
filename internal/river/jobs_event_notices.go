package riverjobs

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/eventnotice"
)

// EventNoticeWorker tells a merchant's host that its event log moved
// (eventnotice.Deliver), queued under the stream's lock by the transaction
// that numbered the facts.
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
	return time.Now().Add(delay)
}

func (w *EventNoticeWorker) Work(ctx context.Context, job *river.Job[eventnotice.Args]) error {
	if w.DB == nil || w.Client == nil {
		return fmt.Errorf("event notice worker is not wired")
	}
	return eventnotice.Deliver(ctx, w.DB, w.Client, job)
}
