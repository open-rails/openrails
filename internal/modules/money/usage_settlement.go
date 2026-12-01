package money

import (
	"context"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db/gen"

	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/usagedelivery"
)

// UsageSettlement collects accepted events and changed balances while the
// lease settles. Its delivery commits with that settlement.
type UsageSettlement struct {
	store   *eventstore.Store
	events  []eventstore.UsageEvent
	changed []UsageAccount
}

// NewUsageSettlement starts a transaction's usage intake into store.
func NewUsageSettlement(store *eventstore.Store) *UsageSettlement {
	return &UsageSettlement{store: store}
}

// Changed are the balances the settled usage took from, for the caller to
// watch once committed (WatchUsage): one that crosses a line of its balance
// watch queues a look, and one that takes arrears to the threshold asks for a
// usage invoice.
func (u *UsageSettlement) Changed() []UsageAccount { return u.changed }

// Ping preserves the settlement's refusal when ClickHouse is unreachable.
func (u *UsageSettlement) Ping(ctx context.Context) error {
	if len(u.events) == 0 {
		return nil
	}
	return u.store.Ping(ctx)
}

// Enqueue commits the prepared events with the lease and its receipts.
func (u *UsageSettlement) Enqueue(ctx context.Context, q *gen.Queries, merchantID, leaseID uuid.UUID) error {
	return usagedelivery.Enqueue(ctx, q, merchantID, leaseID, u.events)
}
