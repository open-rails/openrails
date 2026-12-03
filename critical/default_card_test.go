//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/stretchr/testify/require"
)

// defaultCard is the customer's default card at the merchant c serves.
func defaultCard(t *testing.T, c *openrails.Client, customer billing.CustomerID) *billing.PaymentMethodID {
	t.Helper()
	read, err := c.Customers().Get(t.Context(), customer)
	require.NoError(t, err)
	return read.DefaultPaymentMethodID
}

// chargedCard is the card sub charges: its own, else its customer's default.
func chargedCard(t *testing.T, a *authorityWorld, sub *billing.Subscription) billing.PaymentMethodID {
	t.Helper()
	if sub.PaymentMethodID != nil {
		return *sub.PaymentMethodID
	}
	card := defaultCard(t, a.alpha, sub.CustomerID)
	require.NotNil(t, card, "subscription %s charges a card", sub.ID)
	return *card
}

// agreementOf is the card sub's live recurring agreement is on, and the
// storing transaction it cites.
func agreementOf(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) (billing.PaymentMethodID, string) {
	t.Helper()
	var card uuid.UUID
	var initial string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT payment_method_id, initial_transaction_id FROM "+pgx.Identifier{a.schema, "mandates"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'recurring' AND status = 'active'", a.alpha.MerchantID().UUID(), sub.UUID()).Scan(&card, &initial))
	return billing.PaymentMethodID(card), initial
}

// ownCard is the card sub keeps as its own; nil while it follows the default.
func ownCard(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) *billing.PaymentMethodID {
	t.Helper()
	current, err := a.alpha.Subscriptions().Get(t.Context(), sub)
	require.NoError(t, err)
	return current.PaymentMethodID
}

// buyKeeping is v.subscribe with the customer's choice to keep their default.
func buyKeeping(t *testing.T, v *vaultCards, key string, method billing.PaymentMethod) billing.Subscription {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), v.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{key + ":member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), v.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(24)}})
	require.NoError(t, err)
	buy := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(int64(10_000_000)), Payment: &billing.PaymentParams{PaymentMethodID: &method.ID}, KeepDefault: true}
	status, raw := v.request(t, http.MethodPost, "/v1/me/checkout-sessions", v.aliceToken, buy, map[string]string{"Idempotency-Key": "buy-" + key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, v.authorityWorld, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status, string(raw))
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	sub, err := v.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	return *sub
}

// lastSale is the latest approved sale on the card ending last4.
func lastSale(t *testing.T, j *nmiJournal, last4 string) nmimock.Sale {
	t.Helper()
	var out *nmimock.Sale
	for _, sale := range j.core.Sales() {
		if sale.Card.Last4 == last4 && sale.Declined == "" {
			out = &sale
		}
	}
	require.NotNil(t, out, "a sale on the card ending %s", last4)
	return *out
}

