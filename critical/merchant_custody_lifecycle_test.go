//go:build integration

package critical_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians/basistheory"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/stretchr/testify/require"
)

// The vendor fixture owns collected intents, durable cards and conversion
// idempotency. The separate NMI journal owns actual gateway debit evidence.
type merchantBT struct {
	mu                        sync.Mutex
	server                    *httptest.Server
	intents                   map[string]basistheory.TokenIntent
	tokens                    map[string]basistheory.CardToken
	conversions               int
	deletions                 int
	dropSaleReply             bool
	omitSaleDestinationStatus bool
	gateway                   http.RoundTripper
	stripeGateway             http.RoundTripper
	// numbers are the card numbers held behind intents and tokens; absent
	// is 4242424242424242.
	numbers map[string]string
	// reissues answer the Account Updater for a token; absent is NO_UPDATE.
	reissues map[string]btReissue
	// updaterCalls are the tokens the Account Updater answered, once per
	// idempotency key; replies replay a repeated key.
	updaterCalls []string
	replies      map[string][]byte
	// throttle answers every Account Updater call 429; throttled counts them
	// and throttledKeys are their idempotency keys.
	throttle      bool
	throttled     int
	throttledKeys []string
	// provisioned are the tokens a network token was asked for, in order.
	provisioned []string
	// webhookKey signs webhook deliveries; its public half is the CDN's key.
	webhookKey *rsa.PrivateKey
}

// btReissue is the network's answer for a token. A number mints a token of
// its own; without one the token keeps its id and takes the new expiry.
type btReissue struct {
	code, number string
	card         basistheory.CardDetails
}

const merchantBTTenant = "00000000-0000-4000-8000-000000000031"
const merchantBTApplication = "00000000-0000-4000-8000-000000000032"

// btWebhookKey is the process's stand-in for Basis Theory's webhook key.
var btWebhookKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
})

func newMerchantBT(t *testing.T) *merchantBT {
	key := btWebhookKey()
	b := &merchantBT{intents: map[string]basistheory.TokenIntent{}, tokens: map[string]basistheory.CardToken{}, numbers: map[string]string{}, reissues: map[string]btReissue{}, replies: map[string][]byte{}, webhookKey: key}
	b.server = httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(b.server.Close)
	return b
}

func (b *merchantBT) collect(tenant string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := uuid.NewString()
	b.intents[id] = basistheory.TokenIntent{ID: id, TenantID: tenant, Type: "card", CreatedBy: merchantBTApplication, Fingerprint: "card-4242", Card: &basistheory.CardDetails{Last4: "4242", Brand: "visa", ExpirationMonth: 12, ExpirationYear: 2035}}
	return id
}

// collectCard collects a card with its own number.
func (b *merchantBT) collectCard(tenant, number string, card basistheory.CardDetails) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := uuid.NewString()
	b.intents[id] = basistheory.TokenIntent{ID: id, TenantID: tenant, Type: "card", CreatedBy: merchantBTApplication, Fingerprint: "card-" + card.Last4, Card: &card}
	b.numbers[id] = number
	return id
}

func (b *merchantBT) reissue(token string, update btReissue) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reissues[token] = update
}

func (b *merchantBT) updaterAsked() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.updaterCalls...)
}

func (b *merchantBT) networkTokensAsked() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.provisioned...)
}

func (b *merchantBT) setThrottle(on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.throttle = on
}

func (b *merchantBT) throttledCalls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.throttled
}

// throttledAt counts the throttled calls under idempotency key.
func (b *merchantBT) throttledAt(key string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, k := range b.throttledKeys {
		if k == key {
			n++
		}
	}
	return n
}

