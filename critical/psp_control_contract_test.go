//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/message/email"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/providerposture"
	striperail "github.com/open-rails/openrails/internal/rails/stripe"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/shared/httpx"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// Configuration really lives in a unique KV-v2 mount. Only the external Stripe
// wire is substituted; its journal remains independent from OpenRails' book.
type pspWire struct {
	provider    *providerLedger
	mu          sync.Mutex
	keys        []string
	redirect    string
	liveBalance bool
	// listHeld, when set, holds the next webhook endpoint list until
	// listRelease closes.
	listHeld, listRelease chan struct{}
	// listedWith are the keys webhook endpoints were listed with.
	listedWith  []string
	releaseList func()
}

// holdEndpointList holds the next webhook endpoint list Stripe is asked
// for; the returned channel closes when one is held. The test's end
// releases it on every path.
func (p *pspWire) holdEndpointList(t *testing.T) <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	held, release := make(chan struct{}), make(chan struct{})
	p.listHeld, p.listRelease = held, release
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	p.releaseList = func() { once.Do(func() { close(release) }) }
	return held
}

func (p *pspWire) releaseEndpointList() {
	p.mu.Lock()
	release := p.releaseList
	p.listHeld, p.listRelease, p.releaseList = nil, nil, nil
	p.mu.Unlock()
	if release != nil {
		release()
	}
}

// listed reports whether webhook endpoints were listed with key.
func (p *pspWire) listed(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Contains(p.listedWith, key)
}

func (p *pspWire) serve(out http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	p.mu.Lock()
	p.keys = append(p.keys, key)
	redirect := p.redirect
	live := p.liveBalance
	held, release := p.listHeld, p.listRelease
	listing := r.Method == http.MethodGet && r.URL.Path == "/v1/webhook_endpoints"
	if listing {
		p.listedWith = append(p.listedWith, key)
	}
	if held != nil && listing {
		close(held)
		p.listHeld = nil
	} else {
		release = nil
	}
	p.mu.Unlock()
	if release != nil {
		select {
		case <-release:
		case <-r.Context().Done():
		case <-time.After(time.Minute):
		}
	}
	if redirect != "" {
		http.Redirect(out, r, redirect, http.StatusTemporaryRedirect)
		return
	}
	if key != "sk_test_critical" && key != "sk_test_rotated" {
		http.Error(out, "fixture rejects this credential", http.StatusUnauthorized)
		return
	}
	if live && r.URL.Path == "/v1/balance" {
		out.Header().Set("Content-Type", "application/json")
		_, _ = out.Write([]byte(`{"object":"balance","livemode":true,"available":[],"pending":[]}`))
		return
	}
	copy := r.Clone(r.Context())
	copy.Header.Set("Authorization", "Bearer sk_test_critical")
	p.provider.serve(out, copy)
}

func newPSPWorld(t *testing.T, configure ...func(*world)) (*authorityWorld, *pspWire) {
	t.Helper()
	addr, token := os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"), os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN")
	require.NotEmpty(t, addr, "critical configuration cases require real Vault")
	require.NotEmpty(t, token)
	t.Setenv(vaulttest.AddrEnv, addr)
	t.Setenv(vaulttest.TokenEnv, token)
	vault := vaulttest.New(t)
	p := &pspWire{}
	a := newAuthorityWorld(t, func(w *world) {
		p.provider = newProviderLedger(t, w)
		server := httptest.NewServer(http.HandlerFunc(p.serve))
		t.Cleanup(server.Close)
		target, err := url.Parse(server.URL)
		require.NoError(t, err)
		transport := http.DefaultTransport.(*http.Transport).Clone()
		t.Cleanup(transport.CloseIdleConnections)
		w.deps.StripeTransport = loopbackWire{target: target, wire: transport}
		w.posture = "full"
		w.cfg.Vault = vault.Config()
		w.deps.Vault = vault.Client()
		for i := range w.cfg.Merchants {
			w.cfg.Merchants[i].DisplayName = ""
		}
		for _, change := range configure {
			change(w)
		}
	})
	return a, p
}

// takingPSP adds a PSP and turns on its new payments: a PSP starts off.
func takingPSP(t *testing.T, client *openrails.Client, in billing.CreatePSPParams) *billing.PSP {
	t.Helper()
	psp, err := invoke[*billing.PSP](t.Context(), client, "CreatePSP", in)
	require.NoError(t, err)
	require.False(t, psp.TakesNewPayments, "a new PSP starts off")
	psp, err = invoke[*billing.PSP](t.Context(), client, "UpdatePSP", psp.ID, billing.UpdatePSPParams{TakesNewPayments: ptr(true)})
	require.NoError(t, err)
	require.True(t, psp.TakesNewPayments)
	return psp
}

func pspInput() billing.CreatePSPParams {
	return billing.CreatePSPParams{Key: "stripe", Rail: billing.RailStripe, Environment: "test",
		PSPAccount: billing.PSPAccount{AccountID: "acct_e2e"}, PublishableKey: "pk_test_critical",
		Credentials: map[string]string{"secret_key": "sk_test_critical", "webhook_signing_secret": "whsec_critical_fixture"}}
}

