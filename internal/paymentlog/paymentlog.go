// Package paymentlog keeps what a write of a payment changes beside it, in
// the write's transaction: the customer's earned tier, the host's
// payment.settled and the Stripe fee reads. Every insert, update and delete
// of a payment calls it with the row before and after; a restore refreshes
// the tiers (Rebuild).
package paymentlog

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/stripefees"
)

// Changed keeps what one payment's write changed: old is the row before it
// (nil for an insert), updated after it (nil for a delete).
func Changed(ctx context.Context, q *gen.Queries, old, updated *gen.BillingPayment) error {
	if err := refreshEarnedTiers(ctx, q, old, updated); err != nil {
		return err
	}
	if p := updated; p != nil && p.Status == "succeeded" && p.Amount > 0 && p.RefundedPaymentID == nil && p.MoneyMovement == "rail" &&
		(old == nil || old.Status != p.Status) {
		data, err := json.Marshal(billing.PaymentSettledEvent{PaymentID: billing.PaymentID(p.ID), CustomerID: billing.CustomerID(p.CustomerID),
			InvoiceID: (*billing.InvoiceID)(p.InvoiceID), SubscriptionID: (*billing.SubscriptionID)(p.SubscriptionID),
			CheckoutSessionID: (*billing.CheckoutSessionID)(p.CheckoutSessionID), Amount: p.Amount, Currency: catalog.Currency(p.Currency)})
		if err != nil {
			return err
		}
		amount, currency := p.Amount, p.Currency
		if err := hostevents.Record(ctx, q, hostevents.Fact{MerchantID: p.MerchantID, EventType: "payment.settled", SubjectType: "payment",
			SubjectID: p.ID, PaymentID: &p.ID, Amount: &amount, Currency: &currency, OccurredAt: p.PurchasedAt, Data: data, DedupeKey: "payment:" + p.ID.String()}); err != nil {
			return fmt.Errorf("paymentlog: payment.settled: %w", err)
		}
	}
	return stripefees.PaymentChanged(ctx, q, old, updated)
}

func merchantOf(old, updated *gen.BillingPayment) uuid.UUID {
	if updated != nil {
		return updated.MerchantID
	}
	if old != nil {
		return old.MerchantID
	}
	return uuid.Nil
}

// receiptChannel is a payment whose money the books receive: taken at a rail
// on a PSP, or recorded by the merchant (books.ReceiptOf).
func receiptChannel(p gen.BillingPayment) bool {
	return p.Channel == "manual" || p.MoneyMovement == "rail" && p.PspID != nil
}

// receipt is a settled positive charge the books received.
func receipt(p gen.BillingPayment) bool {
	return p.ReversalKind == nil && p.Amount > 0 && (p.Status == "succeeded" || p.Status == "refunded") && receiptChannel(p)
}

// paid is one payment's part in its customer's paid totals: a settled
// receipt's amount, and its purchase as a first payment; a settled refund,
// chargeback or won dispute of a receipt's signed amount.
type paid struct {
	customer uuid.UUID
	currency string
	amount   int64
	first    *time.Time
}

func paidPart(p gen.BillingPayment, originReceipt bool) (paid, bool) {
	if p.DeletedAt != nil {
		return paid{}, false
	}
	if receipt(p) {
		at := p.PurchasedAt
		return paid{p.CustomerID, p.Currency, p.Amount, &at}, true
	}
	if p.ReversalKind != nil && p.Status == "succeeded" && p.Amount != 0 && originReceipt {
		return paid{p.CustomerID, p.Currency, p.Amount, nil}, true
	}
	return paid{}, false
}

