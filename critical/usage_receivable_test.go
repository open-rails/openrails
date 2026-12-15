//go:build integration

package critical_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
)

// TestUsageReceivable is usage owed: what a customer owes beyond its wallet,
// its usage invoices' due, stored as its receivable and read as the
// usage_receivable balance; usage revenue as it accrued, and a usage
// payment's reversals.
func TestUsageReceivable(t *testing.T) {
	t.Run("OR-J40-S20/usage-beyond-the-balance-is-receivable-collected-by-card-and-by-remittance", func(t *testing.T) {
		t.Run("card", func(t *testing.T) {
			a, customer, _, _ := cardCollectedUsage(t)
			w := a.world
			require.EqualValues(t, 30_000_000, parseUSD(t, oneUsageInvoice(t, a, customer).Total), "billed as it posted")
			require.Equal(t, []int64{30_000_000}, usageSettlements(t, w), "collected by the card")
			owedIsReceivable(t, a, customer, 0)
			require.Equal(t, map[string]int64{"usage_revenue": 30_000_000}, revenueIn(t, a.alpha, window(w), "USD"))
			require.Zero(t, held(t, a.alpha, "usage_receivable", "USD", window(w)))
			booksAudited(t, w)
		})
		t.Run("remittance", func(t *testing.T) {
			a, customer, invoice := openUsageInvoice(t)
			w := a.world
			owedIsReceivable(t, a, customer, 30_000_000)
			remit(t, a, invoice, 10_000_000, "bank-part")
			owedIsReceivable(t, a, customer, 20_000_000)
			remit(t, a, invoice, 20_000_000, "bank-rest")
			owedIsReceivable(t, a, customer, 0)
			require.Equal(t, billing.InvoicePaid, oneUsageInvoice(t, a, customer).Status)
			require.Equal(t, []int64{10_000_000, 20_000_000}, usageSettlements(t, w))
			require.Equal(t, map[string]int64{"usage_revenue": 30_000_000}, revenueIn(t, a.alpha, window(w), "USD"))
			require.Zero(t, held(t, a.alpha, "usage_receivable", "USD", window(w)))
			booksAudited(t, w)
		})
	})
	t.Run("OR-J40-S21/a-waiver-and-an-uncollectible-invoice-collected-or-waived", func(t *testing.T) {
		t.Run("waived", func(t *testing.T) {
			a, customer, invoice := openUsageInvoice(t)
			w := a.world
			_, err := invoke[*billing.Invoice](t.Context(), a.alpha, "WaiveInvoiceBalance", invoice)
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 0)
			require.Equal(t, []int64{30_000_000}, writtenOff(t, w), "the waiver writes what was due off")
			require.Equal(t, map[string]int64{"usage_revenue": 30_000_000, "revenue_adjustments": -30_000_000}, revenueIn(t, a.alpha, window(w), "USD"))
			require.Zero(t, held(t, a.alpha, "usage_receivable", "USD", window(w)))
			booksAudited(t, w)
		})
		t.Run("uncollectible-then-collected", func(t *testing.T) {
			a, customer, invoice := openUsageInvoice(t)
			w := a.world
			_, err := invoke[*billing.Invoice](t.Context(), a.alpha, "MarkInvoiceUncollectible", invoice)
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 30_000_000)
			require.Equal(t, map[string]int64{"usage_revenue": 30_000_000}, revenueIn(t, a.alpha, window(w), "USD"), "uncollectible is no revenue change")
			remit(t, a, invoice, 10_000_000, "bank-late-part")
			owedIsReceivable(t, a, customer, 20_000_000)
			remit(t, a, invoice, 20_000_000, "bank-late-rest")
			owedIsReceivable(t, a, customer, 0)
			require.Equal(t, map[string]int64{"usage_revenue": 30_000_000}, revenueIn(t, a.alpha, window(w), "USD"), "collected, no bad debt stands")
			booksAudited(t, w)
		})
		t.Run("uncollectible-then-waived", func(t *testing.T) {
			a, customer, invoice := openUsageInvoice(t)
			w := a.world
			_, err := invoke[*billing.Invoice](t.Context(), a.alpha, "MarkInvoiceUncollectible", invoice)
			require.NoError(t, err)
			_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "WaiveInvoiceBalance", invoice)
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 0)
			require.Equal(t, map[string]int64{"usage_revenue": 30_000_000, "revenue_adjustments": -30_000_000}, revenueIn(t, a.alpha, window(w), "USD"),
				"the write-off takes the revenue back when it is waived")
			require.Zero(t, netRevenueIn(t, a.alpha, window(w), "USD"), "accrued, then given up")
			require.Zero(t, held(t, a.alpha, "usage_receivable", "USD", window(w)))
			booksAudited(t, w)
		})
	})
	t.Run("OR-J40-S22/units-owed-equal-the-receivable-after-every-path", func(t *testing.T) {
		t.Run("invoiced", func(t *testing.T) {
			a, _, customer := usageBillingWorldAt(t, true, 11*time.Hour)
			w := a.world
			oneUsage(t, a.alpha, usageInput(customer, "every-path", 1))
			a.clock.Advance(time.Second)
			_, err := a.alpha.UsageSessions().Start(t.Context(), billing.StartUsageSessionParams{Reference: "every-path", CustomerID: customer, Currency: "USD", RatePerHour: decUSD(360_000)})
			require.NoError(t, err)
			fleet := quietFleet(t, w)
			a.clock.Advance(12*time.Hour + 10*time.Second)
			_, err = a.alpha.UsageSessions().Stop(t.Context(), "every-path", billing.StopUsageSessionParams{})
			require.NoError(t, err)
			// $10.00 of usage and the running charge's 12 h 10 s at $0.36 an
			// hour post at the bill date, as the period's invoice bills them.
			toBillDate(w)
			runUsageDue(t, fleet)
			invoice := oneUsageInvoice(t, a, customer)
			require.EqualValues(t, 14_321_000, parseUSD(t, invoice.Total))
			owedIsReceivable(t, a, customer, 14_321_000)
			remit(t, a, invoice.ID, 4_321_000, "every-path-part")
			owedIsReceivable(t, a, customer, 10_000_000)
			// Credit in a unit repays none of it.
			_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(5_000_000), Source: "critical", SourceID: "every-path-gift"}})
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 10_000_000)
			_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "MarkInvoiceUncollectible", invoice.ID)
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 10_000_000)
			remit(t, a, invoice.ID, 2_000_000, "every-path-late")
			owedIsReceivable(t, a, customer, 8_000_000)
			_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "WaiveInvoiceBalance", invoice.ID)
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 0)
			require.Equal(t, map[string]int64{"usage_revenue": 14_321_000, "revenue_adjustments": -8_000_000}, revenueIn(t, a.alpha, window(w), "USD"),
				"$8 was waived")
			require.EqualValues(t, 6_321_000, netRevenueIn(t, a.alpha, window(w), "USD"), "$14.321 accrued, $8 of it waived")
			booksAudited(t, w)
		})
		t.Run("charged-back", func(t *testing.T) {
			// A chargeback reopens the debt; with no further usage it is billed
			// at once and collected again.
			a, customer, payment, fleet := cardCollectedUsage(t)
			w := a.world
			owedIsReceivable(t, a, customer, 0)
			ctx, service := paymentService(t, w)
			// A partial chargeback, under the $1.00 minimum invoice.
			_, err := service.Refund(ctx, payment.UUID(), "every-path-chargeback", 500_000, payments.ReversalChargeback)
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 500_000)
			runUsageDue(t, fleet)
			eventually(t, func() bool {
				rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
				return err == nil && len(rows.Items) == 2 && rows.Items[0].Status == billing.InvoicePaid && rows.Items[1].Status == billing.InvoicePaid
			}, 15*time.Second, 20*time.Millisecond, "the reopened debt is billed and collected")
			reopened := usageInvoiceTotalling(t, a, customer, 500_000)
			require.Equal(t, map[string]int64{"chargeback": 500_000}, usageLines(reopened), "billed on its own line")
			logged, _ := billedOwed(t, w, reopened.ID)
			require.Equal(t, logged, usageLines(reopened), "the reopened owed the log holds")
			owedIsReceivable(t, a, customer, 0)
			require.Equal(t, map[string]int64{"usage_revenue": 30_000_000}, revenueIn(t, a.alpha, window(w), "USD"), "a reopened debt is no new revenue")
			booksAudited(t, w)
		})
		t.Run("terms-withdrawn", func(t *testing.T) {
			// The merchant stops billing usage in dollars; the reopened debt
			// needs no usage terms and is billed at once still.
			a, customer, payment, _ := cardCollectedUsage(t)
			w := a.world
			alpha := cfgMerchant(w.cfg, "alpha")
			alpha.UsageBilling = &billing.UsageBillingSettings{BillingDay: 25, Currencies: []billing.UsageBillingCurrency{{Currency: "EUR", CreditLimit: decIn(30_000_000, "EUR"), MinimumInvoiceAmount: decIn(1_000_000, "EUR")}}}
			setCfgMerchant(&w.cfg, "alpha", alpha)
			ctx, service := paymentService(t, w)
			_, err := service.Refund(ctx, payment.UUID(), "terms-chargeback", 500_000, payments.ReversalChargeback)
			require.NoError(t, err)
			reopened := chargebackInvoice(t, a, customer)
			require.EqualValues(t, 500_000, parseUSD(t, reopened.Total), "the reopened debt is billed without usage terms")
			require.Equal(t, billing.InvoiceOpen, reopened.Status)
			require.Len(t, usageInvoices(t, a.alpha, customer), 2)
			database := configuredDB(t, w)
			billed, err := ledger.NewService(database, checkout.NewCollector(checkout.Deps{DB: database, Clock: w.clock}).CanCollectUsage, w.clock).BillDueUsageAccount(ctx, customer.UUID(), "USD", w.clock.Now())
			require.NoError(t, err)
			require.False(t, billed, "nothing is left to bill")
		})
	})
	t.Run("OR-J40-S28/a-chargeback-of-a-usage-payment-reopens-owed-and-its-won-dispute-refunds-what-the-customer-paid-again", func(t *testing.T) {
		a, customer, payment, fleet := surplusCollectedUsage(t)
		w := a.world

		// The network takes the whole $14.33 back: the owed is reopened, the
		// rounding the charge kept is a loss, and nothing leaves unapplied cash.
		ctx, service := paymentService(t, w)
		chargeback, err := service.Refund(ctx, payment.UUID(), "surplus-chargeback", 14_330_000, payments.ReversalChargeback)
		require.NoError(t, err)
		owedIsReceivable(t, a, customer, 14_321_000)
		require.Equal(t, []int64{14_321_000}, reopenedDebt(t, w))
		require.EqualValues(t, -9_000, revenueIn(t, a.alpha, window(w), "USD")["chargebacks"], "the change is the chargeback's loss")
		// The invoice stays as it was paid; the reopened debt is billed at
		// once, on an invoice of its own.
		invoices := usageInvoices(t, a.alpha, customer)
		require.Len(t, invoices, 2)
		reopened := chargebackInvoice(t, a, customer)
		require.Equal(t, [2]any{int64(14_321_000), billing.InvoiceOpen}, [2]any{parseUSD(t, reopened.Total), reopened.Status})
		for _, invoice := range invoices {
			if invoice.ID != reopened.ID {
				require.Equal(t, billing.InvoicePaid, invoice.Status, "the invoice stays as it was paid")
			}
		}
		// Replayed, the chargeback reopens nothing more.
		_, err = service.Refund(ctx, payment.UUID(), "surplus-chargeback", 14_330_000, payments.ReversalChargeback)
		require.NoError(t, err)
		owedIsReceivable(t, a, customer, 14_321_000)
		require.Len(t, usageInvoices(t, a.alpha, customer), 2)

		// The card pays the reopened debt again.
		runUsageDue(t, fleet)
		eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			return err == nil && len(rows.Items) == 2 && rows.Items[0].Status == billing.InvoicePaid && rows.Items[1].Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond)
		owedIsReceivable(t, a, customer, 0)

		// Then the dispute is won: the chargeback's $0.009 loss comes back
		// first, and the customer, having paid twice, is refunded the other
		// $14.321 on the first charge: $14.32, the rounding staying with it.
		win(t, w, service, payment, chargeback.ID, 14_330_000, "surplus-won")
		owedIsReceivable(t, a, customer, 0)
		require.Equal(t, []int64{14_321_000}, reopenedDebt(t, w), "nothing is owed again")
		require.Equal(t, []int64{14_320_000}, overpaymentRefunds(t, w, customer), "refunded through the rail")
		noGrants(t, a.alpha, customer)
		require.Equal(t, map[string]int64{"usage_revenue": 14_321_000}, revenueIn(t, a.alpha, window(w), "USD"), "the loss given back; paying twice is refunded, not revenue")
		require.Zero(t, held(t, a.alpha, "usage_receivable", "USD", window(w)))
		booksAudited(t, w)
	})
	t.Run("OR-J40-S67/a-usage-invoices-lines-are-the-owed-log-by-source", usageLinesAreTheOwedLog)
	t.Run("OR-J40-S68/usage-settled-after-its-periods-invoice-is-billed-by-the-next-once", lateUsageBilledNextOnce)
	t.Run("OR-J40-S29/a-voluntary-refund-of-a-usage-payment-leaves-owed-settled", func(t *testing.T) {
		t.Run("refunds", func(t *testing.T) {
			a, customer, payment, _ := cardCollectedUsage(t)
			armDestructive(t, a, true)
			w := a.world
			refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Goodwill"}, openrails.WithIdempotencyKey("usage-goodwill"))
			require.NoError(t, err)
			require.Equal(t, billing.PaymentSucceeded, refund.Status)
			ctx, service := paymentService(t, w)
			_, err = service.RecordObservedRefund(ctx, payment.UUID(), "usage-observed-refund", 5_000_000, payments.ReversalRefund, w.clock.Now(), nil)
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 0)
			require.Empty(t, reopenedDebt(t, w))
			require.Equal(t, billing.InvoicePaid, oneUsageInvoice(t, a, customer).Status)
			require.Equal(t, map[string]int64{"usage_revenue": 30_000_000, "refunds": -15_000_000}, revenueIn(t, a.alpha, window(w), "USD"))
			booksAudited(t, w)
		})
		t.Run("refund-then-chargeback", func(t *testing.T) {
			// $5.00 of the $14.33 is refunded, then the network takes the
			// other $9.33: only the $9.321 of owed the refund left is owed
			// again; the change is a loss.
			a, customer, payment, _ := surplusCollectedUsage(t)
			armDestructive(t, a, true)
			w := a.world
			refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(5_000_000), Reason: "Goodwill"}, openrails.WithIdempotencyKey("surplus-goodwill"))
			require.NoError(t, err)
			require.Equal(t, billing.PaymentSucceeded, refund.Status)
			ctx, service := paymentService(t, w)
			_, err = service.Refund(ctx, payment.UUID(), "after-refund-chargeback", 9_330_000, payments.ReversalChargeback)
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 9_321_000)
			require.Equal(t, []int64{9_321_000}, reopenedDebt(t, w))
			require.Equal(t, map[string]int64{"usage_revenue": 14_321_000, "refunds": -5_000_000, "chargebacks": -9_000}, revenueIn(t, a.alpha, window(w), "USD"))
			require.EqualValues(t, 9_321_000, held(t, a.alpha, "usage_receivable", "USD", window(w)))
			booksAudited(t, w)
		})
		t.Run("refund-chargeback-then-won", func(t *testing.T) {
			// The dispute after the refund is won: it settles the reopened
			// $9.321 again and gives back the $0.009 loss; nothing is left to
			// refund.
			a, customer, payment, _ := surplusCollectedUsage(t)
			armDestructive(t, a, true)
			w := a.world
			_, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(5_000_000), Reason: "Goodwill"}, openrails.WithIdempotencyKey("won-goodwill"))
			require.NoError(t, err)
			ctx, service := paymentService(t, w)
			chargeback, err := service.Refund(ctx, payment.UUID(), "won-chargeback", 9_330_000, payments.ReversalChargeback)
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 9_321_000)
			win(t, w, service, payment, chargeback.ID, 9_330_000, "won-recovery")
			owedIsReceivable(t, a, customer, 0)
			require.Empty(t, overpaymentRefunds(t, w, customer))
			noGrants(t, a.alpha, customer)
			require.Equal(t, map[string]int64{"usage_revenue": 14_321_000, "refunds": -5_000_000}, revenueIn(t, a.alpha, window(w), "USD"))
			booksAudited(t, w)
		})
		t.Run("refund-reserved-then-chargeback-then-won", func(t *testing.T) {
			// An unsent reservation leaves settled funding intact. The debit
			// takes the $0.009 in unapplied cash and reopens $9.321 of debt.
			// The refund settles later and the win covers that reopened debt.
			a, customer, payment, _ := surplusCollectedUsage(t)
			w := a.world
			ctx, service := paymentService(t, w)
			reserved, err := service.ReserveRefund(ctx, payment.UUID(), "reserved-refund", 5_000_000, billing.RefundRequestedByCustomer, nil)
			require.NoError(t, err)
			w.clock.Advance(time.Second)
			chargeback, err := service.Refund(ctx, payment.UUID(), "reserved-chargeback", 9_330_000, payments.ReversalChargeback)
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 9_321_000)
			require.Equal(t, []int64{9_321_000}, reopenedDebt(t, w))
			w.clock.Advance(time.Second)
			_, err = service.CompleteRefundReservation(ctx, reserved.ID, "reserved-refund-settled", nil)
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 9_321_000)
			_, err = service.RecordDisputeReversal(ctx, payment.UUID(), chargeback.ID, "reserved-recovery", 9_330_000, "USD", w.clock.Now())
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 0)
			require.Equal(t, map[string]int64{"usage_revenue": 14_321_000, "refunds": -5_000_000}, revenueIn(t, a.alpha, window(w), "USD"))
			booksAudited(t, w)
		})
		t.Run("full-chargeback-after-refund-and-partial-issuer-credit", func(t *testing.T) {
			a, customer, payment, _ := cardCollectedUsage(t)
			w := a.world
			ctx, service := paymentService(t, w)
			_, err := service.RecordObservedRefund(ctx, payment.UUID(), "before-full-chargeback", 9_000_000, payments.ReversalRefund, w.clock.Now(), nil)
			require.NoError(t, err)
			w.clock.Advance(time.Second)
			debit, err := service.RecordChargeback(ctx, payment.UUID(), "full-chargeback", 30_000_000, "USD", w.clock.Now(), nil)
			require.NoError(t, err)
			require.EqualValues(t, -30_000_000, debit.Amount)
			owedIsReceivable(t, a, customer, 21_000_000)
			require.Equal(t, map[string]int64{"usage_revenue": 30_000_000, "refunds": -9_000_000}, revenueIn(t, a.alpha, window(w), "USD"))

			w.clock.Advance(time.Second)
			_, err = service.RecordDisputeReversal(ctx, payment.UUID(), debit.ID, "issuer-first-credit", 9_000_000, "USD", w.clock.Now())
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 21_000_000)
			require.Equal(t, map[string]int64{"usage_revenue": 30_000_000, "refunds": -9_000_000}, revenueIn(t, a.alpha, window(w), "USD"))
			w.clock.Advance(time.Second)
			_, err = service.RecordDisputeReversal(ctx, payment.UUID(), debit.ID, "issuer-remaining-credit", 21_000_000, "USD", w.clock.Now())
			require.NoError(t, err)
			owedIsReceivable(t, a, customer, 0)
			reopened := chargebackInvoice(t, a, customer)
			require.Equal(t, billing.InvoiceVoid, reopened.Status)
			require.Zero(t, parseUSD(t, reopened.Total), "the recovered debt was written down in full")
			require.Equal(t, map[string]int64{"usage_revenue": 30_000_000, "refunds": -9_000_000}, revenueIn(t, a.alpha, window(w), "USD"))
			booksAudited(t, w)
		})
	})
}

