package disputes

import (
	"context"
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// RecordCustomerReview asks staff to review a customer named in a chargeback.
func (s *Service) RecordCustomerReview(ctx context.Context, d *db.DB, dispute gen.BillingDispute) error {
	if dispute.CustomerID == nil {
		return nil
	}
	count, err := d.Gen(ctx).CountCustomerChargebacks(ctx, gen.CountCustomerChargebacksParams{MerchantID: dispute.MerchantID, CustomerID: *dispute.CustomerID})
	if err != nil {
		return fmt.Errorf("count the customer's chargebacks: %w", err)
	}
	id := billing.CustomerID(*dispute.CustomerID).String()
	action := fmt.Sprintf("Customer %s filed a chargeback (%s, %s); %d in all.", id, dispute.Reason, billing.DisputeID(dispute.ID).String(), count)
	var refunded, chargeAmount int64
	var currency string
	if dispute.PaymentID != nil {
		charge, err := d.Gen(ctx).GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: dispute.MerchantID, ID: *dispute.PaymentID})
		if err != nil {
			return fmt.Errorf("read disputed charge: %w", err)
		}
		chargeAmount, currency = charge.Amount, charge.Currency
		rows, err := d.Gen(ctx).ListRefundsForPayment(ctx, gen.ListRefundsForPaymentParams{MerchantID: dispute.MerchantID, RefundedPaymentID: dispute.PaymentID})
		if err != nil {
			return fmt.Errorf("read disputed charge refunds: %w", err)
		}
		for _, row := range rows {
			if row.Status == "succeeded" && row.ReversalKind != nil && *row.ReversalKind == "refund" {
				refunded -= row.Amount
			}
		}
	}
	if refunded > 0 {
		action += fmt.Sprintf(" The charge was already refunded (%s of %s): contest the chargeback with your processor and cite the refund.", moneyutil.FormatAmount(refunded, currency), moneyutil.FormatAmount(chargeAmount, currency))
	} else {
		action += " OpenRails does not block customers; to stop serving this customer, suspend their account in your application."
	}
	_, err = (&reconcile.PGStore{DB: d}).RaiseFinding(ctx, reconcile.RaisedFinding{
		Type: FindingCustomerReview, SubjectKey: id, Severity: reconcile.SeverityMedium, RecommendedAction: action,
		Evidence: map[string]any{"customer_id": id, "dispute_id": billing.DisputeID(dispute.ID).String(), "reason": dispute.Reason,
			"network": dispute.Network, "chargebacks": count},
	})
	if err != nil {
		return fmt.Errorf("raise customer review: %w", err)
	}
	return nil
}
