package stripe

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/webhooks"
)

// stripeRefundReturned is the ledger.unbooked operation of a refund Stripe
// settled and then failed or canceled: its money went back to the merchant.
const stripeRefundReturned = "stripe_refund_returned"

// refundReturned reports a refund Stripe failed or canceled.
func refundReturned(status string) bool {
	status = strings.ToLower(strings.TrimSpace(status))
	return status == "failed" || status == "canceled"
}

// raiseStripeRefundReturned raises one ledger.unbooked item for a refund
// booked as succeeded that Stripe now reports failed or canceled. It changes
// no payment, wallet or access: a person corrects the book. A refund not
// held, or not yet settled, is left as before. The item is raised once: a
// later notice neither repeats nor reopens it. An error leaves the notice
// unprocessed, so Stripe sends it again.
func (s *StripeWebhookService) raiseStripeRefundReturned(ctx context.Context, refund stripeRefund) error {
	refundID := strings.TrimSpace(refund.ID)
	if refundID == "" {
		return webhooks.MarkWebhookErrorNonRetryable(fmt.Errorf("stripe refund missing id"))
	}
	if s.PaymentService == nil {
		return fmt.Errorf("payment service is required for stripe refund")
	}
	reversal, err := s.PaymentService.GetByPSPTransactionID(ctx, models.RailStripe, refundID)
	if err != nil && !db.IsNotFound(err) {
		return fmt.Errorf("lookup stripe refund payment: %w", err)
	}
	if err != nil || reversal.RefundedPaymentID == nil || reversal.Status != payments.PaymentStatusSucceededValue {
		s.Log.InfoContext(ctx, "Stripe refund is not succeeded; skipping ledger and entitlement changes", "refund_id", refundID, "status", refund.Status)
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	key := stripeRefundReturned + ":" + refundID
	recorded, err := s.DB.Gen(ctx).IncidentItemRecorded(ctx, gen.IncidentItemRecordedParams{MerchantID: mid.UUID(), Type: incidents.LedgerUnbooked, Key: key})
	if err != nil || recorded {
		return err
	}
	if err := s.recordRefundReturned(ctx, key, refundID, strings.ToLower(strings.TrimSpace(refund.Status)), reversal); err != nil {
		return fmt.Errorf("raise the repair of returned stripe refund %s: %w", refundID, err)
	}
	return nil
}

func (s *StripeWebhookService) recordRefundReturned(ctx context.Context, key, refundID, status string, reversal *models.Payment) error {
	original, err := s.PaymentService.GetByID(ctx, *reversal.RefundedPaymentID)
	if err != nil {
		return err
	}
	// Set once the payment's refunds, together, revoked its access: not
	// necessarily by this refund.
	revoked, _ := original.Metadata["refund_access_revoked"].(bool)
	withdrew, err := s.refundWithdrewUnits(ctx, original.ID, reversal.ID)
	if err != nil {
		return err
	}
	return incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{
		Provider: string(models.RailStripe), Operation: stripeRefundReturned, TransactionID: refundID,
		CustomerID: billing.CustomerID(original.CustomerID).String(), IdempotencyKey: key,
		OriginalPaymentID: &original.ID,
		Metadata: map[string]any{
			"refund_id": refundID, "status": status, "payment_id": billing.PaymentID(original.ID).String(), "reversal_id": billing.PaymentID(reversal.ID).String(),
			"amount": strconv.FormatInt(-reversal.Amount, 10), "currency": reversal.Currency, "payment_access_revoked_by_refunds": revoked, "units_withdrawn": withdrew,
		},
		Action: "Stripe reports refund " + refundID + " " + status + " after OpenRails booked it as succeeded: its money went back to the merchant. " +
			"OpenRails changed nothing: the payment still counts as refunded, any access the payment's refunds revoked stays revoked, and any units this refund withdrew stay withdrawn. " +
			"Correct the book by hand (reverse the refund's booking, and restore that access and those units if the customer keeps them), then resolve this item.",
	})
}

// refundWithdrewUnits reports whether the refund took units of the credit
// grant its charge bought (the credit adjustment its settlement made).
func (s *StripeWebhookService) refundWithdrewUnits(ctx context.Context, original, reversal uuid.UUID) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	q := s.DB.Gen(ctx)
	grant, err := q.GetPurchasedWalletGrant(ctx, gen.GetPurchasedWalletGrantParams{MerchantID: mid.UUID(), PaymentID: original})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	rows, err := q.ListWalletTransactionsAtKey(ctx, gen.ListWalletTransactionsAtKeyParams{MerchantID: mid.UUID(), CustomerID: grant.CustomerID, Currency: grant.Currency,
		Type: string(ledger.Refund), Operation: string(ledger.OpCreditAdjustment), Source: "credit", SourceID: reversal.String()})
	return len(rows) > 0, err
}
