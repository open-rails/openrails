package intents

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/railresolve"
)

// CCBillCancelPayload is the stored payload for a CCBill provider_cancel
// intent. The rail subscription id is re-read from the subscription row at
// execution time; the copy is evidence.
type CCBillCancelPayload struct {
	UserID             string `json:"user_id"`
	RailSubscriptionID string `json:"rail_subscription_id,omitempty"`
	// DisputeID names the dispute (dsp_…) that staged this cancel while payment
	// protection was held by controls.
	DisputeID string `json:"dispute_id,omitempty"`
}

// CCBillCancelIdempotencyKey: the logical identity of "the remote cancel of
// this subscription" — repeated cancels refresh the one pending intent.
func CCBillCancelIdempotencyKey(subscriptionID uuid.UUID) string {
	return "ccbill_cancel_subscription:" + subscriptionID.String()
}

// ErrCCBillRefundUnsupported means DataLink cannot refund this payment (e.g.
// partial refund or a multi-charge subscription).
var ErrCCBillRefundUnsupported = errors.New("CCBill refunds a subscription's one charge, whole, and cancels the subscription")

// ccbillSaleSubscriptionKey matches ccbill.SaleSubscriptionKey.
const ccbillSaleSubscriptionKey = "rail_subscription_id"

// CCBillRefundTarget is the CCBill subscription whose refund returns payment
// whole: the one its subscription holds as its only charge, or the one a sale
// held for refund opened. amount is the refund asked for and refunded what
// payment's refunds already hold. Any other refund wraps
// ErrCCBillRefundUnsupported, saying why.
func CCBillRefundTarget(ctx context.Context, q *gen.Queries, payment *gen.BillingPayment, amount, refunded int64) (string, error) {
	id := billing.PaymentID(payment.ID)
	refuse := func(format string, args ...any) (string, error) {
		return "", fmt.Errorf("%w; %s: refund it in CCBill's admin", ErrCCBillRefundUnsupported, fmt.Sprintf(format, args...))
	}
	switch {
	case payments.RailOf(payment) != models.RailCCBill || payment.PspID == nil:
		return refuse("payment %s is not a CCBill charge", id)
	case refunded > 0:
		return refuse("payment %s is already partly refunded", id)
	case amount != payment.Amount:
		return refuse("this refunds part of payment %s", id)
	}
	if payment.SubscriptionID == nil {
		if ref, _ := payments.MetadataOf(payment)[ccbillSaleSubscriptionKey].(string); strings.TrimSpace(ref) != "" {
			return strings.TrimSpace(ref), nil
		}
		return refuse("payment %s names no CCBill subscription", id)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return "", err
	}
	sub := billing.SubscriptionID(*payment.SubscriptionID)
	row, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: *payment.SubscriptionID})
	if err != nil {
		return "", fmt.Errorf("load subscription %s: %w", sub, err)
	}
	ref := strings.TrimSpace(models.DerefStr(row.RailSubscriptionID))
	if ref == "" {
		return refuse("subscription %s names no CCBill subscription", sub)
	}
	charges, err := q.CountSubscriptionCharges(ctx, gen.CountSubscriptionChargesParams{MerchantID: mid.UUID(), SubscriptionID: *payment.SubscriptionID})
	if err != nil {
		return "", fmt.Errorf("count the charges of subscription %s: %w", sub, err)
	}
	if charges != 1 {
		return refuse("subscription %s holds %d charges", sub, charges)
	}
	return ref, nil
}

// CCBillRefundsReady reports whether the ctx PSP can refund through DataLink:
// it declares a DataLink login and its rail is armed.
func CCBillRefundsReady(ctx context.Context, src railresolve.Source) error {
	if src == nil {
		return errors.New("ccbill rail resolution is not configured")
	}
	proc, err := src.RailConfig(ctx, string(models.RailCCBill), "")
	if err != nil {
		return err
	}
	c := proc.CCBill
	if c == nil || strings.TrimSpace(c.DatalinkUsername) == "" || strings.TrimSpace(c.DatalinkPassword) == "" {
		return fmt.Errorf("no datalink credentials: ccbill account %s", proc.EffectiveAccountID())
	}
	return nil
}

// CCBillNoticeWait is how long a refund CCBill shows waits for its Refund
// notice before the sale's repair asks a person to have CCBill send it.
const CCBillNoticeWait = 24 * time.Hour

// CCBillReadWindow is how long after its send a refund CCBill does not show is
// read again; past it, it waits on CCBill's notice or an operator.
const CCBillReadWindow = 72 * time.Hour