// usageLinesAreTheOwedLog posts two meters' usage and a running charge
// beyond the balance at the period's end: each is an owed accrual of its own
// naming the usage invoice, which bills each on the line its accrual names.
func usageLinesAreTheOwedLog(t *testing.T) {
	a, _, customer := usageBillingWorldAt(t, true, 11*time.Hour)
	w := a.world
	priceMeter(t, a.alpha, "storage", "storage", "gb", "USD", catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(3_000_000), DivideBy: 1}})
	storage := billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: "USD", EventType: "storage",
		Properties: billing.UsageProperties{"gb": 2}, Source: "critical", ID: "lines-storage"}
	settleUsage(t, a.alpha, newStream(), usageInput(customer, "lines-compute", 1), storage)
	_, err := a.alpha.UsageSessions().Start(t.Context(), billing.StartUsageSessionParams{Reference: "lines", CustomerID: customer, Currency: "USD", RatePerHour: decUSD(360_000)})
	require.NoError(t, err)
	fleet := quietFleet(t, w)
	a.clock.Advance(12*time.Hour + 10*time.Second)
	_, err = a.alpha.UsageSessions().Stop(t.Context(), "lines", billing.StopUsageSessionParams{})
	require.NoError(t, err)
	// The bill date posts all of it and bills it.
	toBillDate(w)
	runUsageDue(t, fleet)
	invoice, err := a.alpha.Invoices().Get(t.Context(), oneUsageInvoice(t, a, customer).ID)
	require.NoError(t, err)
	want := map[string]int64{"metered:compute": 10_000_000, "metered:storage": 6_000_000, "usage_session": 4_321_000}
	require.Equal(t, want, usageLines(invoice))
	logged, _ := billedOwed(t, w, invoice.ID)
	require.Equal(t, want, logged, "each line is the owed accruals that name it")
	require.EqualValues(t, 20_321_000, parseUSD(t, invoice.Total))
	owedIsReceivable(t, a, customer, 20_321_000)
	require.Equal(t, map[string]int64{"usage_revenue": 20_321_000}, revenueIn(t, a.alpha, window(w), "USD"))
}

