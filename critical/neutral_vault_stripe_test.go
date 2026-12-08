//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	hscust "github.com/open-rails/openrails/internal/custodians/hyperswitch"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/stretchr/testify/require"
)

func stripeCustodyWorld(t *testing.T) (*authorityWorld, *providerLedger, *merchantBT) {
	t.Helper()
	vendor := newMerchantBT(t)
	t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
	t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
	vault := vaulttest.New(t)
	a, p := newPaymentWorld(t, func(w *world) {
		w.cfg.Vault = vault.Config()
		w.deps.Vault = vault.Client()
		vendor.stripeGateway = w.deps.StripeTransport
		target, err := url.Parse(vendor.server.URL)
		require.NoError(t, err)
		wire := http.DefaultTransport.(*http.Transport).Clone()
		t.Cleanup(wire.CloseIdleConnections)
		w.deps.BasisTheoryTransport = custodianProbeWire{loopback: loopbackWire{target: target, wire: wire}, wire: wire}
		for i := range w.cfg.Merchants {
			w.cfg.Merchants[i].MerchantDocument = billing.MerchantDocument{Slug: w.cfg.Merchants[i].Slug}
		}
	})
	_, err := invoke[*billing.CardVault](t.Context(), a.alphaRemote, "SetCardVault", "owned", billing.SetCardVaultParams{
		ExpectedRevision: 0,
		Kind:             "basis_theory",
		Environment:      "test",
		AccountID:        merchantBTTenant,
		Settings:         map[string]any{"public_api_key": "public-merchant"},
		Credentials:      map[string]string{"api_key": "private-merchant"},
	})
	require.NoError(t, err)
	return a, p, vendor
}

func stripeVaultPSPInput(key, cardVault string) billing.CreatePSPParams {
	return billing.CreatePSPParams{
		Key:            key,
		Rail:           billing.RailStripe,
		Environment:    "test",
		CardVault:      cardVault,
		PSPAccount:     billing.PSPAccount{AccountID: "acct_e2e"},
		PublishableKey: "pk_test_critical",
		Credentials:    map[string]string{"secret_key": "sk_test_critical", "webhook_signing_secret": "whsec_critical_fixture"},
	}
}

