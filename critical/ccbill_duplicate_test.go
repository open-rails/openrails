//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
)

func TestCCBillSaleBesideHeldMembership(t *testing.T) {
	t.Run("OR-J15-S32/a-ccbill-sale-for-a-held-membership-lands-beside-it-and-canceling-the-duplicate-refunds-its-one-charge-through-datalink", func(t *testing.T) {
		a, dataLink, lines, page := ccbillDataLinkWorld(t)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", lines[0].PriceID)
		require.NoError(t, err)
		alice := customerOf(a.alice)

		// Alice opens a CCBill page for the membership.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: lines, ExpectedTotal: ptr(decUSD(10_000_000)),
			Payment: &billing.PaymentParams{PSPID: &page, ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "ccbill-page"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		reservation := ccbillReservation(t, raw)

		// Meanwhile her legacy CCBill membership of the product is imported,
		// and CCBill renews it.
		renewed := a.clock.Now().UTC().Truncate(time.Second)
		importCCBillBook(t, a.alpha, renewed.Add(-time.Hour), billing.DeclaredSubscription{SourceID: "legacy-ccbill", Customer: alice, Product: price.ProductID, Rail: "ccbill",
			RailSubscriptionID: "0334455667700000101"})
		ccbillRenewal(t, a, "0334455667700000101", "0912233445500000901", "10.00", renewed, 30)
		kept := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionActive, kept.Status)

		// Owner decision (2026-12-12, #1758 B2): CCBill's NewSaleSuccess for an
		// already-held membership must not create a second live subscription;
		// settlement expires the checkout, holds the payment, and queues
		// DataLink refund+cancel immediately.
		a.clock.Advance(time.Minute)
		armDestructive(t, a, true)
		dataLink.SetStatus(oneSale("0778899001122334481", a.clock.Now()))
		status, body := ccbillNotice(t, a, "NewSaleSuccess", ccbillLateSale(a, reservation, "0778899001122334481", "0812233445566778851"))
		require.Equal(t, http.StatusOK, status, body)
		subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: alice})
		require.NoError(t, err)
		require.Len(t, subs.Items, 1, "no duplicate live subscription is created")
		require.Equal(t, kept.ID, subs.Items[0].ID)

		closed, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionExpired, closed.Status)
		require.Nil(t, closed.InvoiceID)

		held := ccbillCharge(t, a, "0812233445566778851")
		require.Nil(t, held.SubscriptionID, "the held sale creates no subscription")
		lateIncident(t, a, incidents.ChargeLateCheckout, held.ID)

		operation := operationOf(t, a.world, intents.TypeRefund, held.ID)
		runToEnd(t, a.world, operation, intents.StatusUnknownNeedsVerify)
		sent := dataLink.Refunds()
		require.Len(t, sent, 1, "DataLink refunds the untouched CCBill sale, which atomically cancels it")
		require.Equal(t, "0778899001122334481", sent[0].SubscriptionID)
		require.Equal(t, "10.00", sent[0].Amount)
		require.Equal(t, 1, recoveryCount(t, a.world, "actions", "intent_type = 'refund' AND rail = 'ccbill' AND status = 'unknown_needs_verify'"), "CCBill shows it; its notice books it")
		require.Equal(t, 1, recoveryCount(t, a.world, "payments", "transaction_id = '812233445566778851' AND refunded_payment_id IS NULL"))
		require.Equal(t, 1, recoveryCount(t, a.world, "payments", "refunded_payment_id IS NOT NULL AND status = 'pending'"), "its refund awaits CCBill's notice")
		require.True(t, entitledTo(t, a.alpha, alice, "member:paid"), "access continues through the kept one")
	})
}
