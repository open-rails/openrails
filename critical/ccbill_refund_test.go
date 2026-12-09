//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/stretchr/testify/require"
)

func TestCCBillRefunds(t *testing.T) {
	t.Run("OR-J20-S05/each-partial-refund-of-a-sale-is-booked-once", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		const ref, sale = "556677889900112233", "0812233445566778811"
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ref, sale, now.Add(5*24*time.Hour)))
		charge := func() *billing.Payment {
			t.Helper()
			page, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: alice})
			require.NoError(t, err)
			for _, payment := range page.Items {
				if payment.TransactionID == sale[1:] {
					full, err := a.alpha.Payments().Get(t.Context(), payment.ID)
					require.NoError(t, err)
					return full
				}
			}
			t.Fatalf("no payment of CCBill sale %s", sale)
			return nil
		}
		require.Equal(t, decUSD(10_000_000), charge().Amount)

		// CCBill may name the refunded sale on every partial refund of it.
		refund := func(amount string, at time.Time) {
			t.Helper()
			status, body := ccbillNotice(t, a, "Refund", map[string]any{"subscriptionId": ref, "transactionId": sale,
				"amount": amount, "currencyCode": "840", "reason": "customer request", "timestamp": at.Format(time.DateTime)})
			require.Equal(t, http.StatusOK, status, body)
		}
		first, second := now.Add(-2*time.Hour), now.Add(-time.Hour)
		refund("3.00", first)
		refund("4.00", second)
		refund("3.00", first)
		refund("4.00", second)
		booked := func() {
			t.Helper()
			paid := charge()
			require.Equal(t, decUSD(7_000_000), paid.AmountRefunded, "each partial refund is booked once")
			require.Len(t, paid.Refunds, 2)
			require.ElementsMatch(t, []int64{-3_000_000, -4_000_000}, []int64{parseUSD(t, paid.Refunds[0].Amount), parseUSD(t, paid.Refunds[1].Amount)})
			require.NotEqual(t, paid.Refunds[0].TransactionID, paid.Refunds[1].TransactionID)
		}
		booked()
		unbooked, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
		require.NoError(t, err)
		require.Empty(t, unbooked.Items)

		// More than remains of the sale: nothing is booked and a person is told.
		refund("5.00", now)
		booked()
		unbooked, err = invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
		require.NoError(t, err)
		require.Len(t, unbooked.Items, 1)
		require.Equal(t, charge().ID.String(), unbooked.Items[0].Evidence["original_payment_id"])
	})

	t.Run("OR-J20-S214/a-ccbill-refund-before-its-charge-is-kept-as-orphan-and-booked-when-the-charge-lands", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		fleet := quietFleet(t, a.world)
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		const ref, oldSale, renewalSale = "556677889900112244", "0812233445566778812", "0812233445566778898"
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ref, oldSale, now.Add(5*24*time.Hour)))
		sub := onlySubscription(t, a.alpha, alice)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, paid.Items, 1)
		oldPayment := paid.Items[0]

		// Refund arrives before its renewal charge is recorded: it is kept as a
		// charge.unknown orphan rather than dropped.
		renewedAt := now.Add(5 * 24 * time.Hour)
		status, body := ccbillNotice(t, a, "Refund", map[string]any{
			"subscriptionId": ref, "transactionId": renewalSale,
			"amount": "10.00", "currencyCode": "840", "reason": "customer request",
			"timestamp": renewedAt.Add(time.Minute).Format(time.DateTime),
		})
		require.Equal(t, http.StatusOK, status, body)

		readOld, err := a.alpha.Payments().Get(t.Context(), oldPayment.ID)
		require.NoError(t, err)
		require.Equal(t, catalog.Decimal("0"), readOld.AmountRefunded)
		require.Empty(t, readOld.Refunds)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", ""))
		unknown := incidentsOf(t, a.alpha, incidents.OrphanUnplaced, "charge.unknown:", "")
		require.Len(t, unknown, 1, "refund before its charge is kept as an orphan")

		// The renewal charge lands: the kept refund replays and books against it.
		a.clock.advanceTo(renewedAt)
		status, body = ccbillNotice(t, a, "RenewalSuccess", map[string]any{
			"subscriptionId": ref, "transactionId": renewalSale,
			"billedAmount": "10.00", "billedCurrencyCode": "840",
			"timestamp": renewedAt.Format(time.DateTime), "renewalDate": renewedAt.Format(time.DateOnly),
			"nextRenewalDate": renewedAt.Add(30 * 24 * time.Hour).Format(time.DateOnly),
			"cardType":        "VISA", "last4": "1111",
		})
		require.Equal(t, http.StatusOK, status, body)
		wakeJobs(t, fleet, kindPlace)

		var renewalPayment *billing.Payment
		eventually(t, func() bool {
			listed, lerr := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
			if lerr != nil {
				return false
			}
			for _, item := range listed.Items {
				if item.TransactionID == renewalSale[1:] {
					full, gerr := a.alpha.Payments().Get(t.Context(), item.ID)
					if gerr == nil && len(full.Refunds) == 1 {
						renewalPayment = full
						return true
					}
				}
			}
			return false
		}, 30*time.Second, 50*time.Millisecond, "the replayed refund books against its named renewal charge")

		require.Equal(t, decUSD(10_000_000), renewalPayment.AmountRefunded)
		require.Len(t, renewalPayment.Refunds, 1)
		require.Equal(t, billing.PaymentRefund, renewalPayment.Refunds[0].Kind)
		require.Equal(t, billing.PaymentSucceeded, renewalPayment.Refunds[0].Status)

		readOld, err = a.alpha.Payments().Get(t.Context(), oldPayment.ID)
		require.NoError(t, err)
		require.Equal(t, catalog.Decimal("0"), readOld.AmountRefunded)
		require.Empty(t, readOld.Refunds)

		eventually(t, func() bool { return len(openOrphans(t, a.world)) == 0 }, 20*time.Second, 50*time.Millisecond, "the refund orphan clears")
		require.Empty(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", ""))
	})

	t.Run("OR-J20-S215/a-delayed-renewal-ignores-a-refund-that-occurred-after-the-charge", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		renewedAt := now.Add(5 * ccbillDay)
		const ref, sale, renewalSale = "556677889900112245", "0812233445566778813", "0812233445566778899"
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ref, sale, renewedAt))
		sub := onlySubscription(t, a.alpha, alice)
		params := billing.PaymentListParams{SubscriptionID: sub.ID, Kind: billing.PaymentCharge, TransactionID: sale[1:]}
		charges, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", params)
		require.NoError(t, err)
		require.Len(t, charges.Items, 1)

		refundedAt := renewedAt.Add(time.Minute)
		a.clock.advanceTo(refundedAt)
		status, body := ccbillNotice(t, a, "Refund", map[string]any{
			"subscriptionId": ref, "transactionId": sale,
			"amount": "10.00", "currencyCode": "840", "reason": "customer request",
			"timestamp": refundedAt.Format(time.DateTime),
		})
		require.Equal(t, http.StatusOK, status, body)
		refunded, err := a.alpha.Payments().Get(t.Context(), charges.Items[0].ID)
		require.NoError(t, err)
		require.Equal(t, decUSD(10_000_000), refunded.AmountRefunded)
		require.Len(t, refunded.Refunds, 1)
		sameInstant(t, refundedAt, refunded.Refunds[0].CreatedAt)

		ccbillRenewal(t, a, ref, renewalSale, "10.00", renewedAt, 30)
		params.TransactionID = renewalSale[1:]
		charges, err = invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", params)
		require.NoError(t, err)
		require.Len(t, charges.Items, 1)
		sameInstant(t, renewedAt, charges.Items[0].CreatedAt)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.RenewalAfterRefund, "", ""), "the renewal charge preceded the refund")
	})

	t.Run("OR-J20-S217/a-renewal-on-its-announced-date-after-a-full-refund-is-raised-for-review", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		renewedAt := now.Add(5 * ccbillDay)
		const ref, sale, renewalSale = "556677889900112246", "0812233445566778814", "0812233445566778898"
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ref, sale, renewedAt))
		sub := onlySubscription(t, a.alpha, alice)
		first := onlyCharge(t, a, &sub)

		refundedAt := now.Add(time.Hour)
		a.clock.advanceTo(refundedAt)
		status, body := ccbillNotice(t, a, "Refund", map[string]any{
			"subscriptionId": ref, "transactionId": sale,
			"amount": "10.00", "currencyCode": "840", "reason": "customer request",
			"timestamp": refundedAt.Format(time.DateTime),
		})
		require.Equal(t, http.StatusOK, status, body)
		a.clock.advanceTo(renewedAt)
		// CCBill's announced next date, not the verified cycle's end, is the
		// renewed paid-through.
		ccbillRenewal(t, a, ref, renewalSale, "10.00", renewedAt, 30)
		requireRenewalAfterRefund(t, a, &sub, first, true)
	})
}
