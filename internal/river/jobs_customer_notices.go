package riverjobs

import (
	"context"
	"fmt"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
)

// CustomerNoticeWorker delivers one fact's change to its account-inbox notice,
// queued with its fact (billingfact.Record) and retried with River's backoff.
type CustomerNoticeWorker struct {
	WorkerDefaults[notice.Args]
	DB       *db.DB
	Channels *notificationinbox.Channels
}

func (w *CustomerNoticeWorker) Work(ctx context.Context, job *river.Job[notice.Args]) error {
	if w.DB == nil || w.Channels == nil {
		return fmt.Errorf("customer notice worker is not wired")
	}
	return notificationinbox.Deliver(ctx, w.DB, w.Channels, job.Args)
}
