package handlers

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
)

// PaymentToAPI is a payment on the wire; refunds, when not nil, are the
// reversals of a charge and set its refunded amount: their net, so a won
// dispute gives back what its chargeback took.
func PaymentToAPI(p *models.Payment, refunds []*models.Payment) billing.Payment {
	var amountRefunded int64
	out := make([]billing.Payment, 0, len(refunds))
	for _, r := range refunds {
		if r.Status == payments.PaymentStatusSucceededValue {
			amountRefunded -= r.Amount
		}
		out = append(out, paymentView(r, 0))
	}
	payment := paymentView(p, max(amountRefunded, 0))
	if refunds != nil {
		payment.Refunds = out
	}
	return payment
}

// paymentView is a payment on the wire, given the completed refunds against
// it. A charge reads succeeded, or refunded in full or in part; a reversal
// its own status.
func paymentView(p *models.Payment, amountRefunded int64) billing.Payment {
	out := billing.Payment{
		ID:             billing.PaymentID(p.ID),
		Kind:           paymentKind(p),
		Status:         billing.PaymentSucceeded,
		Amount:         p.Amount,
		AmountRefunded: amountRefunded,
		Currency:       catalog.Currency(p.Currency),
		CustomerID:     billing.CustomerID(p.CustomerID),
		Channel:        billing.ChannelRail,
		TransactionID:  p.TransactionID,
		CreatedAt:      p.OccurredAt,
	}
	if !p.IsCharge() {
		out.Status = reversalStatus(p.Status)
	}
	if p.SubscriptionID != nil {
		id := billing.SubscriptionID(*p.SubscriptionID)
		out.SubscriptionID = &id
	}
	if p.InvoiceID != nil {
		id := billing.InvoiceID(*p.InvoiceID)
		out.InvoiceID = &id
	}
	if p.CheckoutSessionID != nil {
		id := billing.CheckoutSessionID(*p.CheckoutSessionID)
		out.CheckoutSessionID = &id
	}
	if p.Channel == models.ChannelManual {
		out.Channel = billing.ChannelManual
	} else {
		out.Rail = new(billing.Rail(p.Rail))
	}
	if p.PspID != nil {
		psp := billing.PSPID(*p.PspID)
		out.PSPID = &psp
	}
	card := models.Card{}
	if p.CardBrand != nil {
		card.Brand = *p.CardBrand
	}
	if p.CardLast4 != nil {
		card.Last4 = *p.CardLast4
	}
	out.Card = card.Details()
	if p.RefundReason != nil {
		reason := billing.RefundReason(*p.RefundReason)
		out.RefundReason = &reason
	}
	if p.RefundedPaymentID != nil {
		original := billing.PaymentID(*p.RefundedPaymentID)
		out.RefundedPaymentID = &original
		if reason := adminRefundMetadataString(p.Metadata, "admin_refund_reason"); reason != "" {
			out.Reason = &reason
		}
	} else if adminRefundMetadataString(p.Metadata, "changed_by") == "staff" {
		if reason := adminRefundMetadataString(p.Metadata, "reason"); reason != "" {
			out.Reason = &reason
		}
	}
	if out.Kind == billing.PaymentCharge && amountRefunded > 0 {
		out.Status = billing.PaymentPartiallyRefunded
		if amountRefunded >= p.Amount {
			out.Status = billing.PaymentRefunded
		}
	}
	return out
}

func paymentKind(p *models.Payment) billing.PaymentKind {
	if p.ReversalKind != nil {
		return billing.PaymentKind(*p.ReversalKind)
	}
	return billing.PaymentCharge
}

// reversalStatus is a refund, chargeback or won dispute's status.
func reversalStatus(status string) billing.PaymentStatus {
	switch status {
	case payments.PaymentStatusSucceededValue:
		return billing.PaymentSucceeded
	case payments.PaymentStatusFailedValue:
		return billing.PaymentFailed
	}
	return billing.PaymentPending
}