// lateUsageBilledNextOnce: usage settled after its period's invoice issued
// is billed once, by the next period's invoice, its owed dated after the
// first's period; each invoice bills the owed that names it, and the first
// stays as it was.
func lateUsageBilledNextOnce(t *testing.T) {
	a, _, customer := usageBillingWorld(t, true)
	w := a.world
	start := a.clock.Now()
	oneUsage(t, a.alpha, usageInput(customer, "before-the-bill", 3))
	fleet := quietFleet(t, w)
	postUsageMonth(t, w, fleet)
	runUsageDue(t, fleet)
	first := oneUsageInvoice(t, a, customer)

	// Usage of the billed period, settled late, reaches the threshold: the
	// check bills it at once on the next period's invoice.
	late := usageInput(customer, "after-the-bill", 1)
	late.Timestamp = start.Add(time.Hour)
	oneUsage(t, a.alpha, late)
	runUsageDue(t, fleet)
	runUsageDue(t, fleet)
	rows := usageInvoices(t, a.alpha, customer)
	require.Len(t, rows, 2, "billed by the next invoice, and by no other")
	require.Nil(t, usageDraft(t, a.alpha, customer, "USD"))
	billed := map[billing.InvoiceID]map[string]int64{}
	for _, row := range rows {
		invoice, err := a.alpha.Invoices().Get(t.Context(), row.ID)
		require.NoError(t, err)
		logged, _ := billedOwed(t, w, invoice.ID)
		require.Equal(t, logged, usageLines(invoice), "an invoice bills the owed that names it")
		billed[invoice.ID] = logged
	}
	require.Equal(t, map[string]int64{"metered:compute": 30_000_000}, billed[first.ID], "the first invoice stays as it was")
	second := usageInvoiceTotalling(t, a, customer, 10_000_000)
	require.Equal(t, map[string]int64{"metered:compute": 10_000_000}, billed[second.ID])
	require.True(t, second.Usage.PeriodStartsAt.Equal(first.Usage.PeriodEndsAt), "the next period's invoice: %s", second.Usage.PeriodStartsAt)
	_, at := billedOwed(t, w, second.ID)
	require.False(t, at.Before(first.Usage.PeriodEndsAt), "owed after the first invoice's period: %s", at)
	owedIsReceivable(t, a, customer, 40_000_000)
}