func assertNoPSPSecrets(t *testing.T, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	for _, secret := range []string{"sk_test_critical", "sk_test_rotated", "whsec_critical_fixture"} {
		require.NotContains(t, string(raw), secret)
	}
}

func pspRefusal(t *testing.T, err error, status int, code billing.ErrorCode) {
	t.Helper()
	var refusal *billing.StatusError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, status, refusal.Status)
	require.Equal(t, code, refusal.Code)
}

func TestPSPControls(t *testing.T) {
	t.Run("OR-J06-S128/a-psp-re-armed-after-a-duplicate-clears-its-incident", func(t *testing.T) {
		a, _ := newNMIWorld(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.PSPs["second"] = openrails.NMIPSP{GatewayID: "second-gateway", Environment: billing.EnvironmentTest, SecurityKey: "critical-nmi-key"}.PSPConfig()
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		incident := duplicateAccount(t, a.world)
		id, err := uuid.Parse(incident.ItemKey)
		require.NoError(t, err)
		duplicate, err := invoke[*billing.PSP](t.Context(), a.alpha, "GetPSP", billing.PSPID(id))
		require.NoError(t, err)
		require.NotEqual(t, billing.PSPStatusActive, duplicate.Status)

		m := cfgMerchant(a.cfg, "alpha")
		psp := m.PSPs[duplicate.Key]
		psp.Secrets["security_key"] = "critical-distinct-nmi-key"
		m.PSPs[duplicate.Key] = psp
		setCfgMerchant(&a.cfg, "alpha", m)
		a.restart(t)

		rearmed, err := invoke[*billing.PSP](t.Context(), a.alpha, "GetPSP", duplicate.ID)
		require.NoError(t, err)
		require.Equal(t, billing.PSPStatusActive, rearmed.Status)
		closed, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", incident.ID)
		require.NoError(t, err)
		require.Equal(t, billing.IncidentResolved, closed.State, "a re-armed PSP clears its duplicate incident")
		require.Zero(t, closed.OpenItems)
		require.Empty(t, incidentItems(t, a.alpha, incident.ID))
	})
	t.Run("OR-J06-S154/on-vault-a-duplicate-psp-re-keyed-or-archived-clears-its-incident", func(t *testing.T) {
		for _, remedy := range []string{"re-keyed", "archived"} {
			t.Run(remedy, func(t *testing.T) {
				a, _ := newPSPWorld(t)
				for _, key := range []string{"first", "second"} {
					writeVaultDoc(t, a, "psps/"+key, map[string]any{
						"rail": "nmi", "environment": "test", "gateway_id": key + "-gateway",
						"secrets": map[string]any{"security_key": "critical-shared-nmi-key"},
					})
				}
				eventually(t, func() bool {
					return len(incidentsOf(t, a.alpha, incidents.ConfigInvalid, merchants.DuplicateAccount, "")) == 1
				}, 10*time.Second, 50*time.Millisecond)
				incident := duplicateAccount(t, a.world)
				id, err := uuid.Parse(incident.ItemKey)
				require.NoError(t, err)
				duplicate, err := invoke[*billing.PSP](t.Context(), a.alpha, "GetPSP", billing.PSPID(id))
				require.NoError(t, err)

				editVaultDoc(t, a, "psps/"+duplicate.Key, func(doc map[string]any) {
					if remedy == "re-keyed" {
						doc["secrets"].(map[string]any)["security_key"] = "critical-distinct-nmi-key"
					} else {
						doc["archived"] = true
					}
				})
				eventually(t, func() bool {
					closed, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", incident.ID)
					return err == nil && closed.State == billing.IncidentResolved && len(incidentItems(t, a.alpha, incident.ID)) == 0
				}, 10*time.Second, 50*time.Millisecond)
			})
		}
	})
	t.Run("OR-J06-S163/a-duplicate-psp-whose-credential-is-removed-clears-its-incident", func(t *testing.T) {
		for _, configuration := range []string{"file", "vault"} {
			t.Run(configuration, func(t *testing.T) {
				for _, variant := range []string{"duplicate-key-removed", "first-holder-key-removed"} {
					t.Run(variant, func(t *testing.T) {
						var a *authorityWorld
						keys := []string{"nmi", "second"}
						if configuration == "file" {
							a, _ = newNMIWorld(t, func(w *world) {
								m := cfgMerchant(w.cfg, "alpha")
								m.PSPs["second"] = openrails.NMIPSP{GatewayID: "second-gateway", Environment: billing.EnvironmentTest, SecurityKey: "critical-nmi-key"}.PSPConfig()
								setCfgMerchant(&w.cfg, "alpha", m)
							})
						} else {
							a, _ = newPSPWorld(t)
							keys[0] = "first"
							for _, key := range keys {
								writeVaultDoc(t, a, "psps/"+key, map[string]any{
									"rail": "nmi", "environment": "test", "gateway_id": key + "-gateway",
									"secrets": map[string]any{"security_key": "critical-shared-nmi-key"},
								})
							}
							eventually(t, func() bool {
								return len(incidentsOf(t, a.alpha, incidents.ConfigInvalid, merchants.DuplicateAccount, "")) == 1
							}, 10*time.Second, 50*time.Millisecond)
						}
						incident := duplicateAccount(t, a.world)
						id, err := uuid.Parse(incident.ItemKey)
						require.NoError(t, err)
						duplicate, err := invoke[*billing.PSP](t.Context(), a.alpha, "GetPSP", billing.PSPID(id))
						require.NoError(t, err)
						removed := duplicate.Key
						if variant == "first-holder-key-removed" {
							removed = keys[0]
							if removed == duplicate.Key {
								removed = keys[1]
							}
						}
						if configuration == "file" {
							m := cfgMerchant(a.cfg, "alpha")
							delete(m.PSPs[removed].Secrets, "security_key")
							setCfgMerchant(&a.cfg, "alpha", m)
							a.restart(t)
						} else {
							editVaultDoc(t, a, "psps/"+removed, func(doc map[string]any) {
								delete(doc["secrets"].(map[string]any), "security_key")
							})
							eventually(t, func() bool {
								closed, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", incident.ID)
								return err == nil && closed.State == billing.IncidentResolved && len(incidentItems(t, a.alpha, incident.ID)) == 0
							}, 10*time.Second, 50*time.Millisecond)
						}
						closed, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", incident.ID)
						require.NoError(t, err)
						require.Equal(t, billing.IncidentResolved, closed.State)
						require.Empty(t, incidentItems(t, a.alpha, incident.ID))
						require.Empty(t, incidentsOf(t, a.alpha, incidents.ConfigInvalid, merchants.DuplicateAccount, ""))
						for _, key := range keys {
							var duplicateCleared, fingerprintCleared bool
							err := a.pool.QueryRow(t.Context(), "SELECT credential_duplicate_at IS NULL, credential_fingerprint IS NULL FROM "+pgx.Identifier{a.schema, "psps"}.Sanitize()+" WHERE merchant_id = $1 AND key = $2", a.alpha.MerchantID().UUID(), key).Scan(&duplicateCleared, &fingerprintCleared)
							require.NoError(t, err)
							require.True(t, duplicateCleared, key)
							if configuration == "vault" {
								require.Equal(t, key == removed, fingerprintCleared, key)
							}
						}
					})
				}
			})
		}
	})
	t.Run("OR-J06-S01/routing-binds-the-verified-account-and-currency", func(t *testing.T) {
		a, p := newPSPWorld(t)
		psp := takingPSP(t, a.alphaRemote, pspInput())
		require.Equal(t, "acct_e2e", psp.AccountID)
		require.Equal(t, billing.EnvironmentTest, psp.Environment)
		require.True(t, psp.Credentials["secret_key"].Configured)
		require.NotNil(t, psp.Credentials["secret_key"].ValidatedAt)
		input := saleInput(t, a, p.provider)
		preview, err := invoke[*billing.PSPRoutingPreview](t.Context(), a.alphaRemote, "PreviewPSPRouting", billing.PreviewPSPRoutingParams{PriceID: input.Lines[0].PriceID, PSP: "stripe"})
		require.NoError(t, err)
		require.Equal(t, ptr("stripe"), preview.PSP)
		require.Equal(t, ptr(billing.RailStripe), preview.Rail)
		require.Empty(t, p.provider.effects(t), "a routing preview must not debit")
		_, err = invoke[*billing.PSP](t.Context(), a.betaRemote, "GetPSP", psp.ID)
		var hidden *billing.StatusError
		require.ErrorAs(t, err, &hidden)
		require.Equal(t, http.StatusNotFound, hidden.Status)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "verified-processor"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		payment, err := a.alpha.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, catalog.Currency("USD"), payment.Currency)
		require.EqualValues(t, 30_000_000, parseUSD(t, payment.Amount))
		effects := p.provider.effects(t)
		require.Len(t, effects, 1)
		require.Equal(t, "usd", effects[0].Currency)
		require.EqualValues(t, 3000, effects[0].Amount)
		assertNoPSPSecrets(t, psp)
	})
	t.Run("OR-J06-S02/invalid-or-unarmed-credentials-cannot-enable-purchases", func(t *testing.T) {
		a, p := newPSPWorld(t)
		for _, profile := range []string{"environment", "credential-environment", "provider-environment", "account", "secret"} {
			t.Run(profile, func(t *testing.T) {
				in := pspInput()
				switch profile {
				case "environment":
					in.Environment = "live"
				case "credential-environment":
					in.Credentials["secret_key"] = "sk_live_fixture"
				case "provider-environment":
					p.mu.Lock()
					p.liveBalance = true
					p.mu.Unlock()
					defer func() { p.mu.Lock(); p.liveBalance = false; p.mu.Unlock() }()
				case "account":
					in.AccountID = "acct_foreign"
				case "secret":
					in.Credentials["secret_key"] = "sk_test_rejected"
				}
				_, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", in)
				if profile == "environment" {
					pspRefusal(t, err, 409, billing.CodePSPEnvironmentRefused)
				} else {
					pspRefusal(t, err, 400, billing.CodePSPCredentialsRejected)
				}
				require.NotContains(t, err.Error(), in.Credentials["secret_key"])
				psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
				require.NoError(t, err)
				require.Empty(t, psps.Items)
				require.Empty(t, p.provider.effects(t))
			})
		}
		unarmed := pspInput()
		unarmed.Credentials = map[string]string{}
		_, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", unarmed)
		pspRefusal(t, err, 403, billing.CodePSPClaimRequiresProof)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Empty(t, psps.Items, "an account claimed without credentials is not declared")
		input := saleInput(t, a, p.provider)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "unarmed-processor"})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_option_unavailable"`)
		require.Empty(t, p.provider.effects(t))
		takingPSP(t, a.alphaRemote, pspInput())
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "armed-processor"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Len(t, p.provider.effects(t), 1)
	})
	t.Run("OR-J06-S09/a-live-stripe-key-of-another-account-is-mismatched-and-never-armed", func(t *testing.T) {
		// A live PSP never runs beside a fake provider in an engine, so its gate
		// is driven directly, on the production path: a wired factory checks
		// posture and sends writes through the Stripe fixture as through Stripe.
		stripe := stripemock.NewUnstarted(stripemock.Options{})
		factory := stripeapi.NewWiredFactory(stripe, controls.Fixed(controls.Full))
		client := factory.Client(0)
		suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
		declared, own, foreign := "acct_declared"+suffix, "sk_live_acct_declared"+suffix, "rk_live_acct_other"+suffix
		// Each key is registered as its PSP's configuration loads it.
		mid := uuid.New()
		write := func(key string) error {
			t.Helper()
			req, err := http.NewRequestWithContext(merchant.WithID(t.Context(), billing.MerchantID(mid)), http.MethodPost, stripeapi.APIBase+"/v1/customers", strings.NewReader("email=alice%40critical.invalid"))
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			response, err := client.Do(req)
			if response != nil {
				_ = response.Body.Close()
			}
			return err
		}
		factory.RegisterPosture("own", mid, uuid.New(), declared, own)
		factory.RegisterPosture("foreign", mid, uuid.New(), declared, foreign)
		require.NoError(t, write(own), "the declared account's live key goes through the gate")
		require.Len(t, stripe.Submitted("/v1/customers"), 1)
		err := write(foreign)
		require.ErrorIs(t, err, providerposture.ErrDisarmed)
		require.ErrorContains(t, err, "mismatched")
		require.NotContains(t, err.Error(), foreign)
		require.Len(t, stripe.Submitted("/v1/customers"), 1, "a key of another account writes nothing")
		require.Equal(t, 2, stripe.Reads("/v1/account"))
		require.Zero(t, stripe.Reads("/v1/balance"), "a live key's mode is its prefix")
	})
	t.Run("OR-J06-S03", func(t *testing.T) {
		for _, mode := range []string{"readonly", "limited"} {
			t.Run(mode, func(t *testing.T) {
				a, p := newPSPWorld(t, func(w *world) { w.posture = mode })
				takingPSP(t, a.alphaRemote, pspInput()) // read-only credential probes are allowed in both postures
				if mode == "readonly" {
					const reason = "processor maintenance window"
					operator(t, a.world, "writes", "full", "alpha", "prepare payment refusal")
					operator(t, a.world, "writes", "readonly", "alpha", reason)
					input := saleInput(t, a, p.provider)
					status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "readonly-purchase"})
					require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
					require.Contains(t, string(raw), `"code":"provider_writes_disabled"`)
					require.Contains(t, string(raw), "the merchant is not taking payments right now")
					require.NotContains(t, string(raw), reason, "staff's reason is not the customer's")
					require.NotContains(t, string(raw), "openrails merchant writes")
					require.Empty(t, p.provider.effects(t))
					// Writes are one merchant's: alpha's are full while beta's stay readonly.
					operator(t, a.world, "writes", "full", "alpha", "reviewed")
					input.Payment.Token = p.provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
					status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "armed-purchase"})
					require.Equal(t, http.StatusCreated, status, string(raw))
					require.Len(t, p.provider.effects(t), 1, "the armed merchant charges beside a readonly one")
					return
				}
				product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "limited-membership", DisplayName: "Limited membership"})
				require.NoError(t, err)
				price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
				require.NoError(t, err)
				sub := membershipAtPrice(t, a, p.provider, price.ID, a.aliceToken, "limited-customer-purchase")
				require.Len(t, p.provider.effects(t), 1, "limited allows a customer's own purchase")
				require.EqualValues(t, 1000, p.provider.effects(t)[0].Amount)
				a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
				fleet := startFleet(t, a.world)
				runRegistered(t, fleet, "openrails.billing_pass", 2)
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				require.NoError(t, err)
				same(t, sub.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt)
				require.Len(t, p.provider.effects(t), 1, "automatic renewal must not debit under a limited posture")
			})
		}
		t.Run("copied-book", func(t *testing.T) {
			a, p := newPSPWorld(t)
			takingPSP(t, a.alphaRemote, pspInput())
			// The book was armed in another schema: this one is a copy.
			_, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "book_identity"}.Sanitize()+" SET schema_oid = 0")
			require.NoError(t, err)
			input := saleInput(t, a, p.provider)
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "copied-book-purchase"})
			require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
			require.Contains(t, string(raw), `"code":"provider_writes_disabled"`)
			require.Contains(t, string(raw), "the merchant is not taking payments right now")
			require.NotContains(t, string(raw), "copy of the billing book")
			require.NotContains(t, string(raw), "openrails book arm")
			require.Empty(t, p.provider.effects(t))
			hostCLI(t, a.world, "book", "arm", "--by", "critical verified operator")
			input.Payment.Token = p.provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
			status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "armed-book-purchase"})
			require.Equal(t, http.StatusCreated, status, string(raw))
			require.Len(t, p.provider.effects(t), 1, "the armed book charges")
		})
	})
	t.Run("OR-J06-S04/rotation-and-archive-preserve-identity-without-exposing-secrets", func(t *testing.T) {
		a, p := newPSPWorld(t)
		initial := takingPSP(t, a.alphaRemote, pspInput())
		replica, err := openrails.New(t.Context(), a.cfg, a.deps)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, replica.Close(context.Background())) })
		other, err := replica.Merchant(a.alpha.MerchantID())
		require.NoError(t, err)
		cached, err := invoke[*billing.PSP](t.Context(), other, "GetPSP", initial.ID)
		require.NoError(t, err)
		require.Equal(t, initial.Revision, cached.Revision)
		// Observe listener readiness only; all configuration mutation and cache
		// readback below use public clients. Do not wait for the 30s fallback.
		eventually(t, func() bool {
			var listeners int
			err := a.pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE query = $1", "LISTEN \""+merchantdocs.Channel(a.schema)+"\"").Scan(&listeners)
			return err == nil && listeners >= 2
		}, 3*time.Second, 10*time.Millisecond)
		cachedAt := time.Now()
		rotated, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", initial.ID, billing.UpdatePSPParams{ExpectedRevision: &initial.Revision, Credentials: map[string]string{"secret_key": "sk_test_rotated"}})
		require.NoError(t, err)
		require.Equal(t, initial.ID, rotated.ID)
		require.Equal(t, "acct_e2e", rotated.AccountID)
		require.Greater(t, rotated.Revision, initial.Revision)
		eventually(t, func() bool {
			seen, err := invoke[*billing.PSP](t.Context(), other, "GetPSP", initial.ID)
			return err == nil && seen.Revision == rotated.Revision
		}, 3*time.Second, 10*time.Millisecond, "another replica must invalidate its cached credential immediately")
		require.Less(t, time.Since(cachedAt), 30*time.Second, "the periodic cache fallback is not notification proof")
		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", initial.ID, billing.UpdatePSPParams{ExpectedRevision: &initial.Revision, Credentials: map[string]string{"secret_key": "sk_test_critical"}})
		pspRefusal(t, err, 409, billing.CodeRevisionMismatch)
		p.mu.Lock()
		p.keys = nil
		p.mu.Unlock()
		input := saleInput(t, a, p.provider)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "rotated-processor"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		p.mu.Lock()
		keys := append([]string(nil), p.keys...)
		p.mu.Unlock()
		require.Contains(t, keys, "sk_test_rotated")
		require.NotContains(t, keys, "sk_test_critical")
		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", initial.ID, billing.UpdatePSPParams{Archived: true})
		pspRefusal(t, err, 409, billing.CodePSPLastActive)
		archived, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", initial.ID, billing.UpdatePSPParams{Archived: true, AllowLast: true})
		require.NoError(t, err)
		require.True(t, archived.Archived)
		require.Equal(t, initial.ID, archived.ID)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "archived-processor"})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_option_unavailable"`)
		require.Len(t, p.provider.effects(t), 1)
		rows, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alphaRemote, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		assertNoPSPSecrets(t, rows)
		assertNoPSPSecrets(t, rotated)
		assertNoPSPSecrets(t, archived)
	})
	t.Run("OR-J06-S05/provider-redirects-cannot-reach-private-peers", func(t *testing.T) {
		a, p := newPSPWorld(t)
		var received atomic.Int32
		private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received.Add(1); w.WriteHeader(http.StatusNoContent) }))
		t.Cleanup(private.Close)
		address, err := url.Parse(private.URL)
		require.NoError(t, err)
		p.mu.Lock()
		p.redirect = private.URL + "/secret-destination"
		p.mu.Unlock()
		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", pspInput())
		pspRefusal(t, err, 503, billing.CodeServiceUnavailable)
		require.NotContains(t, err.Error(), "secret-destination")
		require.Zero(t, received.Load())
		// Allow only this fixture's entry address. A redirect to a different
		// private address must still be rejected by the real redirect policy.
		entry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/control" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			http.Redirect(w, r, "http://127.0.0.2:"+address.Port()+"/private", http.StatusFound)
		}))
		t.Cleanup(entry.Close)
		redirectClient := (httpx.Policy{Allow: func(ip net.IP) bool { return ip.Equal(net.ParseIP("127.0.0.1")) }}).Client(time.Second)
		t.Cleanup(redirectClient.CloseIdleConnections)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, entry.URL+"/control", nil)
		require.NoError(t, err)
		response, err := redirectClient.Do(request)
		require.NoError(t, err)
		require.Equal(t, http.StatusNoContent, response.StatusCode)
		require.NoError(t, response.Body.Close())
		request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, entry.URL+"/redirect", nil)
		require.NoError(t, err)
		response, err = redirectClient.Do(request)
		if response != nil {
			response.Body.Close()
		}
		require.ErrorIs(t, err, httpx.ErrBlockedAddress)
		require.Zero(t, received.Load())
		// Small independent socket-boundary check: the actual guarded dialer
		// must reject a hostname resolving to loopback, not only literal URLs.
		guarded := (httpx.Policy{}).Client(time.Second)
		t.Cleanup(guarded.CloseIdleConnections)
		request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:"+address.Port()+"/private", nil)
		require.NoError(t, err)
		response, err = guarded.Do(request)
		if response != nil {
			response.Body.Close()
		}
		require.ErrorIs(t, err, httpx.ErrBlockedAddress)
		require.Zero(t, received.Load())
		for _, ip := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "::ffff:127.0.0.1", "fc00::1"} {
			require.True(t, httpx.IsBlockedIP(net.ParseIP(ip)), ip)
		}
		require.False(t, httpx.IsBlockedIP(net.ParseIP("8.8.8.8")))
	})
	t.Run("OR-J06-S30/a-declared-stripe-psp-registers-its-webhook-endpoint", func(t *testing.T) {
		a, p := newPSPWorld(t, func(w *world) { w.cfg.PublicURL = stripeWebhookBase })
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		_, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", pspInput())
		require.NoError(t, err)
		eventually(t, func() bool { return len(p.provider.core.WebhookEndpoints("acct_e2e")) == 1 }, 20*time.Second, 20*time.Millisecond,
			"a new Stripe PSP's endpoint is registered when it is declared, not at the next hourly pass")
		eventually(t, func() bool {
			return len(stripeWebhookPasses(t, fleet, rivertype.JobStateCompleted)) > 0 &&
				len(stripeWebhookPasses(t, fleet, rivertype.JobStateAvailable, rivertype.JobStateRunning, rivertype.JobStateRetryable)) == 0
		}, 20*time.Second, 20*time.Millisecond, "the pass keeps the minted signing secret and ends")
		require.Len(t, p.provider.core.WebhookEndpoints("acct_e2e"), 1, "a kept secret needs no second endpoint")
		endpoint := p.provider.core.WebhookEndpoints("acct_e2e")[0]
		require.Equal(t, stripeWebhookBase+"/v1/webhooks/stripe/acct_e2e", endpoint["url"])
		require.Equal(t, stripeapi.APIVersion, endpoint["api_version"])
		require.Equal(t, strings.Join(striperail.HandledStripeEventTypes, ","), endpoint["enabled_events"])
	})
	t.Run("OR-J06-S31/a-dashboard-endpoint-of-a-file-declared-psp-is-managed-not-refused", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) { w.cfg.PublicURL = stripeWebhookBase })
		url := stripeWebhookBase + "/v1/webhooks/stripe/acct_e2e"
		id := p.core.SeedWebhookEndpoint("acct_e2e", url, stripeapi.APIVersion, []string{"invoice.paid"})
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		// The daily backstop queues the PSP's pass.
		runRegistered(t, fleet, "openrails.stripe_webhook_reconcile", 1)
		// Adoption marks the endpoint, then sets its events: wait for both.
		eventually(t, func() bool {
			endpoints := p.core.WebhookEndpoints("acct_e2e")
			return len(endpoints) == 1 && endpoints[0]["metadata"].(map[string]string)["openrails_managed"] == "true" &&
				endpoints[0]["enabled_events"] == strings.Join(striperail.HandledStripeEventTypes, ",")
		}, 20*time.Second, 20*time.Millisecond)
		endpoints := p.core.WebhookEndpoints("acct_e2e")
		require.Len(t, endpoints, 1, "a file-declared PSP never mints an endpoint it cannot keep the secret of")
		require.Equal(t, id, endpoints[0]["id"])
		require.Equal(t, "true", endpoints[0]["metadata"].(map[string]string)["openrails_managed"])
		require.Equal(t, strings.Join(striperail.HandledStripeEventTypes, ","), endpoints[0]["enabled_events"])
	})
}

