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
	"github.com/open-rails/openrails/internal/notificationinbox"
)

// CustomerNoticeWorker tells one fact through its merchant's notice
// publisher (messages.Service.Deliver), queued with the fact
// (billingfact.Record). A direct send that fails is retried with River's
// backoff, notice.Attempts in all. A notice waiting for a failing endpoint's
// next call (messages.Waiting) sleeps until it, at most noticeHoldCap, so
// one that decided to wait as the endpoint recovered is late by an hour at
// most; the endpoint's recovery, a change to its configuration or the close
// of its notices.endpoint incident wakes it sooner. Anything else that keeps
// a notice from its destination holds it, snoozed a minute, then twice as
// long each time up to noticeHoldCap, never given up: the merchant's readonly
// writes (raising them wakes it, blocks.Release), its configuration, the
// database or the directory.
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
		return fmt.Errorf("customer notice worker is not wired")
	}
	err := w.Messages.Deliver(ctx, job.Args)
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
	case !errors.Is(err, messages.ErrHeld) && w.Log != nil:
		w.Log.WarnContext(ctx, "customer notices: held; tried again", "merchant_id", job.Args.MerchantID, "event_id", job.Args.EventID, "error", err)
	}
	_ = river.RecordOutput(ctx, notificationinbox.WaitState{})
	var held struct {
		Snoozes int `json:"snoozes"`
	}
	_ = json.Unmarshal(job.Metadata, &held)
	return river.JobSnooze(min(time.Minute<<min(held.Snoozes, 6), noticeHoldCap))
}
