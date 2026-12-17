//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/ccbillmock"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
	ccbillrail "github.com/open-rails/openrails/internal/rails/ccbill"
)

func TestCCBillHistoryReversalIdentity(t *testing.T) {
	t.Run("OR-J56-S15/same-price-charges-wait-for-their-own-chargeback-notices", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		customer := customerOf(a.alice)
		const ref, older, newer = "0334455667788990014", "0812233445566778814", "0812233445566778815"
		now := a.clock.Now().UTC().Truncate(time.Second)
		due := now.Add(-2 * ccbillDay)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(customer, price, ref, older, due))
		ccbillRenewal(t, a, ref, newer, "10.00", due, 30)
		page, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, page.Items, 2)
		charges := make(map[string]billing.Payment)
		for _, charge := range page.Items {
			charges[charge.TransactionID] = charge
		}
		oldCharge, newCharge := charges[ccbill.TransactionID(older)], charges[ccbill.TransactionID(newer)]
		require.NotNil(t, oldCharge.PSPID)
		require.NotNil(t, newCharge.PSPID)
		first, second, third := now.Add(-time.Hour), now.Add(-30*time.Minute), now.Add(-10*time.Minute)
		read := func() {
			applyCCBillReversalRows(t, a, *oldCharge.PSPID, ccbill.DataLinkTxnChargeback, ref, first, second, third)
		}
		check := func(charge billing.Payment, count int) {
			t.Helper()
			full, err := a.alpha.Payments().Get(t.Context(), charge.ID)
			require.NoError(t, err)
			require.Len(t, full.Refunds, count)
		}
		unplaced := func(want int64) {
			t.Helper()
			page, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			require.Equal(t, want, page.Items[0].OpenItems)
		}
		read()
		check(oldCharge, 0)
		check(newCharge, 0)
		unplaced(3)
		for _, notice := range []struct {
			sale string
			at   time.Time
		}{{newer, second}, {older, first}} {
			status, body := ccbillNotice(t, a, "Chargeback", map[string]any{"subscriptionId": ref, "transactionId": notice.sale,
				"timestamp": notice.at.Format(time.DateTime), "amount": "4.00", "currencyCode": "840"})
			require.Equal(t, http.StatusOK, status, body)
			read()
		}
		check(oldCharge, 1)
		check(newCharge, 1)
		unplaced(1)
	})

	t.Run("OR-J56-S16/refund-notice-and-history-book-each-exact-receipt-once", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		customer := customerOf(a.alice)
		const ref, sale = "0334455667788990015", "0812233445566778816"
		now := a.clock.Now().UTC().Truncate(time.Second)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(customer, price, ref, sale, now.Add(5*ccbillDay)))
		page, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		charge := page.Items[0]
		require.NotNil(t, charge.PSPID)
		notice := func(at time.Time) {
			t.Helper()
			status, body := ccbillNotice(t, a, "Refund", map[string]any{"subscriptionId": ref, "transactionId": sale,
				"timestamp": at.Format(time.DateTime), "amount": "4.00", "currencyCode": "840"})
			require.Equal(t, http.StatusOK, status, body)
		}
		first, second := now.Add(-time.Hour), now.Add(-30*time.Minute)
		applyCCBillReversalRows(t, a, *charge.PSPID, ccbill.DataLinkTxnRefund, ref, first)
		notice(first)
		got, err := a.alpha.Payments().Get(t.Context(), charge.ID)
		require.NoError(t, err)
		require.Len(t, got.Refunds, 1)
		require.Equal(t, decUSD(4_000_000), got.AmountRefunded)
		notice(second)
		applyCCBillReversalRows(t, a, *charge.PSPID, ccbill.DataLinkTxnRefund, ref, first, second)
		got, err = a.alpha.Payments().Get(t.Context(), charge.ID)
		require.NoError(t, err)
		require.Len(t, got.Refunds, 2)
		require.Equal(t, decUSD(8_000_000), got.AmountRefunded)

		third := now.Add(-10 * time.Minute)
		applyCCBillReversalRows(t, a, *charge.PSPID, ccbill.DataLinkTxnRefund, ref, third)
		got, err = a.alpha.Payments().Get(t.Context(), charge.ID)
		require.NoError(t, err)
		require.Len(t, got.Refunds, 2)
		require.Equal(t, decUSD(8_000_000), got.AmountRefunded)
		unbooked := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", billing.IncidentOpen)
		require.Len(t, unbooked, 1)
		require.Contains(t, unbooked[0].Evidence["error"], "remains after provider refunds")
	})
	t.Run("OR-J56-S18/a-nearby-equal-refund-is-a-second-receipt", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		customer := customerOf(a.alice)
		const ref, sale = "0334455667788990017", "0812233445566778817"
		now := a.clock.Now().UTC().Truncate(time.Second)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(customer, price, ref, sale, now.Add(5*ccbillDay)))
		page, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		charge := page.Items[0]
		require.NotNil(t, charge.PSPID)
		first, second := now.Add(-time.Hour), now.Add(-30*time.Minute)
		status, body := ccbillNotice(t, a, "Refund", map[string]any{"subscriptionId": ref, "transactionId": sale,
			"timestamp": first.Format(time.DateTime), "amount": "4.00", "currencyCode": "840"})
		require.Equal(t, http.StatusOK, status, body)
		applyCCBillReversalRows(t, a, *charge.PSPID, ccbill.DataLinkTxnRefund, ref, first, second)
		got, err := a.alpha.Payments().Get(t.Context(), charge.ID)
		require.NoError(t, err)
		require.Len(t, got.Refunds, 2)
		require.Equal(t, decUSD(8_000_000), got.AmountRefunded)
	})

}

