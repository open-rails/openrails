//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/stripemock"
)

// checkoutAs opens the buyer's (token's) invoice of price from client.
func checkoutAs(t *testing.T, a *authorityWorld, token string, price billing.PriceID, client string) billing.Invoice {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/invoices", token, billing.CreateMyInvoiceParams{Lines: []billing.InvoiceLineParams{{PriceID: price}}},
		map[string]string{"X-Forwarded-For": viaCloudflare(client)})
	require.Contains(t, []int{http.StatusCreated, http.StatusOK}, status, string(raw))
	var invoice billing.Invoice
	require.NoError(t, json.Unmarshal(raw, &invoice))
	return invoice
}

// payAs pays the buyer's invoice with a new card from client.
func payAs(t *testing.T, a *authorityWorld, token string, invoice billing.Invoice, card stripemock.Card, p *providerLedger, key, client string) int {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/pay", token,
		billing.PayInvoiceParams{Payment: billing.InvoicePaymentParams{Token: p.core.NewPaymentMethod(card)}, ExpectedTotal: invoice.Total},
		map[string]string{"Idempotency-Key": key, "X-Forwarded-For": viaCloudflare(client)})
	require.Contains(t, []int{http.StatusOK, http.StatusPaymentRequired}, status, string(raw))
	return status
}

// atNoon moves the world's clock to the next UTC noon, so a burst stays on
// one UTC day.
func atNoon(a *authorityWorld) time.Time {
	now := a.clock.Now().UTC()
	noon := now.Truncate(24 * time.Hour).Add(12 * time.Hour)
	if !noon.After(now) {
		noon = noon.Add(24 * time.Hour)
	}
	a.clock.Advance(noon.Sub(now))
	return noon
}

