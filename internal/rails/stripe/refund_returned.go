package stripe

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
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
// held, or not yet settled, is left as before. It never fails the notice.
func (s *StripeWebhookService) raiseStripeRefundReturned(ctx context.Context, refund stripeRefund) {
	refundID := strings.TrimSpace(refund.ID)
	if refundID == "" || s.PaymentService == nil {
		return
	}
	reversal, err := s.PaymentService.GetByPSPTransactionID(ctx, models.RailStripe, refundID)
	if err != nil || reversal.RefundedPaymentID == nil || reversal.Status != payments.PaymentStatusSucceededValue {
		s.Log.InfoContext(ctx, "Stripe refund is not succeeded; skipping ledger and entitlement changes", "refund_id", refundID, "status", refund.Status)
		return
	}
	if err := s.recordRefundReturned(ctx, refundID, strings.ToLower(strings.TrimSpace(refund.Status)), reversal); err != nil {
		s.Log.ErrorContext(ctx, "Stripe refund returned after it settled; its repair item could not be raised", "refund_id", refundID, "error", err)
	}
}

func (s *StripeWebhookService) recordRefundReturned(ctx context.Context, refundID, status string, reversal *models.Payment) error {
	original, err := s.PaymentService.GetByID(ctx, *reversal.RefundedPaymentID)
	if err != nil {
		return err
	}
	revoked, _ := original.Metadata["refund_access_revoked"].(bool)
	withdrew, err := s.refundWithdrewUnits(ctx, original.ID, reversal.ID)
	if err != nil {
		return err
	}
	return incidents.RecordLedgerRepair(ctx, s.DB, s.now(), incidents.LedgerRepair{
		Provider: string(models.RailStripe), Operation: stripeRefundReturned, TransactionID: refundID,
		CustomerID: billing.CustomerID(original.CustomerID).String(), IdempotencyKey: stripeRefundReturned + ":" + refundID,
		OriginalPaymentID: &original.ID,
		Metadata: map[string]any{
			"refund_id": refundID, "status": status, "payment_id": billing.PaymentID(original.ID).String(), "reversal_id": billing.PaymentID(reversal.ID).String(),
			"amount": strconv.FormatInt(-reversal.Amount, 10), "currency": reversal.Currency, "access_revoked": revoked, "units_withdrawn": withdrew,
		},
		Action: "Stripe reports refund " + refundID + " " + status + " after OpenRails booked it as succeeded: its money went back to the merchant. " +
			"OpenRails changed nothing: the payment still counts as refunded, and the access and units the refund took stay taken. " +
			"Correct the book by hand (reverse the refund's booking, and give back the access and units it took if the customer keeps them), then resolve this item.",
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