// accountUpdate is the real-time Account Updater: a reissue mints a token in
// the same tenant and container; the number never leaves the vault.
func (b *merchantBT) accountUpdate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TokenID     string `json:"token_id"`
		Deduplicate *bool  `json:"deduplicate_token"`
	}
	key := r.Header.Get("BT-IDEMPOTENCY-KEY")
	if json.NewDecoder(r.Body).Decode(&body) != nil || key == "" || body.Deduplicate == nil || *body.Deduplicate {
		w.WriteHeader(400)
		return
	}
	if b.throttle {
		b.throttled++
		b.throttledKeys = append(b.throttledKeys, key)
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"title":"Too Many Requests"}`))
		return
	}
	if reply, ok := b.replies[key]; ok {
		_, _ = w.Write(reply)
		return
	}
	old, ok := b.tokens[body.TokenID]
	if !ok || old.TenantID != merchantBTTenant {
		w.WriteHeader(404)
		return
	}
	b.updaterCalls = append(b.updaterCalls, body.TokenID)
	answer := map[string]any{"result_code": "NO_UPDATE"}
	if update, ok := b.reissues[body.TokenID]; ok {
		answer["result_code"] = update.code
		if update.number == "" {
			card := update.card
			old.Card = &card
			b.tokens[old.ID] = old
			answer["new_token"] = map[string]any{"id": old.ID, "tenant_id": old.TenantID, "type": "card", "fingerprint": old.Fingerprint, "containers": old.Containers, "card": card}
		} else {
			card := update.card
			fresh := basistheory.CardToken{ID: uuid.NewString(), TenantID: old.TenantID, Type: "card", Fingerprint: "card-" + card.Last4, Card: &card, Containers: old.Containers, Metadata: old.Metadata}
			b.tokens[fresh.ID] = fresh
			b.numbers[fresh.ID] = update.number
			answer["new_token"] = map[string]any{"id": fresh.ID, "tenant_id": fresh.TenantID, "type": "card", "fingerprint": fresh.Fingerprint, "containers": fresh.Containers, "card": card,
				"data": map[string]any{"number": "XXXXXXXXXXXX" + card.Last4, "expiration_month": card.ExpirationMonth, "expiration_year": card.ExpirationYear}}
		}
	}
	reply, _ := json.Marshal(answer)
	b.replies[key] = reply
	_, _ = w.Write(reply)
}

// sign is a delivery's BT-SIGNATURE: RSA-PSS SHA-256 over the body.
func (b *merchantBT) sign(t *testing.T, body []byte) string {
	t.Helper()
	digest := sha256.Sum256(body)
	sig, err := rsa.SignPSS(rand.Reader, b.webhookKey, crypto.SHA256, digest[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: crypto.SHA256})
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(sig)
}

func (b *merchantBT) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/keys/webhooks.v1") {
		der, err := x509.MarshalPKIXPublicKey(&b.webhookKey.PublicKey)
		if err != nil {
			w.WriteHeader(500)
			return
		}
		_, _ = w.Write(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
		return
	}
	if r.Header.Get("BT-API-KEY") != "private-merchant" {
		http.Error(w, "not authorized", 401)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/proxy" {
		if r.Method != http.MethodPost {
			w.WriteHeader(405)
			return
		}
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(400)
			return
		}
		destURL := r.Header.Get("BT-PROXY-URL")
		if strings.Contains(destURL, "api.stripe.com") {
			b.serveStripeProxy(w, r, destURL)
			return
		}
		ref := r.Form.Get("ccnumber")
		root := strings.Split(ref, " ")
		if len(root) < 4 {
			http.Error(w, "bad token expression", 400)
			return
		}
		id := root[2]
		b.mu.Lock()
		intent, hasIntent := b.intents[id]
		token, hasToken := b.tokens[id]
		gateway := b.gateway
		b.mu.Unlock()
		if (!hasIntent || intent.TenantID != merchantBTTenant) && (!hasToken || token.TenantID != merchantBTTenant) {
			http.Error(w, "token not in this tenant", 403)
			return
		}
		if !strings.Contains(ref, `| json: "$.data.number"`) || !strings.Contains(r.Form.Get("ccexp"), `card_exp: "MMYY"`) {
			http.Error(w, "bad expression", 400)
			return
		}
		number, expiry := "4242424242424242", "1235"
		b.mu.Lock()
		if held := b.numbers[id]; held != "" {
			number = held
		}
		if held := token.Card; hasToken && held != nil {
			expiry = fmt.Sprintf("%02d%02d", held.ExpirationMonth, held.ExpirationYear%100)
		}
		b.mu.Unlock()
		r.Form.Set("ccnumber", number)
		r.Form.Set("ccexp", expiry)
		if r.Form.Get("cvv") != "" {
			r.Form.Set("cvv", "123")
		}
		forward, err := http.NewRequestWithContext(r.Context(), http.MethodPost, r.Header.Get("BT-PROXY-URL"), strings.NewReader(r.Form.Encode()))
		if err != nil || gateway == nil {
			http.Error(w, "gateway unavailable", 503)
			return
		}
		forward.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response, err := gateway.RoundTrip(forward)
		if err != nil {
			http.Error(w, "gateway reply lost", 502)
			return
		}
		defer response.Body.Close()
		b.mu.Lock()
		drop := b.dropSaleReply && r.Form.Get("type") == "sale"
		if drop {
			b.dropSaleReply = false
		}
		omitStatus := b.omitSaleDestinationStatus && r.Form.Get("type") == "sale"
		if omitStatus {
			b.omitSaleDestinationStatus = false
		}
		b.mu.Unlock()
		if drop {
			_, _ = io.Copy(io.Discard, response.Body)
			http.Error(w, "gateway response lost", 502)
			return
		}
		if !omitStatus {
			w.Header().Set("BT-PROXY-DESTINATION-STATUS", "200")
		}
		w.Header().Set("Content-Type", "application/x-www-form-urlencoded")
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/account-updater/real-time":
		b.accountUpdate(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/network-tokens":
		var body struct {
			TokenID string `json:"token_id"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || r.Header.Get("BT-IDEMPOTENCY-KEY") == "" {
			w.WriteHeader(400)
			return
		}
		if _, ok := b.tokens[body.TokenID]; !ok {
			w.WriteHeader(404)
			return
		}
		b.provisioned = append(b.provisioned, body.TokenID)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "nt-" + body.TokenID, "tenant_id": merchantBTTenant, "status": "active", "par": "PAR" + body.TokenID, "token_id": body.TokenID})
	case r.URL.Path == "/applications/key":
		_ = json.NewEncoder(w).Encode(map[string]string{"tenant_id": merchantBTTenant})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/token-intents/"):
		item, ok := b.intents[strings.TrimPrefix(r.URL.Path, "/token-intents/")]
		if !ok {
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(item)
	case r.Method == http.MethodPost && r.URL.Path == "/tokens":
		var body struct {
			ID         string            `json:"id"`
			Intent     string            `json:"token_intent_id"`
			Containers []string          `json:"containers"`
			Metadata   map[string]string `json:"metadata"`
		}
		idemKey := r.Header.Get("BT-IDEMPOTENCY-KEY")
		if json.NewDecoder(r.Body).Decode(&body) != nil || idemKey == "" {
			w.WriteHeader(400)
			return
		}
		if body.ID == "" {
			if reply, ok := b.replies["tok:"+idemKey]; ok {
				_, _ = w.Write(reply)
				return
			}
			body.ID = uuid.NewString()
		}
		if saved, ok := b.tokens[body.ID]; ok {
			_ = json.NewEncoder(w).Encode(saved)
			return
		}
		intent, ok := b.intents[body.Intent]
		if !ok {
			w.WriteHeader(404)
			return
		}
		saved := basistheory.CardToken{ID: body.ID, TenantID: intent.TenantID, Type: intent.Type, Fingerprint: intent.Fingerprint, Card: intent.Card, Containers: body.Containers, Metadata: body.Metadata}
		b.tokens[body.ID] = saved
		if number, ok := b.numbers[body.Intent]; ok {
			b.numbers[body.ID] = number
		}
		b.conversions++
		reply, _ := json.Marshal(saved)
		b.replies["tok:"+idemKey] = reply
		_, _ = w.Write(reply)
	case strings.HasPrefix(r.URL.Path, "/tokens/"):
		id := strings.TrimPrefix(r.URL.Path, "/tokens/")
		saved, ok := b.tokens[id]
		if !ok {
			w.WriteHeader(404)
			return
		}
		if r.Method == http.MethodDelete {
			delete(b.tokens, id)
			b.deletions++
			w.WriteHeader(204)
			return
		}
		if r.Method != http.MethodGet {
			w.WriteHeader(405)
			return
		}
		_ = json.NewEncoder(w).Encode(saved)
	default:
		w.WriteHeader(404)
	}
}

