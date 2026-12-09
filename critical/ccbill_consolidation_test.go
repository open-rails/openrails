//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/intents"
)

func TestCCBillAccountConsolidation(t *testing.T) {
	t.Run("OR-J28-S31/one-ccbill-psp-routes-multi-subaccount-webhooks-and-signs-checkout-per-subaccount", func(t *testing.T) {
		a := ccbillTokenWorld(t, func(w *world, psp *embedded.CCBillPSP) {
			psp.Subaccounts = []string{"0000", "0001"}
			psp.DefaultSubaccount = "0000"
			psp.Salts = map[string]string{
				"0000": "critical-ccbill-salt-0000",
				"0001": "critical-ccbill-salt-0001",
			}
			psp.WebhookToken = ccbillToken
			fullWrites(w)
		})
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		bob := customerOf(a.bob)
		now := a.clock.Now().UTC().Truncate(time.Second)
		due := now.Add(-time.Hour)

		postSubacc := func(subacc, eventType string, fields map[string]any) (int, string) {
			t.Helper()
			body := map[string]any{
				"clientAccnum": "999999",
				"clientSubacc": subacc,
				"timestamp":    a.clock.Now().UTC().Format(time.DateTime),
			}
			for k, v := range fields {
				body[k] = v
			}
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
				a.server.URL+"/v1/webhooks/ccbill/999999/"+ccbillToken+"?eventType="+eventType,
				bytes.NewReader(raw))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := a.server.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			out, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			return resp.StatusCode, string(out)
		}

		// Import two members under the single consolidated CCBill PSP and deliver renewals on subaccounts 0000 and 0001.
		importLegacyCCBillVia(t, a, now, func(event string, fields map[string]any) (int, string) {
			return postSubacc("0000", event, fields)
		})(legacyCCBillMember(alice, price, "0778899001122334400", "0812233445566778800", due))

		importLegacyCCBillVia(t, a, now, func(event string, fields map[string]any) (int, string) {
			return postSubacc("0001", event, fields)
		})(legacyCCBillMember(bob, price, "0778899001122334401", "0812233445566778801", due))

		// Verify rail_state["client_subacc"] was persisted per subscription.
		aliceSub := onlySubscription(t, a.alpha, alice)
		bobSub := onlySubscription(t, a.alpha, bob)
		readSubacc := func(subID billing.SubscriptionID) string {
			var subacc string
			err := a.pool.QueryRow(t.Context(),
				"SELECT COALESCE(rail_state ->> 'client_subacc', '') FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
				a.alpha.MerchantID().UUID(), subID.UUID(),
			).Scan(&subacc)
			require.NoError(t, err)
			return subacc
		}
		require.Equal(t, "0000", readSubacc(aliceSub.ID))
		require.Equal(t, "0001", readSubacc(bobSub.ID))

		// Unconfigured subaccount 0009 is rejected at ingress.
		status, body := postSubacc("0009", "UserReactivationProbe", nil)
		require.Equal(t, http.StatusBadRequest, status, body)
		require.Contains(t, body, `"invalid_param"`)

		// Checkout uses the default subaccount (0000) and stamps client_subacc in payment_collections.rail_state.
		checkoutProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "ccbill-checkout", DisplayName: "CCBill checkout", Entitlements: []string{"ccbill:checkout"}})
		require.NoError(t, err)
		checkoutPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{
			ProductID: checkoutProd.ID, Key: "ccbill-checkout-monthly", PSP: "ccbill", FlexID: "critical-flex",
			Currency: "USD", UnitAmount: ptr(decUSD(10_000_000)), BillingIntervalHours: ptr(720),
		})
		require.NoError(t, err)

		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		pspID := psps.Items[0].ID

		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: checkoutPrice.ID}},
			ExpectedTotal: ptr(decUSD(10_000_000)),
			Payment:       &billing.PaymentParams{PSPID: &pspID, ReturnURL: alphaSite + "/paid"},
		}, map[string]string{"Idempotency-Key": "ccbill-multi-subacc-checkout"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		checkout := readCheckout(t, raw)
		require.NotNil(t, checkout.Payment.NextAction, string(raw))
		link, err := url.Parse(*checkout.Payment.NextAction.URL)
		require.NoError(t, err)
		require.Equal(t, "0000", link.Query().Get("clientSubacc"))
	})

	t.Run("OR-J28-S32/ccbill-datalink-resolves-unknown-subaccount-on-minus-4-and-caches-it-in-rail-state", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		a := ccbillWebhookWorld(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.PSPs["ccbill"] = embedded.CCBillPSP{
				ClientAccnum:      "999999",
				Subaccounts:       []string{"0000", "0001"},
				DefaultSubaccount: "0000",
				Environment:       billing.EnvironmentSandbox,
				Salts:             map[string]string{"0000": "critical-ccbill-salt"},
				DatalinkUsername:  "critical-datalink",
				DatalinkPassword:  "critical-datalink-password",
			}.PSPConfig()
			setCfgMerchant(&w.cfg, "alpha", m)
			w.deps.ProviderEndpoints.CCBillDataLinkURL = dataLink.URL()
			dataLink.SetClock(w.clock.Now)
			fullWrites(w)
		})
		price := ccbillMemberPrice(t, a.alpha)
		alice := customerOf(a.alice)
		now := a.clock.Now().UTC().Truncate(time.Second)
		const subRef = "0778899001122334477"

		// Seed subscription at CCBill exclusively on subaccount 0001 (usingSubacc=0000 returns -4).
		dataLink.SetStatus(ccbillmock.Status{
			SubscriptionID: subRef,
			Subaccount:     "0001",
			Status:         2,
			Recurring:      true,
			Signup:         now.Add(-48 * time.Hour),
		})

		// Import subscription with NO cached rail_state["client_subacc"].
		book := billing.DeclaredBilling{
			AsOf:       now,
			DefaultPSP: billing.PSPRef{Key: "ccbill"},
			Customers:  []billing.DeclaredCustomer{{Customer: alice}},
			Subscriptions: []billing.DeclaredSubscription{{
				SourceID:           "legacy-minus4",
				Customer:           alice,
				Price:              price,
				Rail:               "ccbill",
				RailSubscriptionID: subRef,
			}},
		}
		res, err := a.alpha.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.Equal(t, []string{"legacy-minus4"}, res.Imported)
		sub := onlySubscription(t, a.alpha, alice)

		// Verify rail_state has no client_subacc yet.
		var beforeSubacc string
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT COALESCE(rail_state ->> 'client_subacc', '') FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), sub.ID.UUID(),
		).Scan(&beforeSubacc))
		require.Empty(t, beforeSubacc)

		// Cancel subscription: intent tries 0000 (-4), resolves 0001, caches it in rail_state, and cancels using 0001.
		armDestructive(t, a, true)
		_, err = a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "staff period-end cancel"})
		require.NoError(t, err)
		runToEnd(t, a.world, subscriptionOperation(t, a.world, intents.TypeProviderCancel, sub.ID), intents.StatusSucceeded)

		var afterSubacc string
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT COALESCE(rail_state ->> 'client_subacc', '') FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), sub.ID.UUID(),
		).Scan(&afterSubacc))
		require.Equal(t, "0001", afterSubacc, "winning subaccount must be cached in subscriptions.rail_state")

		var sawTry0000, sawResolve0001, sawCancel0001 bool
		for _, call := range dataLink.Calls() {
			if call.Form.Get("subscriptionId") != subRef {
				continue
			}
			switch call.Form.Get("action") {
			case "viewSubscriptionStatus":
				if call.Form.Get("usingSubacc") == "0000" {
					sawTry0000 = true
				}
				if call.Form.Get("usingSubacc") == "0001" {
					sawResolve0001 = true
				}
			case "cancelSubscription":
				require.Equal(t, "0001", call.Form.Get("usingSubacc"))
				require.Empty(t, call.Form.Get("clientSubacc"))
				sawCancel0001 = true
			}
		}
		require.True(t, sawTry0000, "first probe should try configured default subaccount 0000")
		require.True(t, sawResolve0001, "probe should fall back to 0001 after -4")
		require.True(t, sawCancel0001, "cancelSubscription must execute with resolved usingSubacc=0001")
	})

	t.Run("OR-J28-S33/datalink-only-ccbill-psp-without-salt-is-read-only-and-refuses-takes-new-payments", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		a, _ := newPSPWorld(t, func(w *world) {
			w.deps.ProviderEndpoints = embedded.ProviderEndpoints{CCBillDataLinkURL: dataLink.URL()}
		})
		dataLink.SetClock(a.clock.Now)

		// Create CCBill PSP with DataLink credentials and subaccounts, but NO FlexForm salt.
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", billing.CreatePSPParams{
			Key:         "ccbill-ro",
			Rail:        billing.RailCCBill,
			Environment: billing.EnvironmentSandbox,
			PSPAccount:  billing.PSPAccount{ClientAccnum: "945280"},
			Subaccounts: []billing.CCBillSubaccountParams{
				{Subaccount: "0000", Default: true},
				{Subaccount: "0001"},
			},
			Credentials: map[string]string{
				"datalink_username": "critical-datalink",
				"datalink_password": "critical-datalink-password",
			},
		})
		require.NoError(t, err)
		require.Equal(t, billing.PSPStatusNotConfigured, psp.Status)
		require.NotNil(t, psp.StatusReason)
		require.Equal(t, "salt", *psp.StatusReason)
		require.False(t, psp.Armed)
		require.False(t, psp.TakesNewPayments)
		require.True(t, psp.Credentials["webhook_token"].Configured)
		require.NotNil(t, psp.WebhookSecretRing)
		require.NotNil(t, psp.WebhookSecretRing.Current)
		require.Len(t, psp.WebhookSecretRing.Current.Value, 40)
		require.Equal(t, []billing.CCBillSubaccount{
			{Subaccount: "0000", Default: true, SaltConfigured: false},
			{Subaccount: "0001", Default: false, SaltConfigured: false},
		}, psp.Subaccounts)

		// Enabling takes_new_payments without a default subaccount salt is refused 400.
		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{
			ExpectedRevision: &psp.Revision,
			TakesNewPayments: ptr(true),
		})
		status, code := refusalCode(t, err)
		require.Equal(t, http.StatusBadRequest, status)
		require.Equal(t, billing.CodeInvalidParam, code)

		// Adding salt to default subaccount 0000 arms the PSP and allows takes_new_payments=true.
		armed, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{
			ExpectedRevision: &psp.Revision,
			TakesNewPayments: ptr(true),
			Subaccounts: []billing.CCBillSubaccountParams{
				{Subaccount: "0000", Default: true, Salt: ptr("critical-salt-0000")},
				{Subaccount: "0001"},
			},
		})
		require.NoError(t, err)
		require.Equal(t, billing.PSPStatusActive, armed.Status)
		require.Nil(t, armed.StatusReason)
		require.True(t, armed.Armed)
		require.True(t, armed.TakesNewPayments)

		// Clearing default subaccount salt automatically disables takes_new_payments and returns to read-only.
		cleared, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{
			ExpectedRevision: &armed.Revision,
			Subaccounts: []billing.CCBillSubaccountParams{
				{Subaccount: "0000", Default: true, ClearSalt: true},
				{Subaccount: "0001"},
			},
		})
		require.NoError(t, err)
		require.Equal(t, billing.PSPStatusNotConfigured, cleared.Status)
		require.NotNil(t, cleared.StatusReason)
		require.Equal(t, "salt", *cleared.StatusReason)
		require.False(t, cleared.Armed)
		require.False(t, cleared.TakesNewPayments)
	})
}