// chargebackInvoice is the customer's issued usage invoice billing a
// chargeback's reopened owed, with its lines.
func chargebackInvoice(t *testing.T, a *authorityWorld, customer billing.CustomerID) *billing.Invoice {
	t.Helper()
	var out *billing.Invoice
	for _, row := range usageInvoices(t, a.alpha, customer) {
		invoice, err := a.alpha.Invoices().Get(t.Context(), row.ID)
		require.NoError(t, err)
		if _, ok := usageLines(invoice)["chargeback"]; ok {
			require.Nil(t, out, "one chargeback invoice")
			out = invoice
		}
	}
	require.NotNil(t, out, "a chargeback's reopened owed is billed")
	return out
}

// toBillDate moves the clock past the grace hour of the scheduled bill.
func toBillDate(w *world) { w.clock.advanceTo(billDate(w.clock.Now()).Add(time.Hour + 10*time.Second)) }

// usageInvoiceTotalling is the customer's usage invoice of total, with its lines.
func usageInvoiceTotalling(t *testing.T, a *authorityWorld, customer billing.CustomerID, total int64) *billing.Invoice {
	t.Helper()
	rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
	require.NoError(t, err)
	for _, row := range rows.Items {
		if row.Usage != nil && parseDec(t, row.Total, knownScale(string(row.Currency))) == total {
			invoice, err := a.alpha.Invoices().Get(t.Context(), row.ID)
			require.NoError(t, err)
			return invoice
		}
	}
	require.Failf(t, "no usage invoice", "of %d", total)
	return nil
}

