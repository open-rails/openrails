//go:build integration

package critical_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/stretchr/testify/require"
)

// A payment is money that moved: a charge is written when it settled, never
// before its provider call; trying to charge, and a decline, are attempts.
func TestPaymentsAreMoneyThatMoved(t *testing.T) {
	good := nmimock.Card{Brand: "visa", Last4: "4242", AVS: "Z", CVV: "M"}
	t.Run("OR-J09-S81/a-decline-writes-no-payment", func(t *testing.T) {
		nmi, journal := newNMIWorld(t)
		price := movedPrice(t, nmi, "moved-decline", nil)
		customer := billing.CustomerID(uuid.MustParse(nmi.alice.ID))
		status, declined := movedBuy(t, nmi, journal, price, nmimock.Card{Brand: "visa", Last4: "1111", AVS: "Z", CVV: "M", Decline: "200"}, "moved-declined")
		require.Equal(t, http.StatusPaymentRequired, status)
		require.Equal(t, billing.CheckoutSessionOpen, declined.Status)
		tried, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), nmi.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, tried.Items, 1, "the decline is its attempt")
		require.Equal(t, billing.AttemptDeclined, tried.Items[0].Outcome)
		require.Nil(t, tried.Items[0].PaymentID)
		require.Zero(t, recoveryCount(t, nmi.world, "payments", "customer_id = $2", customer.UUID()), "a decline writes no payment row")
		require.Equal(t, 1, recoveryCount(t, nmi.world, "actions", "checkout_session_id = $2 AND intent_type = 'card_sale' AND collection_bound_at IS NOT NULL AND status = 'failed_terminal' AND payment_id IS NULL", declined.ID.UUID()),
			"its collection action records the decline")
		listed, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), nmi.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, listed.Items)

		status, paid := movedBuy(t, nmi, journal, price, good, "moved-paid")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, billing.CheckoutSessionComplete, paid.Status)
		require.NotNil(t, paid.Payment.PaymentID)
		charge := paid.Payment.PaymentID.UUID()
		require.Equal(t, 1, recoveryCount(t, nmi.world, "payments", "id = $2 AND status IS NULL AND reversal_kind IS NULL", charge), "a charge has no status of its own")
		// The schema keeps it so: a charge row that failed, waits or reads
		// refunded is refused.
		for _, stored := range []string{"failed", "pending", "refunded", "succeeded"} {
			_, err := nmi.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{nmi.schema, "payments"}.Sanitize()+
				" (merchant_id, customer_id, invoice_id, channel, rail, psp_id, transaction_id, amount, currency, status, occurred_at)"+
				" SELECT merchant_id, customer_id, invoice_id, channel, rail, psp_id, 'placeholder-' || $3::text, amount, currency, $3::text, occurred_at"+
				" FROM "+pgx.Identifier{nmi.schema, "payments"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
				nmi.alpha.MerchantID().UUID(), charge, stored)
			var pgErr *pgconn.PgError
			require.True(t, errors.As(err, &pgErr), "a %s charge row is refused: %v", stored, err)
			require.Equal(t, "23514", pgErr.Code, "a %s charge row breaks a check: %v", stored, err)
		}
		require.Equal(t, 1, recoveryCount(t, nmi.world, "payments", "customer_id = $2", customer.UUID()))
	})
	t.Run("OR-J09-S82/a-lost-sale-answer-recovers-one-payment", func(t *testing.T) {
		// The sale reaches NMI and its answer is lost, as a crash between the
		// call and the record leaves it: the attempt is the only record until
		// NMI's own read settles it into exactly one payment.
		nmi, journal := newNMIWorld(t)
		fleet := quietFleet(t, nmi.world)
		price := movedPrice(t, nmi, "moved-lost", nil)
		customer := billing.CustomerID(uuid.MustParse(nmi.alice.ID))
		journal.core.DropSaleResponses(1)
		status, waiting := movedBuy(t, nmi, journal, price, good, "moved-lost")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, billing.CheckoutSessionOpen, waiting.Status)
		require.Equal(t, billing.PaymentIntentProcessing, waiting.Payment.Status)
		require.Zero(t, recoveryCount(t, nmi.world, "payments", "customer_id = $2", customer.UUID()), "no payment before the money is known to have moved")
		require.Equal(t, 1, recoveryCount(t, nmi.world, "actions", "checkout_session_id = $2 AND collection_bound_at IS NOT NULL AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable') AND payment_id IS NULL", waiting.ID.UUID()),
			"the collection action is the record of trying")
		recover := func() billing.CheckoutSession {
			t.Helper()
			nmi.clock.Advance(6 * time.Minute)
			var current *billing.CheckoutSession
			eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.provider_operation")
				var err error
				current, err = nmi.alpha.Checkouts().Get(t.Context(), waiting.ID)
				return err == nil && current.Status == billing.CheckoutSessionComplete
			}, 20*time.Second, 50*time.Millisecond)
			return *current
		}
		done := recover()
		require.NotNil(t, done.Payment.PaymentID)
		charge := done.Payment.PaymentID.UUID()
		sale := journal.core.LastSale()
		require.NotNil(t, sale)
		require.Equal(t, 1, recoveryCount(t, nmi.world, "payments", "customer_id = $2", customer.UUID()), "exactly one payment")
		require.Equal(t, 1, recoveryCount(t, nmi.world, "payments", "id = $2 AND transaction_id = $3 AND status IS NULL AND amount = 700000", charge, sale.TransactionID),
			"the payment is NMI's sale")
		require.Equal(t, 1, recoveryCount(t, nmi.world, "actions", "checkout_session_id = $2 AND collection_bound_at IS NOT NULL AND status = 'succeeded' AND payment_id = $3", waiting.ID.UUID(), charge),
			"the collection action names the payment it became")
		require.Equal(t, 1, settledEvents(t, nmi, charge))
		// Another pass changes nothing: no second payment, no second fact.
		nmi.clock.Advance(6 * time.Minute)
		wakeJobs(t, fleet, "openrails.provider_operation")
		require.Equal(t, 1, recoveryCount(t, nmi.world, "payments", "customer_id = $2", customer.UUID()))
		require.Equal(t, 1, settledEvents(t, nmi, charge))
		journal.money(t, 1, 70) // one sale at NMI, never resent
	})
	t.Run("OR-J09-S83/a-refunded-sale-reads-refunded", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		armDestructive(t, a, true)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "moved-refund", DisplayName: "Refunded pass", Entitlements: []string{"moved:refund"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "moved-refund", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(30_000_000)}})
		require.NoError(t, err)
		invoice := publicPurchase(t, a, p, price.ID, 1, 30_000_000, "moved-refund")
		charge := *invoice.Payment.PaymentID
		partial, err := a.alpha.Payments().Refund(t.Context(), charge, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Partial refund"}, openrails.WithIdempotencyKey("moved-partial"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, partial.Status)
		read, err := a.alpha.Payments().Get(t.Context(), charge)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentPartiallyRefunded, read.Status)
		_, err = a.alpha.Payments().Refund(t.Context(), charge, billing.RefundPaymentParams{Full: true, Reason: "Refund the rest"}, openrails.WithIdempotencyKey("moved-full"))
		require.NoError(t, err)
		read, err = a.alpha.Payments().Get(t.Context(), charge)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentRefunded, read.Status, "its reversals make it refunded")
		require.Equal(t, decUSD(30_000_000), read.AmountRefunded)
		for status, want := range map[billing.PaymentStatus]int{billing.PaymentRefunded: 1, billing.PaymentSucceeded: 2, billing.PaymentPartiallyRefunded: 0} {
			listed, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: invoice.CustomerID, Status: status})
			require.NoError(t, err)
			require.Len(t, listed.Items, want, "status %s", status)
		}
		// The refunds are the record: the charge row stores no status.
		require.Equal(t, 1, recoveryCount(t, a.world, "payments", "id = $2 AND status IS NULL", charge.UUID()))
		require.Equal(t, 2, recoveryCount(t, a.world, "payments", "refunded_payment_id = $2 AND reversal_kind = 'refund' AND status = 'succeeded'", charge.UUID()))
	})
	t.Run("OR-J09-S84/an-nmi-subscription-purchase-leaves-one-payment", func(t *testing.T) {
		nmi, journal := newNMIWorld(t)
		price := movedPrice(t, nmi, "moved-weekly", ptr(7*24))
		customer := billing.CustomerID(uuid.MustParse(nmi.alice.ID))
		status, paid := movedBuy(t, nmi, journal, price, good, "moved-subscribe")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, billing.CheckoutSessionComplete, paid.Status)
		require.NotNil(t, paid.InvoiceID)
		invoice, err := nmi.alpha.Invoices().Get(t.Context(), *paid.InvoiceID)
		require.NoError(t, err)
		require.NotNil(t, invoice.Lines[0].SubscriptionID)
		sub := *invoice.Lines[0].SubscriptionID
		charge := *invoice.Payment.PaymentID
		require.Equal(t, 1, recoveryCount(t, nmi.world, "payments", "customer_id = $2", customer.UUID()), "one row, nothing hidden beside it")
		require.Equal(t, 1, recoveryCount(t, nmi.world, "payments", "id = $2 AND invoice_id = $3 AND subscription_id = $4 AND status IS NULL AND transaction_id = $5",
			charge.UUID(), invoice.ID.UUID(), sub.UUID(), journal.core.LastSale().TransactionID), "the sale is the subscription's charge on the invoice that bought it")
		for _, params := range []billing.PaymentListParams{{CustomerID: customer}, {SubscriptionID: sub}, {InvoiceID: invoice.ID}} {
			listed, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), nmi.alpha, "ListPayments", params)
			require.NoError(t, err)
			require.Len(t, listed.Items, 1)
			require.Equal(t, charge, listed.Items[0].ID)
			require.Equal(t, billing.PaymentCharge, listed.Items[0].Kind)
			require.Equal(t, billing.PaymentSucceeded, listed.Items[0].Status)
		}
		require.Equal(t, 1, settledEvents(t, nmi, charge.UUID()))
		// What it bought is its invoice's: a checkout's charge is an initial one.
		cash := metricTable(t, nmi.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"kind"},
			Range: &billing.MetricsRange{From: nmi.clock.Now().Add(-time.Hour).Format(time.RFC3339), To: nmi.clock.Now().Add(time.Hour).Format(time.RFC3339)}})
		require.Equal(t, map[string]int64{"initial": 700_000}, keyed(t, cash, "cash", "kind"))
		journal.money(t, 1, 70)
	})
	t.Run("OR-J09-S85/the-settlement-feed-publishes-each-charge-once", func(t *testing.T) {
		nmi, journal := newNMIWorld(t)
		armDestructive(t, nmi, true)
		price := movedPrice(t, nmi, "moved-feed", nil)
		customer := billing.CustomerID(uuid.MustParse(nmi.alice.ID))
		_, first := movedBuy(t, nmi, journal, price, good, "moved-feed-1")
		require.NotNil(t, first.Payment.PaymentID)
		one := first.Payment.PaymentID.UUID()
		// A refund, a replayed refund and money the merchant took by hand move
		// nothing at a rail the feed has not reported.
		_, err := nmi.alpha.Payments().Refund(t.Context(), *first.Payment.PaymentID, billing.RefundPaymentParams{Amount: decUSD(200_000), Reason: "Partial refund"}, openrails.WithIdempotencyKey("moved-feed-refund"))
		require.NoError(t, err)
		_, err = nmi.alpha.Payments().Refund(t.Context(), *first.Payment.PaymentID, billing.RefundPaymentParams{Amount: decUSD(200_000), Reason: "Partial refund"}, openrails.WithIdempotencyKey("moved-feed-refund"))
		require.NoError(t, err)
		extra, err := invoke[*billing.Product](t.Context(), nmi.alpha, "CreateProduct", billing.CreateProductParams{Key: "moved-bill", DisplayName: "Bill", Entitlements: []string{"moved:bill"}})
		require.NoError(t, err)
		billed, err := invoke[*billing.Price](t.Context(), nmi.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: extra.ID, Key: "moved-bill", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(900_000)}})
		require.NoError(t, err)
		bill, err := nmi.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: billed.ID}}}, openrails.WithIdempotencyKey("moved-feed-bill"))
		require.NoError(t, err)
		manual, err := invoke[*billing.Payment](t.Context(), nmi.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: bill.ID, Amount: decUSD(900_000), TransactionID: "wire-1"})
		require.NoError(t, err)
		require.Equal(t, billing.ChannelManual, manual.Channel)
		_, second := movedBuy(t, nmi, journal, movedPrice(t, nmi, "moved-feed-2", nil), good, "moved-feed-2")
		require.NotNil(t, second.Payment.PaymentID)
		two := second.Payment.PaymentID.UUID()
		facts, err := invoke[*billing.EventPage](t.Context(), nmi.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled"}, Limit: 100})
		require.NoError(t, err)
		seen := map[string]int{}
		for _, event := range facts.Data {
			seen[event.Subject.ID]++
		}
		require.Equal(t, map[string]int{billing.PaymentID(one).String(): 1, billing.PaymentID(two).String(): 1}, seen, "each rail charge once; refunds and a remittance never")
		require.Equal(t, 4, recoveryCount(t, nmi.world, "payments", "customer_id = $2", customer.UUID()), "two charges, a refund and a remittance")
	})
}