// stripeWebhookPasses are the River jobs of pspInput's endpoint pass.
func stripeWebhookPasses(t *testing.T, fleet *river.Client[pgx.Tx], states ...rivertype.JobState) []*rivertype.JobRow {
	t.Helper()
	in := pspInput()
	psp := merchants.PspID(string(in.Rail), string(in.Environment), in.AccountID)
	params := river.NewJobListParams().Kinds(riverjobs.KindStripeWebhookReconcile)
	if len(states) > 0 {
		params = params.States(states...)
	}
	jobs, err := fleet.JobList(t.Context(), params)
	require.NoError(t, err)
	var out []*rivertype.JobRow
	for _, job := range jobs.Jobs {
		var args riverjobs.StripeWebhookReconcileArgs
		if json.Unmarshal(job.EncodedArgs, &args) == nil && args.PSPID == psp {
			out = append(out, job)
		}
	}
	return out
}

// engineFleet is a host fleet composed with engine's jobs in w's River schema.
func engineFleet(t *testing.T, w *world, engine *openrails.Engine) *river.Client[pgx.Tx] {
	t.Helper()
	fleet := engineRiver(t, engine, billingWorkers(2))
	fleet.PeriodicJobs().Clear()
	require.NoError(t, engine.Start(t.Context()))
	require.NoError(t, fleet.Start(t.Context()))
	return fleet
}