// cardCollectedUsage is alice's $30.00 of usage beyond her balance, billed
// and collected by her saved card. configure runs as the world is built.
func cardCollectedUsage(t *testing.T, configure ...func(*world)) (*authorityWorld, billing.CustomerID, billing.PaymentID, *river.Client[pgx.Tx]) {
	t.Helper()
	a, _, customer, payment, fleet := cardCollectedUsageAt(t, configure...)
	return a, customer, payment, fleet
}

// cardCollectedUsageAt is cardCollectedUsage with its NMI gateway.
func cardCollectedUsageAt(t *testing.T, configure ...func(*world)) (*authorityWorld, *nmiJournal, billing.CustomerID, billing.PaymentID, *river.Client[pgx.Tx]) {
	t.Helper()
	a, p, customer := usageBillingWorld(t, false, configure...)
	oneUsage(t, a.alpha, usageInput(customer, "card-collected", 3))
	a.clock.Advance(time.Second)
	fleet := quietFleet(t, a.world)
	runUsageDue(t, fleet)
	eventually(t, func() bool {
		rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
	}, 15*time.Second, 20*time.Millisecond)
	invoice := oneUsageInvoice(t, a, customer)
	require.NotNil(t, invoice.Payment.PaymentID)
	return a, p, customer, *invoice.Payment.PaymentID, fleet
}

