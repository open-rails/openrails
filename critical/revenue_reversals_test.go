//go:build integration

package critical_test

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/stripemock"
)

// TestRevenueReversals is journey J41's reversals: refunds, chargebacks and
// won disputes of the money that funds a paid line, read as revenue.
func TestRevenueReversals(t *testing.T) {
	t.Run("OR-J41-S18/a-partial-refund-while-service-runs-is-a-price-reduction-with-catch-up", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC), 1)
		y := start.Year()
		end := start.AddDate(0, 1, 0)
		a, provider := newPaymentWorld(t, atClock(start))
		armDestructive(t, a, true)
		price := calendarPrice(t, a, "monthly", amount("10 USD"), 1)
		invoice := buy(t, a, provider, "monthly-plan", []billing.LineParams{{PriceID: price}}, 10_000_000)
		payment := *invoice.Payment.PaymentID

		// Six and a half days in, 4.00 is refunded and the access kept. The
		// month's 2.166666 earned at 10.00 is recognised first; at 6.00 it
		// earned 1.30, so 0.866666 is the refund's contra and the rest leaves
		// deferred revenue.
		refundedAt := start.Add(156 * time.Hour)
		a.clock.advanceTo(refundedAt)
		refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(4_000_000), Reason: "Partial refund"}, openrails.WithIdempotencyKey("partial-refund"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, refund.Status)
		require.Equal(t, map[string]int64{isoMonth(y, time.June) + "|subscription_revenue": 2_166_666, isoMonth(y, time.June) + "|refunds": -866_666},
			revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.June, 1), isoDay(y, time.June, 30), "USD"), "earned at 10.00 to the refund, then the contra")
		require.EqualValues(t, 4_700_000, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.June, 30)), "6.00 less the 1.30 it earned")

		// The period's end earns the rest of the lower price.
		fleet := startFleet(t, a.world)
		passAt(t, a, fleet, end.Add(time.Hour))
		require.Equal(t, map[string]int64{isoMonth(y, time.June) + "|subscription_revenue": 6_866_666, isoMonth(y, time.June) + "|refunds": -866_666},
			revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.June, 1), isoDay(y, time.June, 30), "USD"), "earned at 10.00 to the refund, the contra, then the lower price's rest")
		require.Zero(t, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.June, 30)))
	})

	t.Run("OR-J41-S19/a-full-refund-that-revokes-access-takes-unrecognised-revenue-first", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC), 1)
		y := start.Year()
		a, provider := newPaymentWorld(t, atClock(start))
		armDestructive(t, a, true)
		pass := oneOffPrice(t, a, "pass", amount("9 USD"), ptr(720))
		invoice := buy(t, a, provider, "pass", []billing.LineParams{{PriceID: pass}}, 9_000_000)
		line := invoice.Lines[0].ID.UUID()

		// Five days in, refunded in full with the access revoked: the access
		// ends there, so its five days are recognised, then the refund takes
		// the 7.50 still deferred and reverses the 1.50 earned.
		refundedAt := start.Add(120 * time.Hour)
		a.clock.advanceTo(refundedAt)
		refund, err := a.alpha.Payments().Refund(t.Context(), *invoice.Payment.PaymentID, billing.RefundPaymentParams{Full: true, Reason: "Full refund"}, openrails.WithIdempotencyKey("full-refund"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, refund.Status)
		same(t, &lineService{Starts: start, Ends: start.Add(720 * time.Hour), Ended: &refundedAt}, serviceOf(t, a.world, line))
		require.Equal(t, map[string]int64{isoMonth(y, time.June) + "|one_time_revenue": 1_500_000, isoMonth(y, time.June) + "|refunds": -1_500_000},
			revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.June, 1), isoDay(y, time.June, 30), "USD"), "the five days earned, then refunded: a refund at the end's instant comes before its forfeit")
		require.Zero(t, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.June, 30)))
	})

	t.Run("OR-J41-S20/a-chargeback-reduces-its-line-and-the-won-dispute-restores-it", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.May, 10, 10, 0, 0, 0, time.UTC), 1)
		y := start.Year()
		m := newDisputedMembership(t, atClock(start))
		a := m.a

		// Six hours into the day's membership the charge is disputed: a
		// quarter of it was earned, so 2.50 is the chargeback's contra and
		// 7.50 leaves deferred revenue. The membership ends there.
		disputedAt := start.Add(6 * time.Hour)
		a.clock.advanceTo(disputedAt)
		d := m.dispute("dp_books", "needs_response", "chargeback", "fraudulent")
		m.notice(t, "evt_books_created", "charge.dispute.created", d)
		require.Len(t, m.reversals(t), 1)
		same(t, []lineService{{Starts: start, Ends: start.Add(24 * time.Hour), Ended: &disputedAt}}, subscriptionServices(t, a.world, m.sub.ID.UUID()))
		require.Equal(t, map[string]int64{isoMonth(y, time.May) + "|subscription_revenue": 2_500_000, isoMonth(y, time.May) + "|chargebacks": -2_500_000},
			revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.May, 1), isoDay(y, time.May, 31), "USD"))

		// Won: what the chargeback took comes back. The membership stays
		// ended, so the restored deferral is earned at once.
		d["status"] = "won"
		m.notice(t, "evt_books_won", "charge.dispute.closed", d)
		reversals := m.reversals(t)
		require.Len(t, reversals, 2)
		require.Equal(t, map[string]int64{isoMonth(y, time.May) + "|subscription_revenue": 10_000_000}, revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.May, 1), isoDay(y, time.May, 31), "USD"),
			"the won dispute gives the contra back to chargebacks and earns the rest: the ended membership whole")
		require.Zero(t, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.May, 31)))
	})

	t.Run("OR-J41-S22/a-duplicate-captures-refund-earns-nothing-and-takes-nothing", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		price, product := catalogLine(t, a, "sale", 10_000_000, nil)
		customer := uuid.MustParse(a.alice.ID)
		psp := worldStripePSP(t, a)
		now := a.clock.Now().UTC().Truncate(time.Microsecond)
		bill := func(transaction string) observed.Bill {
			return observed.Bill{PSPID: psp, CustomerID: customer, Owner: observed.OwnerProvider, Kind: "purchase", SourceKind: "provider_purchase", SourceKey: "twice-paid",
				Currency: "USD", Total: 10_000_000, Lines: []observed.Line{{PriceID: &price, ProductID: &product, Description: "Sale", Quantity: ptr(1), UnitAmount: 10_000_000, Amount: 10_000_000}},
				Payment: &gen.BillingPayment{CustomerID: customer, Rail: new(string(models.RailStripe)), TransactionID: transaction, Amount: 10_000_000, Currency: "USD",
					OccurredAt: now},
				Settled: true, SettlementSource: "cash"}
		}
		require.True(t, recordBill(t, a.world, bill("ch_twice_first"), now).Completed)
		again := recordBill(t, a.world, bill("ch_twice_second"), now)
		require.True(t, again.PaymentCreated)
		require.Equal(t, map[string]int64{"one_time_revenue": 10_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"), "the second capture funds nothing")

		// The provider refunds the second capture: it returns money that
		// funded nothing, so it is no contra.
		database := configuredDB(t, a.world)
		ctx := db.WithPSPID(merchant.WithID(t.Context(), a.alpha.MerchantID()), psp)
		_, err := payments.NewPaymentService(database, a.clock).RefundObservedWithReason(ctx, again.Payment.ID, "re_twice_second", 10_000_000, billing.RefundDuplicate, now)
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"one_time_revenue": 10_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"), "the duplicate's refund is no contra")
	})

	t.Run("OR-J41-S24/a-usage-invoices-refund-is-contra-and-its-chargeback-reopens-the-owed", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, false)
		oneUsage(t, a.alpha, usageInput(customer, "refunded-work", 3))
		a.clock.Advance(time.Second)
		fleet := startFleet(t, a.world)
		runUsageDue(t, fleet)
		eventually(t, func() bool { return oneUsageInvoice(t, a, customer).Status == billing.InvoicePaid }, 15*time.Second, 20*time.Millisecond)
		invoice := oneUsageInvoice(t, a, customer)
		var paid uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+booksTable(a.world, "payments")+" WHERE merchant_id=$1 AND invoice_id=$2",
			a.alpha.MerchantID().UUID(), invoice.ID.UUID()).Scan(&paid))
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		service := payments.NewPaymentService(configuredDB(t, a.world), a.clock)
		now := a.clock.Now().UTC().Truncate(time.Microsecond)

		// The merchant refunds 1.00 of the delivered usage: nothing owed
		// reopens, so it is contra revenue.
		_, err := service.RecordObservedRefund(ctx, paid, "usage-refund", 1_000_000, payments.ReversalRefund, now, nil)
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"usage_revenue": 30_000_000, "refunds": -1_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"))

		// The rest is charged back: the owed amount stands again, receivable
		// once more, with no contra.
		_, err = service.Refund(ctx, paid, "usage-chargeback", 29_000_000, payments.ReversalChargeback)
		require.NoError(t, err)
		funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.EqualValues(t, 29_000_000, owedOf(funds))
		require.EqualValues(t, 29_000_000, usageLines(chargebackInvoice(t, a, customer))["chargeback"], "the reopened debt is billed")
		require.Equal(t, map[string]int64{"usage_revenue": 30_000_000, "refunds": -1_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"),
			"the refund is contra; the chargeback reopens the owed, no contra")
		require.EqualValues(t, 29_000_000, held(t, a.alpha, "usage_receivable", "USD", window(a.world)))
	})

	t.Run("OR-J41-S25/refunds-in-pieces-each-reduce-the-price-from-where-the-last-left-it", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC), 1)
		y := start.Year()
		end := start.AddDate(0, 1, 0)
		a, provider := newPaymentWorld(t, atClock(start))
		armDestructive(t, a, true)
		price := calendarPrice(t, a, "monthly", amount("10 USD"), 1)
		invoice := buy(t, a, provider, "monthly-plan", []billing.LineParams{{PriceID: price}}, 10_000_000)
		payment := *invoice.Payment.PaymentID
		refund := func(key string, at time.Time, amount int64) {
			t.Helper()
			a.clock.advanceTo(at)
			_, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(amount), Reason: "Partial refund"}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
		}
		first, second := start.Add(156*time.Hour), start.Add(240*time.Hour)
		refund("first-piece", first, 4_000_000)
		// Ten days in, at 6.00 the month earned 2.00: 0.70 more is recognised,
		// then the price falls to 4.00, which earned 1.333333.
		refund("second-piece", second, 2_000_000)
		require.Equal(t, map[string]int64{isoMonth(y, time.June) + "|subscription_revenue": 2_866_666, isoMonth(y, time.June) + "|refunds": -1_533_333},
			revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.June, 1), isoDay(y, time.June, 30), "USD"), "2.166666 then 0.70 earned; 0.866666 then 0.666667 contra")
		require.EqualValues(t, 2_666_667, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.June, 30)), "4.00 less the 1.333333 it earned")

		// The period's end earns the rest of 4.00: June holds the whole price.
		passAt(t, a, startFleet(t, a.world), end.Add(time.Hour))
		require.Equal(t, map[string]int64{isoMonth(y, time.June) + "|subscription_revenue": 5_533_333, isoMonth(y, time.June) + "|refunds": -1_533_333},
			revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.June, 1), isoDay(y, time.June, 30), "USD"))
	})

	t.Run("OR-J41-S26/a-refund-of-a-two-line-bill-takes-each-line-pro-rata", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC), 1)
		y := start.Year()
		a, provider := newPaymentWorld(t, atClock(start))
		armDestructive(t, a, true)
		plan := calendarPrice(t, a, "monthly", amount("10 USD"), 1)
		kit := oneOffPrice(t, a, "kit", amount("20 USD"), nil)
		invoice := buy(t, a, provider, "two-lines", []billing.LineParams{{PriceID: plan}, {PriceID: kit}}, 30_000_000)

		// 6.00 of 30.00: 2.00 from the plan, a price reduction six and a half
		// days in; 4.00 from the kit, delivered, all contra.
		at := start.Add(156 * time.Hour)
		a.clock.advanceTo(at)
		_, err := a.alpha.Payments().Refund(t.Context(), *invoice.Payment.PaymentID, billing.RefundPaymentParams{Amount: decUSD(6_000_000), Reason: "Partial refund"}, openrails.WithIdempotencyKey("two-lines"))
		require.NoError(t, err)
		require.Equal(t, map[string]int64{isoMonth(y, time.June) + "|subscription_revenue": 2_166_666, isoMonth(y, time.June) + "|one_time_revenue": 20_000_000, isoMonth(y, time.June) + "|refunds": -4_433_333},
			revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.June, 1), isoDay(y, time.June, 30), "USD"), "the plan's 0.433333 contra and the kit's 4.00")
		require.EqualValues(t, 6_266_667, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.June, 30)), "the plan's 8.00 less the 1.733333 it earned")

		// The plan's end earns the rest of its 8.00.
		passAt(t, a, startFleet(t, a.world), start.AddDate(0, 1, 0).Add(time.Hour))
		require.Equal(t, map[string]int64{isoMonth(y, time.June) + "|subscription_revenue": 8_433_333, isoMonth(y, time.June) + "|one_time_revenue": 20_000_000, isoMonth(y, time.June) + "|refunds": -4_433_333},
			revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.June, 1), isoDay(y, time.June, 30), "USD"))
	})

	t.Run("OR-J41-S27/a-mixed-credit-invoices-reversals-move-each-dollar-once", func(t *testing.T) {
		m := newMixedSale(t)
		a := m.a
		payment := m.buy(t, "mixed-books")

		// The refund returns the credit line's 10.00 and 30.00 of the
		// delivered toolkit: the grant's 25.00 of credit leave it.
		refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(40_000_000), Reason: "Partial refund"}, openrails.WithIdempotencyKey("mixed-books-refund"))
		require.NoError(t, err)
		require.EqualValues(t, 25_000_000, creditAdjustmentUnits(t, a.world, refund.ID.UUID()))

		// The other 60.00 is charged back and won: neither the grant nor the
		// toolkit gives or gets back more than it took.
		charge, intent := m.charge(t, payment)
		dispute := stripemock.Object{"id": "dp_mixed_books", "object": "dispute", "amount": 6_000, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent", "created": a.clock.Now().Unix()}
		m.notice(t, "evt_mixed_books_dispute", "charge.dispute.created", dispute)
		dispute["status"] = "won"
		m.notice(t, "evt_mixed_books_won", "charge.dispute.closed", dispute)
		read, err := a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Len(t, read.Refunds, 3)
		require.Equal(t, map[string]int64{"payment": 100_000_000, "refund": -40_000_000, "chargeback": -60_000_000, "dispute_reversal": 60_000_000},
			keyed(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"cash_kind"}, Range: window(a.world),
				Filters: map[string][]string{"cash_kind": {"payment", "refund", "chargeback", "dispute_reversal"}}}), "cash", "cash_kind"), "each dollar once")
		require.Equal(t, map[billing.CreditTransactionType]int64{billing.CreditTransactionDeposit: 25_000_000, billing.CreditTransactionRefund: -25_000_000},
			balanceMoves(t, a.alpha, m.customer, walletUnit))
		require.Equal(t, map[string]int64{"one_time_revenue": 90_000_000, "refunds": -30_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"),
			"the credit line's 10.00 was deferred, not revenue; the won chargeback nets to nothing")
		require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
		balancesAudited(t, a.world)
	})

	t.Run("OR-J41-S28/a-partial-refund-at-the-revocation-takes-unrecognised-revenue-first", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC), 1)
		y := start.Year()
		a, provider := newPaymentWorld(t, atClock(start))
		armDestructive(t, a, true)
		pass := oneOffPrice(t, a, "pass", amount("9 USD"), ptr(720))
		invoice := buy(t, a, provider, "pass", []billing.LineParams{{PriceID: pass}}, 9_000_000)
		access := *invoice.Lines[0].EntitlementGrantID

		// Revoked five days in, then 3.00 refunded at once: its five days are
		// recognised, the refund takes 3.00 of what is still deferred, no
		// contra, and the rest is forfeited at the end.
		revoked := start.Add(120 * time.Hour)
		a.clock.advanceTo(revoked)
		{
			_, err := a.alpha.Entitlements().Revoke(t.Context(), access, billing.RevokeEntitlementGrantParams{Reason: "Ended by the merchant"})
			require.NoError(t, err)
		}
		_, err := a.alpha.Payments().Refund(t.Context(), *invoice.Payment.PaymentID, billing.RefundPaymentParams{Amount: decUSD(3_000_000), Reason: "Partial refund"}, openrails.WithIdempotencyKey("after-revoke"))
		require.NoError(t, err)
		require.Equal(t, map[string]int64{isoMonth(y, time.June) + "|one_time_revenue": 6_000_000}, revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.June, 1), isoDay(y, time.June, 30), "USD"),
			"1.50 earned and 4.50 forfeited of the 6.00 left")
		require.Zero(t, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.June, 30)))
	})

	t.Run("OR-J41-S29/a-refund-the-rail-confirms-later-is-dated-when-it-settled", func(t *testing.T) {
		m := newMixedSale(t)
		a, provider := m.a, m.p
		payment := m.buy(t, "settled-later")

		// The rail's answer is lost. Credit and cash remain in place until
		// the refund settles.
		provider.mu.Lock()
		provider.lostRefundResponse = true
		provider.mu.Unlock()
		_, _ = a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(40_000_000), Reason: "Partial refund"}, openrails.WithIdempotencyKey("later"))
		walletBalance(t, a.alpha, m.customer, 25_000_000, 0, 25_000_000)
		read, err := a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Len(t, read.Refunds, 1)
		require.Equal(t, map[string]int64{"one_time_revenue": 90_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"), "an unsettled refund takes nothing")

		// Twenty minutes later the retry learns it settled: the grant's
		// withdrawal and the toolkit's contra are dated then.
		provider.mu.Lock()
		provider.lostRefundResponse = false
		provider.mu.Unlock()
		a.clock.Advance(20 * time.Minute)
		settled := a.clock.Now().UTC().Truncate(time.Microsecond)
		fleet := startFleet(t, a.world)
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		for _, job := range jobs.Jobs {
			if job.State != rivertype.JobStateCompleted && job.State != rivertype.JobStateRunning {
				_, err = fleet.JobRetry(t.Context(), job.ID)
				require.NoError(t, err)
			}
		}
		eventually(t, func() bool {
			read, err := a.alpha.Payments().Get(t.Context(), payment)
			return err == nil && read.AmountRefunded == decUSD(40_000_000)
		}, 20*time.Second, 20*time.Millisecond)
		walletBalance(t, a.alpha, m.customer, 0, 0, 0)
		require.Equal(t, map[string]int64{"one_time_revenue": 90_000_000, "refunds": -30_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"))
		require.Equal(t, map[string]int64{"refunds": -30_000_000}, revenueIn(t, a.alpha, instants(settled.Add(-15*time.Minute), settled.Add(15*time.Minute)), "USD"),
			"the toolkit's contra is dated when the refund settled")
		require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
	})

	t.Run("OR-J41-S30/a-timed-line-refunded-before-its-access-earns-nothing", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.July, 6, 9, 0, 0, 0, time.UTC), 1)
		a, _ := newPaymentWorld(t, atClock(start))
		pass, product := catalogLine(t, a, "pass", 9_000_000, ptr(720))
		customer := uuid.MustParse(a.alice.ID)
		psp := worldStripePSP(t, a)
		now := a.clock.Now().UTC().Truncate(time.Microsecond)
		paid := recordBill(t, a.world, observed.Bill{PSPID: psp, CustomerID: customer, Owner: observed.OwnerProvider, Kind: "purchase", SourceKind: "provider_purchase", SourceKey: "refunded-pass",
			Currency: "USD", Total: 9_000_000, Lines: []observed.Line{{PriceID: &pass, ProductID: &product, Description: "Pass", Quantity: ptr(1), UnitAmount: 9_000_000, Amount: 9_000_000, AccessDurationHours: ptr(720)}},
			Payment: &gen.BillingPayment{CustomerID: customer, Rail: new(string(models.RailStripe)), TransactionID: "ch_refunded_pass", Amount: 9_000_000, Currency: "USD",
				OccurredAt: now},
			Settled: true, SettlementSource: "cash"}, now)
		require.True(t, paid.Completed)

		// Refunded whole before its access was granted: the line sells no
		// service and nothing is earned or deferred.
		database := configuredDB(t, a.world)
		ctx := db.WithPSPID(merchant.WithID(t.Context(), a.alpha.MerchantID()), psp)
		_, err := payments.NewPaymentService(database, a.clock).RefundObservedWithReason(ctx, paid.Payment.ID, "re_refunded_pass", 9_000_000, billing.RefundRequestedByCustomer, now)
		require.NoError(t, err)
		require.Empty(t, invoiceServices(t, a.world, paid.Invoice.ID))
		require.Empty(t, revenueIn(t, a.alpha, window(a.world), "USD"), "a line that served nothing earned nothing")
		require.Zero(t, held(t, a.alpha, "deferred_revenue", "USD", window(a.world)))
	})

	t.Run("OR-J41-S31/a-reversals-share-of-a-wallet-grant-is-decided-when-it-settles", func(t *testing.T) {
		// The $10 chargeback takes the credit line. The $90 refund settles
		// with zero units. Recovery and subsequent compensation cannot change it.
		t.Run("card-credits", func(t *testing.T) {
			m := newMixedSale(t)
			a := m.a
			payment := m.buy(t, "decided-share")
			charge, intent := m.charge(t, payment)
			a.clock.Advance(time.Second)
			dispute := stripemock.Object{"id": "dp_decided_share", "object": "dispute", "amount": 1000, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent", "created": a.clock.Now().Unix()}
			m.notice(t, "evt_decided_share_dispute", "charge.dispute.created", dispute)
			a.clock.Advance(time.Second)
			refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(90_000_000), Reason: "Return the toolkit"}, openrails.WithIdempotencyKey("decided-share-refund"))
			require.NoError(t, err)
			r := refund.ID.UUID()
			require.EqualValues(t, 0, creditAdjustmentUnits(t, a.world, r))

			m.notice(t, "evt_decided_share_won", "charge.dispute.closed", stripeFixtureWin(t, a, dispute))
			walletBalance(t, a.alpha, m.customer, 0, 0, 0)
			_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
				CustomerID: m.customer, Currency: walletUnit, Amount: decCredits(4_000_000), Source: "critical", SourceID: "compensation",
			}})
			require.NoError(t, err)
			applyGrantReversal(t, a.world, payment.UUID(), r)
			require.EqualValues(t, 0, creditAdjustmentUnits(t, a.world, r))
			walletBalance(t, a.alpha, m.customer, 4_000_000, 0, 4_000_000)
			require.Equal(t, map[string]int64{"one_time_revenue": 90_000_000, "refunds": -90_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"),
				"the chargeback took the credit line's deferral; the refund the toolkit")
			require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)), "the compensation is a gift")
			balancesAudited(t, a.world)
		})
		// The same in a merchant's own unit: 400 GOLD bought for $20 with a
		// $30 item, all checked out together.
		t.Run("merchant-unit", func(t *testing.T) {
			s, p := unitPaymentWorld(t)
			a := s.a
			armDestructive(t, a, true)
			gold := s.pack(t, "gold-400", "GOLD", 400, 365, unitPrice{"usd", 20_000_000, "USD"})
			item, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "item", DisplayName: "Item", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"item:owned"}})
			require.NoError(t, err)
			itemPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: item.ID, Key: "item", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(30_000_000)}})
			require.NoError(t, err)
			m := &mixedSale{a: a, p: p, customer: s.alice, lines: []billing.LineParams{{PriceID: gold["usd"]}, {PriceID: itemPrice.ID}}}
			input := billing.CreateMyCheckoutSessionParams{Lines: m.lines, ExpectedTotal: ptr(decUSD(50_000_000)), Reusable: ptr(true),
				Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "gold-and-item"})
			require.Equal(t, http.StatusCreated, status, string(raw))
			invoice := paidCheckoutInvoice(t, a, raw)
			require.Equal(t, billing.InvoicePaid, invoice.Status)
			payment := *invoice.Payment.PaymentID
			unitBalance(t, a.alpha, s.alice, "GOLD", 400, 0, 400)

			// R1, a $20 chargeback, takes the pack's line: 400 GOLD, $20.
			charge, intent := m.charge(t, payment)
			a.clock.Advance(time.Second)
			dispute := stripemock.Object{"id": "dp_gold_share", "object": "dispute", "amount": 2000, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent", "created": a.clock.Now().Unix()}
			m.notice(t, "evt_gold_share_dispute", "charge.dispute.created", dispute)
			unitBalance(t, a.alpha, s.alice, "GOLD", 0, 0, 0)
			read, err := a.alpha.Payments().Get(t.Context(), payment)
			require.NoError(t, err)
			require.Len(t, read.Refunds, 1)
			require.EqualValues(t, 400, creditAdjustmentUnits(t, a.world, read.Refunds[0].ID.UUID()))

			// R2, $30 refunded, finds the line returned: it takes none of the
			// grant and is the item's contra.
			a.clock.Advance(time.Second)
			refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(30_000_000), Reason: "Return the item"}, openrails.WithIdempotencyKey("gold-item-refund"))
			require.NoError(t, err)
			r := refund.ID.UUID()
			require.EqualValues(t, 0, creditAdjustmentUnits(t, a.world, r))

			// R1 won: its $20 comes back. A new pack supplies fresh units.
			m.notice(t, "evt_gold_share_won", "charge.dispute.closed", stripeFixtureWin(t, a, dispute))
			unitBalance(t, a.alpha, s.alice, "GOLD", 0, 0, 0)
			s.buy(t, gold["usd"], 20_000_000, "later-gold")
			applyGrantReversal(t, a.world, payment.UUID(), r)
			require.EqualValues(t, 0, creditAdjustmentUnits(t, a.world, r))
			unitBalance(t, a.alpha, s.alice, "GOLD", 400, 0, 400)
			require.Equal(t, map[billing.CreditTransactionType]int64{billing.CreditTransactionDeposit: 800, billing.CreditTransactionRefund: -400},
				balanceMoves(t, a.alpha, s.alice, "GOLD"), "R1 withdrew the first pack; the later one stands")
			require.Equal(t, map[string]int64{"one_time_revenue": 30_000_000, "refunds": -30_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"))
			require.EqualValues(t, 20_000_000, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)), "the later pack's price, in dollars")
			balancesAudited(t, a.world)
		})
	})

	t.Run("OR-J41-S34/a-refund-after-an-early-end-is-contra", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC), 1)
		y := start.Year()
		a, provider := newPaymentWorld(t, atClock(start))
		armDestructive(t, a, true)
		pass := oneOffPrice(t, a, "pass", amount("9 USD"), ptr(720))
		invoice := buy(t, a, provider, "pass", []billing.LineParams{{PriceID: pass}}, 9_000_000)
		line, access := invoice.Lines[0].ID.UUID(), *invoice.Lines[0].EntitlementGrantID

		// Revoked five days in: the pass earns the 7.50 it did not serve at
		// the revocation.
		revoked := start.Add(120 * time.Hour)
		a.clock.advanceTo(revoked)
		{
			_, err := a.alpha.Entitlements().Revoke(t.Context(), access, billing.RevokeEntitlementGrantParams{Reason: "Ended by the merchant"})
			require.NoError(t, err)
		}
		same(t, &lineService{Starts: start, Ends: start.Add(720 * time.Hour), Ended: &revoked}, serviceOf(t, a.world, line))
		fleet := startFleet(t, a.world)
		passAt(t, a, fleet, revoked.Add(time.Hour))
		require.Equal(t, map[string]int64{isoMonth(y, time.June) + "|one_time_revenue": 9_000_000}, revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.June, 1), isoDay(y, time.June, 30), "USD"))

		// 3.00 refunded: the service is over and all of it earned, so it is
		// contra.
		_, err := a.alpha.Payments().Refund(t.Context(), *invoice.Payment.PaymentID, billing.RefundPaymentParams{Amount: decUSD(3_000_000), Reason: "Partial refund"}, openrails.WithIdempotencyKey("after-forfeit"))
		require.NoError(t, err)
		require.Equal(t, map[string]int64{isoMonth(y, time.June) + "|one_time_revenue": 9_000_000, isoMonth(y, time.June) + "|refunds": -3_000_000},
			revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.June, 1), isoDay(y, time.June, 30), "USD"), "a refund after the forfeit is contra")
		require.Zero(t, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.June, 30)))
	})

	t.Run("OR-J41-S35/a-recovery-naming-no-chargeback-restores-the-oldest-and-never-fails", func(t *testing.T) {
		m := newMixedSale(t)
		a := m.a
		payment := m.buy(t, "linked-recovery")
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		service := payments.NewPaymentService(database, a.clock)
		now := a.clock.Now().UTC().Truncate(time.Microsecond)

		// Two chargebacks of 5.00, each half the credit line. The rail
		// reports the later first, so the earlier has the later id.
		late, err := service.RecordObservedRefund(ctx, payment.UUID(), "cb-late", 5_000_000, payments.ReversalChargeback, now, nil)
		require.NoError(t, err)
		early, err := service.RecordObservedRefund(ctx, payment.UUID(), "cb-early", 5_000_000, payments.ReversalChargeback, now.Add(-time.Hour), nil)
		require.NoError(t, err)
		require.EqualValues(t, 12_500_000, creditAdjustmentUnits(t, a.world, late.ID))
		require.EqualValues(t, 12_500_000, creditAdjustmentUnits(t, a.world, early.ID))
		walletBalance(t, a.alpha, m.customer, 0, 0, 0)

		// An issuer credit names the earlier chargeback and restores its share of the grant's cash, which no
		// units come back with.
		original, err := service.GetByID(ctx, payment.UUID())
		require.NoError(t, err)
		kind := payments.ReversalDisputeReversal
		recovery := uuid.New()
		require.NoError(t, service.Create(ctx, &gen.BillingPayment{
			ID: recovery, ChargebackPaymentID: &early.ID, CustomerID: original.CustomerID, InvoiceID: original.InvoiceID, RefundedPaymentID: &original.ID, Rail: original.Rail, PspID: original.PspID,
			TransactionID: "issuer-credit", Amount: 5_000_000, Currency: original.Currency, ReversalKind: &kind,
			Status: new(payments.PaymentStatusSucceededValue), OccurredAt: a.clock.Now(), CreatedAt: a.clock.Now(),
		}))
		walletBalance(t, a.alpha, m.customer, 0, 0, 0)
		require.Equal(t, map[string]int64{"one_time_revenue": 90_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"), "the chargebacks took the credit line, never revenue")
		require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
		balancesAudited(t, a.world)
	})

	t.Run("OR-J41-S36/a-provider-discount-never-reaches-a-credit-line", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		item, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "item", DisplayName: "Item", Ownership: catalog.OwnershipConsumable})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: item.ID, Key: "item", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(90_000_000)}})
		require.NoError(t, err)
		pack, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "pack", DisplayName: "Pack", Ownership: catalog.OwnershipConsumable,
			CreditGrant: &catalog.CreditGrantSpec{Currency: walletUnit, Amount: ptr(decCredits(25_000_000))}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: pack.ID, Key: "pack", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)}})
		require.NoError(t, err)
		itemPrice, packPrice := priceUUID(t, a.world, item.ID.UUID()), priceUUID(t, a.world, pack.ID.UUID())
		customer := uuid.MustParse(a.alice.ID)
		psp := worldStripePSP(t, a)
		now := a.clock.Now().UTC().Truncate(time.Microsecond)

		// A provider bill: the item and the pack, less 10.00 of discount, paid
		// 90.00. The pack's grant is priced at its own 10.00, so the discount is
		// the item's alone.
		paid := recordBill(t, a.world, observed.Bill{PSPID: psp, CustomerID: customer, Owner: observed.OwnerProvider, Kind: "purchase", SourceKind: "provider_purchase", SourceKey: "discounted-mix",
			Currency: "USD", Total: 90_000_000, Lines: []observed.Line{
				{PriceID: &itemPrice, ProductID: ptr(item.ID.UUID()), Description: "Item", Quantity: ptr(1), UnitAmount: 90_000_000, Amount: 90_000_000},
				{PriceID: &packPrice, ProductID: ptr(pack.ID.UUID()), Description: "Pack", Quantity: ptr(1), UnitAmount: 10_000_000, Amount: 10_000_000},
				{Source: "provider_adjustment", Description: "Stripe invoice discount", Amount: -10_000_000}},
			Payment: &gen.BillingPayment{CustomerID: customer, Rail: new(string(models.RailStripe)), TransactionID: "ch_discounted_mix", Amount: 90_000_000, Currency: "USD",
				OccurredAt: now},
			Settled: true, SettlementSource: "cash"}, now)
		require.True(t, paid.Completed)
		require.Len(t, invoiceServices(t, a.world, paid.Invoice.ID), 1, "the item's: the pack's line is its grant's")
		require.Equal(t, map[string]int64{"one_time_revenue": 80_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"), "the discount is the item's alone")
	})
}