func (b *merchantBT) serveStripeProxy(w http.ResponseWriter, r *http.Request, destURL string) {
	ref := r.Form.Get("payment_method_data[card][number]")
	root := strings.Split(ref, " ")
	if len(root) < 4 {
		http.Error(w, "bad token expression", 400)
		return
	}
	id := root[2]
	b.mu.Lock()
	intent, hasIntent := b.intents[id]
	token, hasToken := b.tokens[id]
	gateway := b.stripeGateway
	number := "4242424242424242"
	if held := b.numbers[id]; held != "" {
		number = held
	}
	expMonth, expYear := "12", "2035"
	if hasToken && token.Card != nil {
		expMonth = strconv.Itoa(token.Card.ExpirationMonth)
		expYear = strconv.Itoa(token.Card.ExpirationYear)
	} else if hasIntent && intent.Card != nil {
		expMonth = strconv.Itoa(intent.Card.ExpirationMonth)
		expYear = strconv.Itoa(intent.Card.ExpirationYear)
	}
	b.mu.Unlock()
	if (!hasIntent || intent.TenantID != merchantBTTenant) && (!hasToken || token.TenantID != merchantBTTenant) {
		http.Error(w, "token not in this tenant", 403)
		return
	}
	if !strings.Contains(ref, `| json: "$.data.number"`) ||
		!strings.Contains(r.Form.Get("payment_method_data[card][exp_month]"), `| json: "$.data.expiration_month"`) ||
		!strings.Contains(r.Form.Get("payment_method_data[card][exp_year]"), `| json: "$.data.expiration_year"`) {
		http.Error(w, "bad stripe expression", 400)
		return
	}
	r.Form.Set("payment_method_data[card][number]", number)
	r.Form.Set("payment_method_data[card][exp_month]", expMonth)
	r.Form.Set("payment_method_data[card][exp_year]", expYear)
	if r.Form.Get("payment_method_data[card][cvc]") != "" {
		r.Form.Set("payment_method_data[card][cvc]", "123")
	}
	forward, err := http.NewRequestWithContext(r.Context(), http.MethodPost, destURL, strings.NewReader(r.Form.Encode()))
	if err != nil || gateway == nil {
		http.Error(w, "stripe gateway unavailable", 503)
		return
	}
	for k, vals := range r.Header {
		if strings.HasPrefix(strings.ToUpper(k), "BT-") || strings.EqualFold(k, "Host") || strings.EqualFold(k, "Content-Length") {
			continue
		}
		for _, v := range vals {
			forward.Header.Add(k, v)
		}
	}
	forward.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := gateway.RoundTrip(forward)
	if err != nil {
		http.Error(w, "stripe gateway reply lost", 502)
		return
	}
	defer response.Body.Close()
	w.Header().Set("BT-PROXY-DESTINATION-STATUS", strconv.Itoa(response.StatusCode))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
}

