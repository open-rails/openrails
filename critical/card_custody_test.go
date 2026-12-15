//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/stretchr/testify/require"
)

// custodyWorld is an NMI merchant configured in Vault, with a Basis Theory
// tenant of its own (custodian "owned"), the deployment's hosted vault when
// hosted, and no PSP yet. The NMI journal sees every gateway call, the
// tenant's proxy included.
func custodyWorld(t *testing.T, hosted ...bool) (*authorityWorld, *nmiJournal, *merchantBT) {
	t.Helper()
	vendor := newMerchantBT(t)
	t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
	t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
	vault := vaulttest.New(t)
	a, journal := newNMIWorld(t, func(w *world) {
		w.cfg.Vault = vault.Config()
		w.deps.Vault = vault.Client()
		if len(hosted) > 0 && hosted[0] {
			w.cfg.CardVault = billing.CardVaultConfig{TenantID: merchantBTTenant, KVMount: vault.Config().KVMount}
		}
		vendor.gateway = w.deps.NMITransport
		target, err := url.Parse(vendor.server.URL)
		require.NoError(t, err)
		wire := http.DefaultTransport.(*http.Transport).Clone()
		t.Cleanup(wire.CloseIdleConnections)
		w.deps.BasisTheoryTransport = custodianProbeWire{loopback: loopbackWire{target: target, wire: wire}, wire: wire}
		for i := range w.cfg.Merchants {
			w.cfg.Merchants[i].MerchantDocument = billing.MerchantDocument{Slug: w.cfg.Merchants[i].Slug}
		}
	})
	if len(hosted) > 0 && hosted[0] {
		_, err := a.deps.Vault.Logical().WriteWithContext(t.Context(), a.cfg.Vault.KVMount+"/data/openrails/platform_vault/"+merchantBTTenant, map[string]any{"data": map[string]any{"api_key": "private-merchant",
			"collection_applications": map[string]any{a.alpha.MerchantID().UUID().String(): map[string]string{"id": merchantBTApplication, "public_api_key": "public-merchant"}}}})
		require.NoError(t, err)
	}
	_, err := invoke[*billing.CardVault](t.Context(), a.alphaRemote, "SetCardVault", "owned", billing.SetCardVaultParams{ExpectedRevision: 0, Kind: "basis_theory", Environment: "test", AccountID: merchantBTTenant,
		Settings: map[string]any{"public_api_key": "public-merchant"}, Credentials: map[string]string{"api_key": "private-merchant"}})
	require.NoError(t, err)
	return a, journal, vendor
}

// cardVault is the record of a card's vault: its custodian's kind, the PSP
// the card names and the PSP the custodian is bound to.
func cardVault(t *testing.T, a *authorityWorld, card billing.PaymentMethodID) (string, *uuid.UUID, *uuid.UUID) {
	t.Helper()
	var kind string
	var named, bound *uuid.UUID
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT c.kind, m.psp_id, c.psp_id FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" m JOIN "+
		pgx.Identifier{a.schema, "card_vaults"}.Sanitize()+" c ON c.merchant_id = m.merchant_id AND c.id = m.card_vault_id WHERE m.merchant_id = $1 AND m.id = $2",
		a.alpha.MerchantID().UUID(), card.UUID()).Scan(&kind, &named, &bound))
	return kind, named, bound
}

func oneTimePrice(t *testing.T, a *authorityWorld, key string, amount int64) billing.PriceID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount)}})
	require.NoError(t, err)
	return price.ID
}

