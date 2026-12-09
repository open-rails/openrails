package rails

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/internal/db/gen"
)

// ErrStripeRefundTargetMissing indicates a Stripe payment record lacks both
// a charge (ch_...) and PaymentIntent (pi_...) identifier to refund against.
var ErrStripeRefundTargetMissing = errors.New("stripe refundable transaction id is missing")

// ResolveStripeRefundTarget resolves the Stripe charge or PaymentIntent id for
// refunding payment from its metadata or transaction id.
func ResolveStripeRefundTarget(payment *gen.BillingPayment) (string, error) {
	var metadata map[string]any
	if len(payment.Metadata) > 0 {
		_ = json.Unmarshal(payment.Metadata, &metadata)
	}
	if chargeID := strings.TrimSpace(paymentMetadataString(metadata, "stripe_charge_id")); strings.HasPrefix(chargeID, "ch_") {
		return chargeID, nil
	}
	if paymentIntentID := strings.TrimSpace(paymentMetadataString(metadata, "stripe_payment_intent_id")); strings.HasPrefix(paymentIntentID, "pi_") {
		return paymentIntentID, nil
	}

	transactionID := strings.TrimSpace(payment.TransactionID)
	if strings.HasPrefix(transactionID, "ch_") || strings.HasPrefix(transactionID, "pi_") {
		return transactionID, nil
	}

	return "", fmt.Errorf("%w: payment %s requires Stripe charge/payment_intent id (ch_... or pi_...) in metadata or transaction_id", ErrStripeRefundTargetMissing, payment.ID)
}

func paymentMetadataString(metadata map[string]any, key string) string {
	v, ok := metadata[key]
	if !ok {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return s
}
