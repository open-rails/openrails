// Package paymentlog keeps what a write of a payment, dispute or fraud report
// changes beside it, in the write's transaction: the customer's paid totals
// (customer_paid_totals, including the earned tier), the card PSP's network
// activity (network_activity_daily), the host's payment.settled and the
// Stripe fee reads (stripefees). Every
// insert, update and delete of those rows calls it with the row before and
// after; a restore rebuilds both tables (Rebuild).
package paymentlog

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/stripefees"
)

// Changed keeps what one payment's write changed: old is the row before it
// (nil for an insert), updated after it (nil for a delete).
func Changed(ctx context.Context, q *gen.Queries, old, updated *gen.BillingPayment) error {
	if err := paidTotals(ctx, q, old, updated); err != nil {
		return err
	}
	a := activity{}
	for _, side := range []struct {
		p    *gen.BillingPayment
		sign int64
	}{{old, -1}, {updated, 1}} {
		if err := a.payment(side.p, side.sign); err != nil {
			return err
		}
	}
	if err := a.write(ctx, q, merchantOf(old, updated)); err != nil {
		return err
	}
	if p := updated; p != nil && p.Status == "succeeded" && p.Amount > 0 && p.RefundedPaymentID == nil && p.MoneyMovement == "rail" &&
		(old == nil || old.Status != p.Status) {
		amount, currency := p.Amount, p.Currency
		if err := hostevents.Record(ctx, q, hostevents.Fact{MerchantID: p.MerchantID, EventType: "payment.settled", SubjectType: "payment",
			SubjectID: p.ID, PaymentID: &p.ID, Amount: &amount, Currency: &currency, OccurredAt: p.PurchasedAt, DedupeKey: "payment:" + p.ID.String()}); err != nil {
			return fmt.Errorf("paymentlog: payment.settled: %w", err)
		}
	}
	return stripefees.PaymentChanged(ctx, q, old, updated)
}

// DisputeChanged keeps what one dispute's write changed.
func DisputeChanged(ctx context.Context, q *gen.Queries, old, updated *gen.BillingDispute) error {
	a := activity{}
	merchant := uuid.Nil
	for _, side := range []struct {
		d    *gen.BillingDispute
		sign int64
	}{{old, -1}, {updated, 1}} {
		if side.d == nil {
			continue
		}
		merchant = side.d.MerchantID
		if err := a.dispute(*side.d, side.sign); err != nil {
			return err
		}
	}
	if err := a.write(ctx, q, merchant); err != nil {
		return err
	}
	return stripefees.DisputeChanged(ctx, q, old, updated)
}

