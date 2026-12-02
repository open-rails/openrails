// Package stripefees queues the reads of Stripe's processor fees: a charge or
// refund that settled through the rail, and a dispute. Their writers call it
// in the transaction that wrote the row.
package stripefees

import (
	"context"
	"regexp"

	"github.com/open-rails/openrails/internal/db/gen"
)

// refundRef is a Stripe refund's own id; other refunds have no fee to read.
var refundRef = regexp.MustCompile(`^(re|pyr)_`)

// PaymentChanged queues the fee read of a Stripe payment that just settled
// through the rail (old nil on insert): a charge, or a refund with its own id.
// A dispute's reversal is read as the dispute.
func PaymentChanged(ctx context.Context, q *gen.Queries, old, p *gen.BillingPayment) error {
	if p == nil || p.Rail == nil || *p.Rail != "stripe" || p.PspID == nil || !settled(p) ||
		p.Amount == 0 || p.DeletedAt != nil || p.TransactionID == "" {
		return nil
	}
	if old != nil && settled(old) {
		return nil
	}
	kind := "payment"
	if p.ReversalKind != nil {
		switch *p.ReversalKind {
		case "chargeback", "dispute_reversal":
			return nil
		case "refund":
			if !refundRef.MatchString(p.TransactionID) {
				return nil
			}
			kind = "refund"
		}
	}
	return q.QueueStripeFeeRead(ctx, gen.QueueStripeFeeReadParams{MerchantID: p.MerchantID, PspID: *p.PspID, Ref: p.TransactionID, Kind: kind})
}

// settled is a charge (no status) or a reversal that succeeded.
func settled(p *gen.BillingPayment) bool {
	return p.Status == nil || *p.Status == "succeeded"
}

// DisputeChanged queues the fee read of a Stripe dispute (old nil on insert):
// at once when it is recorded or its status changes. A fraud warning has no
// fee.
func DisputeChanged(ctx context.Context, q *gen.Queries, old, d *gen.BillingDispute) error {
	if d == nil || d.Rail != "stripe" || d.ProviderRef == "" || d.Kind == "fraud_warning" {
		return nil
	}
	return q.QueueStripeDisputeFeeRead(ctx, gen.QueueStripeDisputeFeeReadParams{
		MerchantID: d.MerchantID, PspID: d.PspID, Ref: d.ProviderRef, Fresh: old == nil || old.Status != d.Status,
	})
}
