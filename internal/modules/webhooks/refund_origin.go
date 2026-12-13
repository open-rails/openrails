package webhooks

import (
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/payments"
)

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