func TestCheckoutFailures(t *testing.T) {
	declined := func(last4 string) stripemock.Card {
		return stripemock.Card{Brand: "visa", Last4: last4, Decline: "insufficient_funds"}
	}
	good := stripemock.Card{Brand: "visa", Last4: "4242"}

	t.Run("OR-J45-S18/a-customer-who-fails-then-pays-is-friction-one-who-gives-up-is-lost", func(t *testing.T) {
		a, p := newPaymentWorld(t, behindCloudflare)
		_, price := publicSale(t, a, "checkout-outcomes", 9_990_000, nil)
		start := atNoon(a)
		carol := signIn(t, a.auth, authtest.NewUser(t, a.auth)).AccessToken
		dave := signIn(t, a.auth, authtest.NewUser(t, a.auth)).AccessToken

		// Alice's first card is declined; she pays with another a minute on.
		// Dave pays at once from the same /24. Carol's card is declined and
		// she never tries again.
		alice := checkoutAs(t, a, a.aliceToken, price.ID, "203.0.113.10")
		require.Equal(t, http.StatusPaymentRequired, payAs(t, a, a.aliceToken, alice, declined("0002"), p, "s18-alice-declined", "203.0.113.10"))
		a.clock.Advance(time.Minute)
		require.Equal(t, http.StatusOK, payAs(t, a, a.aliceToken, alice, good, p, "s18-alice-paid", "203.0.113.10"))
		bought := checkoutAs(t, a, dave, price.ID, "203.0.113.99")
		require.Equal(t, http.StatusOK, payAs(t, a, dave, bought, good, p, "s18-dave-paid", "203.0.113.99"))
		gaveUp := checkoutAs(t, a, carol, price.ID, "198.51.100.7")
		require.Equal(t, http.StatusPaymentRequired, payAs(t, a, carol, gaveUp, declined("0003"), p, "s18-carol-declined", "198.51.100.7"))

		// Each attempt records its client network as a keyed hash: one
		// /24 is one network; no address is stored.
		table := pgx.Identifier{a.schema, "payment_attempts"}.Sanitize()
		var attempts, networks int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FILTER (WHERE client_network IS NOT NULL), count(DISTINCT client_network) FROM "+table+
			" WHERE merchant_id = $1 AND kind = 'initial'", a.alpha.MerchantID().UUID()).Scan(&attempts, &networks))
		require.Equal(t, 4, attempts, "every first-purchase attempt records its network")
		require.Equal(t, 2, networks, "Alice and Dave paid from one /24")
		var addresses int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+table+" WHERE merchant_id = $1 AND (client_network LIKE '%203.0.113%' OR client_network LIKE '%198.51.100%')",
			a.alpha.MerchantID().UUID()).Scan(&addresses))
		require.Zero(t, addresses)

		window := &billing.MetricsRange{From: start.Add(-time.Hour).Format(time.RFC3339), To: start.Add(time.Hour).Format(time.RFC3339)}
		failed := metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"failed_first_payments"}, By: []string{"decline_cause"}, Range: window})
		require.Equal(t, map[string]int64{"customer": 2}, split(t, failed, "decline_cause", "failed_first_payments"), "Alice's and Carol's declines")

		// A week on, Carol has not paid: she is lost; under a week she was
		// pending.
		pending := metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"buyers"}, By: []string{"checkout_outcome"}, Range: window})
		require.Equal(t, map[string]int64{"paid_first_try": 1, "paid_after_failure": 1, "pending": 1}, split(t, pending, "checkout_outcome", "buyers"))
		a.clock.Advance(8 * 24 * time.Hour)
		outcomes := metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"buyers"}, By: []string{"checkout_outcome"}, Range: window})
		require.Equal(t, map[string]int64{"paid_first_try": 1, "paid_after_failure": 1, "lost": 1}, split(t, outcomes, "checkout_outcome", "buyers"),
			"Dave paid at once, Alice after a failure, Carol gave up")
		rate := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"checkout_loss_rate"}, Range: window}))
		require.InDelta(t, 1.0/3, fraction(t, rate["checkout_loss_rate"]), 1e-12)
	})

	t.Run("OR-J45-S19/a-burst-of-cards-on-one-account-from-many-networks-is-card-testing-kept-out-of-the-customer-figures", func(t *testing.T) {
		a, p := newPaymentWorld(t, behindCloudflare)
		_, price := publicSale(t, a, "card-testing", 1_000_000, nil)
		start := atNoon(a)

		// Alice fails once and pays: a customer. Within four minutes Bob's
		// one invoice takes four declined cards from three networks.
		alice := checkoutAs(t, a, a.aliceToken, price.ID, "203.0.113.10")
		require.Equal(t, http.StatusPaymentRequired, payAs(t, a, a.aliceToken, alice, declined("0002"), p, "s19-alice-declined", "203.0.113.10"))
		a.clock.Advance(time.Minute)
		require.Equal(t, http.StatusOK, payAs(t, a, a.aliceToken, alice, good, p, "s19-alice-paid", "203.0.113.10"))
		tester := checkoutAs(t, a, a.bobToken, price.ID, "192.0.2.1")
		for i, client := range []string{"192.0.2.1", "198.18.0.1", "100.64.0.1", "198.18.0.1"} {
			a.clock.Advance(time.Minute)
			require.Equal(t, http.StatusPaymentRequired, payAs(t, a, a.bobToken, tester, declined([]string{"0003", "0004", "0005", "0006"}[i]), p,
				"s19-bob-"+client+"-"+[]string{"a", "b", "c", "d"}[i], client))
		}

		window := &billing.MetricsRange{From: start.Add(-time.Hour).Format(time.RFC3339), To: start.Add(time.Hour).Format(time.RFC3339)}
		figures := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"card_testers", "card_test_attempts", "card_trying_customers", "card_trying_attempts"}, Range: window}))
		require.EqualValues(t, 1, whole(t, figures["card_testers"]), "Bob")
		require.EqualValues(t, 4, whole(t, figures["card_test_attempts"]))
		require.EqualValues(t, 1, whole(t, figures["card_trying_customers"]), "Alice")
		require.EqualValues(t, 2, whole(t, figures["card_trying_attempts"]))

		// Bob's declines are no customer's failed payment and no checkout.
		failed := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"failed_first_payments"}, Range: window}))
		require.EqualValues(t, 1, whole(t, failed["failed_first_payments"]), "Alice's decline alone")
		buyers := metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"buyers"}, By: []string{"checkout_outcome"}, Range: window})
		require.Equal(t, map[string]int64{"paid_after_failure": 1}, split(t, buyers, "checkout_outcome", "buyers"))
	})
}