func TestCardCustody(t *testing.T) {
	t.Run("OR-J12-S89/an-nmi-vault-card-is-charged-through-its-own-gateway-alone", func(t *testing.T) {
		a, journal, _ := custodyWorld(t)
		primary, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiAccount("primary", "critical-primary"))
		require.NoError(t, err)
		setNewPayments(t, a, primary.ID, true)
		backup, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiAccount("backup", "critical-backup"))
		require.NoError(t, err)
		card := saveStoredCard(t, a, a.aliceToken, primary.ID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}))

		kind, named, bound := cardVault(t, a, card.ID)
		require.Equal(t, "nmi", kind, "the card is held in an NMI vault")
		require.NotNil(t, bound)
		require.Equal(t, primary.ID.UUID(), *bound, "the vault is the primary gateway's own")
		require.NotNil(t, named)
		require.Equal(t, primary.ID.UUID(), *named, "the card names the one PSP that may charge it")

		// Only the other gateway takes new payments now: the card is refused
		// before any gateway is asked to charge it.
		setNewPayments(t, a, primary.ID, false)
		setNewPayments(t, a, backup.ID, true)
		price := oneTimePrice(t, a, "custody-pass", amount("10 USD"))
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}},
			ExpectedTotal: ptr(decUSD(10_000_000)), Payment: &billing.PaymentParams{PaymentMethodID: &card.ID}}, map[string]string{"Idempotency-Key": "nmi-vault-elsewhere"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_method_psp_mismatch"`)
		require.Empty(t, journal.core.CallsTo(http.MethodPost, "transact.php", func(v url.Values) bool { return v.Get("type") == "sale" }), "no gateway was asked to charge the card")
		journal.money(t, 0, 0)
	})

	t.Run("OR-J12-S90/a-neutral-vault-card-may-be-charged-through-any-psp-its-vault-reaches", func(t *testing.T) {
		a, journal, vendor := custodyWorld(t)
		// Neither PSP is keyed "nmi": a PSP keyed by its rail is what the rail
		// selector routes to, so it would shadow the second gateway.
		first := nmiAccount("primary", "critical-primary")
		first.CardVault = "owned"
		primary, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", first)
		require.NoError(t, err)
		setNewPayments(t, a, primary.ID, true)
		backup, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiAccount("backup", "critical-backup"))
		require.NoError(t, err)
		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", backup.ID, billing.UpdatePSPParams{CardVault: ptr("owned")})
		require.NoError(t, err)
		card := saveStoredCard(t, a, a.aliceToken, primary.ID, vendor.collect(merchantBTTenant))

		kind, named, bound := cardVault(t, a, card.ID)
		require.Equal(t, "basis_theory", kind)
		require.Nil(t, named, "a neutral vault's card names no PSP")
		require.Nil(t, bound, "a neutral vault is bound to no PSP")

		// Only the other gateway takes new payments now. The customer collects
		// the same card again in its page: the card she saved through the first
		// gateway is charged through the second, by the vault's proxy.
		setNewPayments(t, a, primary.ID, false)
		setNewPayments(t, a, backup.ID, true)
		price := oneTimePrice(t, a, "portable-pass", amount("10 USD"))
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}},
			ExpectedTotal: ptr(decUSD(10_000_000)), Payment: &billing.PaymentParams{Token: vendor.collect(merchantBTTenant), PSPID: &backup.ID, BillingDetails: billedTo("US", "10001")}},
			map[string]string{"Idempotency-Key": "neutral-card-elsewhere"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
		journal.money(t, 1, 1000)
		sales := journal.core.CallsTo(http.MethodPost, "transact.php", func(v url.Values) bool { return v.Get("type") == "sale" })
		require.Len(t, sales, 1)
		require.Equal(t, "critical-nmi-key-backup", sales[0].Form.Get("security_key"), "the second gateway took the charge")
		var book uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT book_id FROM "+pgx.Identifier{a.schema, "book_identity"}.Sanitize()+" WHERE singleton").Scan(&book))
		require.Equal(t, book.String(), sales[0].Form.Get("merchant_defined_field_20"), "the proxied sale carries the book, as a direct one does")
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: card.CustomerID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1)
		require.NotNil(t, payments.Items[0].PSPID)
		require.Equal(t, backup.ID, *payments.Items[0].PSPID)
		var paidWith uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT payment_method_id FROM "+pgx.Identifier{a.schema, "payments"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), payments.Items[0].ID.UUID()).Scan(&paidWith))
		require.Equal(t, card.ID.UUID(), paidWith, "the saved card paid, not a new one")
		cards, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", card.CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, cards.Items, 1)
	})

	t.Run("OR-J12-S91/a-person-retrying-a-card-removal-reuses-its-operation", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		card := saveStoredCard(t, a, a.aliceToken, psps.Items[0].ID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}))
		vaults := journal.core.Vaults()
		require.Len(t, vaults, 1)
		recordPath := "/v5/customers/" + vaults[0].ID
		matchesVault := func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, recordPath) }
		var deletes atomic.Int32
		journal.core.Intercept(matchesVault, func(r *http.Request, next func() *http.Response) (*http.Response, error) {
			if r.Method == http.MethodDelete {
				deletes.Add(1)
				response := next()
				_ = response.Body.Close()
				return nil, io.ErrUnexpectedEOF
			}
			if r.Method == http.MethodGet && deletes.Load() > 0 {
				return answer(r, http.StatusNotFound, "route not found"), nil
			}
			return next(), nil
		})

		path := "/v1/customers/" + card.CustomerID.String() + "/payment-methods/" + card.ID.String()
		status, raw := a.request(t, http.MethodDelete, path, a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		first := readCardRemoval(t, raw)
		intents := pgx.Identifier{a.schema, "actions"}.Sanitize()
		removals := func() []uuid.UUID {
			t.Helper()
			rows, err := a.pool.Query(t.Context(), "SELECT id FROM "+intents+" WHERE merchant_id = $1 AND intent_type = 'method_delete' AND rail = 'nmi' AND payload->>'payment_method_id' = $2",
				a.alpha.MerchantID().UUID(), card.ID.UUID().String())
			require.NoError(t, err)
			ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
			require.NoError(t, err)
			return ids
		}
		require.Equal(t, []uuid.UUID{first.Reference.UUID()}, removals())
		var key, cardStatus string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT i.idempotency_key, m.status FROM "+intents+" i JOIN "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+
			" m ON m.merchant_id = i.merchant_id AND m.id = $2 WHERE i.merchant_id = $1 AND i.id = $3", a.alpha.MerchantID().UUID(), card.ID.UUID(), first.Reference.UUID()).Scan(&key, &cardStatus))
		require.Equal(t, "payment_method_delete:"+card.ID.UUID().String(), key, "the card finds its removal by its own id")
		require.Equal(t, "removed", cardStatus, "the admitted removal ends the card while its erasure is unconfirmed")

		journal.core.ClearIntercepts()
		journal.core.Intercept(matchesVault, func(r *http.Request, next func() *http.Response) (*http.Response, error) {
			if r.Method == http.MethodGet {
				return answer(r, http.StatusNotFound, `{"error_code":"E_NOT_FOUND"}`), nil
			}
			deletes.Add(1)
			return next(), nil
		})
		a.clock.Advance(time.Hour)
		status, raw = a.request(t, http.MethodDelete, path, a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		journal.core.ClearIntercepts()
		require.Equal(t, []uuid.UUID{first.Reference.UUID()}, removals(), "the retry reused the removal it started")
		var operationStatus string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+intents+" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), first.Reference.UUID()).Scan(&operationStatus))
		require.Equal(t, "succeeded", operationStatus)
		require.EqualValues(t, 1, deletes.Load(), "verified absence completes without a second delete")
		status, raw = a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var customerListed billing.ListPage[billing.PaymentMethod]
		require.NoError(t, json.Unmarshal(raw, &customerListed))
		require.Empty(t, customerListed.Items, "an erased card leaves the customer's list")
		listed, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", card.CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, listed.Items, 1, "admin view retains the erased card with erasure metadata")
		require.NotNil(t, listed.Items[0].ErasedAt)
		require.NotNil(t, listed.Items[0].ErasedBy)
		require.Equal(t, billing.PaymentMethodErasedByStaff, *listed.Items[0].ErasedBy)
		require.NotNil(t, listed.Items[0].ErasureReason)
		require.Equal(t, billing.PaymentMethodErasureReasonOwnerRequest, *listed.Items[0].ErasureReason)
		journal.money(t, 0, 0)
	})

	t.Run("OR-J12-S92/a-card-its-vault-reports-gone-stops-charging-with-an-incident-and-cancels-nothing", func(t *testing.T) {
		a, journal, vendor := custodyWorld(t)
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiStoragePSP("owned"))
		require.NoError(t, err)
		setNewPayments(t, a, psp.ID, true)
		card := saveStoredCard(t, a, a.aliceToken, psp.ID, vendor.collect(merchantBTTenant))
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "vault-membership", DisplayName: "Vault membership", Entitlements: []string{"vault:member"}})
		require.NoError(t, err)
		membership, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(23_000_000), BillingIntervalHours: ptr(24)}})
		require.NoError(t, err)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: membership.ID}},
			ExpectedTotal: ptr(decUSD(23_000_000)), Payment: &billing.PaymentParams{PaymentMethodID: &card.ID}}, map[string]string{"Idempotency-Key": "vault-membership"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
		journal.money(t, 1, 2300)
		subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: card.CustomerID})
		require.NoError(t, err)
		require.Len(t, subs.Items, 1)
		sub := subs.Items[0]
		require.Equal(t, billing.SubscriptionActive, sub.Status)

		// The vault reports the token deleted, signed, to the webhook route.
		var token string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT rail_method_ref FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), card.ID.UUID()).Scan(&token))
		body, err := json.Marshal(map[string]any{"id": "evt-token-gone", "tenant_id": merchantBTTenant, "type": "token.deleted", "data": map[string]any{"token": map[string]any{"id": token}}})
		require.NoError(t, err)
		path := "/v1/webhooks/basis_theory/" + merchantBTTenant
		status, raw = a.request(t, http.MethodPost, path, "", json.RawMessage(body), map[string]string{"BT-SIGNATURE": vendor.sign(t, []byte("forged")), "BT-SIGNATURE-VERSION": "v1"})
		require.Equal(t, http.StatusUnauthorized, status, "a delivery its signature does not cover is refused: %s", raw)
		cards, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", card.CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, cards.Items, 1)
		require.Equal(t, billing.PaymentMethodActive, cards.Items[0].Status, "and changes nothing")
		status, raw = a.request(t, http.MethodPost, path, "", json.RawMessage(body), map[string]string{"BT-SIGNATURE": vendor.sign(t, body), "BT-SIGNATURE-VERSION": "v1"})
		require.Equal(t, http.StatusOK, status, string(raw))

		cards, err = invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", card.CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, cards.Items, 1)
		require.Equal(t, billing.PaymentMethodRemoved, cards.Items[0].Status, "a card its vault no longer holds is removed")
		gone := incidentsOf(t, a.alpha, incidents.CardMissing, webhooks.CardGone, "")
		require.Len(t, gone, 1)
		require.Contains(t, incidentItems(t, a.alpha, gone[0].ID), card.ID.UUID().String())
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status, "the membership it paid is not canceled")
		require.Nil(t, current.CanceledAt)

		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: oneTimePrice(t, a, "vault-pass", 10_000_000)}},
			ExpectedTotal: ptr(decUSD(10_000_000)), Payment: &billing.PaymentParams{PaymentMethodID: &card.ID}}, map[string]string{"Idempotency-Key": "vault-card-gone"})
		require.NotEqual(t, http.StatusCreated, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_method_stale"`)
		journal.money(t, 1, 2300)
	})

	t.Run("OR-J28-S30/a-basis-theory-delivery-dated-before-its-replay-record-is-kept-applies-nothing", func(t *testing.T) {
		a, _, vendor := custodyWorld(t)
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiStoragePSP("owned"))
		require.NoError(t, err)
		setNewPayments(t, a, psp.ID, true)
		card := saveStoredCard(t, a, a.aliceToken, psp.ID, vendor.collect(merchantBTTenant))
		var token string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT rail_method_ref FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), card.ID.UUID()).Scan(&token))
		// deleted delivers the vault's signed report that the token is gone,
		// dated at.
		deleted := func(id string, at time.Time) {
			t.Helper()
			body, err := json.Marshal(map[string]any{"id": id, "tenant_id": merchantBTTenant, "type": "token.deleted", "delivered_at": at.UTC(), "data": map[string]any{"token": map[string]any{"id": token}}})
			require.NoError(t, err)
			status, raw := a.request(t, http.MethodPost, "/v1/webhooks/basis_theory/"+merchantBTTenant, "", json.RawMessage(body), map[string]string{"BT-SIGNATURE": vendor.sign(t, body), "BT-SIGNATURE-VERSION": "v1"})
			require.Equal(t, http.StatusOK, status, string(raw))
		}
		current := func() billing.PaymentMethod {
			t.Helper()
			cards, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", card.CustomerID, billing.PaymentMethodListParams{})
			require.NoError(t, err)
			require.Len(t, cards.Items, 1)
			return cards.Items[0]
		}
		// The signature covers no time, and the event id is long forgotten: a
		// delivery dated before its replay record would be kept is a replay,
		// acknowledged unapplied, and a person is told.
		deleted("evt-token-gone-replayed", a.clock.Now().Add(-91*24*time.Hour))
		require.Equal(t, billing.PaymentMethodActive, current().Status, "the replay removes nothing")
		require.Empty(t, incidentsOf(t, a.alpha, incidents.CardMissing, webhooks.CardGone, ""))
		refused := incidentsOf(t, a.alpha, incidents.PSPWebhooks, incidents.WebhookReplayRefused, "")
		require.Len(t, refused, 1)
		require.Equal(t, "basis_theory:evt-token-gone-replayed", refused[0].ItemKey)
		// A delivery of its own time applies.
		deleted("evt-token-gone", a.clock.Now().Add(-time.Hour))
		require.Equal(t, billing.PaymentMethodRemoved, current().Status)
		require.Len(t, incidentsOf(t, a.alpha, incidents.CardMissing, webhooks.CardGone, ""), 1)
	})

	t.Run("OR-J12-S93/billing-details-round-trip-through-the-customer-edit", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		given := &billing.BillingDetails{Name: ptr("Alice Buyer"), Email: ptr("alice@example.test"), Phone: ptr("+15555550100"),
			Address: &billing.BillingAddress{Line1: ptr("1 Main St"), Line2: ptr("Apt 2"), City: ptr("Springfield"), State: ptr("IL"), PostalCode: ptr("62701"), Country: ptr("US")}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID,
			Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: given})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var card billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &card))
		shown := func() *billing.BillingDetails {
			t.Helper()
			status, raw := a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var cards billing.ListPage[billing.PaymentMethod]
			require.NoError(t, json.Unmarshal(raw, &cards))
			require.Len(t, cards.Items, 1)
			return cards.Items[0].BillingDetails
		}
		require.Equal(t, given, shown(), "the details given with the card are shown back")

		status, raw = a.request(t, http.MethodPatch, "/v1/me/payment-methods/"+card.ID.String(), a.aliceToken, billing.UpdatePaymentMethodParams{
			BillingDetails: &billing.BillingDetails{Address: &billing.BillingAddress{PostalCode: ptr("62702"), Line2: ptr("")}}})
		require.Equal(t, http.StatusOK, status, string(raw))
		edited := *given
		address := *given.Address
		address.PostalCode, address.Line2 = ptr("62702"), nil
		edited.Address = &address
		require.Equal(t, &edited, shown(), "a field given replaces, an empty one clears, an absent one stays")

		var stored map[string]any
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT billing_details FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), card.ID.UUID()).Scan(&stored))
		require.Equal(t, map[string]any{"name": "Alice Buyer", "email": "alice@example.test", "phone": "+15555550100",
			"address": map[string]any{"line1": "1 Main St", "city": "Springfield", "state": "IL", "postal_code": "62702", "country": "US"}}, stored, "the column holds the typed details, an absent field left out")

		// NMI's answer to the next edit is lost: the outcome is unknown, and the stored details stay.
		journal.core.FailRequests(func(r *http.Request) bool {
			return r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/customers/")
		}, http.StatusBadGateway, 1)
		status, raw = a.request(t, http.MethodPatch, "/v1/me/payment-methods/"+card.ID.String(), a.aliceToken, billing.UpdatePaymentMethodParams{
			BillingDetails: &billing.BillingDetails{Address: &billing.BillingAddress{PostalCode: ptr("62703")}}})
		require.Equal(t, http.StatusConflict, status, string(raw))
		var refusal struct {
			Error billing.ErrorDetails `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &refusal))
		require.Equal(t, billing.CodeProviderOutcomeUnknown, refusal.Error.Code)
		require.Equal(t, "The payment provider did not confirm whether the change was made. Refresh your payment methods before trying again.", refusal.Error.Message)
		var after map[string]any
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT billing_details FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), card.ID.UUID()).Scan(&after))
		require.Equal(t, stored, after, "a lost answer leaves the stored details unchanged")
	})

	t.Run("OR-J12-S94/a-removal-set-aside-keeps-a-platform-card-from-export-until-a-retry-erases-it", func(t *testing.T) {
		a, _, vendor := custodyWorld(t, true)
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiStoragePSP(billing.PlatformCardVault))
		require.NoError(t, err)
		setNewPayments(t, a, psp.ID, true)
		card := saveStoredCard(t, a, a.aliceToken, psp.ID, vendor.collect(merchantBTTenant))
		require.Equal(t, "platform", storedIn(t, a, card.ID))

		// The merchant's writes go readonly: the removal is admitted, the card
		// removed, and its erasure waits. An operator sets it aside.
		operator(t, a.world, "writes", "readonly", merchantRef(a.alpha.MerchantID()), "processor review")
		status, raw := a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+card.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		removal := readCardRemoval(t, raw)
		require.Equal(t, billing.PaymentMethodRemovalPending, removal.Status)
		var operation uuid.UUID
		var cardStatus string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT i.id, m.status FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" i JOIN "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+
			" m ON m.merchant_id = i.merchant_id AND i.idempotency_key = 'payment_method_delete:' || m.id::text WHERE m.merchant_id = $1 AND m.id = $2", a.alpha.MerchantID().UUID(), card.ID.UUID()).Scan(&operation, &cardStatus))
		require.Equal(t, "removed", cardStatus)
		require.Equal(t, billing.ProviderOperationID(operation), removal.Reference, "the pending removal names its operation")
		canceled, err := invoke[*billing.ProviderOperationCancelResult](t.Context(), a.alpha, "CancelProviderOperations", billing.CancelProviderOperationsParams{IDs: []billing.ProviderOperationID{billing.ProviderOperationID(operation)}, Reason: "set aside by hand"})
		require.NoError(t, err)
		require.Len(t, canceled.Canceled, 1)
		operator(t, a.world, "writes", "full", merchantRef(a.alpha.MerchantID()), "review done")
		vendor.mu.Lock()
		held := len(vendor.tokens)
		vendor.mu.Unlock()
		require.Equal(t, 1, held, "the vault still holds the card")
		var refused bytes.Buffer
		requireCode(t, exportArchive(t.Context(), a.alpha, &refused), billing.CodeBillingArchivePlatformCards)

		// The customer asks again: the same removal runs, and erases the card.
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+card.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var removals int
		var operationStatus string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*), max(status) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE merchant_id = $1 AND intent_type = 'method_delete' AND rail = 'platform'",
			a.alpha.MerchantID().UUID()).Scan(&removals, &operationStatus))
		require.Equal(t, 1, removals, "the retry revived the removal it started")
		require.Equal(t, "succeeded", operationStatus)
		vendor.mu.Lock()
		deletions, remaining := vendor.deletions, len(vendor.tokens)
		vendor.mu.Unlock()
		require.Equal(t, 1, deletions)
		require.Zero(t, remaining)
		var exported bytes.Buffer
		require.NoError(t, exportArchive(t.Context(), a.alpha, &exported), "an erased card keeps no export back")
	})
}

func TestNMICardEditOrdering(t *testing.T) {
	t.Run("OR-J12-S252/nmi-card-edit-credential-refusals-hold-the-edit-until-key-recovery", func(t *testing.T) {
		for _, method := range []string{http.MethodGet, http.MethodPatch} {
			t.Run(method, func(t *testing.T) {
				h := newHeldWorld(t)
				h.takeNewPayments(t)
				a, p := h.a, h.p
				psp := onlyPSP(t, a.alpha)
				saved := saveStoredCard(t, a, a.aliceToken, psp, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}))
				vault := vaultHolding(t, p, "4242")
				var writes atomic.Int32
				p.core.Intercept(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/customers/"+vault) },
					func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
						if r.Method == method && r.Header.Get("Authorization") == "critical-nmi-key" {
							return answer(r, http.StatusUnauthorized, `{"type":"error","error_code":"unauthorized","message":"Authentication failed"}`), nil
						}
						if r.Method == http.MethodPatch {
							writes.Add(1)
						}
						return serve(), nil
					})
				status, raw := a.request(t, http.MethodPatch, "/v1/me/payment-methods/"+saved.ID.String(), a.aliceToken,
					billing.UpdatePaymentMethodParams{ExpMonth: ptr(2), ExpYear: ptr(2036)})
				require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
				held := heldOn(t, a.world, intents.TypeNMICardEdit, 1)
				require.False(t, held.IsZero())
				incident := incidentByID(t, a.alpha, held)
				require.Equal(t, incidents.HoldPSPCredentials, incident.Type)
				require.Equal(t, &psp, incident.PSPID)
				op := opsOf(t, a.world, intents.TypeNMICardEdit)[0]
				require.Zero(t, op.Attempts)
				var sent bool
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT COALESCE(result_evidence ? 'card_edit_sent', false) FROM "+
					booksTable(a.world, "actions")+" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), op.ID).Scan(&sent))
				require.False(t, sent)
				require.Zero(t, writes.Load())

				quietFleet(t, a.world, 1)
				h.putPSPKey(t, "critical-nmi-key-rotated")
				h.announce(t)
				eventually(t, func() bool {
					ops := opsOf(t, a.world, intents.TypeNMICardEdit)
					return len(ops) == 1 && ops[0].ID == op.ID && ops[0].Status == intents.StatusSucceeded && ops[0].BlockedBy == nil
				}, 20*time.Second, 50*time.Millisecond, "the recovered key runs the existing edit")
				require.EqualValues(t, 1, writes.Load())
				require.Equal(t, "0236", p.core.Vault(vault).Card.Exp)
				require.Equal(t, ptr(2), storedCardByID(t, a, saved.CustomerID, saved.ID).Card.ExpMonth)
				require.Equal(t, billing.IncidentResolved, incidentByID(t, a.alpha, held).Status)
			})
		}
	})

	t.Run("OR-J12-S249/an-nmi-card-edit-holds-the-entry-until-its-lost-reply-is-verified", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		saved := saveStoredCard(t, a, a.aliceToken, psps.Items[0].ID, journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}))
		vault := vaultHolding(t, journal, "4242")
		// The imported record resolves to the saved card's NMI billing entry.
		// Removing the saved record exercises the entry fence across local IDs.
		imported, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
			AsOf:       a.clock.Now(),
			DefaultPSP: billing.PSPRef{Key: "nmi"},
			PaymentMethods: []billing.DeclaredPaymentMethod{
				{SourceID: "vault-only", Customer: saved.CustomerID, Rail: billing.RailNMI, RailCustomerRef: vault},
			},
		})
		require.NoError(t, err)
		require.Empty(t, imported.Blocked, "%v", imported.Reasons)
		mid := a.alpha.MerchantID()
		methods := pgx.Identifier{a.schema, "payment_methods"}.Sanitize()
		actions := pgx.Identifier{a.schema, "actions"}.Sanitize()
		var editID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+methods+
			" WHERE merchant_id = $1 AND rail_customer_ref = $2 AND rail_method_ref IS NULL", mid.UUID(), vault).Scan(&editID))
		require.NotEqual(t, saved.ID.UUID(), editID)
		path := "/v1/me/payment-methods/" + billing.PaymentMethodID(editID).String()

		applied, release := make(chan struct{}), make(chan struct{})
		releaseReply := sync.OnceFunc(func() { close(release) })
		defer releaseReply()
		var writes atomic.Int32
		journal.core.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/customers/"+vault)
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			reply := serve()
			if writes.Add(1) != 1 {
				return reply, nil
			}
			close(applied)
			select {
			case <-release:
				reply.Body.Close()
				reply.StatusCode = http.StatusBadGateway
				reply.Body = io.NopCloser(strings.NewReader(""))
				return reply, nil
			case <-r.Context().Done():
				reply.Body.Close()
				return nil, r.Context().Err()
			}
		})
		type response struct {
			status int
			raw    []byte
			err    error
		}
		first := make(chan response, 1)
		go func() {
			status, raw, err := a.do(t.Context(), http.MethodPatch, path, a.aliceToken, billing.UpdatePaymentMethodParams{ExpMonth: ptr(1), ExpYear: ptr(2036)})
			first <- response{status, raw, err}
		}()
		select {
		case <-applied:
		case <-time.After(5 * time.Second):
			t.Fatal("NMI did not apply the first edit")
		}
		require.Equal(t, "0136", journal.core.Vault(vault).Card.Exp)
		second := billing.UpdatePaymentMethodParams{ExpMonth: ptr(2), ExpYear: ptr(2036)}
		status, raw := a.request(t, http.MethodPatch, path, a.aliceToken, second)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeProviderOutcomeUnknown))
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+saved.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		require.EqualValues(t, 1, writes.Load())
		var removals int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+actions+
			" WHERE merchant_id = $1 AND idempotency_key = $2", mid.UUID(), intents.MethodDeleteKey(saved.ID.UUID())).Scan(&removals))
		require.Zero(t, removals, "the edit fence refuses removal before admission")

		releaseReply()
		lost := <-first
		require.NoError(t, lost.err)
		require.Equal(t, http.StatusConflict, lost.status, string(lost.raw))
		status, raw = a.request(t, http.MethodPatch, path, a.aliceToken, second)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.EqualValues(t, 1, writes.Load())

		var id uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+actions+
			" WHERE merchant_id = $1 AND payment_method_id = $2 AND intent_type = $3", mid.UUID(), editID, intents.TypeNMICardEdit).Scan(&id))
		rt := internalengine.Graph(a.engine).Runtime
		ctx := merchant.WithID(t.Context(), mid)
		refuseNMI(journal.core, "critical-nmi-key")
		require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
			row, err := rt.IntentRunner().VerifyByID(ctx, id)
			if err == nil {
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				require.Nil(t, row.BlockedBy, "an ambiguous write must remain in verification")
			}
			return err
		}))
		require.EqualValues(t, 1, writes.Load())
		journal.core.ClearIntercepts()
		journal.core.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/customers/"+vault)
		}, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
			writes.Add(1)
			return serve(), nil
		})
		require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
			row, err := rt.IntentRunner().VerifyByID(ctx, id)
			if err == nil {
				require.Equal(t, intents.StatusSucceeded, row.Status)
			}
			return err
		}))
		require.EqualValues(t, 1, writes.Load(), "verification only reads NMI")
		var verifiedMonth int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT card_exp_month FROM "+methods+
			" WHERE merchant_id = $1 AND id = $2", mid.UUID(), editID).Scan(&verifiedMonth))
		require.Equal(t, 1, verifiedMonth, "the readback commits the first edit")
		status, raw = a.request(t, http.MethodPatch, path, a.aliceToken, second)
		require.Equal(t, http.StatusOK, status, string(raw))
		var card billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &card))
		require.NotNil(t, card.Card)
		require.Equal(t, ptr(2), card.Card.ExpMonth)
		require.Equal(t, "0236", journal.core.Vault(vault).Card.Exp)
		require.EqualValues(t, 2, writes.Load())
	})
}
