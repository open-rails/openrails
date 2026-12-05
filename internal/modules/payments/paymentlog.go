// Payment log helpers keep what a write of a payment changes beside it, in
// the write's transaction: placing kept provider facts and recording the
// host's payment.settled event. Every insert, update and delete of a payment
// calls LogChanged with the row before and after.
package payments

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
)

// LogChanged keeps what one payment's write changed: old is the row before it
// (nil for an insert), updated after it (nil for a delete).
func LogChanged(ctx context.Context, q *gen.Queries, old, updated *gen.BillingPayment) error {
	// A charge recorded places the provider events kept waiting for it.
	if p := updated; old == nil && p != nil && p.ReversalKind == nil && p.Channel == "rail" && p.PspID != nil {
		if err := blocks.Charged(ctx, q, p.MerchantID, *p.PspID, p.TransactionID); err != nil {
			return fmt.Errorf("paymentlog: %w", err)
		}
	}
	// The host's feed: a charge at a rail, once, as it is written. A charge is
	// written only when its money moved.
	if p := updated; old == nil && p != nil && p.ReversalKind == nil && p.Amount > 0 && p.Channel == "rail" {
		data, err := json.Marshal(hostevents.PaymentSettled{PaymentID: billing.PaymentID(p.ID), CustomerID: billing.CustomerID(p.CustomerID),
			InvoiceID: (*billing.InvoiceID)(p.InvoiceID), SubscriptionID: (*billing.SubscriptionID)(p.SubscriptionID),
			CheckoutSessionID: (*billing.CheckoutSessionID)(p.CheckoutSessionID), Amount: p.Amount, Currency: catalog.Currency(p.Currency)})
		if err != nil {
			return err
		}
		amount, currency := p.Amount, p.Currency
		if err := hostevents.Record(ctx, q, hostevents.Fact{MerchantID: p.MerchantID, EventType: "payment.settled", SubjectType: "payment",
			SubjectID: p.ID, PaymentID: &p.ID, Amount: &amount, Currency: &currency, OccurredAt: p.OccurredAt, Data: data, DedupeKey: "payment:" + p.ID.String()}); err != nil {
			return fmt.Errorf("paymentlog: payment.settled: %w", err)
		}
	}
	// A settled refund of a charge, once, whether written directly or completed
	// from a pending reservation.
	if p := updated; p != nil && p.ReversalKind != nil && *p.ReversalKind == ReversalRefund && p.Amount < 0 &&
		p.Status != nil && *p.Status == PaymentStatusSucceededValue &&
		(old == nil || old.Status == nil || *old.Status != PaymentStatusSucceededValue) {
		amount, currency := -p.Amount, p.Currency
		payload := hostevents.PaymentRefunded{
			PaymentID:         billing.PaymentID(p.ID),
			RefundedPaymentID: (*billing.PaymentID)(p.RefundedPaymentID),
			CustomerID:        billing.CustomerID(p.CustomerID),
			InvoiceID:         (*billing.InvoiceID)(p.InvoiceID),
			SubscriptionID:    (*billing.SubscriptionID)(p.SubscriptionID),
			CheckoutSessionID: (*billing.CheckoutSessionID)(p.CheckoutSessionID),
			Amount:            amount,
			Currency:          catalog.Currency(currency),
		}
		if p.RefundReason != nil {
			payload.Reason = billing.RefundReason(*p.RefundReason)
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if err := hostevents.Record(ctx, q, hostevents.Fact{MerchantID: p.MerchantID, EventType: string(billing.HostEventPaymentRefunded), SubjectType: "payment",
			SubjectID: p.ID, PaymentID: &p.ID, Amount: &amount, Currency: &currency, OccurredAt: p.OccurredAt, Data: data, DedupeKey: "payment.refunded:" + p.ID.String()}); err != nil {
			return fmt.Errorf("paymentlog: payment.refunded: %w", err)
		}
	}
	return nil
}

// LogChangedFrom keeps what a write changed of payment id as it now stands, the
// row before it being this one with prior applied: for a write that returned
// only the values it replaced.
func LogChangedFrom(ctx context.Context, q *gen.Queries, merchant, id uuid.UUID, prior func(*gen.BillingPayment)) error {
	rows, err := q.GetPaymentsAnyState(ctx, gen.GetPaymentsAnyStateParams{MerchantID: merchant, Ids: []uuid.UUID{id}})
	if err != nil {
		return fmt.Errorf("paymentlog: read payment %s: %w", id, err)
	}
	if len(rows) != 1 {
		return fmt.Errorf("paymentlog: payment %s is gone", id)
	}
	updated := rows[0]
	old := updated
	prior(&old)
	return LogChanged(ctx, q, &old, &updated)
}

// LogInserted keeps what inserting payment id changed.
func LogInserted(ctx context.Context, q *gen.Queries, merchant, id uuid.UUID) error {
	rows, err := q.GetPaymentsAnyState(ctx, gen.GetPaymentsAnyStateParams{MerchantID: merchant, Ids: []uuid.UUID{id}})
	if err != nil {
		return fmt.Errorf("paymentlog: read payment %s: %w", id, err)
	}
	if len(rows) != 1 {
		return fmt.Errorf("paymentlog: payment %s is gone", id)
	}
	return LogChanged(ctx, q, nil, &rows[0])
}