func TestMerchantOwnedBasisTheoryCardLifecycle(t *testing.T) {
	for _, profile := range []string{"merchant-owned-vault", "hosted-isolated-vault"} {
		t.Run("OR-J12-S06/"+profile, func(t *testing.T) {
			vendor := newMerchantBT(t)
			t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
			t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
			vault := vaulttest.New(t)
			a, journal := newNMIWorld(t, func(w *world) {
				w.cfg.Vault = vault.Config()
				w.deps.Vault = vault.Client()
				if profile == "hosted-isolated-vault" {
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
			custody := "owned"
			if profile == "hosted-isolated-vault" {
				custody = billing.PlatformCardVault
				_, err := a.deps.Vault.Logical().WriteWithContext(t.Context(), a.cfg.Vault.KVMount+"/data/openrails/platform_vault/"+merchantBTTenant, map[string]any{"data": map[string]any{"api_key": "private-merchant", "collection_applications": map[string]any{a.alpha.MerchantID().UUID().String(): map[string]string{"id": merchantBTApplication, "public_api_key": "public-merchant"}}}})
				require.NoError(t, err)
			} else {
				_, err := invoke[*billing.CardVault](t.Context(), a.alphaRemote, "SetCardVault", "owned", billing.SetCardVaultParams{ExpectedRevision: 0, Kind: "basis_theory", Environment: "test", AccountID: merchantBTTenant, Settings: map[string]any{"public_api_key": "public-merchant"}, Credentials: map[string]string{"api_key": "private-merchant"}})
				require.NoError(t, err)
			}
			_, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", billing.CreatePSPParams{Key: "nmi", Rail: billing.RailNMI, Environment: "test", CardVault: custody, PSPAccount: billing.PSPAccount{GatewayID: "critical-gateway"}, TokenizationKey: "critical-collect-key", Credentials: map[string]string{"security_key": "critical-nmi-key", "webhook_signing_secret": "critical-nmi-webhook"}})
			require.NoError(t, err)
			psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
			require.NoError(t, err)
			require.Len(t, psps.Items, 1)
			_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psps.Items[0].ID, billing.UpdatePSPParams{TakesNewPayments: ptr(true)})
			require.NoError(t, err)
			collected := vendor.collect(merchantBTTenant)
			input := billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID, Token: collected, BillingDetails: billedTo("US", "10001")}
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, input)
			require.Equal(t, http.StatusCreated, status, string(raw))
			var method billing.PaymentMethod
			require.NoError(t, json.Unmarshal(raw, &method))
			require.Equal(t, billing.PaymentMethodActive, method.Status)
			require.Equal(t, "4242", *method.Card.Last4)
			require.True(t, method.DefaultEligible)
			status, raw = a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: method.ID})
			require.Equal(t, http.StatusOK, status, string(raw))
			journal.money(t, 0, 0)
			status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, input)
			require.Equal(t, 201, status, string(raw))
			var replay billing.PaymentMethod
			require.NoError(t, json.Unmarshal(raw, &replay))
			require.Equal(t, method.ID, replay.ID)
			vendor.mu.Lock()
			conversions := vendor.conversions
			vendor.mu.Unlock()
			require.Equal(t, 1, conversions)
			status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.bobToken, input)
			require.Equal(t, http.StatusConflict, status, string(raw))
			require.Equal(t, billing.CodeResourceConflict, wireErrorCode(t, raw), "another customer's collection is not theirs to save")
			bad := input
			bad.Token = vendor.collect("foreign-vault")
			status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, bad)
			require.Equal(t, http.StatusBadRequest, status, string(raw))
			require.Equal(t, billing.CodeInvalidParam, wireErrorCode(t, raw), "a collection from another vault is refused")
			journal.money(t, 0, 0)
			product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "merchant-bt-membership", DisplayName: "Merchant vault membership", Entitlements: []string{"vault:member"}})
			require.NoError(t, err)
			price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(23_000_000), BillingIntervalHours: ptr(24)}})
			require.NoError(t, err)
			buy := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(23_000_000)), Payment: &billing.PaymentParams{PaymentMethodID: &method.ID}}
			vendor.mu.Lock()
			vendor.dropSaleReply = true
			vendor.mu.Unlock()
			status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, buy, map[string]string{"Idempotency-Key": "merchant-owned-bt-sale"})
			require.Equal(t, 201, status, string(raw))
			pending := readCheckout(t, raw)
			require.Equal(t, billing.CheckoutSessionOpen, pending.Status, "the lost reply leaves the sale unconfirmed")
			require.Equal(t, billing.PaymentIntentProcessing, pending.Payment.Status)
			journal.money(t, 1, 2300)
			status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, buy, map[string]string{"Idempotency-Key": "merchant-owned-bt-sale"})
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Equal(t, pending.ID, readCheckout(t, raw).ID)
			journal.money(t, 1, 2300)
			// Replay preserves the original answer while the ordinary operation
			// worker verifies the lost gateway reply from its independent receipt.
			a.clock.Advance(2 * time.Minute)
			fleet := startFleet(t, a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			var settled *billing.CheckoutSession
			eventually(t, func() bool {
				var err error
				settled, err = a.alpha.Checkouts().Get(t.Context(), pending.ID)
				return err == nil && settled.Status == billing.CheckoutSessionComplete
			}, 15*time.Second, 20*time.Millisecond, "lost proxy response is recovered through exact gateway evidence")
			require.NotNil(t, settled.InvoiceID)
			invoice, err := a.alpha.Invoices().Get(t.Context(), *settled.InvoiceID)
			require.NoError(t, err)
			require.Equal(t, billing.InvoicePaid, invoice.Status)
			journal.money(t, 1, 2300)
			subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: method.CustomerID})
			require.NoError(t, err)
			require.Len(t, subs.Items, 1)
			sub := subs.Items[0]
			require.Equal(t, "engine", string(sub.CollectionPolicy))
			require.NotNil(t, sub.CurrentPeriodEndsAt)
			due := *sub.CurrentPeriodEndsAt
			_, err = invoke[*billing.PSP](t.Context(), a.alpha, "UpdatePSP", psps.Items[0].ID, billing.UpdatePSPParams{CardVault: ptr("")})
			require.NoError(t, err, "changing new-card custody must preserve existing mandates")
			status, raw = a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var methods billing.ListPage[billing.PaymentMethod]
			require.NoError(t, json.Unmarshal(raw, &methods))
			require.Len(t, methods.Items, 1)
			require.False(t, methods.Items[0].DefaultEligible)
			status, raw = a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: method.ID})
			require.Equal(t, http.StatusBadRequest, status, string(raw))
			require.Contains(t, string(raw), `"code":"default_payment_method_invalid"`)
			a.clock.advanceTo(due)
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			eventually(t, func() bool {
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.After(due)
			}, 15*time.Second, 20*time.Millisecond, "the engine renews with this merchant's own vault and original mandate")
			journal.money(t, 2, 4600)
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			journal.money(t, 2, 4600)
			status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+method.ID.String(), a.aliceToken, nil)
			require.Equal(t, http.StatusConflict, status, string(raw))
			require.Error(t, invokeErr(t.Context(), a.alphaRemote, "DeletePaymentMethod", method.CustomerID, method.ID), "merchant removal preserves the same active obligation guard")
			status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
			require.Equal(t, 200, status, string(raw))
			require.NoError(t, invokeErr(t.Context(), a.alpha, "DeletePaymentMethod", method.CustomerID, method.ID), "a trusted embedded host removes an unused card without impersonating its customer")
			status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+method.ID.String(), a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			vendor.mu.Lock()
			deletions := vendor.deletions
			remaining := len(vendor.tokens)
			vendor.mu.Unlock()
			require.Equal(t, 1, deletions)
			require.Zero(t, remaining)
			journal.money(t, 2, 4600)
			payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: method.CustomerID})
			require.NoError(t, err)
			require.Len(t, payments.Items, 2, "removal retains both financial receipts")
		})
	}
}

