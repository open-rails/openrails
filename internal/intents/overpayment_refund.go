package intents

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const overpaymentRefundKey = "overpayment"

// RefundOverpayment queues, in d's transaction, the refund of what payment
// brought beyond what its usage invoice had due, through the payment's rail;
// source is what brought it (the payment's own settlement, or a won
// dispute's recovery), and keys the refund and, with the payment, its
// incident item:
// an overpayment is the payer's cash, never credit. What the rail's minor
// unit cannot express stays as the charge's rounding. A payment no refund can
// reach (a recorded remittance, Solana) is an item of the merchant's
// charge.unexpected incident, for staff to refund. It acts once per payment.
func RefundOverpayment(ctx context.Context, d *db.DB, paymentID, source uuid.UUID, excess int64, clock clockwork.Clock) error {
	if d == nil || d.Pool() != nil {
		return errors.New("overpayment refund requires the recording transaction")
	}
	if excess <= 0 {
		return nil
	}
	clock = timeutil.FirstClock(clock)
	payment, err := payments.NewPaymentService(d, clock).GetByID(ctx, paymentID)
	if err != nil {
		return err
	}
	refundable, err := wholeMinor(payment.Currency, excess)
	if err != nil || refundable <= 0 {
		return err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	kind := overpaymentRefundKey
	if source != payment.ID {
		kind += ":" + source.String()
	}
	key := RefundIdempotencyKey(payment.ID, kind)
	reason := "paid beyond what was due"
	refund, _, err := queueRefund(ctx, d, mid.UUID(), payment, false, refundable, key, kind, reason, billing.RefundOverpayment,
		map[string]any{"overpayment": true, "overpayment_of": source.String(), "overpayment_excess": strconv.FormatInt(excess, 10), "refund_reason": reason}, clock)
	if err != nil || refund != "" {
		return err
	}
	item := payment.ID.String()
	if source != payment.ID {
		item += ":" + source.String()
	}
	if recorded, err := d.Gen(ctx).IncidentItemRecorded(ctx, gen.IncidentItemRecordedParams{MerchantID: mid.UUID(), Type: incidents.ChargeUnexpected, Key: item}); err != nil || recorded {
		return err
	}
	evidence := map[string]any{
		"payment_id": payment.ID.String(), "customer_id": payment.CustomerID.String(), "channel": string(payment.Channel),
		"transaction_id": payment.TransactionID, "amount": strconv.FormatInt(payment.Amount, 10), "currency": payment.Currency,
		"refund_amount": strconv.FormatInt(refundable, 10), "source_id": source.String(),
	}
	if payment.InvoiceID != nil {
		evidence["invoice_id"] = payment.InvoiceID.String()
	}
	rail := payments.RailOf(payment)
	if rail != "" {
		evidence["rail"] = string(rail)
	}
	action := "A payment brought more than its usage invoice had due and no refund can reach it automatically: refund refund_amount to the payer"
	switch rail {
	case models.RailSolana:
		action += " from the merchant wallet."
	case "":
		action += " the way it was received."
	default:
		action += " at the provider."
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, d.Gen(ctx), incidents.Incident{Merchant: mid.UUID(), PSP: payment.PspID, Type: incidents.ChargeUnexpected, Subject: incidents.ChargeOverpaid,
		Severity: incidents.Critical, Action: action, Evidence: raw}, incidents.Item{Key: item, Body: raw})
	return err
}

// wholeMinor is amount less what the currency's minor unit cannot express.
func wholeMinor(currency string, amount int64) (int64, error) {
	if amount <= 0 {
		return 0, nil
	}
	minor, err := moneyutil.NativeToRailMinor(currency, amount)
	if err != nil {
		return 0, err
	}
	native, err := moneyutil.RailMinorToNative(currency, minor)
	if err != nil {
		return 0, err
	}
	if native > amount {
		if native, err = moneyutil.RailMinorToNative(currency, minor-1); err != nil {
			return 0, err
		}
	}
	return native, nil
}