// movedPrice is a $0.70 price on alpha, recurring every hours when set.
func movedPrice(t *testing.T, a *authorityWorld, key string, hours *int) billing.PriceID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{key + ":owned"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key, Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(700_000), BillingIntervalHours: hours, AccessDurationHours: hours}})
	require.NoError(t, err)
	return price.ID
}

// movedBuy is alice opening a checkout of price and paying it with card, as
// BuyButton does; it answers the pay call's status and the session after it.
func movedBuy(t *testing.T, a *authorityWorld, journal *nmiJournal, price billing.PriceID, card nmimock.Card, key string) (int, billing.CheckoutSession) {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(raw))
	session := readCheckout(t, raw)
	pay := billing.PayParams{Payment: billing.PaymentParams{Token: journal.core.Tokenize(card), BillingDetails: billedTo("US", "10001")}, ExpectedTotal: session.Total, Reusable: ptr(true)}
	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": key})
	require.Contains(t, []int{http.StatusOK, http.StatusPaymentRequired}, status, string(raw))
	current, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
	require.NoError(t, err)
	return status, *current
}

// settledEvents counts the payment.settled facts naming payment.
func settledEvents(t *testing.T, a *authorityWorld, payment uuid.UUID) int {
	t.Helper()
	facts, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled"}, Limit: 100})
	require.NoError(t, err)
	n := 0
	for _, event := range facts.Data {
		if event.Subject.ID == billing.PaymentID(payment).String() {
			n++
		}
	}
	return n
}