func TestBasisTheoryNMIEngineUpgrade(t *testing.T) {
	t.Run("OR-J12-S221/an-engine-subscription-paid-with-a-basis-theory-card-on-nmi-upgrades-cleanly", func(t *testing.T) {
		vendor := newMerchantBT(t)
		t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
		t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
		vault := vaulttest.New(t)
		a, journal := newNMIWorld(t, func(w *world) {
			w.cfg.Vault = vault.Config()
			w.deps.Vault = vault.Client()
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
		_, err := invoke[*billing.CardVault](t.Context(), a.alphaRemote, "SetCardVault", "owned", billing.SetCardVaultParams{
			ExpectedRevision: 0, Kind: "basis_theory", Environment: "test", AccountID: merchantBTTenant,
			Settings:    map[string]any{"public_api_key": "public-merchant"},
			Credentials: map[string]string{"api_key": "private-merchant"},
		})
		require.NoError(t, err)
		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", billing.CreatePSPParams{
			Key: "nmi", Rail: billing.RailNMI, Environment: "test", CardVault: "owned",
			PSPAccount:      billing.PSPAccount{GatewayID: "critical-gateway"},
			TokenizationKey: "critical-collect-key",
			Credentials:     map[string]string{"security_key": "critical-nmi-key", "webhook_signing_secret": "critical-nmi-webhook"},
		})
		require.NoError(t, err)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psps.Items[0].ID, billing.UpdatePSPParams{TakesNewPayments: ptr(true)})
		require.NoError(t, err)

		collected := vendor.collect(merchantBTTenant)
		input := billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID, Token: collected, BillingDetails: billedTo("US", "10001")}
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, input)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var method billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &method))
		status, raw = a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: method.ID})
		require.Equal(t, http.StatusOK, status, string(raw))

		starter, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "bt-starter", DisplayName: "Starter", TierGroup: ptr("bt-tiers"), TierRank: 1, Entitlements: []string{"bt:starter"},
		})
		require.NoError(t, err)
		starterPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: starter.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)},
		})
		require.NoError(t, err)
		pro, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "bt-pro", DisplayName: "Pro", TierGroup: ptr("bt-tiers"), TierRank: 2, Entitlements: []string{"bt:pro"},
		})
		require.NoError(t, err)
		proPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: pro.ID, Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(25_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)},
		})
		require.NoError(t, err)

		buy := billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: starterPrice.ID}},
			ExpectedTotal: ptr(decUSD(10_000_000)),
			Payment:       &billing.PaymentParams{PaymentMethodID: &method.ID},
		}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, buy, map[string]string{"Idempotency-Key": "bt-starter-buy"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		checkout := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, checkout.Status)
		journal.money(t, 1, 1000)

		subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: method.CustomerID})
		require.NoError(t, err)
		require.Len(t, subs.Items, 1)
		sub := subs.Items[0]
		require.Equal(t, "engine", string(sub.CollectionPolicy))
		require.NotNil(t, sub.PriceID)
		require.Equal(t, starterPrice.ID, *sub.PriceID)

		// Upgrade midway through the period: must charge via the Basis Theory
		// proxy without stalling on an NMI vault readback.
		a.clock.Advance(12 * time.Hour)
		status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken,
			map[string]any{"price_id": proPrice.ID}, map[string]string{"Idempotency-Key": "bt-upgrade-to-pro"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed map[string]any
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed["status"], string(raw))
		require.Equal(t, "now", changed["effective"], string(raw))

		upgraded, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, upgraded.Status)
		require.NotNil(t, upgraded.PriceID)
		require.Equal(t, proPrice.ID, *upgraded.PriceID)
		require.True(t, entitledTo(t, a.alpha, method.CustomerID, "bt:pro"))
		require.NotNil(t, upgraded.CurrentPeriodEndsAt)
		// Initial $10.00 + prorated upgrade ($25.00 - $5.00 unused = $20.00) = $30.00.
		journal.money(t, 2, 3000)

		// Renewal on the upgraded price bills $25.00 via the Basis Theory proxy.
		due := *upgraded.CurrentPeriodEndsAt
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.After(due)
		}, 15*time.Second, 20*time.Millisecond, "upgraded Basis Theory NMI engine subscription renews cleanly")
		journal.money(t, 3, 5500)
	})
}