func applyCCBillReversalRows(t *testing.T, a *authorityWorld, psp billing.PSPID, kind ccbill.DataLinkTxnType, ref string, times ...time.Time) {
	t.Helper()
	rt := internalengine.Graph(a.engine).Runtime
	mid := a.alpha.MerchantID()
	var rows []ccbill.DataLinkExportRow
	for _, at := range times {
		rows = append(rows, ccbill.DataLinkExportRow{TransactionType: kind, Fields: []string{
			string(kind), "999999", "0000", ref, at.Format(time.DateTime), "4.00",
		}})
	}
	require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
		return ccbillrail.ApplyHistory(ctx, rt.DB, mid.UUID(), psp.UUID(), rows, a.clock.Now())
	}))
}

func TestCCBillRosterCompletion(t *testing.T) {
	t.Run("OR-J56-S17/an-unqualified-roster-keeps-exact-reads-due-and-paid-access", func(t *testing.T) {
		feed := ccbillmock.New()
		t.Cleanup(feed.Close)
		a := ccbillWebhookWorld(t, func(w *world) {
			declareCCBill(w, feed.URL())
			w.deps.ProviderEndpoints.CCBillWebhookSources = []string{"127.0.0.1/32"}
			feed.SetClock(w.clock.Now)
		})
		price := ccbillMemberPrice(t, a.alpha)
		now := a.clock.Now().UTC().Truncate(time.Second)
		paid := now.Add(5 * ccbillDay)
		const paidRef, neighborRef = "0223344556600000516", "0223344556600000517"
		alice, bob := customerOf(a.alice), customerOf(a.bob)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, paidRef, "0812233445566778516", paid))
		neighbor, _ := legacyCCBillMember(bob, price, neighborRef, "", paid)
		importCCBillBook(t, a.alpha, now, neighbor)

		account, subaccount := ccbillAccount(t, a.alpha)
		notice := func(event string, fields map[string]any) {
			t.Helper()
			fields["subscriptionId"] = paidRef
			status, body := ccbillNoticeTo(t, a, account, subaccount, event, fields)
			require.Equal(t, http.StatusOK, status, body)
		}
		notice("UserReactivation", map[string]any{"transactionId": "0912233445566778516"})
		notice("Cancellation", map[string]any{"reason": "user", "source": "user", "timestamp": now.Add(-time.Hour).Format(time.DateTime)})
		member := onlySubscription(t, a.alpha, alice)
		queued := func() int {
			return recoveryCount(t, a.world, "psp_reads", "subscription_id = $2 AND 'unverified' = ANY(reasons)", member.ID.UUID())
		}
		require.Equal(t, 1, queued())
		page, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		psp, mid := page.Items[0].ID.UUID(), a.alpha.MerchantID()
		dl := ccbill.NewDataLinkClient(slog.Default(), &billing.CCBillPSP{ClientAccnum: account, Subaccounts: []string{subaccount},
			Environment: billing.EnvironmentSandbox, DatalinkUsername: "critical", DatalinkPassword: "critical"})
		dl.BaseURL, dl.LoopbackFixture = feed.URL(), true
		db := internalengine.Graph(a.engine).Runtime.DB
		read := func() {
			t.Helper()
			require.NoError(t, db.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
				_, err := ccbillrail.StepHistory(ctx, db, mid.UUID(), psp, dl, a.clock.Now())
				return err
			}))
			require.Zero(t, recoveryCount(t, a.world, "psp_sync_state", "psp_id = $2 AND roster_watermark_at IS NOT NULL", psp))
			require.Equal(t, 1, queued())
			require.True(t, entitledTo(t, a.alpha, alice, "ccbill:member"))
		}

		read() // Empty.
		var omitted []billing.DeclaredSubscription
		for i := range 10 {
			ref := fmt.Sprintf("02233445566000006%02d", i)
			row, _ := legacyCCBillMember(billing.CustomerID(uuid.New()), price, ref, "", paid)
			omitted = append(omitted, row)
		}
		importCCBillBook(t, a.alpha, now, omitted...)
		signup := now.Add(-25 * ccbillDay).Truncate(time.Second)
		feed.AddMember(ccbillmock.Member{SubscriptionID: neighborRef, Subaccount: subaccount, Signup: signup, Rebill: &paid})
		read() // One of twelve linked members can still hydrate.
		hydrated := ccbillSubscription(t, a.world, neighborRef)
		require.NotNil(t, hydrated.startedAt)
		sameInstant(t, signup, *hydrated.startedAt)

		feed.AddMember(ccbillmock.Member{SubscriptionID: paidRef, Subaccount: subaccount, Signup: signup, Expiry: &paid})
		read() // The ratio passes, but a listed member still needs a decision.
		require.Equal(t, "unverified", subscriptionReadState(t, a.world, member.ID))

		feed.SetStatus(ccbillmock.Status{SubscriptionID: paidRef, Status: 1, Recurring: true, Signup: signup, Cancel: now, Expires: paid})
		armDestructive(t, a, false)
		drainReads(t, worldVerifier(a.world), mid, psp)
		require.Zero(t, queued())
		decided := onlySubscription(t, a.alpha, alice)
		require.NotNil(t, decided.CanceledAt)
		require.NotNil(t, decided.EndReason)
		require.Equal(t, billing.EndReasonUser, *decided.EndReason)
		require.True(t, entitledTo(t, a.alpha, alice, "ccbill:member"), "the exact cancellation preserves paid access")
		require.Empty(t, feed.Mutations())
	})
}