// surplusCollectedUsage is alice's $10.00 of usage and a running charge's
// 12 h 10 s at $0.36 an hour, $14.321, billed at the bill date, which her
// card pays as $14.33: the $0.009 rounding stays with the charge.
func surplusCollectedUsage(t *testing.T) (*authorityWorld, billing.CustomerID, billing.PaymentID, *river.Client[pgx.Tx]) {
	t.Helper()
	a, p, customer := usageBillingWorldAt(t, false, 11*time.Hour)
	oneUsage(t, a.alpha, usageInput(customer, "surplus", 1))
	a.clock.Advance(time.Second)
	_, err := a.alpha.UsageSessions().Start(t.Context(), billing.StartUsageSessionParams{Reference: "surplus", CustomerID: customer, Currency: "USD", RatePerHour: decUSD(360_000)})
	require.NoError(t, err)
	fleet := quietFleet(t, a.world)
	a.clock.Advance(12*time.Hour + 10*time.Second)
	_, err = a.alpha.UsageSessions().Stop(t.Context(), "surplus", billing.StopUsageSessionParams{})
	require.NoError(t, err)
	toBillDate(a.world)
	runUsageDue(t, fleet)
	eventually(t, func() bool { return oneUsageInvoice(t, a, customer).Status == billing.InvoicePaid }, 15*time.Second, 20*time.Millisecond)
	invoice := oneUsageInvoice(t, a, customer)
	require.EqualValues(t, 14_321_000, parseUSD(t, invoice.Total))
	require.NotNil(t, invoice.Payment.PaymentID)
	p.money(t, 1, 1433)
	noGrants(t, a.alpha, customer)
	return a, customer, *invoice.Payment.PaymentID, fleet
}