// refreshEarnedTiers evaluates the accounts whose payment inputs changed.
func refreshEarnedTiers(ctx context.Context, q *gen.Queries, old, updated *gen.BillingPayment) error {
	origins := map[uuid.UUID]bool{}
	var ids []uuid.UUID
	for _, p := range []*gen.BillingPayment{old, updated} {
		if p != nil && p.ReversalKind != nil && p.RefundedPaymentID != nil {
			ids = append(ids, *p.RefundedPaymentID)
		}
	}
	if len(ids) > 0 {
		rows, err := q.GetPaymentsAnyState(ctx, gen.GetPaymentsAnyStateParams{MerchantID: merchantOf(old, updated), Ids: ids})
		if err != nil {
			return fmt.Errorf("paymentlog: read the reversed payment: %w", err)
		}
		for _, o := range rows {
			origins[o.ID] = receiptChannel(o)
		}
	}
	part := func(p *gen.BillingPayment) (paid, bool) {
		if p == nil {
			return paid{}, false
		}
		var origin bool
		if p.RefundedPaymentID != nil {
			origin = origins[*p.RefundedPaymentID]
		}
		return paidPart(*p, origin)
	}
	before, had := part(old)
	after, has := part(updated)
	if had == has && (!had || before.customer == after.customer && before.currency == after.currency && before.amount == after.amount &&
		(before.first == nil) == (after.first == nil) && (before.first == nil || before.first.Equal(*after.first))) {
		return nil
	}
	payment := updated
	if payment == nil {
		payment = old
	}
	u, err := merchantconfig.PrepareTierUpdate(ctx, q, payment.MerchantID, db.BusinessTimeOf(q, payment.PurchasedAt))
	if err != nil {
		return err
	}
	var accounts []merchantconfig.TierAccount
	if had && (!has || before.customer != after.customer || before.currency != after.currency) {
		accounts = append(accounts, merchantconfig.TierAccount{CustomerID: before.customer, Currency: before.currency})
	}
	if has {
		accounts = append(accounts, merchantconfig.TierAccount{CustomerID: after.customer, Currency: after.currency})
	}
	return u.Refresh(ctx, accounts)
}

// rebuildPage is how many rows Rebuild reads at a time.
const rebuildPage = 1000

// Rebuild restores a merchant's derived tiers from its payments.
func Rebuild(ctx context.Context, q *gen.Queries, merchant uuid.UUID, now time.Time) error {
	accounts := map[string]merchantconfig.TierAccount{}
	var after uuid.UUID
	for {
		page, err := q.ListPaymentsAfter(ctx, gen.ListPaymentsAfterParams{MerchantID: merchant, AfterID: after, RowLimit: rebuildPage})
		if err != nil {
			return fmt.Errorf("paymentlog: read payments: %w", err)
		}
		var ids []uuid.UUID
		for _, p := range page {
			if p.ReversalKind != nil && p.RefundedPaymentID != nil {
				ids = append(ids, *p.RefundedPaymentID)
			}
		}
		origins := map[uuid.UUID]bool{}
		if len(ids) > 0 {
			rows, err := q.GetPaymentsAnyState(ctx, gen.GetPaymentsAnyStateParams{MerchantID: merchant, Ids: ids})
			if err != nil {
				return fmt.Errorf("paymentlog: read reversed payments: %w", err)
			}
			for _, o := range rows {
				origins[o.ID] = receiptChannel(o)
			}
		}
		for _, p := range page {
			var origin bool
			if p.RefundedPaymentID != nil {
				origin = origins[*p.RefundedPaymentID]
			}
			if part, ok := paidPart(p, origin); ok {
				k := part.customer.String() + "/" + part.currency
				accounts[k] = merchantconfig.TierAccount{CustomerID: part.customer, Currency: part.currency}
			}
		}
		if len(page) < rebuildPage {
			break
		}
		after = page[len(page)-1].ID
	}
	if len(accounts) != 0 {
		u, err := merchantconfig.PrepareTierUpdate(ctx, q, merchant, now)
		if err != nil {
			return err
		}
		ordered := make([]merchantconfig.TierAccount, 0, len(accounts))
		for _, key := range slices.Sorted(maps.Keys(accounts)) {
			ordered = append(ordered, accounts[key])
		}
		return u.Refresh(ctx, ordered)
	}
	return nil
}

// ChangedFrom keeps what a write changed of payment id as it now stands, the
// row before it being this one with prior applied: for a write that returned
// only the values it replaced.
func ChangedFrom(ctx context.Context, q *gen.Queries, merchant, id uuid.UUID, prior func(*gen.BillingPayment)) error {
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
	return Changed(ctx, q, &old, &updated)
}

// Inserted keeps what inserting payment id changed.
func Inserted(ctx context.Context, q *gen.Queries, merchant, id uuid.UUID) error {
	rows, err := q.GetPaymentsAnyState(ctx, gen.GetPaymentsAnyStateParams{MerchantID: merchant, Ids: []uuid.UUID{id}})
	if err != nil {
		return fmt.Errorf("paymentlog: read payment %s: %w", id, err)
	}
	if len(rows) != 1 {
		return fmt.Errorf("paymentlog: payment %s is gone", id)
	}
	return Changed(ctx, q, nil, &rows[0])
}
