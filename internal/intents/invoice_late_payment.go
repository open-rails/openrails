package intents

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// A payment that settled an invoice or checkout another already settled, or
// that no longer accepted it, is an item of the merchant's charge.unexpected
// incident of late invoice or checkout payments.

const invoiceLatePaymentRefundKey = "order_late_payment"

// RefundLatePayment queues, in d's transaction, the full refund of a
// payment that arrived for an invoice that no longer takes it, and records the
// finding. It acts once per payment.
func RefundLatePayment(ctx context.Context, d *db.DB, payment *gen.BillingPayment, clock clockwork.Clock) error {
	return refundLate(ctx, d, payment, nil, clock)
}

// OwnedLine is a paid line its customer already owned as the payment settled:
// it is not delivered and its amount is refunded.
type OwnedLine struct {
	Position    int32
	ProductID   uuid.UUID
	Description string
	Amount      int64
}

// RefundOwnedLines queues, in d's transaction, one refund of the owned lines'
// amounts on the payment that paid them, and records the late-payment finding
// naming them. It acts once per payment.
func RefundOwnedLines(ctx context.Context, d *db.DB, payment *gen.BillingPayment, lines []OwnedLine, clock clockwork.Clock) error {
	if len(lines) == 0 {
		return errors.New("an owned-lines refund names its lines")
	}
	return refundLate(ctx, d, payment, lines, clock)
}

func refundLate(ctx context.Context, d *db.DB, payment *gen.BillingPayment, lines []OwnedLine, clock clockwork.Clock) error {
	if d == nil || d.Pool() != nil || payment == nil || (payment.InvoiceID == nil) == (payment.CheckoutSessionID == nil) {
		return errors.New("late payment refund requires its payable and the recording transaction")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	subject, payableType, reason := incidents.ChargeLateInvoice, "invoice", "paid after the invoice closed"
	payable := payment.InvoiceID
	action := "A payment arrived for an invoice already paid, or closed while what it bought was owned."
	if payment.CheckoutSessionID != nil {
		subject, payableType, reason = incidents.ChargeLateCheckout, "checkout_session", "paid after the checkout closed"
		payable = payment.CheckoutSessionID
		action = "A payment arrived after the checkout could no longer accept it."
	}
	amount, full := payment.Amount, lines == nil
	if !full {
		amount = 0
		for _, l := range lines {
			amount += l.Amount
		}
		// Owned lines that cost nothing leave nothing to refund.
		if amount <= 0 {
			return nil
		}
		reason = "paid for lines the customer already owned"
		action = "A payment settled lines the customer already owned; the other lines were delivered."
	}
	if recorded, err := d.Gen(ctx).IncidentItemRecorded(ctx, gen.IncidentItemRecordedParams{MerchantID: mid.UUID(), Type: incidents.ChargeUnexpected, Key: payment.ID.String()}); err != nil || recorded {
		return err
	}
	clock = timeutil.FirstClock(clock)
	key := RefundIdempotencyKey(payment.ID, invoiceLatePaymentRefundKey)
	refund, _, err := queueRefund(ctx, d, mid.UUID(), payment, full, amount, key, invoiceLatePaymentRefundKey, reason, billing.RefundDuplicate,
		map[string]any{"order_late_payment": true, "refund_reason": reason}, clock)
	if err != nil {
		return err
	}
	rail := payments.RailOf(payment)
	evidence := map[string]any{
		"payment_id": payment.ID.String(), payableType + "_id": payable.String(), "customer_id": payment.CustomerID.String(),
		"rail": string(rail), "transaction_id": payment.TransactionID, "amount": strconv.FormatInt(payment.Amount, 10), "currency": payment.Currency,
		"refund_amount": strconv.FormatInt(amount, 10),
	}
	if lines != nil {
		owned := make([]map[string]any, 0, len(lines))
		for _, l := range lines {
			owned = append(owned, map[string]any{"position": l.Position, "product_id": l.ProductID.String(), "description": l.Description, "amount": strconv.FormatInt(l.Amount, 10)})
		}
		evidence["refunded_lines"] = owned
	}
	if refund == "" {
		part := ""
		if lines != nil {
			part = "refund_amount of "
		}
		if rail == models.RailSolana {
			action += " Refund " + part + "the transfer from the merchant wallet."
		} else {
			action += " Refund " + part + "it at the provider."
		}
	} else {
		action += " Confirm the queued refund completes."
		evidence["refund_intent_idempotency_key"] = refund
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, d.Gen(ctx), incidents.Incident{Merchant: mid.UUID(), Type: incidents.ChargeUnexpected, Subject: subject, Severity: incidents.Critical,
		Action: action, Evidence: raw}, incidents.Item{Key: payment.ID.String(), Body: raw})
	return err
}
