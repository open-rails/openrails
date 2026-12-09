//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
)

// The subscriptions CCBill opens in these scenarios: the one that keeps the
// membership, and a duplicate sale of it.
const (
	keptSale, keptTransaction = "0778899001122334491", "0812233445566778891"
	dupSale, dupTransaction   = "0778899001122334492", "0812233445566778892"
)

// ccbillDataLinkWorld is ccbillMembership with alpha's CCBill PSP reading and
// writing a stateful DataLink, its writes full.
func ccbillDataLinkWorld(t *testing.T) (*authorityWorld, *ccbillmock.Mock, []billing.LineParams, billing.PSPID) {
	t.Helper()
	dataLink := ccbillmock.New()
	t.Cleanup(dataLink.Close)
	t.Cleanup(func() { require.Empty(t, dataLink.Unexpected()) })
	a, _, lines, page := ccbillMembership(t, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.PSPs["ccbill"] = embedded.CCBillPSP{ClientAccnum: "999999", Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentSandbox, Salts: map[string]string{"0000": "critical-ccbill-salt"},
			DatalinkUsername: "critical-datalink", DatalinkPassword: "critical-datalink-password"}.PSPConfig()
		setCfgMerchant(&w.cfg, "alpha", m)
		w.deps.ProviderEndpoints.CCBillDataLinkURL = dataLink.URL()
		dataLink.SetClock(w.clock.Now)
		fullWrites(w)
	})
	armDestructive(t, a, true)
	return a, dataLink, lines, page
}

// oneSale is CCBill's record of a subscription signed up at signup and never
// charged again, refunded, voided or charged back.
func oneSale(id string, signup time.Time) ccbillmock.Status {
	return ccbillmock.Status{SubscriptionID: id, Status: 2, Recurring: true, Signup: signup}
}

// smsCalls counts the subscription-management calls of action CCBill received.
func smsCalls(dataLink *ccbillmock.Mock, action string) int {
	n := 0
	for _, call := range dataLink.Calls() {
		if call.Form.Get("action") == action {
			n++
		}
	}
	return n
}

// ccbillCharge is Alice's one charge of the CCBill transaction, with its refunds.
func ccbillCharge(t *testing.T, a *authorityWorld, transaction string) billing.Payment {
	t.Helper()
	listed, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customerOf(a.alice)})
	require.NoError(t, err)
	var found []billing.Payment
	for _, p := range listed.Items {
		if p.Kind == billing.PaymentCharge && p.TransactionID == ccbill.TransactionID(transaction) {
			found = append(found, p)
		}
	}
	require.Len(t, found, 1, "%+v", listed.Items)
	full, err := a.alpha.Payments().Get(t.Context(), found[0].ID)
	require.NoError(t, err)
	return *full
}

// ccbillRefundNotice is CCBill's Refund notice of transaction's whole 10.00.
func ccbillRefundNotice(t *testing.T, a *authorityWorld, subscription, transaction string, at time.Time) {
	t.Helper()
	status, body := ccbillNotice(t, a, "Refund", map[string]any{"subscriptionId": subscription, "transactionId": transaction, "amount": "10.00",
		"currencyCode": "840", "reason": "duplicate sale", "timestamp": at.UTC().Format(time.DateTime)})
	require.Equal(t, http.StatusOK, status, body)
}

// operationRow is operation id as it stands.
func operationRow(t *testing.T, w *world, id uuid.UUID) struct{ Status, LastFailureReason string } {
	t.Helper()
	var row struct{ Status, LastFailureReason string }
	var reason *string
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT status, last_failure_reason FROM "+pgx.Identifier{w.schema, "actions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
		w.alpha.MerchantID().UUID(), id).Scan(&row.Status, &reason))
	if reason != nil {
		row.LastFailureReason = *reason
	}
	return row
}

// resolveOperation applies an operator's resolution to operation id.
func resolveOperation(t *testing.T, w *world, id uuid.UUID, resolution intents.Resolution) (gen.BillingAction, error) {
	t.Helper()
	rt := internalengine.Graph(w.engine).Runtime
	var row gen.BillingAction
	err := rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), w.alpha.MerchantID()), func(ctx context.Context) error {
		var err error
		row, err = rt.IntentRunner().Resolve(ctx, id, resolution)
		return err
	})
	return row, err
}