// balancesAudited is balance-audit passing for the world's merchant.
func balancesAudited(t *testing.T, w *world) {
	t.Helper()
	require.Contains(t, hostCLI(t, w, "balance-audit", "--merchant", "id:"+w.alpha.MerchantID().String()), "Balance integrity OK")
}

// creditAdjustmentUnits is what a reversal's credit adjustment withdrew: the
// balance log's refund rows naming it.
func creditAdjustmentUnits(t *testing.T, w *world, reversal uuid.UUID) int64 {
	t.Helper()
	var units int64
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT COALESCE(-sum(amount), 0)::bigint FROM "+booksTable(w, "credit_transactions")+
		" WHERE merchant_id=$1 AND payment_id=$2 AND type='refund' AND operation='credit_adjustment'",
		w.alpha.MerchantID().UUID(), reversal).Scan(&units))
	return units
}

func applyGrantReversal(t *testing.T, w *world, payment, reversal uuid.UUID) {
	t.Helper()
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)
	ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
	service := payments.NewPaymentService(database, w.clock)
	row, err := service.GetByID(ctx, reversal)
	require.NoError(t, err)
	if row.PspID != nil {
		ctx = db.WithPSPID(ctx, *row.PspID)
	}
	replayed, err := service.RecordObservedRefund(ctx, payment, row.TransactionID, -row.Amount, *row.ReversalKind, row.OccurredAt, payments.MetadataOf(row))
	require.NoError(t, err)
	require.Equal(t, reversal, replayed.ID)
}

