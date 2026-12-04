package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/modules/messages"
	"github.com/open-rails/openrails/internal/notice"
)

// CustomerNoticeWorker tells one fact through its merchant's notice
// publisher (messages.Service.Deliver), queued with the fact
// (billingfact.Record). A notice held while the merchant's writes are
// readonly, or one its destination did not take, waits, snoozed: a minute,
// then twice as long each time up to an hour, never given up; raising the
// writes wakes it at once (blocks.Release). One whose destination is broken
// waits noticeParked, woken when the destination's configuration changes or
// its notices.endpoint incident closes. A direct send that fails is retried
// with River's backoff, notice.Attempts in all.
type CustomerNoticeWorker struct {
	WorkerDefaults[notice.Args]
	Messages *messages.Service
}

const (
	// noticeHoldCap bounds a held notice's wait between checks.
	noticeHoldCap = time.Hour
	// noticeParked is a waiting notice's longest sleep, should no wake reach it.
	noticeParked = 7 * 24 * time.Hour
)

func (w *CustomerNoticeWorker) Work(ctx context.Context, job *river.Job[notice.Args]) error {
	if w.Messages == nil {
		return fmt.Errorf("customer notice worker is not wired")
	}
	err := w.Messages.Deliver(ctx, job.Args, job.CreatedAt)
	switch {
	case errors.Is(err, messages.ErrWaits):
		return river.JobSnooze(noticeParked)
	case errors.Is(err, messages.ErrHeld):
		var held struct {
			Snoozes int `json:"snoozes"`
		}
		_ = json.Unmarshal(job.Metadata, &held)
		return river.JobSnooze(min(time.Minute<<min(held.Snoozes, 6), noticeHoldCap))
	}
	return err
}
