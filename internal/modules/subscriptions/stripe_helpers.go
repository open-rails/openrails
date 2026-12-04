package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/railresolve"
)

// StripeOperationMetadata is the PaymentIntent metadata key naming the
// OpenRails engine payment operation ID.
const StripeOperationMetadata = "openrails_engine_operation"

// StripeRefundMetadataKey tags every refund OpenRails creates with the intent
// ledger idempotency key, so the verifier can re-find the refund via reads
// (GET /v1/refunds) when the create's outcome was ambiguous.
const StripeRefundMetadataKey = "openrails_idempotency_key"

var ErrStripeRefundTargetMissing = errors.New("stripe refundable transaction id is missing")

// RequireStripeSecretKey resolves the ctx merchant's armed Stripe account (the
// psps row plus scoped secrets). An unarmed rail fails closed.
func RequireStripeSecretKey(ctx context.Context, src railresolve.Source) (*config.ResolvedPSP, string, error) {
	if src == nil {
		return nil, "", fmt.Errorf("stripe configuration is not available")
	}
	proc, err := src.RailConfig(ctx, string(models.RailStripe), "")
	if err != nil {
		return nil, "", fmt.Errorf("stripe configuration is not available: %w", err)
	}
	if proc.Stripe == nil {
		return nil, "", fmt.Errorf("stripe configuration is not available")
	}
	secretKey := strings.TrimSpace(proc.Stripe.SecretKey)
	if secretKey == "" {
		return nil, "", fmt.Errorf("stripe secret key is not configured")
	}
	return proc, secretKey, nil
}

func ParseStripeAPIError(body []byte) string {
	var out struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return ""
	}
	return strings.TrimSpace(out.Error.Message)
}

// StripeRefundIdempotencyKey content-addresses one logical refund: the same
// (charge, amount, reason) is one provider mutation, however many times it is
// asked for. This is both the Stripe Idempotency-Key default and the intent
// ledger idempotency_key for Stripe refund intents.
func StripeRefundIdempotencyKey(chargeID string, amount int64, reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "unspecified"
	}
	return fmt.Sprintf("openrails-refund:%s:%d:%s", strings.TrimSpace(chargeID), amount, reason)
}

func ResolveStripeRefundTarget(payment *models.Payment) (string, error) {
	if chargeID := strings.TrimSpace(metadataStringValue(payment.Metadata, "stripe_charge_id")); strings.HasPrefix(chargeID, "ch_") {
		return chargeID, nil
	}
	if paymentIntentID := strings.TrimSpace(metadataStringValue(payment.Metadata, "stripe_payment_intent_id")); strings.HasPrefix(paymentIntentID, "pi_") {
		return paymentIntentID, nil
	}

	transactionID := strings.TrimSpace(payment.TransactionID)
	if strings.HasPrefix(transactionID, "ch_") || strings.HasPrefix(transactionID, "pi_") {
		return transactionID, nil
	}

	return "", fmt.Errorf("%w: payment %s requires Stripe charge/payment_intent id (ch_... or pi_...) in metadata or transaction_id", ErrStripeRefundTargetMissing, payment.ID)
}

func metadataStringValue(metadata map[string]any, key string) string {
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

func stripeObjectID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var id string
	if json.Unmarshal(raw, &id) == nil {
		return strings.TrimSpace(id)
	}
	var obj struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &obj)
	return strings.TrimSpace(obj.ID)
}
