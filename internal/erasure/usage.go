package erasure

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

const UsageKind = "openrails.usage_erasure"

// UsageArgs names the customer whose usage is erased.
type UsageArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	CustomerID uuid.UUID `json:"customer_id" river:"unique"`
}

func (UsageArgs) Kind() string { return UsageKind }

// InsertOpts: one erasure per customer while one is outstanding; River
// retries it until the store answers.
func (UsageArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 25, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled,
	}}}
}

// EraseUsage erases the customer's usage from store under its spend lock in q's
// transaction: no intake adds to its events while they are cleared. A
// customer with no row has no usage to wait for.
func EraseUsage(ctx context.Context, q *gen.Queries, store *eventstore.Store, merchantID, customer uuid.UUID) error {
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: customer}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err := usagedelivery.Erase(ctx, q, merchantID, customer); err != nil {
		return err
	}
	return store.EraseCustomer(ctx, billing.CustomerID(customer))
}
