// Payment log helpers keep what a write of a payment changes beside it, in
// the write's transaction: the customer's earned tier and the host's
// payment.settled. Every insert, update and delete of a payment calls
// LogChanged with the row before and after; a restore refreshes the tiers
// (RebuildPaymentLog).
package payments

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
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// LogChanged keeps what one payment's write changed: old is the row before it
// (nil for an insert), updated after it (nil for a delete).
func LogChanged(ctx context.Context, q *gen.Queries, old, updated *gen.BillingPayment) error {
	if err := refreshEarnedTiers(ctx, q, old, updated); err != nil {
		return err
	}
	// A charge recorded places the provider events kept waiting for it.
	if p := updated; old == nil && p != nil && p.ReversalKind == nil && p.Channel == "rail" && p.PspID != nil {
		if err := blocks.Charged(ctx, q, p.MerchantID, *p.PspID, p.TransactionID); err != nil {
			return fmt.Errorf("paymentlog: %w", err)
		}
	}
	// The host's feed: a charge at a rail, once, as it is written. A charge is
	// written only when its money moved.
	if p := updated; old == nil && p != nil && p.ReversalKind == nil && p.Amount > 0 && p.Channel == "rail" {
		data, err := json.Marshal(billing.PaymentSettledEvent{PaymentID: billing.PaymentID(p.ID), CustomerID: billing.CustomerID(p.CustomerID),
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
	return nil
}

// receipt is a positive charge: money the books received.
func receipt(p gen.BillingPayment) bool {
	return p.ReversalKind == nil && p.Amount > 0
}

// paid is one payment's part in its customer's paid totals: a receipt's
// amount, and its purchase as a first payment; a settled refund, chargeback
// or won dispute's signed amount.
type paid struct {
	customer uuid.UUID
	currency string
	amount   int64
	first    *time.Time
}

func paidPart(p gen.BillingPayment) (paid, bool) {
	if p.DeletedAt != nil {
		return paid{}, false
	}
	if receipt(p) {
		at := p.OccurredAt
		return paid{p.CustomerID, p.Currency, p.Amount, &at}, true
	}
	if p.ReversalKind != nil && p.Status != nil && *p.Status == "succeeded" && p.Amount != 0 {
		return paid{p.CustomerID, p.Currency, p.Amount, nil}, true
	}
	return paid{}, false
}

// refreshEarnedTiers evaluates the accounts whose payment inputs changed.
func refreshEarnedTiers(ctx context.Context, q *gen.Queries, old, updated *gen.BillingPayment) error {
	part := func(p *gen.BillingPayment) (paid, bool) {
		if p == nil {
			return paid{}, false
		}
		return paidPart(*p)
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
	u, err := merchantconfig.PrepareTierUpdate(ctx, q, payment.MerchantID, db.BusinessTimeOf(q, payment.OccurredAt))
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

// rebuildPage is how many rows RebuildPaymentLog reads at a time.
const rebuildPage = 1000

// RebuildPaymentLog restores a merchant's derived tiers from its payments.
func RebuildPaymentLog(ctx context.Context, q *gen.Queries, merchant uuid.UUID, now time.Time) error {
	accounts := map[string]merchantconfig.TierAccount{}
	var after uuid.UUID
	for {
		page, err := q.ListPaymentsAfter(ctx, gen.ListPaymentsAfterParams{MerchantID: merchant, AfterID: after, RowLimit: rebuildPage})
		if err != nil {
			return fmt.Errorf("paymentlog: read payments: %w", err)
		}
		for _, p := range page {
			if part, ok := paidPart(p); ok {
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
