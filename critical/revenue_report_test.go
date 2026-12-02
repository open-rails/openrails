//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

// TestRevenueReport is a merchant keeping its books in New York over June
// and July 2026, every revenue source read through public figures: what an
// accountant's monthly report shows.
func TestRevenueReport(t *testing.T) {
	t.Run("OR-J53-S15/a-new-york-merchants-june-and-july-from-plans-a-purchase-credits-owed-and-fees", revenueReport)
}

// An annual calendar plan ($120) and a lifetime purchase ($30, $5 of it
// refunded on 20 June) bought on 10 June at 10:00 in New York; $3 of usage
// owed and repaid by a $5 gift; an 11-credit pack ($10, 30 days) with one
// credit spent that lapses on 11 July and is charged back on 20 July, its
// credits taken from a second pack ($10 for 10, bought 1 July) and the gift;
// a monthly plan ($10) bought on 5 July; Stripe's fees on every charge and
// the dispute.
func revenueReport(t *testing.T) {
	york, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	start := time.Date(2026, time.June, 10, 14, 0, 0, 0, time.UTC)
	s := newCreditShop(t, atClock(start), inZone("America/New_York"))
	a, w := s.a, s.a.world

	buy(t, a, s.p, "s15-annual", []billing.InvoiceLineParams{{PriceID: calendarPrice(t, a, "s15-annual", 120_000_000, 12)}}, 120_000_000)
	lifetime := buy(t, a, s.p, "s15-lifetime", []billing.InvoiceLineParams{{PriceID: oneOffPrice(t, a, "s15-lifetime", 30_000_000, nil)}}, 30_000_000)

	// Owed beyond the balance, repaid at face by a gift.
	s.owes(t, 3_000_000, "s15-owed")
	_, err = a.alpha.CreateCreditGrants(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.customer, Currency: "USD", Amount: 5_000_000, Source: "critical", SourceID: "s15-gift"}})
	require.NoError(t, err)
	balance(t, a.alpha, s.customer, 2_000_000, 0, 2_000_000)

	// The short pack: one credit spent at $10/11.
	packA, _ := s.buy(t, s.pack(t, "s15-pack-a", 11_000_000, 10_000_000, 30), 10_000_000, "s15-pack-a")
	s.spend(t, 1_000_000, "s15-spend")

	refundAt := time.Date(2026, time.June, 20, 16, 0, 0, 0, time.UTC)
	a.clock.Advance(refundAt.Sub(a.clock.Now()))
	refund, err := a.alpha.RefundPayment(t.Context(), "s15-lifetime-refund", *lifetime.Payment.PaymentID, billing.RefundPaymentParams{Amount: 5_000_000, Reason: "Partial refund"})
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)

	// New York's 1 July: June's share of the annual plan posts.
	fleet := s.fleet
	passAt(t, a, fleet, time.Date(2026, time.July, 1, 5, 0, 0, 0, time.UTC))
	s.buy(t, s.pack(t, "s15-pack-b", 10_000_000, 10_000_000, 365), 10_000_000, "s15-pack-b")
	a.clock.Advance(time.Date(2026, time.July, 5, 14, 0, 0, 0, time.UTC).Sub(a.clock.Now()))
	buy(t, a, s.p, "s15-monthly", []billing.InvoiceLineParams{{PriceID: calendarPrice(t, a, "s15-monthly", 10_000_000, 1)}}, 10_000_000)

	// The short pack lapses with ten credits, then its payment is charged
	// back: its 11 credits come from the second pack and the gift.
	a.clock.Advance(time.Date(2026, time.July, 12, 0, 0, 0, 0, time.UTC).Sub(a.clock.Now()))
	expireLapsed(t, s)
	a.clock.Advance(time.Date(2026, time.July, 20, 12, 0, 0, 0, time.UTC).Sub(a.clock.Now()))
	s.chargeback(t, packA, "dp_s15_pack", 1000)
	balance(t, a.alpha, s.customer, 1_000_000, 0, 1_000_000)

	// At New York's 1 August itself July's shares post, and the fee reads:
	// nothing has earned past the month the report closes.
	passAt(t, a, fleet, time.Date(2026, time.August, 1, 4, 0, 0, 0, time.UTC))

	// By month in New York, the plans and the purchase. The annual plan is a
	// twelfth a month, linear within its own months from 10 June 14:00 UTC:
	// June 494 of 8640 hours, July to 1262 of 8928. The monthly plan's July
	// is 638 of its 744 hours.
	plans := func(months map[string]int64) map[string]int64 {
		out := map[string]int64{}
		for k, v := range months {
			switch k[8:] {
			case "subscription_revenue", "one_time_revenue", "refunds":
				out[k] = v
			}
		}
		return out
	}
	require.Equal(t, map[string]int64{
		"2026-06|subscription_revenue": 6_861_111, "2026-06|one_time_revenue": 30_000_000, "2026-06|refunds": -5_000_000,
		"2026-07|subscription_revenue": 18_676_522,
	}, plans(revenueByMonth(t, a.alpha, york, "2026-06-01", "2026-07-31", "USD")))
	require.EqualValues(t, 113_138_889, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", "2026-06-30"), "the annual plan's other eleven and a third months")
	require.EqualValues(t, 104_462_367, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", "2026-07-31"), "the annual plan's 103.037635 and the monthly plan's 1.424732")

	// Credit and usage money is dated as it was stored, on the database's
	// clock: read over the whole run. The owed $3 accrued; the credit spent is
	// $0.909090; the pack's ten lapsed credits and the second pack's ten the
	// chargeback took are breakage; the chargeback found the pack consumed.
	run := window(w)
	revenue := revenueIn(t, a.alpha, run, "USD")
	require.EqualValues(t, 3_909_090, revenue["usage_revenue"])
	require.EqualValues(t, 19_090_910, revenue["breakage_revenue"])
	require.EqualValues(t, -10_000_000, revenue["chargebacks"])
	// Net: the plans' $25.537633 and the purchase's $25, the credit figures
	// above, less the $3 the gift repaid.
	require.EqualValues(t, 60_537_633, netRevenueIn(t, a.alpha, run, "USD"))
	require.EqualValues(t, 20_000_000, creditsSoldIn(t, a.alpha, run, "USD"))
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", run), "nothing bought is left")
	require.EqualValues(t, 1_000_000, held(t, a.alpha, "customer_units", "USD", run), "the gift's last credit")
	require.Zero(t, held(t, a.alpha, "usage_receivable", "USD", run))
	require.Equal(t, map[billing.BalanceTransactionType]int64{billing.BalanceTransactionDeposit: 26_000_000, billing.BalanceTransactionSpend: -1_000_000,
		billing.BalanceTransactionExpire: -10_000_000, billing.BalanceTransactionRefund: -11_000_000, billing.BalanceTransactionOwedAccrual: 3_000_000,
		billing.BalanceTransactionOwedRepayment: -3_000_000}, balanceMoves(t, a.alpha, s.customer, "USD"))

	// Stripe's 2.9% + 30¢ on $120, $30 and three $10 charges, and the
	// dispute's $15.
	require.EqualValues(t, -21_720_000, feesIn(t, a.alpha, run, "USD"))
}