func TestDefaultCard(t *testing.T) {
	t.Run("OR-J12-S206/two-buys-with-two-cards-follow-the-latest-default", func(t *testing.T) {
		v := newVaultCards(t, false, false)
		first := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		second := v.saveCard(t, v.aliceToken, "4242424242424242", "visa", "4242")
		alice := first.CustomerID

		// The first card paid with becomes the default; the subscription
		// follows it.
		older := v.subscribe(t, v.aliceToken, "older-plan", 24, 10_000_000, first)
		require.Nil(t, older.PaymentMethodID, "buying sets no card of its own")
		require.Equal(t, &first.ID, defaultCard(t, v.alpha, alice))

		// Paying with another card makes it the default: the most recent card
		// wins, and the older subscription's agreement moves to it.
		newer := v.subscribe(t, v.aliceToken, "newer-plan", 24, 10_000_000, second)
		require.Nil(t, newer.PaymentMethodID)
		require.Equal(t, &second.ID, defaultCard(t, v.alpha, alice))
		for _, sub := range []billing.SubscriptionID{older.ID, newer.ID} {
			require.Nil(t, ownCard(t, v.authorityWorld, sub), "subscription %s follows the default", sub)
			card, _ := agreementOf(t, v.authorityWorld, sub)
			require.Equal(t, second.ID, card, "subscription %s renews on the default", sub)
		}

		// Both renew on the new default, each citing its own agreement.
		fleet := startVaultFleet(t, v)
		due := *older.CurrentPeriodEndsAt
		v.clock.Advance(due.Sub(v.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewedPast(t, v.authorityWorld, older.ID, due)
		renewedPast(t, v.authorityWorld, newer.ID, *newer.CurrentPeriodEndsAt)
		require.Equal(t, 1, approvedSales(v.journal, "1111"), "the first card paid its purchase only")
		require.Equal(t, 3, approvedSales(v.journal, "4242"))
		_, cited := agreementOf(t, v.authorityWorld, older.ID)
		require.NotEmpty(t, cited)
		require.Equal(t, cited, lastSale(t, v.journal, "4242").Initial)
	})

	t.Run("OR-J12-S207/an-explicit-pin-holds-through-a-purchase-and-a-default-change", func(t *testing.T) {
		v := newVaultCards(t, false, false)
		first := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		second := v.saveCard(t, v.aliceToken, "4242424242424242", "visa", "4242")
		third := v.saveCard(t, v.aliceToken, "5555555555554444", "mastercard", "4444")
		alice := first.CustomerID
		pinned := v.subscribe(t, v.aliceToken, "pinned-plan", 24, 10_000_000, first)

		// The customer charges it to the first card explicitly.
		status, raw := selectCard(t, v.authorityWorld, pinned.ID, first.ID)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, &first.ID, ownCard(t, v.authorityWorld, pinned.ID))

		// A purchase with another card and a default change move only what
		// follows the default.
		following := v.subscribe(t, v.aliceToken, "following-plan", 24, 10_000_000, second)
		require.Equal(t, &second.ID, defaultCard(t, v.alpha, alice))
		setDefaultCard(t, v.authorityWorld, v.aliceToken, third.ID)
		require.Equal(t, &first.ID, ownCard(t, v.authorityWorld, pinned.ID))
		card, _ := agreementOf(t, v.authorityWorld, pinned.ID)
		require.Equal(t, first.ID, card, "the pinned subscription keeps its card")
		require.Nil(t, ownCard(t, v.authorityWorld, following.ID))
		card, _ = agreementOf(t, v.authorityWorld, following.ID)
		require.Equal(t, third.ID, card, "the following one moves")

		// Unpinned, it follows the default.
		followDefault(t, v.authorityWorld, pinned.ID)
		require.Nil(t, ownCard(t, v.authorityWorld, pinned.ID))
		card, _ = agreementOf(t, v.authorityWorld, pinned.ID)
		require.Equal(t, third.ID, card)
	})

	t.Run("OR-J12-S208/a-default-change-moves-an-unpinned-renewal", func(t *testing.T) {
		v := newVaultCards(t, false, false)
		first := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		second := v.saveCard(t, v.aliceToken, "4242424242424242", "visa", "4242")
		sub := v.subscribe(t, v.aliceToken, "moved-renewal", 24, 10_000_000, first)
		require.Nil(t, sub.PaymentMethodID)

		// A new default takes the subscription's agreement, stored by a
		// verification on its account.
		setDefaultCard(t, v.authorityWorld, v.aliceToken, second.ID)
		card, cited := agreementOf(t, v.authorityWorld, sub.ID)
		require.Equal(t, second.ID, card)

		// The next renewal charges it, citing that agreement.
		fleet := startVaultFleet(t, v)
		due := *sub.CurrentPeriodEndsAt
		v.clock.Advance(due.Sub(v.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewedPast(t, v.authorityWorld, sub.ID, due)
		require.Equal(t, 1, approvedSales(v.journal, "1111"))
		require.Equal(t, 1, approvedSales(v.journal, "4242"))
		require.Equal(t, cited, lastSale(t, v.journal, "4242").Initial)
	})

	t.Run("OR-J12-S209/keeping-the-default-at-checkout-gives-the-purchase-its-own-card", func(t *testing.T) {
		v := newVaultCards(t, false, false)
		first := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		second := v.saveCard(t, v.aliceToken, "4242424242424242", "visa", "4242")
		alice := first.CustomerID
		older := v.subscribe(t, v.aliceToken, "default-plan", 24, 10_000_000, first)

		// The customer keeps their default: the new card pays its own
		// subscription and nothing else moves.
		kept := buyKeeping(t, v, "kept-plan", second)
		require.Equal(t, &first.ID, defaultCard(t, v.alpha, alice))
		require.Equal(t, &second.ID, kept.PaymentMethodID, "the purchase keeps the card it chose")
		card, _ := agreementOf(t, v.authorityWorld, kept.ID)
		require.Equal(t, second.ID, card)
		require.Nil(t, ownCard(t, v.authorityWorld, older.ID))
		card, _ = agreementOf(t, v.authorityWorld, older.ID)
		require.Equal(t, first.ID, card)
	})

	t.Run("OR-J12-S210/paying-a-renewal-with-another-card-makes-it-the-default", func(t *testing.T) {
		v := newVaultCards(t, false, false)
		first := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		second := v.saveCard(t, v.aliceToken, "4242424242424242", "visa", "4242")
		sub := v.subscribe(t, v.aliceToken, "paid-renewal", 24, 10_000_000, first)
		fleet := startVaultFleet(t, v)
		v.journal.core.SetDecline("1111", "202")
		due := *sub.CurrentPeriodEndsAt
		v.clock.Advance(due.Sub(v.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, v.authorityWorld, sub.ID, "past_due")

		// The customer pays the renewal with another card: it becomes the
		// default, which the subscription keeps following.
		status, raw := payMyRenewal(t, v.authorityWorld, renewalInvoice(t, v.authorityWorld, sub.ID, due), second.ID, "pay-with-another-card")
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Eventually(t, func() bool {
			return renewalInvoice(t, v.authorityWorld, sub.ID, due).Status == billing.InvoicePaid
		}, 20*time.Second, 20*time.Millisecond, "the renewal is paid")
		require.Equal(t, &second.ID, defaultCard(t, v.alpha, first.CustomerID))
		require.Nil(t, ownCard(t, v.authorityWorld, sub.ID), "it still follows the default")
		card, _ := agreementOf(t, v.authorityWorld, sub.ID)
		require.Equal(t, second.ID, card)
	})

	t.Run("OR-J12-S211/one-customer-has-a-default-at-each-merchant", func(t *testing.T) {
		a, journal := newNMIWorld(t, func(w *world) {
			beta := cfgMerchant(w.cfg, "beta")
			beta.PSPs = billing.PSPs{"nmi": openrails.NMIPSP{GatewayID: "critical-gateway-beta", Environment: billing.EnvironmentTest, SecurityKey: "critical-nmi-key-beta",
				WebhookSigningSecret: "critical-nmi-webhook-beta", TokenizationKey: "critical-collect-key-beta"}.PSPConfig()}
			setCfgMerchant(&w.cfg, "beta", beta)
		})
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		atBeta := a.signedToken(t, func(_ map[string]any, claims map[string]any) {
			claims["group_id"] = a.beta.MerchantID().String()
		})
		status, raw := a.request(t, http.MethodGet, "/v1/me", atBeta, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		card := func(last4 string) string {
			return journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: last4, Exp: "1235"})
		}

		// The same customer saves a card at each merchant and makes it the
		// default there.
		alphaCard := saveStoredCard(t, a, a.aliceToken, billing.PSPID(pspIDs(t, a.alpha)["nmi"]), card("1881"))
		betaCard := saveStoredCard(t, a, atBeta, billing.PSPID(pspIDs(t, a.beta)["nmi"]), card("2992"))
		require.Equal(t, alice, alphaCard.CustomerID)
		require.Equal(t, alice, betaCard.CustomerID)
		setDefaultCard(t, a, a.aliceToken, alphaCard.ID)
		setDefaultCard(t, a, atBeta, betaCard.ID)

		// A purchase at one merchant with a new card makes it the default
		// there alone.
		sub := buyNMIEngine(t, a, journal, a.aliceToken, "alpha-plan", "3003")
		bought := defaultCard(t, a.alpha, alice)
		require.NotNil(t, bought)
		require.NotEqual(t, alphaCard.ID, *bought, "the card paid with is alpha's default")
		agreed, _ := agreementOf(t, a, sub.ID)
		require.Equal(t, *bought, agreed)
		require.Equal(t, &betaCard.ID, defaultCard(t, a.beta, alice), "beta's default is its own")

		// A default changed at the other merchant leaves this one's.
		another := saveStoredCard(t, a, atBeta, billing.PSPID(pspIDs(t, a.beta)["nmi"]), card("4114"))
		setDefaultCard(t, a, atBeta, another.ID)
		require.Equal(t, &another.ID, defaultCard(t, a.beta, alice))
		require.Equal(t, bought, defaultCard(t, a.alpha, alice))

		// Neither merchant's card can be the other's default.
		status, raw = a.request(t, http.MethodPut, "/v1/me/default-payment-method", atBeta, billing.SetDefaultPaymentMethodParams{PaymentMethodID: alphaCard.ID})
		require.Equal(t, http.StatusNotFound, status, string(raw))
	})
}
