// Package wake is a provider operation's River job: the wake that runs it,
// committed in the transaction that leaves the operation live. It sits below
// intents so a producer intents depends on can schedule an operation too.
package wake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

const Kind = "openrails.provider_operation"

// Args carries identities only. The ledger decides what is authorized.
type Args struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	IntentID   uuid.UUID `json:"intent_id" river:"unique"`
}

func (Args) Kind() string { return Kind }

// Opts schedules a wake at at.
func Opts(at time.Time) *river.InsertOpts {
	return &river.InsertOpts{Queue: "billing", ScheduledAt: at.UTC(),
		// Business/infra waiting uses Snooze (which does not consume attempts).
		// Leave maximal room for River's crash rescue; never use its usual finite
		// provider-error retry budget to abandon an accepted financial operation.
		MaxAttempts: math.MaxInt16,
	}
}

// At is when a live operation is next due: its next attempt, or a producer's
// hold on a pending one when later.
func At(row gen.BillingProviderIntent) time.Time {
	at := row.NextAttemptAt
	if row.Status == "pending" && row.LeaseExpiresAt != nil && row.LeaseExpiresAt.After(at) {
		at = *row.LeaseExpiresAt
	}
	return at
}

// Queue inserts row's wake at At in tx, the transaction that wrote row.
func Queue(ctx context.Context, d *db.DB, tx pgx.Tx, row gen.BillingProviderIntent) error {
	_, err := d.InsertRiverJobTx(ctx, tx, Args{MerchantID: row.MerchantID, IntentID: row.ID}, Opts(At(row)))
	return err
}

// waiting are a wake's states before it finishes.
var waiting = []rivertype.JobState{
	rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
	rivertype.JobStateRetryable, rivertype.JobStateScheduled,
}

// Requeue inserts an overdue operation's wake to run now, in tx, unless one
// Requeue inserted is still waiting: an operation held past due gains one
// extra wake, not one per call. It reports whether it inserted one.
func Requeue(ctx context.Context, d *db.DB, tx pgx.Tx, merchantID, id uuid.UUID) (bool, error) {
	opts := Opts(time.Time{})
	opts.UniqueOpts = river.UniqueOpts{ByArgs: true, ByState: waiting}
	result, err := d.InsertRiverJobTx(ctx, tx, Args{MerchantID: merchantID, IntentID: id}, opts)
	if err != nil {
		return false, err
	}
	return !result.UniqueSkippedAsDuplicate, nil
}

// Merchant wakes merchantID's operations now, in the transaction q runs in, so
// they commit with what changed (a change of its writes): a sleeping wake is
// made available, and one running is queued again beside it, as it may have
// read the merchant's writes before the change.
func Merchant(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) error {
	return wakeWhere(ctx, q, river.NewJobListParams().Where("args->>'merchant_id' = @merchant_id", river.NamedArgs{"merchant_id": merchantID.String()}))
}

// All is Merchant for every merchant's operations (the book armed).
func All(ctx context.Context, q *gen.Queries) error {
	return wakeWhere(ctx, q, river.NewJobListParams())
}

const wakePage = 500

func wakeWhere(ctx context.Context, q *gen.Queries, params *river.JobListParams) error {
	// An available job is retried too: the retry holds it until q commits, so
	// it cannot start against the writes before the change.
	params = params.Kinds(Kind).First(wakePage).States(rivertype.JobStateAvailable, rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled)
	for {
		page, err := db.ListRiverJobsWith(ctx, q, params)
		if err != nil {
			return err
		}
		for _, job := range page.Jobs {
			if job.State != rivertype.JobStateRunning {
				retried, err := db.RetryRiverJobWith(ctx, q, job.ID)
				if errors.Is(err, rivertype.ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				// One a producer took since the listing is running now.
				if retried.State != rivertype.JobStateRunning {
					continue
				}
			}
			var args Args
			if err := json.Unmarshal(job.EncodedArgs, &args); err != nil {
				return fmt.Errorf("wake %d: %w", job.ID, err)
			}
			if _, err := db.InsertRiverJobWith(ctx, q, args, Opts(time.Time{})); err != nil {
				return err
			}
		}
		if len(page.Jobs) < wakePage {
			return nil
		}
		params = params.After(page.LastCursor)
	}
}