// verifyOperation runs operation id's verifier once.
func verifyOperation(t *testing.T, w *world, id uuid.UUID) gen.BillingAction {
	t.Helper()
	rt := internalengine.Graph(w.engine).Runtime
	var row gen.BillingAction
	require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), w.alpha.MerchantID()), func(ctx context.Context) error {
		var err error
		row, err = rt.IntentRunner().VerifyByID(ctx, id)
		return err
	}))
	return row
}

// flexFormSale: Alice buys the membership on a CCBill page and CCBill reports
// the sale; it pays the checkout and opens its subscription.
func flexFormSale(t *testing.T, a *authorityWorld, lines []billing.LineParams, page billing.PSPID) billing.Payment {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: lines, ExpectedTotal: ptr(decUSD(10_000_000)),
		Payment: &billing.PaymentParams{PSPID: &page, ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "ccbill-page"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	status, body := ccbillNotice(t, a, "NewSaleSuccess", ccbillLateSale(a, ccbillReservation(t, raw), keptSale, keptTransaction))
	require.Equal(t, http.StatusOK, status, body)
	sale := ccbillCharge(t, a, keptTransaction)
	require.NotNil(t, sale.SubscriptionID)
	return sale
}

// twoPagesPaid: Alice opens a CCBill page for the membership, lets it lapse
// and pays a second one; then CCBill reports the first paid as well. The
// second sale pays the invoice and keeps the membership; the first is held
// for refund. It answers the held charge and its refund operation.
func twoPagesPaid(t *testing.T, a *authorityWorld, lines []billing.LineParams, page billing.PSPID) (billing.Payment, uuid.UUID) {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: lines, ExpectedTotal: ptr(decUSD(10_000_000)),
		Payment: &billing.PaymentParams{PSPID: &page, ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "ccbill-page-1"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	session := readCheckout(t, raw)
	first := ccbillReservation(t, raw)
	a.clock.Advance(61 * time.Minute)
	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken, billing.PayParams{ExpectedTotal: decUSD(10_000_000),
		Payment: billing.PaymentParams{PSPID: &page, ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "ccbill-page-2"})
	require.Equal(t, http.StatusOK, status, string(raw))
	second := ccbillReservation(t, raw)
	require.NotEqual(t, first, second)

	status, body := ccbillNotice(t, a, "NewSaleSuccess", ccbillLateSale(a, second, keptSale, keptTransaction))
	require.Equal(t, http.StatusOK, status, body)
	paid, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CheckoutSessionComplete, paid.Status)
	a.clock.Advance(time.Second)
	for range 2 {
		status, body = ccbillNotice(t, a, "NewSaleSuccess", ccbillLateSale(a, first, dupSale, dupTransaction))
		require.Equal(t, http.StatusOK, status, body)
	}
	held := ccbillCharge(t, a, dupTransaction)
	require.Nil(t, held.SubscriptionID, "the held sale grants nothing")
	require.Equal(t, billing.RailCCBill, onlySubscription(t, a.alpha, customerOf(a.alice)).Rail, "the second page's membership is the only one")
	late := lateIncident(t, a, incidents.ChargeLateInvoice, held.ID)
	require.Contains(t, *late.Action, "queued refund")
	return held, operationOf(t, a.world, intents.TypeRefund, held.ID)
}

func TestCCBillDuplicateRefund(t *testing.T) {
	t.Run("OR-J38-S145/a-second-flexform-sale-of-one-invoice-is-refunded-and-canceled-once-and-booked-from-ccbills-notice", func(t *testing.T) {
		a, dataLink, lines, page := ccbillDataLinkWorld(t)
		dataLink.SetStatus(oneSale(dupSale, a.clock.Now()))
		held, operation := twoPagesPaid(t, a, lines, page)
		require.Equal(t, decUSD(10_000_000), held.Amount)

		runToEnd(t, a.world, operation, intents.StatusUnknownNeedsVerify)
		require.Contains(t, operationRow(t, a.world, operation).LastFailureReason, "its Refund notice books it")
		refunds := dataLink.Refunds()
		require.Len(t, refunds, 1, "one refund reaches CCBill")
		require.Equal(t, dupSale, refunds[0].SubscriptionID)
		require.Equal(t, "10.00", refunds[0].Amount, "the sale whole, in major units")
		require.Equal(t, 1, smsCalls(dataLink, "refundTransaction"))
		require.Zero(t, smsCalls(dataLink, "cancelSubscription"), "the refund cancels the subscription")
		require.Empty(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", ""), "nothing for a person to repair")
		pending := ccbillCharge(t, a, dupTransaction)
		require.Equal(t, decUSD(0), pending.AmountRefunded, "DataLink's answer books nothing")
		require.Len(t, pending.Refunds, 1)
		require.Equal(t, billing.PaymentPending, pending.Refunds[0].Status)

		// CCBill's Refund notice books it, once.
		at := a.clock.Now()
		for range 2 {
			ccbillRefundNotice(t, a, dupSale, dupTransaction, at)
		}
		booked := ccbillCharge(t, a, dupTransaction)
		require.Equal(t, decUSD(10_000_000), booked.AmountRefunded)
		require.Len(t, booked.Refunds, 1, "the notice completes the queued refund")
		require.Equal(t, pending.Refunds[0].ID, booked.Refunds[0].ID)
		require.Equal(t, billing.PaymentSucceeded, booked.Refunds[0].Status)
		runToEnd(t, a.world, operation, intents.StatusSucceeded)
		require.Equal(t, 1, smsCalls(dataLink, "refundTransaction"))
		require.Equal(t, decUSD(0), ccbillCharge(t, a, keptTransaction).AmountRefunded, "the kept sale is untouched")
		require.True(t, entitledTo(t, a.alpha, customerOf(a.alice), "member:paid"))
	})

	t.Run("OR-J38-S146/a-duplicate-ccbill-sale-whose-subscription-rebilled-is-refused-and-raises-its-repair", func(t *testing.T) {
		a, dataLink, lines, page := ccbillDataLinkWorld(t)
		rebilled := oneSale(dupSale, a.clock.Now())
		rebilled.Rebills = 1
		dataLink.SetStatus(rebilled)
		held, operation := twoPagesPaid(t, a, lines, page)

		runToEnd(t, a.world, operation, intents.StatusFailedTerminal)
		require.Zero(t, smsCalls(dataLink, "refundTransaction"), "a refund would return its first charge and cancel what it billed since")
		require.Empty(t, dataLink.Refunds())
		charge := ccbillCharge(t, a, dupTransaction)
		require.Equal(t, decUSD(0), charge.AmountRefunded)
		require.Len(t, charge.Refunds, 1)
		require.Equal(t, billing.PaymentFailed, charge.Refunds[0].Status, "its reservation is released")
		repairs := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", "")
		require.Len(t, repairs, 1)
		require.Equal(t, intents.TypeRefund, repairs[0].Evidence["operation"])
		require.Equal(t, dupSale, repairs[0].Evidence["metadata"].(map[string]any)["rail_subscription_id"])
		require.Equal(t, held.ID.String(), repairs[0].Evidence["original_payment_id"])
		require.Contains(t, *repairs[0].Action, "timesRebilled=1")
		require.Contains(t, *repairs[0].Action, "Refund transaction "+held.TransactionID+" and cancel subscription "+dupSale)
	})

	t.Run("OR-J38-S147/a-ccbill-refund-answered-minus-seven-is-read-back-and-never-sent-again", func(t *testing.T) {
		t.Run("carried-out", func(t *testing.T) {
			a, dataLink, lines, page := ccbillDataLinkWorld(t)
			dataLink.SetStatus(oneSale(dupSale, a.clock.Now()))
			dataLink.AnswerNext("refundTransaction", "-7", true)
			_, operation := twoPagesPaid(t, a, lines, page)

			runToEnd(t, a.world, operation, intents.StatusUnknownNeedsVerify)
			read := verifyOperation(t, a.world, operation)
			require.Equal(t, intents.StatusUnknownNeedsVerify, read.Status, "the status read shows the refund; its notice books it")
			require.NotEmpty(t, intents.EvidenceString(read, "refund_confirmed_at"))
			require.Len(t, dataLink.Refunds(), 1)
			require.Equal(t, 1, smsCalls(dataLink, "refundTransaction"), "the status read decides it")
			require.Empty(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", ""))
			ccbillRefundNotice(t, a, dupSale, dupTransaction, a.clock.Now())
			require.Equal(t, decUSD(10_000_000), ccbillCharge(t, a, dupTransaction).AmountRefunded)
			runToEnd(t, a.world, operation, intents.StatusSucceeded)
		})
		t.Run("not-carried-out", func(t *testing.T) {
			a, dataLink, lines, page := ccbillDataLinkWorld(t)
			dataLink.SetStatus(oneSale(dupSale, a.clock.Now()))
			dataLink.AnswerNext("refundTransaction", "-7", false)
			held, operation := twoPagesPaid(t, a, lines, page)

			runToEnd(t, a.world, operation, intents.StatusUnknownNeedsVerify)
			for range 3 {
				require.Equal(t, intents.StatusUnknownNeedsVerify, verifyOperation(t, a.world, operation).Status, "CCBill shows no refund: it stays unresolved")
			}
			require.Equal(t, 1, smsCalls(dataLink, "refundTransaction"), "never resent")
			require.Empty(t, dataLink.Refunds())
			repairs := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", "")
			require.Len(t, repairs, 1, "a person is told once")
			require.Contains(t, *repairs[0].Action, "after an answer that may have carried it out")
			require.Contains(t, incidentItems(t, a.alpha, repairs[0].ID), "ccbill_refund:"+held.TransactionID)

			// The merchant refunds it in CCBill's admin: its notice books the
			// queued refund, clears the repair and closes the operation.
			require.Equal(t, "1", dataLink.Refund(dupSale, "10.00"))
			ccbillRefundNotice(t, a, dupSale, dupTransaction, a.clock.Now())
			booked := ccbillCharge(t, a, dupTransaction)
			require.Equal(t, decUSD(10_000_000), booked.AmountRefunded)
			require.Len(t, booked.Refunds, 1)
			require.NotContains(t, incidentItems(t, a.alpha, repairs[0].ID), "ccbill_refund:"+held.TransactionID)
			runToEnd(t, a.world, operation, intents.StatusSucceeded)
			require.Equal(t, 1, smsCalls(dataLink, "refundTransaction"))
		})
	})
}

func TestCCBillRefundRecovery(t *testing.T) {
	t.Run("OR-J38-S150/a-ccbill-refund-whose-stalled-claim-fences-after-another-claim-sent-it-is-read-back-never-sent-twice", func(t *testing.T) {
		a, dataLink, lines, page := ccbillDataLinkWorld(t)
		dataLink.SetStatus(oneSale(dupSale, a.clock.Now()))
		_, operation := twoPagesPaid(t, a, lines, page)
		runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())

		// A passes its claim check and stalls before its send fence commits;
		// B, and any claim after it, passes straight through. A sync.Once
		// would hold B until A's stall returned.
		arrived, release := make(chan struct{}), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		var stalled atomic.Bool
		t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.BeforeLock && site.Kind == intents.TypeRefund && site.Operation == operation && stalled.CompareAndSwap(false, true) {
				close(arrived)
				select {
				case <-release:
				case <-time.After(time.Minute):
				}
			}
			return nil
		}))
		done := make(chan gen.BillingAction, 1)
		go func() {
			row, _ := runner.ExecuteNowByID(context.WithoutCancel(ctx), operation)
			done <- row
		}()
		select {
		case <-arrived:
		case <-time.After(15 * time.Second):
			t.Fatal("A never reached its send fence")
		}

		// Its lease lapses: B recovers it, reads CCBill (no refund), claims it
		// and sends.
		lapseLease(t, a.world, operation)
		_, err := runner.Store.PrepareDispatch(ctx, operation, a.clock.Now())
		require.NoError(t, err)
		verified, err := runner.VerifyByID(ctx, operation)
		require.NoError(t, err)
		require.Equal(t, intents.StatusFailedRetryable, verified.Status, "CCBill shows no refund and none was sent")
		type execution struct {
			row gen.BillingAction
			err error
		}
		b := make(chan execution, 1)
		go func() {
			row, err := runner.ExecuteNowByID(context.WithoutCancel(ctx), operation)
			b <- execution{row, err}
		}()
		var sent execution
		select {
		case sent = <-b:
		case <-time.After(30 * time.Second):
			t.Fatal("B never finished its send")
		}
		require.NoError(t, sent.err)
		require.Equal(t, intents.StatusUnknownNeedsVerify, sent.row.Status)
		require.Len(t, dataLink.Refunds(), 1)

		// A's fence commits after B's: it reads B's send back and sends nothing.
		releaseOnce()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatal("A never finished")
		}
		require.Equal(t, 1, smsCalls(dataLink, "refundTransaction"), "one refund request reaches CCBill")
		ccbillRefundNotice(t, a, dupSale, dupTransaction, a.clock.Now())
		runToEnd(t, a.world, operation, intents.StatusSucceeded)
		booked := ccbillCharge(t, a, dupTransaction)
		require.Equal(t, decUSD(10_000_000), booked.AmountRefunded)
		require.Len(t, booked.Refunds, 1)
	})

	t.Run("OR-J38-S151/a-refused-ccbill-refund-refunded-in-ccbills-admin-clears-its-repair-when-its-notice-books", func(t *testing.T) {
		a, dataLink, lines, page := ccbillDataLinkWorld(t)
		rebilled := oneSale(dupSale, a.clock.Now())
		rebilled.Rebills = 1
		dataLink.SetStatus(rebilled)
		held, operation := twoPagesPaid(t, a, lines, page)
		runToEnd(t, a.world, operation, intents.StatusFailedTerminal)
		repairs := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", "")
		require.Len(t, repairs, 1)
		key := "ccbill_refund:" + held.TransactionID
		require.Contains(t, incidentItems(t, a.alpha, repairs[0].ID), key)

		// The merchant refunds the sale in CCBill's admin; its notice books it,
		// with no reservation of OpenRails' left, and the repair clears.
		require.Equal(t, "1", dataLink.Refund(dupSale, "10.00"))
		for range 2 {
			ccbillRefundNotice(t, a, dupSale, dupTransaction, a.clock.Now())
		}
		charge := ccbillCharge(t, a, dupTransaction)
		require.Equal(t, decUSD(10_000_000), charge.AmountRefunded)
		require.NotContains(t, incidentItems(t, a.alpha, repairs[0].ID), key)
		require.Zero(t, smsCalls(dataLink, "refundTransaction"))
	})

	t.Run("OR-J38-S152/a-ccbill-refund-whose-notice-names-no-recorded-charge-books-by-its-subscription-and-a-day-unbooked-raises-its-repair", func(t *testing.T) {
		a, dataLink, lines, page := ccbillDataLinkWorld(t)
		dataLink.SetStatus(oneSale(dupSale, a.clock.Now()))
		held, operation := twoPagesPaid(t, a, lines, page)
		runToEnd(t, a.world, operation, intents.StatusUnknownNeedsVerify)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", ""))

		// No notice comes for a day: a person is told to have CCBill send it.
		a.clock.Advance(intents.CCBillNoticeWait + time.Minute)
		require.Equal(t, intents.StatusUnknownNeedsVerify, verifyOperation(t, a.world, operation).Status)
		repairs := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", "")
		require.Len(t, repairs, 1)
		require.Contains(t, *repairs[0].Action, "no Refund notice has booked it")
		key := "ccbill_refund:" + held.TransactionID
		require.Contains(t, incidentItems(t, a.alpha, repairs[0].ID), key)

		// The redelivered notice names the refund, not the sale: the refund
		// sent on its subscription for its amount books it, once.
		for range 2 {
			status, body := ccbillNotice(t, a, "Refund", map[string]any{"subscriptionId": dupSale, "transactionId": "0912233445566778899", "amount": "10.00",
				"currencyCode": "840", "reason": "duplicate sale", "timestamp": a.clock.Now().UTC().Format(time.DateTime)})
			require.Equal(t, http.StatusOK, status, body)
		}
		booked := ccbillCharge(t, a, dupTransaction)
		require.Equal(t, decUSD(10_000_000), booked.AmountRefunded)
		require.Len(t, booked.Refunds, 1)
		require.Equal(t, billing.PaymentSucceeded, booked.Refunds[0].Status)
		require.NotContains(t, incidentItems(t, a.alpha, repairs[0].ID), key)
		runToEnd(t, a.world, operation, intents.StatusSucceeded)
		require.Equal(t, 1, smsCalls(dataLink, "refundTransaction"))
	})

	t.Run("OR-J38-S153/an-operator-releases-or-confirms-a-ccbill-refund-its-reads-never-showed-and-the-reads-stop-after-three-days", func(t *testing.T) {
		t.Run("released", func(t *testing.T) {
			a, dataLink, lines, page := ccbillDataLinkWorld(t)
			dataLink.SetStatus(oneSale(dupSale, a.clock.Now()))
			dataLink.AnswerNext("refundTransaction", "-7", false)
			held, operation := twoPagesPaid(t, a, lines, page)
			runToEnd(t, a.world, operation, intents.StatusUnknownNeedsVerify)
			require.Equal(t, intents.StatusUnknownNeedsVerify, verifyOperation(t, a.world, operation).Status)

			// Three days on, its verifier no longer reads CCBill.
			a.clock.Advance(intents.CCBillReadWindow + time.Hour)
			reads := smsCalls(dataLink, "viewSubscriptionStatus")
			require.Equal(t, intents.StatusUnknownNeedsVerify, verifyOperation(t, a.world, operation).Status)
			require.Equal(t, reads, smsCalls(dataLink, "viewSubscriptionStatus"), "past its read window it reads nothing")

			// A refund CCBill does not show cannot be confirmed; one it does
			// not show is released.
			_, err := resolveOperation(t, a.world, operation, intents.Resolution{ProviderReference: "refunded-in-admin", Actor: "operator", Reason: "Thought it went through"})
			require.ErrorIs(t, err, intents.ErrResolutionRejected)
			released, err := resolveOperation(t, a.world, operation, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "CCBill shows no refund"})
			require.NoError(t, err)
			require.Equal(t, intents.StatusFailedTerminal, released.Status)
			charge := ccbillCharge(t, a, dupTransaction)
			require.Len(t, charge.Refunds, 1)
			require.Equal(t, billing.PaymentFailed, charge.Refunds[0].Status, "its reservation is freed")
			require.Equal(t, 1, smsCalls(dataLink, "refundTransaction"), "never resent")
			require.Contains(t, incidentItems(t, a.alpha, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", "")[0].ID), "ccbill_refund:"+held.TransactionID,
				"the sale is still to be refunded")
		})
		t.Run("confirmed", func(t *testing.T) {
			a, dataLink, lines, page := ccbillDataLinkWorld(t)
			dataLink.SetStatus(oneSale(dupSale, a.clock.Now()))
			dataLink.AnswerNext("refundTransaction", "-7", false)
			_, operation := twoPagesPaid(t, a, lines, page)
			runToEnd(t, a.world, operation, intents.StatusUnknownNeedsVerify)
			a.clock.Advance(intents.CCBillReadWindow + time.Hour)

			// The merchant refunds it in CCBill's admin: CCBill shows it, so it
			// cannot be released; confirmed, it waits for CCBill's notice.
			require.Equal(t, "1", dataLink.Refund(dupSale, "10.00"))
			_, err := resolveOperation(t, a.world, operation, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Nothing went through"})
			require.ErrorIs(t, err, intents.ErrResolutionRejected)
			confirmed, err := resolveOperation(t, a.world, operation, intents.Resolution{ProviderReference: "refunded-in-admin", Actor: "operator", Reason: "Refunded in CCBill's admin"})
			require.NoError(t, err)
			require.Equal(t, intents.StatusUnknownNeedsVerify, confirmed.Status)
			ccbillRefundNotice(t, a, dupSale, dupTransaction, a.clock.Now())
			runToEnd(t, a.world, operation, intents.StatusSucceeded)
			require.Equal(t, decUSD(10_000_000), ccbillCharge(t, a, dupTransaction).AmountRefunded)
			require.Equal(t, 1, smsCalls(dataLink, "refundTransaction"))
		})
	})
}

