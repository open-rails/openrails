// Package renewals voids the renewal invoices a subscription's end leaves
// open. It imports no module, so the subscription writer can call it.
package renewals

import (
	"context"
	"fmt"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
)

// VoidEnded voids a canceled or deleted subscription's open renewal
// invoices the engine collects, each told to the host once (invoice.voided).
// Each write of a subscription's status or deletion calls it in its
// transaction; a live subscription's invoices are left alone.
func VoidEnded(ctx context.Context, q *gen.Queries, s gen.BillingSubscription) error {
	if s.Status != "canceled" && s.DeletedAt == nil {
		return nil
	}
	if _, err := hostevents.With(ctx, q, func(q *gen.Queries) ([]gen.BillingHostOutbox, error) {
		return q.VoidEndedRenewalInvoices(ctx, gen.VoidEndedRenewalInvoicesParams{MerchantID: s.MerchantID, SubscriptionID: s.ID})
	}); err != nil {
		return fmt.Errorf("renewals: void subscription %s's renewals: %w", s.ID, err)
	}
	return nil
}
