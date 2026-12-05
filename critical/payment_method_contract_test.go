//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

func saveMethod(t *testing.T, a *authorityWorld, p *providerLedger, bearer, last4 string, decline ...string) *billing.PaymentMethod {
	t.Helper()
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, psps.Items, 1)
	card := stripemock.Card{Brand: "visa", Last4: last4}
	if len(decline) > 0 {
		card.Decline = decline[0]
	}
	token := p.core.NewPaymentMethod(card)
	status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", bearer, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID, Token: token})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var method billing.PaymentMethod
	require.NoError(t, json.Unmarshal(raw, &method))
	return &method
}

// buyWithCard is alice buying a daily plan in currency with a saved card; the
// engine renews it.
func buyWithCard(t *testing.T, a *authorityWorld, key string, currency catalog.Currency, method billing.PaymentMethodID) billing.Subscription {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{key + ":member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key, Currency: currency, Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decIn(10_000_000, currency), BillingIntervalHours: ptr(24)}})
	require.NoError(t, err)
	buy := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decIn(10_000_000, currency)),
		Payment: &billing.PaymentParams{PaymentMethodID: &method}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, buy, map[string]string{"Idempotency-Key": "buy-" + key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	require.Equal(t, "engine", string(sub.CollectionPolicy))
	return *sub
}

// myMethods are alice's saved cards by id.
func myMethods(t *testing.T, a *authorityWorld) map[billing.PaymentMethodID]billing.PaymentMethod {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var page billing.ListPage[billing.PaymentMethod]
	require.NoError(t, json.Unmarshal(raw, &page))
	out := map[billing.PaymentMethodID]billing.PaymentMethod{}
	for _, m := range page.Items {
		out[m.ID] = m
	}
	return out
}

// paidSubscriptions are the subscriptions a card pays.
func paidSubscriptions(m billing.PaymentMethod) []billing.SubscriptionID {
	out := []billing.SubscriptionID{}
	for _, s := range m.Subscriptions {
		out = append(out, s.ID)
	}
	return out
}

// myDefault is alice's default card, as GET /v1/me reads it.
func myDefault(t *testing.T, a *authorityWorld) *billing.PaymentMethodID {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/me", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var me billing.CustomerAccount
	require.NoError(t, json.Unmarshal(raw, &me))
	return me.DefaultPaymentMethodID
}

func TestPaymentMethodContracts(t *testing.T) {
	t.Run("OR-J12-S84/one-default-pays-a-usd-and-a-eur-subscription-without-a-card-of-their-own", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		first := saveMethod(t, a, p, a.aliceToken, "4242")
		setDefaultCard(t, a, a.aliceToken, first.ID)
		dollars := buyWithCard(t, a, "dollar-plan", "USD", first.ID)
		euros := buyWithCard(t, a, "euro-plan", "EUR", first.ID)
		require.Nil(t, dollars.PaymentMethodID, "bought with the default, it follows the default")
		require.Nil(t, euros.PaymentMethodID, "in either currency")
		require.ElementsMatch(t, []billing.SubscriptionID{dollars.ID, euros.ID}, paidSubscriptions(myMethods(t, a)[first.ID]))

		// One change, no currency: the new card pays both.
		second := saveMethod(t, a, p, a.aliceToken, "5556")
		setDefaultCard(t, a, a.aliceToken, second.ID)
		require.Equal(t, &second.ID, myDefault(t, a))
		methods := myMethods(t, a)
		require.True(t, methods[second.ID].Default)
		require.False(t, methods[first.ID].Default)
		require.ElementsMatch(t, []billing.SubscriptionID{dollars.ID, euros.ID}, paidSubscriptions(methods[second.ID]))
		require.Empty(t, methods[first.ID].Subscriptions)
		for _, sub := range []billing.Subscription{dollars, euros} {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Nil(t, current.PaymentMethodID, "it still follows the default")
			i := slices.IndexFunc(methods[second.ID].Mandates, func(m billing.Mandate) bool {
				return m.Kind == billing.MandateRecurring && m.SubscriptionID != nil && *m.SubscriptionID == sub.ID
			})
			require.GreaterOrEqual(t, i, 0, "its recurring agreement moved onto the new default")
		}
		unscheduled := slices.IndexFunc(methods[second.ID].Mandates, func(m billing.Mandate) bool { return m.Kind == billing.MandateUnscheduled })
		require.GreaterOrEqual(t, unscheduled, 0, "one collection agreement, the customer's")
	})
	t.Run("OR-J12-S85/a-default-change-is-refused-when-a-following-subscription-is-on-another-psp-account", func(t *testing.T) {
		a, journal := newNMIWorld(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.PSPs["second"] = openrails.NMIPSP{GatewayID: "second-gateway", Environment: billing.EnvironmentTest, SecurityKey: "critical-second-nmi-key",
				WebhookSigningSecret: "critical-second-nmi-webhook", TokenizationKey: "critical-second-collect-key"}.PSPConfig()
			// Both accounts sell: the rail kind alone names only the account keyed "nmi".
			m.PSPRouting = &[]billing.PSPRoutingRule{{Prefer: []string{"nmi", "second"}}}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		listed, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		psps := map[string]billing.PSPID{}
		for _, psp := range listed.Items {
			require.Equal(t, billing.PSPStatusActive, psp.Status, psp.Key)
			psps[psp.Key] = psp.ID
		}
		require.Len(t, psps, 2)
		save := func(psp billing.PSPID, last4 string) billing.PaymentMethod {
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psp,
				Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: last4, Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
			require.Equal(t, http.StatusCreated, status, string(raw))
			var method billing.PaymentMethod
			require.NoError(t, json.Unmarshal(raw, &method))
			return method
		}
		onSecond := save(psps["second"], "1881")
		setDefaultCard(t, a, a.aliceToken, onSecond.ID)
		// A euro plan on the second account follows the default.
		euros := buyWithCard(t, a, "euro-plan", "EUR", onSecond.ID)
		require.Nil(t, euros.PaymentMethodID)
		require.Equal(t, psps["second"], euros.PSPID)

		// A dollar default on the first account would leave the euro plan on a
		// card its account cannot charge: refused, whatever the currency.
		onFirst := save(psps["nmi"], "4242")
		status, raw := a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: onFirst.ID})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_method_psp_mismatch"`)

		// Nothing changed.
		require.Equal(t, &onSecond.ID, myDefault(t, a))
		methods := myMethods(t, a)
		require.True(t, methods[onSecond.ID].Default)
		require.False(t, methods[onFirst.ID].Default)
		require.Equal(t, []billing.SubscriptionID{euros.ID}, paidSubscriptions(methods[onSecond.ID]))
		require.Empty(t, methods[onFirst.ID].Subscriptions)
		require.False(t, slices.ContainsFunc(methods[onFirst.ID].Mandates, func(m billing.Mandate) bool { return m.Kind == billing.MandateUnscheduled }),
			"the refused card carries no collection agreement")
		current, err := a.alpha.Subscriptions().Get(t.Context(), euros.ID)
		require.NoError(t, err)
		require.Nil(t, current.PaymentMethodID)
	})
	t.Run("OR-J12-S78/an-imported-card-not-yet-paid-with-gets-a-plain-default-refusal", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		vaultID := journal.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"})
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		imported, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
			AsOf: a.clock.Now(), DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers: []billing.DeclaredCustomer{{Customer: customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{
				SourceID: "card-" + vaultID, Customer: customer, Rail: "nmi", RailCustomerRef: vaultID, RailMethodRef: journal.core.Vault(vaultID).BillingID,
			}},
		})
		require.NoError(t, err)
		require.Empty(t, imported.Blocked, "%+v", imported.Reasons)
		status, raw := a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var methods billing.ListPage[billing.PaymentMethod]
		require.NoError(t, json.Unmarshal(raw, &methods))
		require.Len(t, methods.Items, 1)
		require.False(t, methods.Items[0].Reusable)
		require.Contains(t, string(raw), `"default_eligible":false`)
		status, raw = a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: methods.Items[0].ID})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		var refusal struct {
			Error billing.ErrorDetails `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &refusal))
		require.Equal(t, billing.CodeDefaultPaymentMethodInvalid, refusal.Error.Code)
		require.Equal(t, "Pay once with this card before making it your default.", refusal.Error.Message)

		sub, _ := importNMISchedule(t, a, journal, catalog.Field[int]{}, nil)
		require.NotNil(t, sub.PaymentMethodID)
		status, raw = a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &methods))
		require.Len(t, methods.Items, 2)
		i := slices.IndexFunc(methods.Items, func(m billing.PaymentMethod) bool { return m.ID == *sub.PaymentMethodID })
		require.GreaterOrEqual(t, i, 0)
		recurring := methods.Items[i]
		require.Len(t, recurring.Mandates, 1)
		require.Equal(t, billing.MandateRecurring, recurring.Mandates[0].Kind)
		require.Equal(t, billing.MandateActive, recurring.Mandates[0].Status)
		require.NotNil(t, recurring.Mandates[0].InitialTransactionID)
		listed, err := json.Marshal(recurring)
		require.NoError(t, err)
		require.Contains(t, string(listed), `"default_eligible":false`)
		status, raw = a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: *sub.PaymentMethodID})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &refusal))
		require.Equal(t, billing.CodeDefaultPaymentMethodInvalid, refusal.Error.Code)
		require.Equal(t, "Pay once with this card before making it your default.", refusal.Error.Message)

		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{
			PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "5556", Exp: "1235"}), BillingDetails: billedTo("US", "10001"),
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var saved billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &saved))
		status, raw = a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &methods))
		require.Len(t, methods.Items, 3)
		i = slices.IndexFunc(methods.Items, func(m billing.PaymentMethod) bool { return m.ID == saved.ID })
		require.GreaterOrEqual(t, i, 0)
		listed, err = json.Marshal(methods.Items[i])
		require.NoError(t, err)
		require.Contains(t, string(listed), `"default_eligible":true`)
		status, raw = a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: saved.ID})
		require.Equal(t, http.StatusOK, status, string(raw))
	})
	t.Run("OR-J12-S81/a-parked-card-is-not-offered-as-a-default", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{
			PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001"),
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var saved billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &saved))
		require.Equal(t, billing.PaymentMethodActive, saved.Status, "the save answers the card as stored")
		require.True(t, saved.DefaultEligible)
		require.NotEmpty(t, saved.Mandates)

		// A removal NMI cannot confirm waits for support to finish it: the
		// vault is already gone, so no retry can. The card is removed at once.
		vaults := journal.core.Vaults()
		require.Len(t, vaults, 1)
		journal.core.RemoveVault(vaults[0].ID)
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+saved.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		removal := readCardRemoval(t, raw)
		require.Equal(t, billing.PaymentMethodRemovalNeedsSupport, removal.Status)
		var cardStatus string
		var operation uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT m.status, i.id FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" m JOIN "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+
			" i ON i.merchant_id = m.merchant_id AND i.idempotency_key = 'payment_method_delete:' || m.id::text WHERE m.merchant_id = $1 AND m.id = $2",
			a.alpha.MerchantID().UUID(), saved.ID.UUID()).Scan(&cardStatus, &operation))
		require.Equal(t, "removed", cardStatus, "the unconfirmed removal ends the card")
		require.Equal(t, removal.Reference.UUID(), operation)

		status, raw = a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var methods billing.ListPage[billing.PaymentMethod]
		require.NoError(t, json.Unmarshal(raw, &methods))
		require.Len(t, methods.Items, 1)
		pending := methods.Items[0]
		require.Len(t, pending.Mandates, len(saved.Mandates), "an unconfirmed erasure keeps the card's agreements")
		for i, m := range pending.Mandates {
			require.Equal(t, saved.Mandates[i].ID, m.ID)
			require.Equal(t, billing.MandateActive, m.Status)
		}
		require.False(t, pending.DefaultEligible, "a removed card is not offered as a default")
		status, raw = a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: saved.ID})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"default_payment_method_invalid"`)
	})
	t.Run("OR-J12-S77/a-saved-card-payment-is-not-refused-for-another-customers-declines", func(t *testing.T) {
		a, journal := newNMIWorld(t, func(w *world) {
			w.cfg.RateLimits = paymentLimitOnly
		})
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		save := func(bearer string, card nmimock.Card) (int, []byte) {
			return a.request(t, http.MethodPost, "/v1/me/payment-methods", bearer, billing.CreatePaymentMethodParams{
				PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(card), BillingDetails: billedTo("US", "10001"),
			})
		}
		card := nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}
		status, raw := save(a.bobToken, card)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var bobCard billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &bobCard))
		status, raw = save(a.aliceToken, card)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var aliceCard billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &aliceCard))
		for i := range 6 {
			status, raw = save(a.aliceToken, nmimock.Card{Brand: "visa", Last4: "0002", Exp: "1235", Decline: "200"})
			require.Equal(t, http.StatusPaymentRequired, status, "decline %d: %s", i, raw)
			require.Contains(t, string(raw), `"code":"card_declined"`)
		}
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "shared-address", DisplayName: "Shared address"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)}})
		require.NoError(t, err)
		pay := func(bearer string, method billing.PaymentMethodID, key string) (int, []byte) {
			return a.request(t, http.MethodPost, "/v1/me/checkout-sessions", bearer, billing.CreateMyCheckoutSessionParams{
				Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)),
				Payment: &billing.PaymentParams{PaymentMethodID: &method},
			}, map[string]string{"Idempotency-Key": key})
		}
		status, raw = pay(a.bobToken, bobCard.ID, "bob-saved-card")
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, billing.InvoicePaid, invoice.Status, string(raw))
		status, raw = save(a.bobToken, card)
		require.Equal(t, http.StatusTooManyRequests, status, string(raw))
		require.Contains(t, string(raw), `"code":"card_attempts_blocked"`)
		status, raw = pay(a.aliceToken, aliceCard.ID, "alice-saved-card")
		require.Equal(t, http.StatusTooManyRequests, status, string(raw))
		require.Contains(t, string(raw), `"code":"card_attempts_blocked"`)
	})
	t.Run("OR-J12-S15/a-hyperswitch-card-save-consults-the-card-testing-ledger", func(t *testing.T) {
		// HyperSwitch answers nothing: a save that reaches it is counted and
		// refused as unavailable.
		var asked atomic.Int32
		a, journal := newNMIWorld(t, func(w *world) {
			hyperswitch := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, _ *http.Request) {
				asked.Add(1)
				http.Error(out, "fixture answers nothing", http.StatusServiceUnavailable)
			}))
			t.Cleanup(hyperswitch.Close)
			w.cfg.HyperSwitch = billing.HyperSwitchConfig{APIBaseURL: hyperswitch.URL, SDKURL: hyperswitch.URL + "/sdk"}
			merchant := cfgMerchant(w.cfg, "alpha")
			merchant.Custodians = billing.Custodians{"hs": {Kind: billing.CardVaultHyperSwitch, Environment: billing.EnvironmentTest, AccountID: "merchant_critical",
				Settings: map[string]any{"public_api_key": "pk_snd_critical", "profile_id": "pro_critical"}, Secrets: map[string]string{"api_key": "snd_critical_private"}}}
			merchant.PSPs["hs"] = openrails.NMIPSP{GatewayID: "critical-hyperswitch", Environment: billing.EnvironmentTest, Custodian: "hs", SecurityKey: "critical-hs-key", WebhookSigningSecret: "critical-hs-webhook"}.PSPConfig()
			setCfgMerchant(&w.cfg, "alpha", merchant)
		})
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 2)
		ids := map[string]billing.PSPID{}
		for _, psp := range psps.Items {
			ids[psp.Key] = psp.ID
		}
		save := func(key string) (int, []byte) {
			return a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: ids["hs"],
				BillingDetails: &billing.BillingDetails{Name: ptr("Alice Buyer"), Email: ptr("alice@critical.invalid")}}, map[string]string{"Idempotency-Key": key})
		}
		before := asked.Load()
		status, raw := save("hyperswitch-unblocked")
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		require.Equal(t, before+1, asked.Load(), "an unblocked customer's save asks HyperSwitch")
		// Six cards the issuer refuses, saved at the PSP's own vault, block the
		// customer for the window.
		for i := range 6 {
			token := journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "0002", Exp: "1235", Decline: "200"})
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: ids["nmi"], Token: token, BillingDetails: billedTo("US", "10001")})
			require.Equal(t, http.StatusPaymentRequired, status, "decline %d: %s", i, raw)
			require.Contains(t, string(raw), `"code":"card_declined"`)
		}
		status, raw = save("hyperswitch-blocked")
		require.Equal(t, http.StatusTooManyRequests, status, string(raw))
		require.Contains(t, string(raw), `"code":"card_attempts_blocked"`)
		require.Equal(t, before+1, asked.Load(), "a blocked customer's save never reaches HyperSwitch")
	})
	t.Run("OR-J12-S04/provider-detach-after-acceptance-preserves-payment-and-replay", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		saved := saveMethod(t, a, p, a.aliceToken, "4242")
		setup := p.core.Submitted("/v1/setup_intents")
		require.Len(t, setup, 1)
		input := saleInput(t, a, p)
		input.Payment, input.Reusable = &billing.PaymentParams{PaymentMethodID: &saved.ID}, nil
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		p.mu.Lock()
		p.responseGate = gate
		p.mu.Unlock()
		defer gate.unblock()
		type response struct {
			status int
			raw    []byte
			err    error
		}
		finished := make(chan response, 1)
		go func() {
			status, raw, err := a.do(t.Context(), http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "owned-card-sale"})
			finished <- response{status, raw, err}
		}()
		select {
		case <-gate.arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("checkout did not reach the provider acceptance barrier")
		}
		require.Len(t, p.effects(t), 1)
		status, raw := a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+saved.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_method_delete_unsupported"`)
		// Stripe owns removal for this rail. The provider detaches its card
		// after accepting the debit, before OpenRails receives that evidence.
		p.core.Detach(setup[0].Form.Get("payment_method"))
		gate.unblock()
		answer := <-finished
		require.NoError(t, answer.err)
		require.Equal(t, http.StatusCreated, answer.status, string(answer.raw))
		accepted := readCheckout(t, answer.raw)
		paid := paidCheckoutInvoice(t, a, answer.raw)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "owned-card-sale"})
		require.Equal(t, http.StatusOK, status, string(raw))
		replay := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, replay.Status)
		require.Equal(t, accepted.ID, replay.ID)
		require.Equal(t, accepted.InvoiceID, replay.InvoiceID)
		require.Equal(t, paid.Payment.PaymentID, replay.Payment.PaymentID)
		require.NotNil(t, paid.Payment.PaymentID)
		payment, err := a.alpha.Payments().Get(t.Context(), *paid.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, payment.Status)
		require.Equal(t, decUSD(30_000_000), payment.Amount)
		require.Len(t, p.effects(t), 1)
		require.EqualValues(t, 3000, p.effects(t)[0].Amount)
	})
	t.Run("OR-J12-S02/foreign-reused-and-removed-card-references-cannot-pay", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		saved := saveMethod(t, a, p, a.aliceToken, "4242")
		calls := p.core.Submitted("/v1/setup_intents")
		require.Len(t, calls, 1)
		token := calls[0].Form.Get("payment_method")
		require.NotEmpty(t, token)
		request := billing.CreatePaymentMethodParams{PSPID: *saved.PSPID, Token: token}
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, request)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var replay billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &replay))
		require.Equal(t, saved.ID, replay.ID)
		require.Len(t, p.core.Submitted("/v1/setup_intents"), 1)
		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.bobToken, request)
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_method_stale"`)
		status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods/"+saved.ID.String()+"/confirm", a.bobToken, billing.ConfirmPaymentMethodParams{})
		require.Equal(t, http.StatusNotFound, status, string(raw))
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+saved.ID.String(), a.bobToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+saved.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_method_delete_unsupported"`)
		status, raw = a.request(t, http.MethodGet, "/v1/me/payment-methods", a.bobToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var methods billing.ListPage[billing.PaymentMethod]
		require.NoError(t, json.Unmarshal(raw, &methods))
		require.Empty(t, methods.Items)
		require.Empty(t, p.effects(t))
		facts, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled", "invoice.paid"}, Limit: 100})
		require.NoError(t, err)
		require.Empty(t, facts.Events)

		// NMI owns the public removal contract; a truly removed stored method
		// must be unusable afterward, even with its formerly valid public ID.
		nmi, journal := newNMIWorld(t)
		enableLifecycleMaintenance(t, nmi)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), nmi.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		status, raw = nmi.request(t, http.MethodPost, "/v1/me/payment-methods", nmi.aliceToken, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(nmimock.Card{Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var old billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &old))
		status, raw = nmi.request(t, http.MethodDelete, "/v1/me/payment-methods/"+old.ID.String(), nmi.aliceToken, nil)
		require.Equal(t, http.StatusNoContent, status, string(raw))
		product, err := invoke[*billing.Product](t.Context(), nmi.alpha, "CreateProduct", billing.CreateProductParams{Key: "removed-card", DisplayName: "Removed card purchase"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), nmi.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(30_000_000)}})
		require.NoError(t, err)
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(30_000_000)), Payment: &billing.PaymentParams{PaymentMethodID: &old.ID}}
		status, raw = nmi.request(t, http.MethodPost, "/v1/me/checkout-sessions", nmi.aliceToken, input, map[string]string{"Idempotency-Key": "removed-card-purchase"})
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_method_stale"`)
		journal.money(t, 0, 0)
		facts, err = invoke[*billing.EventPage](t.Context(), nmi.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled", "invoice.paid"}, Limit: 100})
		require.NoError(t, err)
		require.Empty(t, facts.Events)
	})
	t.Run("OR-J12-S03/default-and-attached-card-change-preserve-accepted-instrument", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		replacement := saveMethod(t, a, p, a.aliceToken, "5556")
		require.Equal(t, billing.PaymentMethodActive, replacement.Status)
		due := *sub.CurrentPeriodEndsAt
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		p.mu.Lock()
		p.responseGate = gate
		p.mu.Unlock()
		defer gate.unblock()
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		select {
		case <-gate.arrived:
		case <-time.After(15 * time.Second):
			t.Fatal("accepted renewal never reached provider")
		}
		// The subscription follows the default its purchase set: neither a new
		// default nor its own card moves it while the renewal is in flight.
		require.Nil(t, sub.PaymentMethodID)
		status, raw := a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: replacement.ID})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"rebill_terms_committed"`)
		_, err := invoke[*billing.Subscription](t.Context(), a.alpha, "SetSubscriptionPaymentMethod", sub.ID, billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &replacement.ID})
		require.Error(t, err)
		var refusal *billing.StatusError
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, billing.CodeRebillTermsCommitted, refusal.Code)
		gate.unblock()
		renewalSettled(t, a, p, sub, due)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, sub.PaymentMethodID, current.PaymentMethodID)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 2)
		for _, payment := range payments.Items {
			require.Equal(t, decUSD(10_000_000), payment.Amount)
		}
		calls := p.core.Submitted("/v1/payment_intents")
		require.Len(t, calls, 2)
		require.Equal(t, calls[0].Form.Get("payment_method"), calls[1].Form.Get("payment_method"))
	})
	t.Run("OR-J12-S01/owned-card-setup-confirms-once-without-a-charge", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		saved := saveMethod(t, a, p, a.aliceToken, "4242", "auth")
		require.Equal(t, billing.PaymentMethodRequiresAction, saved.Status)
		require.NotNil(t, saved.NextAction)
		setup, _, ok := strings.Cut(saved.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok)
		require.True(t, p.core.AuthenticateSetup(setup), "only the external bank completes authentication")
		for range 2 {
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods/"+saved.ID.String()+"/confirm", a.aliceToken, billing.ConfirmPaymentMethodParams{})
			require.Equal(t, http.StatusOK, status, string(raw))
			var confirmed billing.PaymentMethod
			require.NoError(t, json.Unmarshal(raw, &confirmed))
			require.Equal(t, saved.ID, confirmed.ID)
			require.Equal(t, billing.PaymentMethodActive, confirmed.Status)
			require.Equal(t, saved.CustomerID, confirmed.CustomerID)
			require.Nil(t, confirmed.NextAction)
			require.Equal(t, "4242", *confirmed.Card.Last4)
		}
		status, raw := a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var methods billing.ListPage[billing.PaymentMethod]
		require.NoError(t, json.Unmarshal(raw, &methods))
		require.Len(t, methods.Items, 1)
		require.Equal(t, saved.ID, methods.Items[0].ID)
		require.Len(t, p.core.Submitted("/v1/setup_intents"), 1)
		require.Empty(t, p.effects(t), "saving and confirming a card never collects money")
	})
}
