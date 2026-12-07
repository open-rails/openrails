package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/modules/messages"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/shared/transient"
)

// CustomerNoticeWorker tells one fact through its merchant's notice
// publisher (messages.Service.Deliver), queued with the fact
// (billingfact.Record). A direct send that fails is retried with River's
// backoff, notice.Attempts in all. A notice waiting for a failing endpoint's
// next call (messages.Waiting) sleeps until it, at most noticeHoldCap, so
// one that decided to wait as the endpoint recovered is late by an hour at
// most; the endpoint's recovery, a change to its configuration or the close
// of its notices.endpoint incident wakes it sooner. Explicit holds and
// transient dependencies (readonly writes, missing contact, unavailable
// directory/config/database) snooze with exponential backoff up to
// noticeHoldCap; unclassified permanent errors return to River so bounded
// retries apply instead of snoozing forever.
type CustomerNoticeWorker struct {
	WorkerDefaults[notice.Args]
	Messages *messages.Service
	Log      *slog.Logger
}

const (
	// noticeHoldCap bounds a waiting or held notice's sleep.
	noticeHoldCap = time.Hour
	// noticeWaitFloor is a waiting notice's shortest sleep.
	noticeWaitFloor = 5 * time.Second
)

func (w *CustomerNoticeWorker) Work(ctx context.Context, job *river.Job[notice.Args]) error {
	if w.Messages == nil {
		return river.JobCancel(errors.New("customer notice worker is not wired"))
	}
	if job == nil || job.Args.MerchantID == uuid.Nil || strings.TrimSpace(job.Args.EventID) == "" {
		return river.JobCancel(errors.New("customer notice: merchant_id and event_id are required"))
	}
	err := w.Messages.Deliver(ctx, job.Args)
	return customerNoticeOutcome(ctx, w.Log, job, err)
}

func customerNoticeOutcome(ctx context.Context, log *slog.Logger, job *river.Job[notice.Args], err error) error {
	var snooze *rivertype.JobSnoozeError
	var cancel *rivertype.JobCancelError
	var waiting *messages.Waiting
	switch {
	case err == nil, errors.As(err, &cancel), errors.Is(err, messages.ErrSendFailed):
		return err
	case errors.As(err, &snooze):
		_ = river.RecordOutput(ctx, notificationinbox.WaitState{})
		return err
	case errors.As(err, &waiting):
		_ = river.RecordOutput(ctx, notificationinbox.WaitState{Endpoint: waiting.Endpoint})
		return river.JobSnooze(min(max(waiting.For, noticeWaitFloor), noticeHoldCap))
	case isCustomerNoticeHeldOrTransient(err):
		if !errors.Is(err, messages.ErrHeld) && log != nil {
			var mid uuid.UUID
			var eventID string
			if job != nil {
				mid, eventID = job.Args.MerchantID, job.Args.EventID
			}
			log.WarnContext(ctx, "customer notices: held; tried again", "merchant_id", mid, "event_id", eventID, "error", err)
		}
		_ = river.RecordOutput(ctx, notificationinbox.WaitState{})
		var held struct {
			Snoozes int `json:"snoozes"`
		}
		if job != nil && job.JobRow != nil {
			_ = json.Unmarshal(job.Metadata, &held)
		}
		return river.JobSnooze(min(time.Minute<<min(held.Snoozes, 6), noticeHoldCap))
	default:
		// Unclassified error: do not silently snooze forever; let River's
		// bounded retry budget handle it.
		_ = river.RecordOutput(ctx, notificationinbox.WaitState{})
		if log != nil {
			var mid uuid.UUID
			var eventID string
			if job != nil {
				mid, eventID = job.Args.MerchantID, job.Args.EventID
			}
			log.WarnContext(ctx, "customer notices: delivery failed; returning for bounded retry", "merchant_id", mid, "event_id", eventID, "error", err)
		}
		return err
	}
}

func isCustomerNoticeHeldOrTransient(err error) bool {
	return errors.Is(err, messages.ErrHeld) ||
		errors.Is(err, messages.ErrDirectory) ||
		errors.Is(err, messages.ErrNoContact) ||
		errors.Is(err, merchantdocs.ErrUnavailable) ||
		transient.Is(err)
}
