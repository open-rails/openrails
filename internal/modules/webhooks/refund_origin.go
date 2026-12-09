package webhooks

import (
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/payments"
)

// RefundDecidedByOpenRails reports a refund OpenRails itself issued. Its
// access and membership effects were decided when it was asked for (a full
// refund revokes unless keep_access) and applied when it completed; the
// provider's notification of the same refund must not apply a second,
// different decision.
func RefundDecidedByOpenRails(refund *gen.BillingPayment) bool {
	if refund == nil {
		return false
	}
	_, ok := payments.MetadataOf(refund)["admin_refund_idempotency_key"]
	return ok
}

// RefundInitiatedByOpenRails reports whether OpenRails asked for the refund:
// a staff refund or one of its automatic refunds, each marked when reserved.
func RefundInitiatedByOpenRails(refund *gen.BillingPayment) bool {
	if refund == nil {
		return false
	}
	meta := payments.MetadataOf(refund)
	for _, key := range []string{"admin_refund_idempotency_key", "charge_after_cancel", "fraud_warning", "order_late_payment"} {
		if _, ok := meta[key]; ok {
			return true
		}
	}
	return false
}