// configuredDB is a database a scenario opens itself, reading the world's
// declared merchant configuration as the runtime binds it: a provider
// refund's access policy is read there.
func configuredDB(t *testing.T, w *world) *db.DB {
	t.Helper()
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)
	database.SetMerchantConfig(declaredConfig{w: w})
	// As an engine's: pending usage is the event store's.
	if w.engine != nil {
		database.SetEventStore(engine.Graph(w.engine).Runtime.DB.EventStore())
	}
	return database
}

// producerDB is a handle on the world's schema as an engine's is: its River
// producer bound in the world's River schema, so a billing fact queues its
// customer message's job with it.
func producerDB(pool *pgxpool.Pool, schema string) (*db.DB, error) {
	database, err := db.NewWithPGXPool(slog.Default(), pool, schema)
	if err != nil {
		return nil, err
	}
	producer, err := river.NewClient(riverpgxv5.New(pool), &river.Config{Schema: schema + "_river"})
	if err != nil {
		return nil, err
	}
	database.SetRiverJobInserter(producer)
	return database, nil
}

// declaredConfig serves the world's merchant declarations.
type declaredConfig struct{ w *world }

func (c declaredConfig) declaration(id billing.MerchantID) billing.MerchantDeclaration {
	for _, m := range c.w.cfg.Merchants {
		if id == c.w.alpha.MerchantID() && m.Slug == "alpha" || c.w.beta != nil && id == c.w.beta.MerchantID() && m.Slug == "beta" {
			return m
		}
	}
	return billing.MerchantDeclaration{}
}

