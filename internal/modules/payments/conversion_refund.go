package payments

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// DuplicateResolutionRefundMetadata links a conversion reservation to the credit it withdrew.
const DuplicateResolutionRefundMetadata = "duplicate_resolution_id"

// ReturnConversionCredit restores a released conversion slice under the credit owner's lock.
func ReturnConversionCredit(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, now time.Time, reservation gen.BillingPayment, lockedCustomers []uuid.UUID) error {
	raw, ok := MetadataOf(&reservation)[DuplicateResolutionRefundMetadata].(string)
	if !ok {
		return nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return fmt.Errorf("parse duplicate resolution ID: %w", err)
	}
	res, err := q.GetDuplicateResolution(ctx, gen.GetDuplicateResolutionParams{MerchantID: merchantID, ID: id})
	if err != nil {
		return fmt.Errorf("load duplicate resolution: %w", err)
	}
	// A conversion can commit while chargeback booking waits for the payment
	// owner's lock. Retry the booking with the newly visible owner in lock order.
	if !slices.Contains(lockedCustomers, res.CustomerID) {
		return ErrRefundReservationPending
	}
	book := ledger.NewBook(q, merchantID, func() time.Time { return now })
	original, err := book.Grant(ctx, res.CreditGrantID)
	if err != nil {
		return fmt.Errorf("load duplicate resolution grant: %w", err)
	}
	amount := -reservation.Amount
	key := ledger.DuplicateRefundReturnKeyPrefix + res.ID.String() + ":" + reservation.ID.String()
	if err := book.RestoreDuplicateRefund(ctx, original, amount, key); err != nil {
		return fmt.Errorf("return duplicate refund credit: %w", err)
	}
	status, refundedAt := billing.DuplicateResolutionPartiallyRefunded, res.RefundedAt
	if res.RefundedAmount == amount {
		status, refundedAt = billing.DuplicateResolutionCredited, nil
	}
	if _, err := q.ReturnDuplicateResolutionRefund(ctx, gen.ReturnDuplicateResolutionRefundParams{
		MerchantID: merchantID, ID: res.ID, Delta: amount,
		Status: string(status), RefundedAt: refundedAt, Now: now,
	}); err != nil {
		return fmt.Errorf("update duplicate resolution refund: %w", err)
	}
	return nil
}
