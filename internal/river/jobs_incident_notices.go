package riverjobs

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/notificationinbox"
)

// IncidentNoticeWorker tells an incident's audience of one transition (a
// merchant's operators, or the deployment's), queued with the transition and
// retried with River's backoff. ConsoleURL prefixes its link; empty links a
// path the console resolves.
type IncidentNoticeWorker struct {
	WorkerDefaults[incidents.NoticeArgs]
	DB         *db.DB
	Channels   *notificationinbox.Channels
	ConsoleURL func() string
}

func (w *IncidentNoticeWorker) Work(ctx context.Context, job *river.Job[incidents.NoticeArgs]) error {
	if w.DB == nil || w.Channels == nil {
		return river.JobCancel(errors.New("incident notice worker is not wired"))
	}
	if job == nil || job.Args.IncidentID == uuid.Nil {
		return river.JobCancel(errors.New("incident notice: incident_id is required"))
	}
	console := ""
	if w.ConsoleURL != nil {
		console = w.ConsoleURL()
	}
	return incidents.Deliver(ctx, w.DB, w.Channels, console, job.Args)
}