func (c declaredConfig) MerchantSettings(_ context.Context, id billing.MerchantID) (string, billing.MerchantSettings, error) {
	d := c.declaration(id)
	return d.DisplayName, d.MerchantSettings, nil
}

func (c declaredConfig) MerchantMessages(_ context.Context, id billing.MerchantID) (billing.MessageSettings, error) {
	if d := c.declaration(id); d.Messages != nil {
		return *d.Messages, nil
	}
	return billing.MessageSettings{}, nil
}

func (c declaredConfig) StoredCurrencies(_ context.Context, id billing.MerchantID) ([]billing.PricingUnit, error) {
	return c.declaration(id).PricingUnits, nil
}

func (c declaredConfig) MerchantNotifications(_ context.Context, id billing.MerchantID) (*billing.NotificationsConfig, error) {
	return c.declaration(id).Notifications, nil
}

func (c declaredConfig) MerchantEventNotices(_ context.Context, id billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return c.declaration(id).EventNotices, nil
}

func (declaredConfig) LoadMerchantConfig(context.Context, billing.MerchantID) error { return nil }

// worldStripePSP is the payment world's Stripe PSP.
func worldStripePSP(t *testing.T, a *authorityWorld) uuid.UUID {
	t.Helper()
	var psp uuid.UUID
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+booksTable(a.world, "psps")+" WHERE merchant_id=$1 AND rail='stripe'", a.alpha.MerchantID().UUID()).Scan(&psp))
	return psp
}
