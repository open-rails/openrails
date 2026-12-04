package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/modules/messages"
	"github.com/open-rails/openrails/internal/notice"
)

// CustomerNoticeWorker tells one fact through its merchant's notice
// publisher (messages.Service.Deliver), queued with the fact
// (billingfact.Record). A direct send that fails is retried with River's
// backoff, notice.Attempts in all. Anything else that keeps a notice from
// its destination holds it, snoozed a minute, then twice as long each time
// up to an hour, never given up: the merchant's readonly writes (raising
// them wakes it, blocks.Release), its configuration or the database, the
// directory, or the failing endpoint it probes. One waiting for its
// endpoint's probe sleeps noticeParked, woken when the probe succeeds or
// frees the probe, the endpoint's configuration changes, or its
// notices.endpoint incident closes.
type CustomerNoticeWorker struct {
	WorkerDefaults[notice.Args]
	Messages *messages.Service
	Log      *slog.Logger
}

const (
	// noticeHoldCap bounds a held notice's wait between tries.
	noticeHoldCap = time.Hour
	// noticeParked is a waiting notice's longest sleep, should no wake reach
	// it: it then rereads its endpoint's circuit, and takes a probe whose
	// holder stopped.
	noticeParked = 24 * time.Hour
)

func (w *CustomerNoticeWorker) Work(ctx context.Context, job *river.Job[notice.Args]) error {
	if w.Messages == nil {
		return fmt.Errorf("customer notice worker is not wired")
	}
	err := w.Messages.Deliver(ctx, job.Args)
	var snooze *rivertype.JobSnoozeError
	var cancel *rivertype.JobCancelError
	switch {
	case err == nil, errors.As(err, &snooze), errors.As(err, &cancel), errors.Is(err, messages.ErrSendFailed):
		return err
	case errors.Is(err, messages.ErrWaits):
		return river.JobSnooze(noticeParked)
	case !errors.Is(err, messages.ErrHeld) && w.Log != nil:
		w.Log.WarnContext(ctx, "customer notices: held; tried again", "merchant_id", job.Args.MerchantID, "event_id", job.Args.EventID, "error", err)
	}
	var held struct {
		Snoozes int `json:"snoozes"`
	}
	_ = json.Unmarshal(job.Metadata, &held)
	return river.JobSnooze(min(time.Minute<<min(held.Snoozes, 6), noticeHoldCap))
}