func TestStripeWebhookDueWork(t *testing.T) {
	t.Run("OR-J06-S60/a-boot-reconciles-a-stripe-endpoint-only-when-its-configuration-changed", func(t *testing.T) {
		a, p := newPSPWorld(t, func(w *world) { w.cfg.PublicURL = stripeWebhookBase })
		fleet := engineFleet(t, a.world, a.engine)
		_, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", pspInput())
		require.NoError(t, err)
		eventually(t, func() bool {
			return len(p.provider.core.WebhookEndpoints("acct_e2e")) == 1 && len(stripeWebhookPasses(t, fleet, rivertype.JobStateCompleted)) > 0 &&
				len(stripeWebhookPasses(t, fleet, rivertype.JobStateAvailable, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled)) == 0
		}, 20*time.Second, 20*time.Millisecond)
		require.NoError(t, fleet.Stop(t.Context()))
		settled := len(stripeWebhookPasses(t, fleet))

		restarted, err := openrails.New(t.Context(), a.cfg, a.deps)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, restarted.Close(context.Background())) })
		other, err := restarted.Merchant(a.alpha.MerchantID())
		require.NoError(t, err)
		_, err = invoke[*billing.ListPage[billing.PSP]](t.Context(), other, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		holds(t, func() bool { return len(stripeWebhookPasses(t, fleet)) <= settled }, 2*time.Second, 50*time.Millisecond,
			"a restart at the configuration the endpoint was settled at reads nothing from Stripe")

		// Every replica at the old URL stops: the next one starts at the new.
		require.NoError(t, restarted.Close(t.Context()))
		require.NoError(t, a.engine.Close(t.Context()))
		cfg := a.cfg
		cfg.PublicURL = "https://billing-moved.example.test"
		moved, err := openrails.New(t.Context(), cfg, a.deps)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, moved.Close(context.Background())) })
		engineFleet(t, a.world, moved)
		eventually(t, func() bool {
			endpoints := p.provider.core.WebhookEndpoints("acct_e2e")
			return len(endpoints) == 1 && endpoints[0]["url"] == "https://billing-moved.example.test/v1/webhooks/stripe/acct_e2e"
		}, 20*time.Second, 20*time.Millisecond, "a restart whose webhook URL moved reconciles the endpoint")
	})
	t.Run("OR-J06-S61/a-superseded-endpoint-is-retired-by-the-pass-scheduled-at-its-deadline", func(t *testing.T) {
		a, p := newPSPWorld(t, func(w *world) { w.cfg.PublicURL = stripeWebhookBase })
		armDestructive(t, a, true)
		url := stripeWebhookBase + "/v1/webhooks/stripe/acct_e2e"
		old := p.provider.core.SeedManagedWebhookEndpoint("acct_e2e", url, "2020-08-27", striperail.HandledStripeEventTypes)
		fleet := engineFleet(t, a.world, a.engine)
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", pspInput())
		require.NoError(t, err)
		superseded := func() bool {
			for _, endpoint := range p.provider.core.WebhookEndpoints("acct_e2e") {
				if endpoint["id"] == old {
					return endpoint["metadata"].(map[string]string)["openrails_superseded_at"] != ""
				}
			}
			return false
		}
		waiting := func() *rivertype.JobRow {
			if passes := stripeWebhookPasses(t, fleet, rivertype.JobStateScheduled); len(passes) == 1 && len(stripeWebhookPasses(t, fleet, rivertype.JobStateAvailable, rivertype.JobStateRunning)) == 0 {
				return passes[0]
			}
			return nil
		}
		eventually(t, func() bool {
			return len(p.provider.core.WebhookEndpoints("acct_e2e")) == 2 && superseded() && waiting() != nil
		}, 20*time.Second, 20*time.Millisecond, "the rollover's pass waits for the predecessor's retirement")

		// A change while the retirement waits runs the pass now; it waits again.
		first := waiting()
		current, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "GetPSP", psp.ID)
		require.NoError(t, err)
		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{ExpectedRevision: &current.Revision, Credentials: map[string]string{"secret_key": "sk_test_rotated"}})
		require.NoError(t, err)
		eventually(t, func() bool {
			job := waiting()
			return job != nil && job.ID != first.ID
		}, 20*time.Second, 20*time.Millisecond)
		require.Len(t, p.provider.core.WebhookEndpoints("acct_e2e"), 2, "the predecessor keeps delivering through its overlap")

		a.clock.Advance(7*24*time.Hour + time.Minute)
		wakeJobs(t, fleet, "openrails.stripe_webhook_reconcile")
		eventually(t, func() bool {
			endpoints := p.provider.core.WebhookEndpoints("acct_e2e")
			return len(endpoints) == 1 && endpoints[0]["id"] != old
		}, 20*time.Second, 20*time.Millisecond, "the pass retires the predecessor at its deadline")
	})
	t.Run("OR-J06-S63/a-psp-change-while-its-pass-runs-reaches-stripe-without-the-backstop", func(t *testing.T) {
		a, p := newPSPWorld(t, func(w *world) { w.cfg.PublicURL = stripeWebhookBase })
		fleet := engineFleet(t, a.world, a.engine)
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", pspInput())
		require.NoError(t, err)
		eventually(t, func() bool {
			return len(p.provider.core.WebhookEndpoints("acct_e2e")) == 1 && len(stripeWebhookPasses(t, fleet, rivertype.JobStateCompleted)) > 0 &&
				len(stripeWebhookPasses(t, fleet, rivertype.JobStateAvailable, rivertype.JobStateRunning, rivertype.JobStateRetryable)) == 0
		}, 20*time.Second, 20*time.Millisecond)

		// The daily backstop's pass is in flight at Stripe when the PSP's key
		// is rotated.
		held := p.holdEndpointList(t)
		runRegistered(t, fleet, "openrails.stripe_webhook_reconcile", 1)
		select {
		case <-held:
		case <-time.After(20 * time.Second):
			t.Fatal("the PSP's pass never reached Stripe")
		}
		current, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "GetPSP", psp.ID)
		require.NoError(t, err)
		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{ExpectedRevision: &current.Revision, Credentials: map[string]string{"secret_key": "sk_test_rotated"}})
		require.NoError(t, err)
		require.False(t, p.listed("sk_test_rotated"))
		p.releaseEndpointList()
		eventually(t, func() bool { return p.listed("sk_test_rotated") }, 20*time.Second, 20*time.Millisecond,
			"the pass that ran on the old key queues the next at once, not at the daily backstop")
		require.Len(t, p.provider.core.WebhookEndpoints("acct_e2e"), 1)
	})
	t.Run("OR-J06-S87/an-unresolved-undeclared-account-is-told-once-and-stays-open", func(t *testing.T) {
		w := undeclaredAccountWorld(t)
		fleet := hostFleet(t, w)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, w.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		var undeclared []billing.Incident
		eventually(t, func() bool {
			undeclared = incidentsOf(t, w.alpha, incidents.ConfigInvalid, merchantdocs.UndeclaredAccountSubject, "")
			return len(undeclared) == 1
		}, 20*time.Second, 20*time.Millisecond, "the configuration load that finds the account opens its incident")
		require.True(t, undeclared[0].NeedsPerson)
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, undeclared[0].ID), "its operators are told")
		for range 3 {
			w.clock.Advance(24*time.Hour + time.Minute)
			runRegistered(t, fleet, "openrails.billing_pass", 2)
		}
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, undeclared[0].ID), "days of passes tell it no more")
		open, err := invoke[*billing.Incident](t.Context(), w.alpha, "GetIncident", undeclared[0].ID)
		require.NoError(t, err)
		require.Equal(t, billing.IncidentOpen, open.State, "it stays open for a person")
		require.True(t, open.NeedsPerson)
		require.EqualValues(t, 1, open.Episode)
	})
}

