package jobargs

import (
	"context"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

const KindProviderOperation = "openrails.provider_operation"

// ProviderOperationArgs carries identities only. The ledger decides what is
// authorized. Released marks the wake a cause's release queued
// (blocks.Release): it runs a request-only operation the cause held, as the
// request it was.
type ProviderOperationArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	IntentID   uuid.UUID `json:"intent_id" river:"unique"`
	Released   bool      `json:"released,omitempty"`
}

func (ProviderOperationArgs) Kind() string { return KindProviderOperation }

// ProviderOperationOpts schedules a wake at at.
func ProviderOperationOpts(at time.Time) *river.InsertOpts {
	return &river.InsertOpts{
		Queue:       Queue,
		ScheduledAt: at.UTC(),
		// Business/infra waiting uses Snooze (which does not consume attempts).
		// Leave maximal room for River's crash rescue; never use its usual finite
		// provider-error retry budget to abandon an accepted financial operation.
		MaxAttempts: math.MaxInt16,
	}
}

// ProviderOperationAt is when a live operation is next due: its next attempt,
// or a producer's hold on a pending one when later.
func ProviderOperationAt(row gen.BillingProviderIntent) time.Time {
	at := row.NextAttemptAt
	if row.Status == "pending" && row.LeaseExpiresAt != nil && row.LeaseExpiresAt.After(at) {
		at = *row.LeaseExpiresAt
	}
	return at
}

// QueueProviderOperation inserts row's wake at ProviderOperationAt in tx, the
// transaction that wrote row.
func QueueProviderOperation(ctx context.Context, d *db.DB, tx pgx.Tx, row gen.BillingProviderIntent) error {
	_, err := d.InsertRiverJobTx(ctx, tx, ProviderOperationArgs{MerchantID: row.MerchantID, IntentID: row.ID}, ProviderOperationOpts(ProviderOperationAt(row)))
	return err
}

// RequeueProviderOperation inserts an overdue operation's wake to run now, in
// tx, unless one RequeueProviderOperation inserted is still waiting: an
// operation held past due gains one extra wake, not one per call. It reports
// whether it inserted one.
func RequeueProviderOperation(ctx context.Context, d *db.DB, tx pgx.Tx, merchantID, id uuid.UUID) (bool, error) {
	opts := ProviderOperationOpts(time.Time{})
	opts.UniqueOpts = river.UniqueOpts{ByArgs: true, ByState: UniqueStates}
	result, err := d.InsertRiverJobTx(ctx, tx, ProviderOperationArgs{MerchantID: merchantID, IntentID: id}, opts)
	if err != nil {
		return false, err
	}
	return !result.UniqueSkippedAsDuplicate, nil
}
