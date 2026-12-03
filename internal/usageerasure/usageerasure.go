// Package usageerasure is the erasure of one customer's personal data from
// the usage event store: queued in the transaction that erases the customer,
// it clears its events' invoker and metadata. History names no invoker;
// quantities and what posted stay.
package usageerasure

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/usagedelivery"
)

const Kind = "openrails.usage_erasure"

// Args names the customer whose usage is erased.
type Args struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	CustomerID uuid.UUID `json:"customer_id" river:"unique"`
}

func (Args) Kind() string { return Kind }

// InsertOpts: one erasure per customer while one is outstanding; River
// retries it until the store answers.
func (Args) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 25, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled,
	}}}
}

// ErasePending redacts the customer's pending usage deliveries under its spend
// lock in q's transaction so no intake adds to its unredacted events before
// commit. Callers then erase the event store outside the Postgres transaction.
func ErasePending(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID) error {
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: customer}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return usagedelivery.Erase(ctx, q, merchantID, customer)
}

// Erase redacts pending deliveries in q's transaction and erases the customer
// from store. Prefer ErasePending followed by store.EraseCustomer after commit
// so ClickHouse mutations never run inside a PostgreSQL transaction.
func Erase(ctx context.Context, q *gen.Queries, store *eventstore.Store, merchantID, customer uuid.UUID) error {
	if err := ErasePending(ctx, q, merchantID, customer); err != nil {
		return err
	}
	return store.EraseCustomer(ctx, billing.CustomerID(customer))
}
