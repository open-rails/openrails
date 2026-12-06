package controls

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventnotice"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/notice"
)

// QueueDue runs the merchant's due work now, in the transaction q runs in:
// the hourly pass found it due, or a change of its controls released the
// renewals and endings they held, which do not wait for the hour.
//
// A burst queues one run; a run already going, which may have read before
// this, gets one after it.
func QueueDue(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) error {
	args := DueArgs{MerchantID: merchantID}
	opts := args.InsertOpts()
	for range 4 {
		res, err := db.InsertRiverJobWith(ctx, q, args, &opts)
		if errors.Is(err, db.ErrNoRiverProducer) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("queue the merchant's due work: %w", err)
		}
		if res == nil || !res.UniqueSkippedAsDuplicate || res.Job == nil || res.Job.State != rivertype.JobStateRunning {
			return nil
		}
		args.After = res.Job.ID
	}
	return fmt.Errorf("queue the merchant's due work: runs already going for merchant %s", merchantID)
}

// DueKind runs one merchant's due work: queued by the hourly pass for each
// merchant with due work, and by a change of its controls, so what waited on
// the switch does not wait for the hour.
const DueKind = "openrails.merchant_due"

// DueArgs names the merchant. After is the run already going when it was
// queued: it may have read before the pass or change that queued this one.
type DueArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	After      int64     `json:"after,omitempty" river:"unique"`
}

func (DueArgs) Kind() string { return DueKind }

// InsertOpts keep one run per merchant waiting.
func (DueArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 3, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled}}}
}

// WakeNotices makes the customer and event notices held for the merchant's
// readonly writes (snoozed notice jobs) run now. One running may have read
// the writes before this change; it waits out its snooze, at most notice's
// hold cap or eventnotice.Hold.
func WakeNotices(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) error {
	return wakeNotices(ctx, q, river.NewJobListParams().Kinds(notice.JobKind, eventnotice.Kind, jobargs.KindWebhookDeliver).States(rivertype.JobStateScheduled).
		Where("args->>'merchant_id' = @merchant_id", river.NamedArgs{"merchant_id": merchantID.String()}))
}

// WakeAllNotices is WakeNotices for every merchant: arming the book lifts
// every merchant's readonly writes.
func WakeAllNotices(ctx context.Context, q *gen.Queries) error {
	return wakeNotices(ctx, q, river.NewJobListParams().Kinds(notice.JobKind, eventnotice.Kind, jobargs.KindWebhookDeliver).States(rivertype.JobStateScheduled))
}

func wakeNotices(ctx context.Context, q *gen.Queries, params *river.JobListParams) error {
	err := db.WakeRiverJobsWith(ctx, q, params, func(*rivertype.JobRow) error { return nil })
	if errors.Is(err, db.ErrNoRiverProducer) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("wake held notices: %w", err)
	}
	return nil
}
