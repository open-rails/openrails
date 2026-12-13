package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/open-rails/openrails/billing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// ChargeAfterCancel is the charge.unexpected subject of charges the engine's
// own collection took on a subscription canceled before them, an item each.
const ChargeAfterCancel = incidents.ChargeAfterCancel

const chargeAfterCancelRefundKey = "charge_after_cancel"

// ChargeAfterCancelRefundWindow bounds the automatic refund to a charge that
// just landed; an older one found later raises the finding only.
const ChargeAfterCancelRefundWindow = 30 * 24 * time.Hour

// RefundChargeAfterCancel records, in d's transaction, that payment was
// collected on a subscription canceled before it, grants it no access, and
// queues the payment's full refund. It acts once per payment: a record of it,
// open or not, means the charge was already handled. A charge no refund is
// queued for (CCBill, or too old) is critical: a person refunds it.
func RefundChargeAfterCancel(ctx context.Context, d *db.DB, payment *gen.BillingPayment, clock clockwork.Clock) (refundQueued bool, err error) {
	if d == nil || d.Pool() != nil || payment == nil {
		return false, errors.New("charge-after-cancel refund requires the recording transaction")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	q := d.Gen(ctx)
	if err := q.MarkPaymentAccessRevoked(ctx, gen.MarkPaymentAccessRevokedParams{MerchantID: mid.UUID(), PaymentID: payment.ID}); err != nil {
		return false, err
	}
	key := RefundIdempotencyKey(payment.ID, chargeAfterCancelRefundKey)
	recorded, err := q.IncidentItemRecorded(ctx, gen.IncidentItemRecordedParams{MerchantID: mid.UUID(), Type: incidents.ChargeUnexpected, Key: chargeAfterCancelSubject(payment.ID)})
	if err != nil {
		return false, err
	}
	if recorded {
		_, err := q.GetActionByIdempotencyKey(ctx, gen.GetActionByIdempotencyKeyParams{MerchantID: mid.UUID(), IdempotencyKey: key})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	}
	clock = timeutil.FirstClock(clock)
	refund := ""
	if clock.Now().Sub(payment.OccurredAt) <= ChargeAfterCancelRefundWindow {
		if refund, err = queueChargeAfterCancelRefund(ctx, d, mid.UUID(), payment, key, clock); err != nil {
			return false, err
		}
	}
	evidence := map[string]any{
		"payment_id": payment.ID.String(), "customer_id": payment.CustomerID.String(), "rail": string(payments.RailOf(payment)),
		"transaction_id": payment.TransactionID, "amount": strconv.FormatInt(payment.Amount, 10), "currency": payment.Currency,
	}
	if payment.SubscriptionID != nil {
		evidence["subscription_id"] = payment.SubscriptionID.String()
	}
	action := "A charge landed on a subscription that was already canceled; its full refund is queued, and this record clears when it completes."
	severity := incidents.High
	if refund == "" {
		severity = incidents.Critical
		action = "A charge landed on a subscription that was already canceled and was not refunded automatically (its rail cannot, or it is too old); refund it at the provider."
	} else {
		evidence["refund_intent_idempotency_key"] = refund
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return false, err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: mid.UUID(), PSP: payment.PspID, Type: incidents.ChargeUnexpected, Subject: ChargeAfterCancel,
		Severity: severity, Action: action, Evidence: raw}, incidents.Item{Key: chargeAfterCancelSubject(payment.ID), Body: raw})
	return refund != "", err
}

// chargeAfterCancelSubject is a payment's item under ChargeAfterCancel.
func chargeAfterCancelSubject(payment uuid.UUID) string { return "payment:" + payment.String() }

// queueChargeAfterCancelRefund reserves and enqueues the refund; it answers the
// intent key, or "" when the rail cannot refund automatically.
func queueChargeAfterCancelRefund(ctx context.Context, d *db.DB, merchantID uuid.UUID, payment *gen.BillingPayment, key string, clock clockwork.Clock) (string, error) {
	queued, _, err := queueFullRefund(ctx, d, merchantID, payment, key, chargeAfterCancelRefundKey, "charged after cancellation", billing.RefundChargedAfterCancel,
		map[string]any{"charge_after_cancel": true, "refund_reason": "charged after cancellation"}, clock)
	return queued, err
}

const fraudWarningRefundKey = "fraud_warning"

