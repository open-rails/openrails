package erasure

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/eventstore"
)

// KindUsage is the River job kind that erases one customer's personal data from
// the usage event store: queued in the transaction that erases the customer,
// it clears its events' invoker and metadata once that committed, outside any
// PostgreSQL transaction. History names no invoker; quantities and what
// posted stay.
const KindUsage = "openrails.usage_erasure"

// UsageArgs names the customer whose usage is erased. CustomerKey, when non-empty,
// also matches key-only raw events ingested before the erasure, so a reused key is never redacted.
type UsageArgs struct {
	MerchantID  uuid.UUID `json:"merchant_id" river:"unique"`
	CustomerID  uuid.UUID `json:"customer_id" river:"unique"`
	CustomerKey string    `json:"customer_key,omitempty"`
	Before      time.Time `json:"before" river:"unique"`
}

func (UsageArgs) Kind() string { return KindUsage }

// InsertOpts: one job per customer and boundary; River
// retries it until the store answers.
func (UsageArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 25, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled,
	}}}
}

// EraseUsage erases the customer's usage from store across both usage_events
// and raw_usage_events (matching by customer_id, and by customerKey when set).
// It holds no PostgreSQL connection while ClickHouse rewrites its events.
func EraseUsage(ctx context.Context, store *eventstore.Store, args UsageArgs) error {
	return store.EraseCustomer(ctx, billing.CustomerID(args.CustomerID), args.CustomerKey, args.Before)
}