// duplicateAccount is alpha's one open duplicate-account incident, with one
// item: the disarmed PSP.
func duplicateAccount(t *testing.T, w *world) billing.Incident {
	t.Helper()
	open := incidentsOf(t, w.alpha, incidents.ConfigInvalid, merchants.DuplicateAccount, "")
	require.Len(t, open, 1)
	require.Equal(t, merchants.DuplicateAccount, open[0].Subject)
	require.Equal(t, []string{open[0].ItemKey}, incidentItems(t, w.alpha, open[0].ID))
	return open[0]
}

// undeclaredAccountWorld boots alpha with a CCBill membership on an account
// its declaration no longer names.
func undeclaredAccountWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t, func(w *world) { declareCCBill(w, "") })
	importCCBillAttribution(t, w)
	// The operator removes the account from the declaration while the
	// provider still bills a membership on it.
	require.NoError(t, w.engine.Close(t.Context()))
	m := cfgMerchant(w.cfg, "alpha")
	m.PSPs = nil
	setCfgMerchant(&w.cfg, "alpha", m)
	var err error
	w.engine, err = openrails.New(t.Context(), w.cfg, w.deps)
	require.NoError(t, err)
	w.alpha, err = declaredMerchant(w.engine, "alpha")
	require.NoError(t, err)
	return w
}

