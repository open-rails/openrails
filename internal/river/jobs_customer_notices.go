package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
)

// CustomerNoticeWorker delivers one fact's change to its account-inbox notice,
// queued with its fact (billingfact.Record) and retried with River's backoff.
// While the merchant's writes are readonly it waits, snoozed: a minute, then
// twice as long each time up to an hour, and at once when writes come back
// (blocks.Release).
type CustomerNoticeWorker struct {
	WorkerDefaults[notice.Args]
	DB       *db.DB
	Channels *notificationinbox.Channels
}

// noticeHoldCap bounds a held notice's wait between checks.
const noticeHoldCap = time.Hour

func (w *CustomerNoticeWorker) Work(ctx context.Context, job *river.Job[notice.Args]) error {
	if w.DB == nil || w.Channels == nil {
		return fmt.Errorf("customer notice worker is not wired")
	}
	err := notificationinbox.Deliver(ctx, w.DB, w.Channels, job.Args)
	if errors.Is(err, notificationinbox.ErrReadOnly) {
		var held struct {
			Snoozes int `json:"snoozes"`
		}
		_ = json.Unmarshal(job.Metadata, &held)
		return river.JobSnooze(min(time.Minute<<min(held.Snoozes, 6), noticeHoldCap))
	}
	return err
}