func TestCCBillLateUpgrade(t *testing.T) {
	t.Run("OR-J38-S174/a-paid-upgrade-before-its-subscription-is-visible-until-it-books", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		bob := customerOf(a.bob)
		now := a.clock.Now().UTC().Truncate(time.Second)
		const original, replacement, transaction = "0223344556677889924", "0667788990011223374", "0812233445566778894"
		fields := map[string]any{"originalSubscriptionId": original, "subscriptionId": replacement,
			"transactionId": transaction, "flexId": "critical-flex", "billedInitialPrice": "10.00", "billedRecurringPrice": "10.00",
			"recurringPeriod": "30", "billedCurrencyCode": "840", "nextRenewalDate": now.Add(720 * time.Hour).Format(time.DateOnly)}
		for range 2 {
			status, body := ccbillNotice(t, a, "UpgradeSuccess", fields)
			require.Equal(t, http.StatusInternalServerError, status, body)
		}
		open := func() []billing.Incident {
			t.Helper()
			page, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
			require.NoError(t, err)
			return page.Items
		}
		findings := open()
		require.Len(t, findings, 1)
		require.Equal(t, "provider_bill_unresolved", findings[0].Evidence["operation"])
		require.Equal(t, ccbill.TransactionID(transaction), findings[0].Evidence["transaction_id"])
		const renewalSubscription, renewalTransaction = "0223344556677889925", "0812233445566778896"
		renewalAt := now.Add(-time.Hour)
		renewal := map[string]any{"subscriptionId": renewalSubscription, "transactionId": renewalTransaction,
			"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": renewalAt.Format(time.DateTime),
			"nextRenewalDate": renewalAt.Add(30 * ccbillDay).Format(time.DateOnly)}
		for range 2 {
			status, body := ccbillNotice(t, a, "RenewalSuccess", renewal)
			require.Equal(t, http.StatusInternalServerError, status, body)
		}
		require.Len(t, open(), 1)
		require.EqualValues(t, 2, open()[0].OpenItems, "the renewal and upgrade are independent items")
		importLegacyCCBill(t, a, now)(legacyCCBillMember(bob, price, original, "0812233445566778895", now.Add(5*ccbillDay)))
		for range 2 {
			status, body := ccbillNotice(t, a, "UpgradeSuccess", fields)
			require.Equal(t, http.StatusOK, status, body)
		}
		require.Len(t, ccbillPayments(t, a.world, bob), 2)
		require.Len(t, open(), 1)
		require.EqualValues(t, 1, open()[0].OpenItems, "the upgrade clears only its own item")
		alice := customerOf(a.alice)
		importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, renewalSubscription, "0812233445566778897", now.Add(-3*time.Hour)))
		status, body := ccbillNotice(t, a, "RenewalSuccess", renewal)
		require.Equal(t, http.StatusOK, status, body)
		require.Contains(t, ccbillPayments(t, a.world, alice), ccbill.TransactionID(renewalTransaction))
		require.Empty(t, open())
	})
}