// QueueFraudWarningRefund queues, in d's transaction, the full refund of a
// charge an issuer reported as fraud. It answers the reservation the refund
// completes, or nil when the rail cannot refund automatically or nothing
// remains to refund.
func QueueFraudWarningRefund(ctx context.Context, d *db.DB, payment *gen.BillingPayment, clock clockwork.Clock) (*uuid.UUID, error) {
	if d == nil || d.Pool() != nil || payment == nil {
		return nil, errors.New("fraud warning refund requires the reporting transaction")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	key := RefundIdempotencyKey(payment.ID, fraudWarningRefundKey)
	if existing, gerr := NewStore(d).GetByIdempotencyKey(ctx, key); gerr == nil {
		switch existing.Status {
		case StatusDiscarded:
			// Operator explicitly discarded this staged fraud-warning refund.
			return nil, nil
		case StatusSuperseded, StatusExpired:
			// Revivable: proceed to re-check remaining amount and enqueue.
		default:
			if p, perr := DecodeRefundPayload(existing); perr == nil && p.ReservationID != uuid.Nil {
				resID := p.ReservationID
				return &resID, nil
			}
		}
	} else if !errors.Is(gerr, pgx.ErrNoRows) {
		return nil, gerr
	}
	// A charge no refund can reach (no money moved at the rail, a usage
	// invoice's settlement, a rail that refunds nothing, no provider target)
	// has nothing to refund; what it paid for still ends.
	svc := payments.NewPaymentService(d, clock)
	refunded, err := svc.GetRefundTotalByPaymentID(ctx, payment.ID)
	if err != nil {
		return nil, err
	}
	remaining := payment.Amount - refunded
	if remaining <= 0 || svc.ValidateRefund(ctx, payment, remaining) != nil {
		return nil, nil
	}
	if _, _, _, err := RefundIntentFor(payment, fraudWarningRefundKey); err != nil {
		return nil, nil
	}
	if payments.RailOf(payment) == models.RailStripe {
		if _, err := rails.ResolveStripeRefundTarget(payment); err != nil {
			return nil, nil
		}
	}
	queued, reservation, err := queueFullRefund(ctx, d, mid.UUID(), payment, key, fraudWarningRefundKey, "the issuer reported fraud", billing.RefundFraudWarning,
		map[string]any{"fraud_warning": true}, timeutil.FirstClock(clock))
	if err != nil || queued == "" {
		return nil, err
	}
	return &reservation, nil
}

// queueFullRefund reserves and enqueues the refund of what remains of
// payment; it answers the intent key and the reservation, or "" when the rail
// cannot refund automatically or nothing remains.
func queueFullRefund(ctx context.Context, d *db.DB, merchantID uuid.UUID, payment *gen.BillingPayment, key, kind, reason string, why billing.RefundReason, metadata map[string]any, clock clockwork.Clock) (string, uuid.UUID, error) {
	return queueRefund(ctx, d, merchantID, payment, true, 0, key, kind, reason, why, metadata, clock)
}

// queueRefund reserves and enqueues a refund of payment: all that remains
// when full, else amount, at most what remains (none for amount <= 0). NMI
// and Stripe refund any amount; CCBill refunds only a late sale, whole, that
// is its subscription's one charge (CCBillRefundTarget); Solana refunds
// nothing automatically, and nothing refunds a part the rail's minor unit
// cannot express.
func queueRefund(ctx context.Context, d *db.DB, merchantID uuid.UUID, payment *gen.BillingPayment, full bool, amount int64, key, kind, reason string, why billing.RefundReason, metadata map[string]any, clock clockwork.Clock) (string, uuid.UUID, error) {
	if !full && amount <= 0 {
		return "", uuid.Nil, nil
	}
	rail := payments.RailOf(payment)
	if rail == models.RailCCBill && kind != invoiceLatePaymentRefundKey || rail == models.RailSolana || payment.PspID == nil {
		return "", uuid.Nil, nil
	}
	svc := payments.NewPaymentService(d, clock)
	refunded, err := svc.GetRefundTotalByPaymentID(ctx, payment.ID)
	if err != nil {
		return "", uuid.Nil, err
	}
	remaining := payment.Amount - refunded
	if full || amount > remaining {
		amount = remaining
	}
	if amount <= 0 {
		return "", uuid.Nil, nil
	}
	cents, err := moneyutil.NativeToRailMinorExact(payment.Currency, amount)
	if err != nil && amount < remaining {
		return "", uuid.Nil, nil
	}
	if err != nil {
		return "", uuid.Nil, fmt.Errorf("%s refund amount: %w", kind, err)
	}
	target, transaction := payment.TransactionID, ""
	switch rail {
	case models.RailStripe:
		if target, err = rails.ResolveStripeRefundTarget(payment); err != nil {
			return "", uuid.Nil, err
		}
	case models.RailCCBill:
		target, err = CCBillRefundTarget(ctx, d.Gen(ctx), payment, amount, refunded)
		if errors.Is(err, ErrCCBillRefundUnsupported) {
			return "", uuid.Nil, nil
		}
		if err != nil {
			return "", uuid.Nil, err
		}
		transaction = payment.TransactionID
	}
	reservation, err := svc.ReserveRefund(ctx, payment.ID, kind+"_refund:"+payment.ID.String(), amount, why, metadata)
	if err != nil {
		return "", uuid.Nil, fmt.Errorf("reserve %s refund: %w", kind, err)
	}
	intentType, provider, _, err := RefundIntentFor(payment, kind)
	if err != nil {
		return "", uuid.Nil, err
	}
	custID := payment.CustomerID
	refundAmt := amount
	_, err = NewStore(d).Enqueue(ctx, EnqueueParams{
		MerchantID: merchantID, Provider: provider, IntentType: intentType,
		SubscriptionID: payment.SubscriptionID, PaymentID: &payment.ID,
		CustomerID: &custID, InvoiceID: payment.InvoiceID, PaymentMethodID: payment.PaymentMethodID,
		Amount: &refundAmt, Currency: payment.Currency, PspID: *payment.PspID,
		Payload: RefundPayload{OriginalPaymentID: payment.ID, ReservationID: reservation.ID, AmountCents: cents,
			Currency: payment.Currency, Reason: reason, RefundReason: why, ProviderTarget: target, ProviderTransactionID: transaction,
			KeepAccess: kind == invoiceLatePaymentRefundKey},
		IdempotencyKey: key, NextAttemptAt: clock.Now(), Origin: OriginSystem, OriginReason: reason,
	})
	if err != nil {
		return "", uuid.Nil, fmt.Errorf("enqueue %s refund: %w", kind, err)
	}
	return key, reservation.ID, nil
}