// openUsageInvoice is alice's $30.00 of usage beyond her balance on an open
// usage invoice she pays by invoice.
func openUsageInvoice(t *testing.T) (*authorityWorld, billing.CustomerID, billing.InvoiceID) {
	t.Helper()
	a, _, customer := usageBillingWorld(t, true)
	oneUsage(t, a.alpha, usageInput(customer, "invoiced", 3))
	fleet := quietFleet(t, a.world)
	postUsageMonth(t, a.world, fleet)
	runUsageDue(t, fleet)
	invoice := oneUsageInvoice(t, a, customer)
	require.Equal(t, billing.InvoiceOpen, invoice.Status)
	return a, customer, invoice.ID
}

// remit records money the merchant received for a usage invoice.
func remit(t *testing.T, a *authorityWorld, invoice billing.InvoiceID, amount int64, key string) {
	t.Helper()
	_, err := invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice, Amount: decUSD(amount), TransactionID: key})
	require.NoError(t, err)
}

// owedIsReceivable checks that the customer owes amount, and the
// usage_receivable balance reads as much.
func owedIsReceivable(t *testing.T, a *authorityWorld, customer billing.CustomerID, amount int64) {
	t.Helper()
	funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, amount, owedOf(funds), "owed")
	require.Equal(t, amount, held(t, a.alpha, "usage_receivable", "USD", window(a.world)), "usage receivable")
}

