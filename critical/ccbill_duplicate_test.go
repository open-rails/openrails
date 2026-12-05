//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/jobargs"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/incidents"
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
		reservation := ccbillReservation(t, raw)

		// Meanwhile her legacy CCBill membership of the product is imported,
		// and CCBill renews it.
		renewed := a.clock.Now().UTC().Truncate(time.Second)
		importCCBillBook(t, a.alpha, renewed.Add(-time.Hour), billing.DeclaredSubscription{SourceID: "legacy-ccbill", Customer: alice, Product: price.ProductID, Rail: "ccbill",
			RailSubscriptionID: "0334455667700000101"})
		ccbillRenewal(t, a, "0334455667700000101", "0912233445500000901", "10.00", renewed, 30)
		kept := onlySubscription(t, a.alpha, alice)
		require.Equal(t, billing.SubscriptionActive, kept.Status)

		// CCBill's sale of her page lands beside it: CCBill bills it either way.
		a.clock.Advance(time.Minute)
		dataLink.SetStatus(oneSale("0778899001122334481", a.clock.Now()))
		status, body := ccbillNotice(t, a, "NewSaleSuccess", ccbillLateSale(a, reservation, "0778899001122334481", "0812233445566778851"))
		require.Equal(t, http.StatusOK, status, body)
		subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: alice})
		require.NoError(t, err)
		require.Len(t, subs.Items, 2, "the sale lands beside the held membership")
		var dup billing.Subscription
		for _, s := range subs.Items {
			if s.ID != kept.ID {
				dup = s
			}
		}
		require.Equal(t, billing.RailCCBill, dup.Rail)
		require.Equal(t, billing.SubscriptionActive, dup.Status)

		fleet := quietFleet(t, a.world)
		_, err = fleet.Insert(t.Context(), jobargs.CustomerConvergeArgs{MerchantID: a.alpha.MerchantID().UUID(), CustomerID: alice.UUID()}, nil)
		require.NoError(t, err)
		settle(t, fleet, "openrails.customer_converge")
		found := incidentsOf(t, a.alpha, incidents.BillingDuplicate, "subscription", "")
		require.Len(t, found, 1, "an ordinary duplicate item")
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", found[0].ID, billing.IncidentItemListParams{})
		require.NoError(t, err)
		require.Len(t, items.Items, 1)
		require.Equal(t, duplicatePair(dup.ID, kept.ID), items.Items[0].Key)
		require.Equal(t, dup.ID.String(), items.Items[0].Body["local"].(map[string]any)["duplicate"].(map[string]any)["subscription_id"], "the sale's subscription is the later one")

		armDestructive(t, a, true)
		res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, a), "ActOnIncident", found[0].ID, incidents.ActionCancelAndRefund, billing.IncidentActionParams{Items: []string{items.Items[0].Key}, Reason: "bought twice"})
		require.NoError(t, err)
		require.Equal(t, "canceled", res.Done[0].Execution["cancel"])
		require.Equal(t, "queued", res.Done[0].Execution["provider_cancel"], "canceled through CCBill's cancel")
		refunds := res.Done[0].Execution["refunds"].([]any)
		require.Len(t, refunds, 1, "its sale")
		require.Equal(t, "queued", refunds[0].(map[string]any)["refund"], "CCBill refunded it; its notice books it")
		require.Equal(t, "10000000", refunds[0].(map[string]any)["amount"], "an action's execution is native units")
		sent := dataLink.Refunds()
		require.Len(t, sent, 1, "DataLink refunds the subscription's one charge, which cancels it")
		require.Equal(t, "0778899001122334481", sent[0].SubscriptionID)
		require.Equal(t, "10.00", sent[0].Amount)
		require.Equal(t, 1, recoveryCount(t, a.world, "provider_intents", "intent_type = 'provider_cancel' AND rail = 'ccbill'"))
		require.Equal(t, 1, recoveryCount(t, a.world, "provider_intents", "intent_type = 'refund' AND rail = 'ccbill' AND status = 'unknown_needs_verify'"), "CCBill shows it; its notice books it")
		require.Equal(t, 1, recoveryCount(t, a.world, "payments", "transaction_id = '812233445566778851' AND refunded_payment_id IS NULL"))
		require.Equal(t, 1, recoveryCount(t, a.world, "payments", "refunded_payment_id IS NOT NULL AND status = 'pending'"), "its refund awaits CCBill's notice")

		canceled, err := a.alpha.Subscriptions().Get(t.Context(), dup.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionCanceled, canceled.Status)
		require.True(t, entitledTo(t, a.alpha, alice, "member:paid"), "access continues through the kept one")
	})
}
