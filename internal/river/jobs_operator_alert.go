package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/alerting"
	"github.com/riverqueue/river"
)

// OperatorAlertWorker fans an operator alert out to one job per configured
// channel, each delivered and retried on its own.
type OperatorAlertWorker struct {
	WorkerDefaults[alerting.DeliveryArgs]
	DB     *db.DB
	Alerts *alerting.Service
}

// channelWait is how often a delivery waiting for its channel is tried.
const channelWait = time.Hour

// NextRetry waits attempt⁴ seconds, capped at channelWait.
func (OperatorAlertWorker) NextRetry(job *river.Job[alerting.DeliveryArgs]) time.Time {
	attempt := min(job.Attempt, 8)
	delay := min(time.Duration(attempt*attempt*attempt*attempt)*time.Second, channelWait)
	return time.Now().Add(delay)
}

func (w *OperatorAlertWorker) Work(ctx context.Context, job *river.Job[alerting.DeliveryArgs]) error {
	if w.DB == nil || w.Alerts == nil {
		return fmt.Errorf("operator alert worker is not wired")
	}
	a := job.Args
	if !a.Valid() {
		return river.JobCancel(fmt.Errorf("operator alert names no merchant and source"))
	}
	mid := billing.MerchantID(a.MerchantID)
	ctx = merchant.WithID(ctx, mid)
	if a.Channel != nil {
		err := w.Alerts.Deliver(ctx, a)
		if errors.Is(err, destructive.ErrHeld) {
			return river.JobSnooze(destructive.HeldRetryAfter)
		}
		if err == nil || !errors.Is(err, alerting.ErrUndeliverable) && job.Attempt < job.MaxAttempts {
			return err
		}
		// The channel cannot deliver, or its retries ran out: it is a finding,
		// and the delivery waits for it (a snooze spends no attempt), so an
		// alert claimed while it was down is sent once it is wired or fixed.
		if err := w.Alerts.Undeliverable(ctx, *a.Channel, err); err != nil {
			w.DB.Log.ErrorContext(ctx, "operator alert: could not record the undeliverable channel", logx.Err(err), "channel", a.Channel.Type)
		}
		return river.JobSnooze(channelWait)
	}
	channels, err := w.Alerts.Channels(ctx, a)
	if err != nil || len(channels) == 0 {
		return err
	}
	return w.DB.DataPool().CommittedMerchantTx(ctx, mid, func(ctx context.Context, tx pgx.Tx) error {
		for _, channel := range channels {
			next := a
			next.Channel = &channel
			if _, err := w.DB.InsertRiverJobTx(ctx, tx, next, nil); err != nil {
				return err
			}
		}
		return nil
	})
}