// FraudReportChanged keeps what one fraud report's write changed.
func FraudReportChanged(ctx context.Context, q *gen.Queries, old, updated *gen.BillingFraudReport) error {
	a := activity{}
	merchant := uuid.Nil
	for _, side := range []struct {
		f    *gen.BillingFraudReport
		sign int64
	}{{old, -1}, {updated, 1}} {
		if side.f == nil {
			continue
		}
		merchant = side.f.MerchantID
		a.fraudReport(*side.f, side.sign)
	}
	return a.write(ctx, q, merchant)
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

// paidTotals moves the customer's paid totals by what the write changed. A
// receipt that stops counting hands first_paid_at to the earliest left.
func paidTotals(ctx context.Context, q *gen.Queries, old, updated *gen.BillingPayment) error {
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
	if had {
		if err := q.AddCustomerPaidTotal(ctx, gen.AddCustomerPaidTotalParams{MerchantID: old.MerchantID, CustomerID: before.customer, Currency: before.currency, Amount: -before.amount}); err != nil {
			return fmt.Errorf("paymentlog: paid totals: %w", err)
		}
		if before.first != nil {
			if err := q.ResetCustomerFirstPaid(ctx, gen.ResetCustomerFirstPaidParams{MerchantID: old.MerchantID, CustomerID: before.customer, Currency: before.currency, PurchasedAt: *before.first}); err != nil {
				return fmt.Errorf("paymentlog: first payment: %w", err)
			}
		}
	}
	if has {
		if err := q.AddCustomerPaidTotal(ctx, gen.AddCustomerPaidTotalParams{MerchantID: updated.MerchantID, CustomerID: after.customer, Currency: after.currency, Amount: after.amount, FirstPaidAt: after.first}); err != nil {
			return fmt.Errorf("paymentlog: paid totals: %w", err)
		}
	}
	if had && (!has || before.customer != after.customer || before.currency != after.currency) {
		if err := u.Refresh(ctx, before.customer, before.currency); err != nil {
			return err
		}
	}
	if has {
		return u.Refresh(ctx, after.customer, after.currency)
	}
	return nil
}

// dayKey is one network_activity_daily row.
type dayKey struct {
	psp           uuid.UUID
	rail, network string
	currency      string
	day           time.Time
}

// counts is a day's measures: sales, refunds, chargebacks, fraud
// chargebacks and fraud reports, each a count and an amount.
type counts [10]int64

const (
	sale = iota * 2
	refund
	chargeback
	fraudChargeback
	fraudReport
)

// activity is what writes move of card PSPs' days.
type activity map[dayKey]*counts

func (a activity) add(k dayKey, measure int, sign, amount int64) {
	k.day = time.Date(k.day.UTC().Year(), k.day.UTC().Month(), k.day.UTC().Day(), 0, 0, 0, 0, time.UTC)
	c, ok := a[k]
	if !ok {
		c = &counts{}
		a[k] = c
	}
	c[measure] += sign
	c[measure+1] += sign * amount
}

// payment counts a settled card sale and a succeeded refund on their own
// day; a deleted row counts nothing.
func (a activity) payment(p *gen.BillingPayment, sign int64) error {
	if p == nil || p.Channel != "rail" || p.Rail == nil || p.DeletedAt != nil || !slices.Contains([]string{"nmi", "stripe", "ccbill"}, *p.Rail) {
		return nil
	}
	measure := -1
	switch {
	case p.ReversalKind == nil && p.MoneyMovement == "rail" && p.Amount > 0 && (p.Status == "succeeded" || p.Status == "refunded"):
		measure = sale
	case p.ReversalKind != nil && *p.ReversalKind == "refund" && p.Status == "succeeded":
		measure = refund
	}
	if measure < 0 {
		return nil
	}
	if p.PspID == nil {
		return fmt.Errorf("paymentlog: card payment %s names no PSP", p.ID)
	}
	brand := ""
	if p.CardBrand != nil {
		brand = *p.CardBrand
	}
	amount := p.Amount
	if amount < 0 {
		amount = -amount
	}
	a.add(dayKey{*p.PspID, *p.Rail, string(disputerules.Network(brand)), p.Currency, p.PurchasedAt}, measure, sign, amount)
	return nil
}

// dispute counts a chargeback on its day, and again as a fraud chargeback
// when its reason is fraud or unrecognized.
func (a activity) dispute(d gen.BillingDispute, sign int64) error {
	if d.Kind != "chargeback" {
		return nil
	}
	if d.ChargebackAt == nil {
		return fmt.Errorf("paymentlog: chargeback %s has no chargeback_at", d.ID)
	}
	var currency string
	var amount int64
	if d.Currency != nil {
		currency = *d.Currency
	}
	if d.Amount != nil {
		amount = *d.Amount
	}
	k := dayKey{d.PspID, d.Rail, d.Network, currency, *d.ChargebackAt}
	a.add(k, chargeback, sign, amount)
	if d.Reason == "fraud" || d.Reason == "unrecognized" {
		a.add(k, fraudChargeback, sign, amount)
	}
	return nil
}

// fraudReport counts an issuer's fraud report on its day.
func (a activity) fraudReport(f gen.BillingFraudReport, sign int64) {
	a.add(dayKey{f.PspID, f.Rail, f.Network, f.Currency, f.ReportedAt}, fraudReport, sign, f.Amount)
}

type dayRow struct {
	PspID                 uuid.UUID `json:"psp_id"`
	Rail                  string    `json:"rail"`
	Network               string    `json:"network"`
	Currency              string    `json:"currency"`
	DayAt                 time.Time `json:"day_at"`
	Sales                 int64     `json:"sales"`
	SalesAmount           int64     `json:"sales_amount"`
	Refunds               int64     `json:"refunds"`
	RefundAmount          int64     `json:"refund_amount"`
	Chargebacks           int64     `json:"chargebacks"`
	ChargebackAmount      int64     `json:"chargeback_amount"`
	FraudChargebacks      int64     `json:"fraud_chargebacks"`
	FraudChargebackAmount int64     `json:"fraud_chargeback_amount"`
	FraudReports          int64     `json:"fraud_reports"`
	FraudReportAmount     int64     `json:"fraud_report_amount"`
}

// write folds the days a write moved, each locked in key order; a day it
// moved by nothing is left alone.
func (a activity) write(ctx context.Context, q *gen.Queries, merchant uuid.UUID) error {
	var rows []dayRow
	for _, k := range slices.SortedFunc(maps.Keys(a), func(x, y dayKey) int {
		return cmp.Or(bytes.Compare(x.psp[:], y.psp[:]), strings.Compare(x.network, y.network), strings.Compare(x.currency, y.currency), x.day.Compare(y.day))
	}) {
		c := a[k]
		if *c == (counts{}) {
			continue
		}
		rows = append(rows, dayRow{k.psp, k.rail, k.network, k.currency, k.day, c[0], c[1], c[2], c[3], c[4], c[5], c[6], c[7], c[8], c[9]})
	}
	if len(rows) == 0 {
		return nil
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	if err := q.AddNetworkActivity(ctx, gen.AddNetworkActivityParams{MerchantID: merchant, Days: raw}); err != nil {
		return fmt.Errorf("paymentlog: network activity: %w", err)
	}
	return nil
}

// rebuildPage is how many rows Rebuild reads at a time.
const rebuildPage = 1000

// Rebuild writes a restored merchant's paid totals and network activity from
// its payments, disputes and fraud reports: the archive carries neither.
func Rebuild(ctx context.Context, q *gen.Queries, merchant uuid.UUID, now time.Time) error {
	totals := map[string]*paid{}
	a := activity{}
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
				t, seen := totals[k]
				if !seen {
					t = &paid{customer: part.customer, currency: part.currency}
					totals[k] = t
				}
				t.amount += part.amount
				if part.first != nil && (t.first == nil || part.first.Before(*t.first)) {
					t.first = part.first
				}
			}
			if err := a.payment(&p, 1); err != nil {
				return err
			}
		}
		if len(page) < rebuildPage {
			break
		}
		after = page[len(page)-1].ID
	}
	if len(totals) != 0 {
		u, err := merchantconfig.PrepareTierUpdate(ctx, q, merchant, now)
		if err != nil {
			return err
		}
		for _, key := range slices.Sorted(maps.Keys(totals)) {
			t := totals[key]
			if err := q.AddCustomerPaidTotal(ctx, gen.AddCustomerPaidTotalParams{MerchantID: merchant, CustomerID: t.customer, Currency: t.currency, Amount: t.amount, FirstPaidAt: t.first}); err != nil {
				return fmt.Errorf("paymentlog: paid totals: %w", err)
			}
			if err := u.Refresh(ctx, t.customer, t.currency); err != nil {
				return err
			}
		}
	}

	for after = uuid.Nil; ; {
		page, err := q.ListDisputesAfter(ctx, gen.ListDisputesAfterParams{MerchantID: merchant, AfterID: after, RowLimit: rebuildPage})
		if err != nil {
			return fmt.Errorf("paymentlog: read disputes: %w", err)
		}
		for _, d := range page {
			if err := a.dispute(d, 1); err != nil {
				return err
			}
		}
		if len(page) < rebuildPage {
			break
		}
		after = page[len(page)-1].ID
	}
	for after = uuid.Nil; ; {
		page, err := q.ListFraudReportsAfter(ctx, gen.ListFraudReportsAfterParams{MerchantID: merchant, AfterID: after, RowLimit: rebuildPage})
		if err != nil {
			return fmt.Errorf("paymentlog: read fraud reports: %w", err)
		}
		for _, f := range page {
			a.fraudReport(f, 1)
		}
		if len(page) < rebuildPage {
			break
		}
		after = page[len(page)-1].ID
	}
	return a.write(ctx, q, merchant)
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