// alertMailbox is a message.Sender that records what OpenRails sends,
// refusing the first refuse.
type alertMailbox struct {
	mu      sync.Mutex
	sent    []message.Message
	refuse  int
	refused int
}

func (m *alertMailbox) Send(_ context.Context, msg message.Message) error {
	if err := msg.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refused < m.refuse {
		m.refused++
		return errors.New("critical mailbox refused the message")
	}
	m.sent = append(m.sent, msg)
	return nil
}

func (m *alertMailbox) CheckHealth(context.Context) error { return nil }

// count is how many messages mention text.
func (m *alertMailbox) count(text string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, msg := range m.sent {
		if strings.Contains(mailText(msg), text) {
			n++
		}
	}
	return n
}

// to is what the mailbox took for address.
func (m *alertMailbox) to(address string) []message.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []message.Message
	for _, msg := range m.sent {
		if msg.To.Email == address {
			out = append(out, msg)
		}
	}
	return out
}

// all is everything the mailbox took.
func (m *alertMailbox) all() []message.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]message.Message(nil), m.sent...)
}

// mailText is msg's plain-text email, as helpers' email sender writes it.
func mailText(msg message.Message) string {
	content, err := email.Render(email.Config{Brand: email.Brand{Name: "Critical"}}, msg)
	if err != nil {
		panic(err)
	}
	return content.Text
}

// refusals is how many sends it refused.
func (m *alertMailbox) refusals() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refused
}

// stripeWebhookBase is a public https billing mount Stripe could reach.
const stripeWebhookBase = "https://billing.example.test"