func TestCCBillAdminRefund(t *testing.T) {
	t.Run("OR-J20-S210/a-staff-refund-of-a-ccbill-subscriptions-one-charge-refunds-and-cancels-it-and-any-other-is-unsupported", func(t *testing.T) {
		t.Run("one-charge", func(t *testing.T) {
			a, dataLink, lines, page := ccbillDataLinkWorld(t)
			dataLink.SetStatus(oneSale(keptSale, a.clock.Now()))
			sale := flexFormSale(t, a, lines, page)

			_, err := a.alpha.Payments().Refund(t.Context(), sale.ID, billing.RefundPaymentParams{Amount: decUSD(5_000_000), Reason: "Half back"}, openrails.WithIdempotencyKey("part"))
			require.ErrorIs(t, err, billing.ErrRefundUnsupported)
			require.ErrorContains(t, err, "part of payment")
			require.Zero(t, smsCalls(dataLink, "refundTransaction"))

			params := billing.RefundPaymentParams{Full: true, Reason: "Customer asked"}
			refund, err := a.alpha.Payments().Refund(t.Context(), sale.ID, params, openrails.WithIdempotencyKey("whole"))
			require.NoError(t, err)
			require.Equal(t, billing.PaymentPending, refund.Status, "CCBill's notice books it")
			require.Equal(t, decUSD(-10_000_000), refund.Amount)
			refunds := dataLink.Refunds()
			require.Len(t, refunds, 1)
			require.Equal(t, keptSale, refunds[0].SubscriptionID)
			require.Equal(t, "10.00", refunds[0].Amount)
			again, err := a.alpha.Payments().Refund(t.Context(), sale.ID, params, openrails.WithIdempotencyKey("whole"))
			require.NoError(t, err)
			require.Equal(t, refund.ID, again.ID, "a replay is the same refund")
			require.Equal(t, 1, smsCalls(dataLink, "refundTransaction"))

			ccbillRefundNotice(t, a, keptSale, keptTransaction, a.clock.Now())
			booked := ccbillCharge(t, a, keptTransaction)
			require.Equal(t, decUSD(10_000_000), booked.AmountRefunded)
			require.Len(t, booked.Refunds, 1)
			require.Equal(t, refund.ID, booked.Refunds[0].ID)
			require.Equal(t, billing.PaymentSucceeded, booked.Refunds[0].Status)
		})
		t.Run("rebilled", func(t *testing.T) {
			a, dataLink, lines, page := ccbillDataLinkWorld(t)
			flexFormSale(t, a, lines, page)
			a.clock.Advance(30 * ccbillDay)
			const rebill = "0912233445566778891"
			ccbillRenewal(t, a, keptSale, rebill, "10.00", a.clock.Now(), 30)
			for _, transaction := range []string{keptTransaction, rebill} {
				charge := ccbillCharge(t, a, transaction)
				_, err := a.alpha.Payments().Refund(t.Context(), charge.ID, billing.RefundPaymentParams{Full: true, Reason: "Customer asked"}, openrails.WithIdempotencyKey("whole-"+transaction))
				require.ErrorIs(t, err, billing.ErrRefundUnsupported)
				require.ErrorContains(t, err, "holds 2 charges")
			}
			require.Zero(t, smsCalls(dataLink, "refundTransaction"))
		})
	})
}