func TestNeutralVaultStripeCharges(t *testing.T) {
	t.Run("OR-J12-S217/stripe-psp-declaring-a-neutral-vault-probes-raw-card-access-at-arming", func(t *testing.T) {
		a, p, _ := stripeCustodyWorld(t)

		p.core.SetRawCardAccess(false)
		_, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", stripeVaultPSPInput("stripe-raw-denied", "owned"))
		pspRefusal(t, err, http.StatusConflict, billing.CodeStripeRawCardDataNotEnabled)

		// A non-custodial Stripe PSP does not require raw-card access and creates cleanly.
		native, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", stripeVaultPSPInput("stripe-native", ""))
		require.NoError(t, err)

		// Attaching a neutral vault while raw-card access is disabled is refused.
		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", native.ID, billing.UpdatePSPParams{CardVault: ptr("owned")})
		pspRefusal(t, err, http.StatusConflict, billing.CodeStripeRawCardDataNotEnabled)

		// Once raw-card API permission is enabled on the Stripe account, arming succeeds.
		p.core.SetRawCardAccess(true)
		updated, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", native.ID, billing.UpdatePSPParams{CardVault: ptr("owned")})
		require.NoError(t, err)
		require.Equal(t, "owned", updated.CardVault)
	})

	t.Run("OR-J12-S218/basis-theory-card-pays-one-off-saved-and-mit-renewal-through-stripe-with-network-transaction-id", func(t *testing.T) {
		a, p, vendor := stripeCustodyWorld(t)
		psp := takingPSP(t, a.alphaRemote, stripeVaultPSPInput("stripe-bt", "owned"))

		// 1. One-off checkout with a freshly collected Basis Theory token intent.
		oneOff := oneTimePrice(t, a, "bt-stripe-oneoff", amount("12 USD"))
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: oneOff}},
			ExpectedTotal: ptr(decUSD(12_000_000)),
			Payment:       &billing.PaymentParams{Token: vendor.collect(merchantBTTenant), PSPID: &psp.ID},
			Reusable:      ptr(false),
		}, map[string]string{"Idempotency-Key": "bt-stripe-oneoff"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)

		calls := p.core.Submitted("/v1/payment_intents")
		require.Len(t, calls, 1)
		require.Equal(t, "4242424242424242", calls[0].Form.Get("payment_method_data[card][number]"))
		require.Equal(t, "false", calls[0].Form.Get("off_session"))
		require.True(t, strings.HasPrefix(calls[0].IdempotencyKey, "engine:"))

		// 2. Save a card in Basis Theory through the Stripe PSP (verified via SetupIntent).
		card := saveStoredCard(t, a, a.aliceToken, psp.ID, vendor.collect(merchantBTTenant))
		kind, named, bound := cardVault(t, a, card.ID)
		require.Equal(t, "basis_theory", kind)
		require.Nil(t, named, "neutral-vault card is bound to no PSP")
		require.Nil(t, bound)
		require.NotEmpty(t, p.core.Submitted("/v1/setup_intents"), "card save verified via Stripe SetupIntent through proxy")

		// 3. Start a recurring subscription with the saved Basis Theory card through Stripe.
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "bt-stripe-sub", DisplayName: "BT Stripe Sub", Entitlements: []string{"bt:stripe"},
		})
		require.NoError(t, err)
		recurringPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID:       product.ID,
			Currency:        "USD",
			Kind:            "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(25_000_000), BillingIntervalHours: ptr(24)},
		})
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: recurringPrice.ID}},
			ExpectedTotal: ptr(decUSD(25_000_000)),
			Payment:       &billing.PaymentParams{PaymentMethodID: &card.ID},
		}, map[string]string{"Idempotency-Key": "bt-stripe-sub-init"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)

		// Verify network_transaction_id was recorded write-once on payment_methods and mandates.
		var cardNTID string
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT COALESCE(network_transaction_id, '') FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), card.ID.UUID()).Scan(&cardNTID))
		require.True(t, strings.HasPrefix(cardNTID, "ntid_ch_"), "payment_methods.network_transaction_id should capture scheme TID, got %q", cardNTID)

		var mandateNTID string
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT COALESCE(network_transaction_id, '') FROM "+pgx.Identifier{a.schema, "mandates"}.Sanitize()+" WHERE merchant_id = $1 AND payment_method_id = $2 AND kind = 'recurring' AND status = 'active'",
			a.alpha.MerchantID().UUID(), card.ID.UUID()).Scan(&mandateNTID))
		require.Equal(t, cardNTID, mandateNTID, "recurring mandate should record the same network_transaction_id")

		// 4. Advance past the first billing period and run the engine renewal (MIT).
		subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: card.CustomerID})
		require.NoError(t, err)
		require.Len(t, subs.Items, 1)
		sub := subs.Items[0]
		require.NotNil(t, sub.CurrentPeriodEndsAt)
		due := *sub.CurrentPeriodEndsAt

		fleet := startFleet(t, a.world)
		a.clock.advanceTo(due)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			cur, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && cur.CurrentPeriodEndsAt != nil && cur.CurrentPeriodEndsAt.After(due)
		}, 15*time.Second, 20*time.Millisecond, "engine renewal on Basis Theory card through Stripe should settle")

		calls = p.core.Submitted("/v1/payment_intents")
		require.Len(t, calls, 3, "expected one-off + initial subscription + renewal PaymentIntents")
		renewal := calls[2]
		require.Equal(t, "true", renewal.Form.Get("off_session"))
		require.Equal(t, cardNTID, renewal.Form.Get("payment_method_options[card][mit_exemption][network_transaction_id]"), "MIT renewal must forward recorded network_transaction_id")
		require.True(t, strings.HasPrefix(renewal.IdempotencyKey, "engine:"))
	})

	t.Run("OR-J12-S219/basis-theory-3ds-card-through-stripe-returns-requires-action-and-settles-after-authentication", func(t *testing.T) {
		a, p, vendor := stripeCustodyWorld(t)
		psp := takingPSP(t, a.alphaRemote, stripeVaultPSPInput("stripe-3ds", "owned"))

		const card3DS = "4000000000003155"
		p.core.SetRawCardDecline(card3DS, "auth")
		tokenIntent := vendor.collectCard(merchantBTTenant, card3DS, basistheory.CardDetails{
			Last4: "3155", Brand: "visa", ExpirationMonth: 12, ExpirationYear: 2035,
		})
		price := oneTimePrice(t, a, "bt-stripe-3ds-pass", amount("18 USD"))

		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price}},
			ExpectedTotal: ptr(decUSD(18_000_000)),
			Payment:       &billing.PaymentParams{Token: tokenIntent, PSPID: &psp.ID},
			Reusable:      ptr(false),
		}, map[string]string{"Idempotency-Key": "bt-stripe-3ds"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		waiting := readCheckout(t, raw)
		require.Equal(t, billing.PaymentIntentRequiresAction, waiting.Payment.Status)
		require.NotNil(t, waiting.Payment.NextAction)
		require.Equal(t, "authenticate", waiting.Payment.NextAction.Type)
		intentID, _, ok := strings.Cut(waiting.Payment.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok, "authenticate action must return Stripe client_secret")

		require.True(t, p.core.Authenticate(intentID))
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+waiting.ID.String()+"/confirm", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		completed := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, completed.Status)
		require.NotNil(t, completed.InvoiceID)
	})

	t.Run("OR-J12-S220/hyperswitch-stripe-connector-executes-card-charge-with-network-transaction-id-and-idempotency-key", func(t *testing.T) {
		stripeMock := stripemock.NewUnstarted(stripemock.Options{})
		var hsRequests []map[string]any
		var hsIdemKeys []string

		hsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v2/payment-methods/pm_critical":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "pm_critical", "merchant_id": "merchant_critical", "customer_id": "cus_critical", "storage_type": "persistent",
					"payment_method_data": map[string]any{"card": map[string]string{"last4_digits": "4242", "expiry_month": "12", "expiry_year": "2035", "card_network": "Visa"}},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/v2/payments":
				var body map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				hsRequests = append(hsRequests, body)
				hsIdemKeys = append(hsIdemKeys, r.Header.Get("Idempotency-Key"))
				// Forward through HyperSwitch's Stripe connector to stripemock.
				form := url.Values{
					"amount":                               {strconv.FormatInt(int64(body["amount"].(float64)), 10)},
					"currency":                             {strings.ToLower(body["currency"].(string))},
					"confirm":                              {"true"},
					"capture_method":                       {"automatic"},
					"confirmation_method":                  {"automatic"},
					"expand[]":                             {"latest_charge"},
					"payment_method_data[type]":            {"card"},
					"payment_method_data[card][number]":    {"4242424242424242"},
					"payment_method_data[card][exp_month]": {"12"},
					"payment_method_data[card][exp_year]":  {"2035"},
				}
				if off, _ := body["off_session"].(bool); off {
					form.Set("off_session", "true")
				}
				if sfu, _ := body["setup_future_usage"].(string); sfu != "" {
					form.Set("setup_future_usage", sfu)
				}
				if ntid, _ := body["network_transaction_id"].(string); ntid != "" {
					form.Set("payment_method_options[card][mit_exemption][network_transaction_id]", ntid)
				}
				fwd, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "https://api.stripe.com/v1/payment_intents", strings.NewReader(form.Encode()))
				require.NoError(t, err)
				fwd.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				fwd.Header.Set("Idempotency-Key", r.Header.Get("Idempotency-Key"))
				resp, err := stripeMock.RoundTrip(fwd)
				require.NoError(t, err)
				defer resp.Body.Close()
				var pi map[string]any
				require.NoError(t, json.NewDecoder(resp.Body).Decode(&pi))
				ch, _ := pi["latest_charge"].(map[string]any)
				pmd, _ := ch["payment_method_details"].(map[string]any)
				card, _ := pmd["card"].(map[string]any)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"payment_id":               "pay_hs_" + strconv.Itoa(len(hsRequests)),
					"connector_transaction_id": pi["id"],
					"status":                   pi["status"],
					"network_transaction_id":   card["network_transaction_id"],
				})
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(hsServer.Close)

		cust := hscust.New(hscust.Deps{APIBaseURL: hsServer.URL, SDKURL: hsServer.URL + "/sdk"})
		creds := custodians.Credentials{
			Kind:          models.CustodianHyperSwitch,
			Environment:   "test",
			AccountID:     "merchant_critical",
			DeploymentURL: hsServer.URL,
			Settings:      map[string]any{"profile_id": "pro_critical", "public_api_key": "pk_hs_critical"},
			Secrets:       map[string]string{custodians.SecretAPIKey: "snd_critical_private"},
		}
		charger, err := cust.NewProxyCharger(t.Context(), custodians.ProxyChargerOptions{
			Credentials:  creds,
			Target:       custodians.GatewayTarget{Rail: models.RailStripe},
			Source:       custodians.ProxyChargeSource{CustomerRef: "cus_critical", MethodRef: "pm_critical"},
			VerifyStored: true,
		})
		require.NoError(t, err)

		// Initial CIT charge records Stripe PaymentIntent ID and scheme network_transaction_id.
		cit, err := charger.Charge(t.Context(), custodians.ProxyChargeRequest{
			Rail:           string(models.RailStripe),
			CustomerRef:    "cus_critical",
			MethodRef:      "pm_critical",
			AmountMinor:    2000,
			Currency:       "USD",
			OrderRef:       "engine:hs-cit",
			IdempotencyKey: "engine:hs-cit",
			Initiator:      "customer",
			Agreement:      "recurring",
		})
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(cit.PaymentIntentID, "pi_"))
		require.True(t, strings.HasPrefix(cit.NetworkTransactionID, "ntid_ch_"))

		// Subsequent MIT renewal forwards the recorded network_transaction_id and Idempotency-Key.
		mit, err := charger.Charge(t.Context(), custodians.ProxyChargeRequest{
			Rail:                 string(models.RailStripe),
			CustomerRef:          "cus_critical",
			MethodRef:            "pm_critical",
			AmountMinor:          2000,
			Currency:             "USD",
			OrderRef:             "engine:hs-mit",
			IdempotencyKey:       "engine:hs-mit",
			Initiator:            "merchant",
			Agreement:            "recurring",
			NetworkTransactionID: cit.NetworkTransactionID,
		})
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(mit.PaymentIntentID, "pi_"))
		require.Equal(t, []string{"engine:hs-cit", "engine:hs-mit"}, hsIdemKeys)
		require.Len(t, hsRequests, 2)
		routing, _ := hsRequests[1]["routing"].(map[string]any)
		routingData, _ := routing["data"].(map[string]any)
		require.Equal(t, "single", routing["type"])
		require.Equal(t, "stripe", routingData["connector"])
		require.Equal(t, cit.NetworkTransactionID, hsRequests[1]["network_transaction_id"])

		stripeCalls := stripeMock.Submitted("/v1/payment_intents")
		require.Len(t, stripeCalls, 2)
		require.Equal(t, "true", stripeCalls[1].Form.Get("off_session"))
		require.Equal(t, cit.NetworkTransactionID, stripeCalls[1].Form.Get("payment_method_options[card][mit_exemption][network_transaction_id]"))
		require.Equal(t, "engine:hs-mit", stripeCalls[1].IdempotencyKey)
	})
}