// owedOf is what a wallet's customer owes in its currency: its receivable's
// amount due, none in a merchant's unit.
func owedOf(w any) int64 {
	switch v := w.(type) {
	case billing.CreditBalance:
		return owedOf(&v)
	case *billing.CreditBalance:
		if v == nil || v.Receivable == nil {
			return 0
		}
		n, err := v.Receivable.AmountDue.ParseInt64(walletScale(string(v.Currency), v.Unit))
		if err != nil {
			panic(err)
		}
		return n
	}
	panic("owedOf: not a wallet")
}

// usageSettlements are what each of alpha's usage invoice payments settled
// of what was due, in the order made.
func usageSettlements(t *testing.T, w *world) []int64 {
	t.Helper()
	return int64s(t, w, "SELECT -p.receivable_change FROM "+booksTable(w, "payments")+" p JOIN "+booksTable(w, "invoices")+
		" i ON i.merchant_id = p.merchant_id AND i.id = p.invoice_id AND i.origin = 'usage'"+
		" WHERE p.merchant_id = $1 AND p.reversal_kind IS NULL ORDER BY p.created_at, p.id")
}

// overpaymentRefunds are the overpayment refunds of the customer's payments
// at alpha, in the order reserved, whatever their status.
func overpaymentRefunds(t *testing.T, w *world, customer billing.CustomerID) []int64 {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT -amount FROM "+booksTable(w, "payments")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND refund_reason = 'overpayment' ORDER BY created_at, id", w.alpha.MerchantID().UUID(), customer.UUID())
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	require.NoError(t, err)
	return out
}

// noGrants checks the customer holds no wallet grant: nothing paid is ever
// credit.
func noGrants(t *testing.T, client *openrails.Client, customer billing.CustomerID) {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), client, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Empty(t, page.Items)
}

// writtenOff is what alpha's voided usage invoices still had due.
func writtenOff(t *testing.T, w *world) []int64 {
	t.Helper()
	return int64s(t, w, "SELECT total - amount_paid FROM "+booksTable(w, "invoices")+" WHERE merchant_id = $1 AND origin = 'usage' AND status = 'void' ORDER BY voided_at, id")
}

// reopenedDebt is what each chargeback of alpha's usage payments reopened.
func reopenedDebt(t *testing.T, w *world) []int64 {
	t.Helper()
	return int64s(t, w, "SELECT receivable_change FROM "+booksTable(w, "payments")+
		" WHERE merchant_id = $1 AND reversal_kind = 'chargeback' AND receivable_change > 0 ORDER BY created_at, id")
}

// int64s runs query with alpha's merchant id and collects its one column.
func int64s(t *testing.T, w *world, query string) []int64 {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), query, w.alpha.MerchantID().UUID())
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	require.NoError(t, err)
	return out
}

// win records a won dispute's recovery of amount of a chargeback, as the
// Stripe webhook records one, and returns its id. It is stored at its
// chargeback's instant with an id sorting before the chargeback's, as an
// imported one's may.
func win(t *testing.T, w *world, service *payments.PaymentService, payment billing.PaymentID, chargeback uuid.UUID, amount int64, key string) uuid.UUID {
	t.Helper()
	ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
	original, err := service.GetByID(ctx, payment.UUID())
	require.NoError(t, err)
	reversal, err := service.GetByID(ctx, chargeback)
	require.NoError(t, err)
	id := uuid.New()
	id[0], id[1] = 0, 0
	require.Less(t, id.String(), chargeback.String())
	kind := payments.ReversalDisputeReversal
	require.NoError(t, service.Create(ctx, &gen.BillingPayment{
		ID: id, CustomerID: original.CustomerID, InvoiceID: original.InvoiceID, RefundedPaymentID: &original.ID, Rail: original.Rail, PspID: original.PspID,
		TransactionID: key, ChargebackPaymentID: &chargeback, Amount: amount,
		Currency: original.Currency, ReversalKind: &kind, Status: new(payments.PaymentStatusSucceededValue),
		OccurredAt: reversal.OccurredAt, CreatedAt: reversal.CreatedAt,
	}))
	return id
}

// paymentService is the payments service a provider's notices record
// reversals through, bound to the world's merchant.
func paymentService(t *testing.T, w *world) (context.Context, *payments.PaymentService) {
	t.Helper()
	return merchant.WithID(t.Context(), w.alpha.MerchantID()), payments.NewPaymentService(configuredDB(t, w), w.clock)
}
