//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
)

// dunnedOnce waits for sub's first declined renewal of a case: past due, its
// retry scheduled.
func dunnedOnce(t *testing.T, a *authorityWorld, id billing.SubscriptionID) *billing.Subscription {
	t.Helper()
	var current *billing.Subscription
	eventually(t, func() bool {
		var err error
		current, err = a.alpha.Subscriptions().Get(t.Context(), id)
		return err == nil && current.Status == billing.SubscriptionPastDue && current.Dunning != nil &&
			current.Dunning.Attempts == 1 && current.Dunning.NextRetryAt != nil
	}, 20*time.Second, 20*time.Millisecond, "the renewal is declined and its retry scheduled")
	return current
}

func TestRenewalCollectors(t *testing.T) {
	t.Run("OR-J16-S215/a-renewal-invoice-paid-while-its-retry-is-with-stripe-or-retried-while-paid-is-charged-once", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24, func(w *world) { w.clock.Advance(-15 * 24 * time.Hour) })
		enableLifecycleMaintenance(t, a)
		fleet := startFleet(t, a.world)
		const week = 7 * 24 * time.Hour
		charges := func() int {
			n := 0
			for _, effect := range p.effects(t) {
				if effect.Kind == "charge" {
					n++
				}
			}
			return n
		}
		// declined renews sub at due with the card declining: the case's
		// invoice and retry. The card pays from then on.
		declined := func(due time.Time) (billing.Invoice, time.Time) {
			t.Helper()
			p.core.SetDecline("4242", "insufficient_funds")
			a.clock.Advance(due.Sub(a.clock.Now()))
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			current := dunnedOnce(t, a, sub.ID)
			p.core.SetDecline("4242", "")
			require.NotNil(t, current.Dunning.InvoiceID)
			invoice, err := a.alpha.Invoices().Get(t.Context(), *current.Dunning.InvoiceID)
			require.NoError(t, err)
			return *invoice, *current.Dunning.NextRetryAt
		}
		// parked holds every PaymentIntent create until release, counting them.
		parked := func() (first <-chan struct{}, release func()) {
			arrived, gate := make(chan struct{}), make(chan struct{})
			var once sync.Once
			p.core.Intercept(func(r *http.Request) bool { return r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents" },
				func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
					once.Do(func() { close(arrived) })
					select {
					case <-gate:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					return serve(), nil
				})
			return arrived, func() { close(gate); p.core.ClearIntercepts() }
		}
		arrive := func(first <-chan struct{}, who string) {
			t.Helper()
			select {
			case <-first:
			case <-time.After(20 * time.Second):
				t.Fatalf("%s never reached Stripe", who)
			}
		}

		// The scheduled retry is with Stripe when the customer pays the
		// invoice: their payment is refused unsent, and the retry pays it.
		due := *sub.CurrentPeriodEndsAt
		invoice, retry := declined(due)
		rebills, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID, Kind: []string{"rebill"}})
		require.NoError(t, err)
		require.Len(t, rebills.Items, 1)
		require.True(t, strings.HasPrefix(rebills.Items[0].TransactionID, "pi_"), rebills.Items[0].TransactionID)
		require.Equal(t, "canceled", p.core.PaymentIntent(rebills.Items[0].TransactionID)["status"], "a declined renewal's PaymentIntent is canceled before its decline counts: nothing can succeed on it later")
		before := paymentIntentCreates(p)
		first, release := parked()
		a.clock.Advance(retry.Sub(a.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		arrive(first, "the retry")
		status, raw := payMyRenewal(t, a, invoice, *sub.PaymentMethodID, "pay-during-retry")
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_in_progress"`)
		require.Equal(t, before+1, paymentIntentCreates(p), "only the retry reached Stripe")
		release()
		renewed := subscriptionState(t, a, sub.ID, "active")
		require.True(t, renewed.CurrentPeriodEndsAt.Equal(due.Add(week)), "one period: %s", renewed.CurrentPeriodEndsAt)
		paid, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		require.Equal(t, before+1, paymentIntentCreates(p))
		require.Equal(t, 2, charges(), "the purchase and the retry")

		// The customer's payment is with Stripe when the retry comes due: the
		// retry sends nothing, and the customer's payment pays the invoice.
		due = *renewed.CurrentPeriodEndsAt
		invoice, retry = declined(due)
		before = paymentIntentCreates(p)
		first, release = parked()
		answered := make(chan int, 1)
		method := *sub.PaymentMethodID
		go func() {
			status, _, _ := a.do(context.WithoutCancel(t.Context()), http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken,
				billing.PayParams{ExpectedTotal: invoice.Total, Payment: billing.PaymentParams{PaymentMethodID: &method}}, map[string]string{"Idempotency-Key": "pay-before-retry"})
			answered <- status
		}()
		arrive(first, "the customer's payment")
		a.clock.Advance(retry.Sub(a.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Equal(t, before+1, paymentIntentCreates(p), "the retry sends nothing while the customer's payment is unresolved")
		release()
		select {
		case status := <-answered:
			require.Equal(t, http.StatusOK, status)
		case <-time.After(20 * time.Second):
			t.Fatal("the customer's payment never answered")
		}
		renewed = subscriptionState(t, a, sub.ID, "active")
		require.True(t, renewed.CurrentPeriodEndsAt.Equal(due.Add(week)), "one period: %s", renewed.CurrentPeriodEndsAt)
		paid, err = a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Equal(t, before+1, paymentIntentCreates(p))
		require.Equal(t, 3, charges(), "each period once")
	})

	t.Run("OR-J16-S216/a-declined-nmi-renewal-later-found-paid-is-settled-by-its-retry-which-sends-nothing", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t)
		const week = 7 * 24 * time.Hour
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "202")
		a.clock.Advance(due.Sub(a.clock.Now()))
		fleet := passlessFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		dunned := dunnedOnce(t, a, sub.ID)
		declined := p.core.LastDecline()
		require.NotNil(t, declined)
		// NMI later shows the period's order paid: the declined charge
		// settled after all.
		late := p.core.AddSale(nmimock.Sale{OrderID: declined.OrderID, Vault: declined.Vault, BillingID: declined.BillingID,
			OrderDescription: declined.OrderDescription, Amount: declined.Amount, Currency: declined.Currency})
		p.core.SetDecline("4242", "")
		sent := len(p.core.Attempts())
		a.clock.Advance(dunned.Dunning.NextRetryAt.Sub(a.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		renewed := subscriptionState(t, a, sub.ID, "active")
		require.Nil(t, renewed.Dunning, "the case is closed")
		require.True(t, renewed.CurrentPeriodEndsAt.Equal(due.Add(week)), "one period: %s", renewed.CurrentPeriodEndsAt)
		require.Len(t, p.core.Attempts(), sent, "the retry sends nothing: the period was paid")
		bills, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{SubscriptionID: sub.ID, Origin: billing.InvoiceOriginSubscription})
		require.NoError(t, err)
		var renewal *billing.Invoice
		for i := range bills.Items {
			if bills.Items[i].Renewal != nil && bills.Items[i].Renewal.PeriodStartsAt.Equal(due) {
				renewal = &bills.Items[i]
			}
		}
		require.NotNil(t, renewal, "the period's renewal invoice")
		require.Equal(t, billing.InvoicePaid, renewal.Status)
		require.NotNil(t, renewal.Payment.PaymentID)
		payment, err := a.alpha.Payments().Get(t.Context(), *renewal.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, late.TransactionID, payment.TransactionID, "the late charge pays it")
		require.EqualValues(t, 10_000_000, payment.Amount)
		// The next pass has nothing to collect for the period.
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Len(t, p.core.Attempts(), sent)
	})
}
