//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/jobargs"
)

func TestCCBillSaleBesideHeldMembership(t *testing.T) {
	t.Run("OR-J15-S32/a-ccbill-sale-for-a-held-membership-lands-beside-it-and-canceling-the-duplicate-leaves-its-refund-to-ccbill", func(t *testing.T) {
		a, _, lines, page := ccbillMembership(t)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", lines[0].PriceID)
		require.NoError(t, err)
		alice := customerOf(a.alice)

		// Alice opens a CCBill page for the membership.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: lines, ExpectedTotal: ptr(int64(10_000_000)),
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
		found, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: findingDuplicateSubscription})
		require.NoError(t, err)
		require.Len(t, found.Items, 1, "an ordinary duplicate record")
		records, err := invoke[*billing.ListPage[billing.FindingSubject]](t.Context(), a.alpha, "ListFindingSubjects", found.Items[0].ID, billing.FindingSubjectListParams{})
		require.NoError(t, err)
		require.Len(t, records.Items, 1)
		require.Equal(t, duplicatePair(dup.ID, kept.ID), records.Items[0].SubjectKey)
		require.Equal(t, dup.ID.String(), records.Items[0].Evidence["local"].(map[string]any)["duplicate"].(map[string]any)["subscription_id"], "the sale's subscription is the later one")

		armDestructive(t, a, true)
		res, err := invoke[*billing.FindingResolution](t.Context(), a.alphaRemote, "ResolveFinding", found.Items[0].ID, billing.ResolveFindingParams{Outcome: billing.FindingApprove, SubjectKey: records.Items[0].SubjectKey, Notes: "bought twice"})
		require.NoError(t, err)
		require.Equal(t, "canceled", res.Execution["cancel"])
		require.Equal(t, "queued", res.Execution["provider_cancel"], "canceled through CCBill's cancel")
		refunds := res.Execution["refunds"].([]any)
		require.Len(t, refunds, 1, "its sale")
		require.Equal(t, "refused", refunds[0].(map[string]any)["refund"])
		require.Contains(t, refunds[0].(map[string]any)["error"], "refund it at CCBill", "the operator refunds it at CCBill")
		require.Equal(t, 1, recoveryCount(t, a.world, "provider_intents", "intent_type = 'ccbill_cancel_subscription'"))
		require.Equal(t, 1, recoveryCount(t, a.world, "payments", "transaction_id = '812233445566778851' AND refunded_payment_id IS NULL"))
		require.Zero(t, recoveryCount(t, a.world, "payments", "refunded_payment_id IS NOT NULL"), "nothing is refunded here")

		canceled, err := a.alpha.Subscriptions().Get(t.Context(), dup.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionCanceled, canceled.Status)
		require.True(t, entitledTo(t, a.alpha, alice, "member:paid"), "access continues through the kept one")
	})
}
