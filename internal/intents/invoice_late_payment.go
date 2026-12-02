package intents

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/open-rails/openrails/billing"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// InvoiceLatePaymentFindingType is raised when money moved on an invoice another
// payment completed, or that had closed and whose ownership was taken
// meanwhile: the payment is refunded.
const InvoiceLatePaymentFindingType = "life.invoice.late_payment"

const CheckoutSessionLatePaymentFindingType = "life.checkout_session.late_payment"

const invoiceLatePaymentRefundKey = "order_late_payment"

// RefundLatePayment queues, in d's transaction, the full refund of a
// payment that arrived for an invoice that no longer takes it, and records the
// finding. It acts once per payment.
func RefundLatePayment(ctx context.Context, d *db.DB, payment *models.Payment, clock clockwork.Clock) error {
	if d == nil || d.Pool() != nil || payment == nil || (payment.InvoiceID == nil) == (payment.CheckoutSessionID == nil) {
		return errors.New("late payment refund requires its payable and the recording transaction")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	finding, payableType, reason := InvoiceLatePaymentFindingType, "invoice", "paid after the invoice closed"
	payable := payment.InvoiceID
	action := "A payment arrived for an invoice already paid, or closed while what it bought was owned."
	if payment.CheckoutSessionID != nil {
		finding, payableType, reason = CheckoutSessionLatePaymentFindingType, "checkout_session", "paid after the checkout closed"
		payable = payment.CheckoutSessionID
		action = "A payment arrived after the checkout could no longer accept it."
	}
	if recorded, err := d.Gen(ctx).FindingSubjectRecorded(ctx, gen.FindingSubjectRecordedParams{MerchantID: mid.UUID(), FindingType: finding, SubjectKey: payment.ID.String()}); err != nil || recorded {
		return err
	}
	clock = timeutil.FirstClock(clock)
	key := RefundIdempotencyKey(payment.ID, invoiceLatePaymentRefundKey)
	refund, _, err := queueFullRefund(ctx, d, mid.UUID(), payment, key, invoiceLatePaymentRefundKey, reason, billing.RefundDuplicate,
		map[string]any{"order_late_payment": true, "refund_reason": reason}, clock)
	if err != nil {
		return err
	}
	evidence := map[string]any{
		"payment_id": payment.ID.String(), payableType + "_id": payable.String(), "customer_id": payment.CustomerID.String(),
		"rail": string(payment.Rail), "transaction_id": payment.TransactionID, "amount": strconv.FormatInt(payment.Amount, 10), "currency": payment.Currency,
	}
	if refund == "" {
		if payment.Rail == models.RailSolana {
			action += " Refund the transfer from the merchant wallet."
		} else {
			action += " Refund it at the provider."
		}
	} else {
		action += " Confirm the queued refund completes."
		evidence["refund_intent_idempotency_key"] = refund
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	_, err = findings.Raise(ctx, d.Gen(ctx), findings.Observation{
		MerchantID: mid.UUID(), FindingType: finding, SubjectKey: payment.ID.String(),
		Status: "requires_review", RecommendedAction: &action, Evidence: raw,
	})
	return err
}
