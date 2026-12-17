package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/notificationinbox"
)

const incidentRouteRetryWindow = 24 * time.Hour

// IncidentNoticeWorker tells an incident's audience of one transition (a
// merchant's operators, or the deployment's), queued with the transition and
// retried with River's backoff. A critical notice with no route waits up to
// an hour between checks. ConsoleURL prefixes its link; empty links a path
// the console resolves.
type IncidentNoticeWorker struct {
	WorkerDefaults[incidents.NoticeArgs]
	DB               *db.DB
	Channels         *notificationinbox.Channels
	ConsoleURL       func() string
	Log              *slog.Logger
	DeliveryFailures metric.Int64Counter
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
	err := incidents.Deliver(ctx, w.DB, w.Channels, console, job.Args)
	var failure *incidents.CriticalDeliveryError
	if !errors.As(err, &failure) {
		if errors.Is(err, incidents.ErrRefused) {
			return river.JobCancel(err)
		}
		return err
	}

	outcome, result := "exhausted", err
	switch {
	case errors.Is(err, incidents.ErrNoNoticeRoute):
		remaining := job.CreatedAt.Add(incidentRouteRetryWindow).Sub(failure.ReadAt)
		if remaining > 0 {
			outcome, result = "missing", river.JobSnooze(min(time.Hour, remaining))
		} else {
			result = river.JobCancel(fmt.Errorf("incident notice routing retry window exhausted: %w", err))
		}
	case errors.Is(err, incidents.ErrRefused):
		outcome, result = "refused", river.JobCancel(err)
	case job.Attempt < job.MaxAttempts:
		return err
	}

	w.Log.WarnContext(ctx, "critical incident notice delivery failed", "job_id", job.ID, "incident_id", billing.IncidentID(job.Args.IncidentID).String(),
		"type", failure.Type, "audience", failure.Audience, "outcome", outcome, logx.Err(err))
	if w.DeliveryFailures != nil {
		w.DeliveryFailures.Add(ctx, 1, metric.WithAttributes(attribute.String("type", failure.Type),
			attribute.String("audience", failure.Audience), attribute.String("outcome", outcome)))
	}
	return result
}
