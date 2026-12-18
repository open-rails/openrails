//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/custodians/basistheory"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/open-rails/openrails/internal/subscriptionderive"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/stretchr/testify/require"
)

// seedInvoiceAuthorization puts earlier provider-action evidence on a payable
// so a critical scenario can exercise a rolling boundary with a real next send.
func seedInvoiceAuthorization(t *testing.T, w *world, invoice billing.InvoiceID, method billing.PaymentMethodID, psp billing.PSPID, rail billing.Rail, at time.Time, evidence map[string]any) {
	t.Helper()
	evidence["submitted_at"] = at.UTC().Format(time.RFC3339Nano)
	_, err := w.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{w.schema, "actions"}.Sanitize()+`
		(merchant_id, invoice_id, payment_method_id, psp_id, rail, intent_type, idempotency_key, status, origin, next_attempt_at, result_evidence)
		VALUES ($1, $2, $3, $4, $5, 'invoice_collection', $6, 'failed_terminal', 'system', $7, $8)`,
		w.alpha.MerchantID().UUID(), invoice.UUID(), method.UUID(), psp.UUID(), rail, uuid.NewString(), at, evidence)
	require.NoError(t, err)
}

const (
	failoverNMIPrimaryKey = "nmi-primary-sec-key"
	failoverNMIBackupKey  = "nmi-backup-sec-key"
	failoverNMINativeKey  = "nmi-native-sec-key"
)

// nmiKeyRouter dispatches NMI Direct Post, Query, and V5 requests to isolated
// nmimock instances keyed by security_key so each PSP behaves as a completely
// independent gateway account.
type nmiKeyRouter struct {
	byKey    map[string]*nmimock.Mock
	fallback *nmimock.Mock
}

func (rt *nmiKeyRouter) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	key := ""
	if form, err := url.ParseQuery(string(body)); err == nil {
		key = form.Get("security_key")
	}
	if key == "" {
		key = r.URL.Query().Get("security_key")
	}
	if key == "" {
		key = strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	}
	if target := rt.byKey[key]; target != nil {
		return target.RoundTrip(r)
	}
	return rt.fallback.RoundTrip(r)
}

type failoverHarness struct {
	a          *authorityWorld
	vendor     *merchantBT
	nmiPrimary *nmimock.Mock
	nmiBackup  *nmimock.Mock
	nmiNative  *nmimock.Mock
	stripe     *stripemock.Mock
	pspPrimary *billing.PSP
	pspBackup  *billing.PSP
	pspStripe  *billing.PSP
}

func newFailoverHarness(t *testing.T, configure ...func(*world)) *failoverHarness {
	t.Helper()
	vendor := newMerchantBT(t)
	t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
	t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
	vault := vaulttest.New(t)

	var (
		nmiPrimary *nmimock.Mock
		nmiBackup  *nmimock.Mock
		nmiNative  *nmimock.Mock
		stripeCore *stripemock.Mock
	)

	a := newAuthorityWorldWithAuth(t, nil, func(w *world) {
		w.cfg.Vault = vault.Config()
		w.deps.Vault = vault.Client()
		w.posture = "full"

		nmiPrimary = nmimock.NewUnstarted(nmimock.Options{Clock: w.clock.Now})
		nmiBackup = nmimock.NewUnstarted(nmimock.Options{Clock: w.clock.Now})
		nmiNative = nmimock.NewUnstarted(nmimock.Options{Clock: w.clock.Now})
		nmiPrimary.AddNumber("4242424242424242", nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"})
		nmiBackup.AddNumber("4242424242424242", nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"})
		stripeCore = stripemock.NewUnstarted(stripemock.Options{Clock: w.clock.Now})

		router := &nmiKeyRouter{
			byKey: map[string]*nmimock.Mock{
				failoverNMIPrimaryKey: nmiPrimary,
				failoverNMIBackupKey:  nmiBackup,
				failoverNMINativeKey:  nmiNative,
			},
			fallback: nmiPrimary,
		}
		w.deps.NMITransport = router
		w.deps.StripeTransport = stripeCore
		vendor.gateway = router
		vendor.stripeGateway = stripeCore

		target, err := url.Parse(vendor.server.URL)
		require.NoError(t, err)
		wire := http.DefaultTransport.(*http.Transport).Clone()
		t.Cleanup(wire.CloseIdleConnections)
		w.deps.BasisTheoryTransport = custodianProbeWire{loopback: loopbackWire{target: target, wire: wire}, wire: wire}

		for i := range w.cfg.Merchants {
			w.cfg.Merchants[i].MerchantDocument = billing.MerchantDocument{Slug: w.cfg.Merchants[i].Slug}
		}
		for _, fn := range configure {
			fn(w)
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

	pspPrimary := takingPSP(t, a.alphaRemote, billing.CreatePSPParams{
		Key:             "nmi-primary",
		Rail:            billing.RailNMI,
		Environment:     "test",
		CardVault:       "owned",
		PSPAccount:      billing.PSPAccount{GatewayID: "gw-primary"},
		TokenizationKey: "collect-primary",
		Credentials:     map[string]string{"security_key": failoverNMIPrimaryKey, "webhook_signing_secret": "whsec-primary"},
	})
	pspBackup := takingPSP(t, a.alphaRemote, billing.CreatePSPParams{
		Key:             "nmi-backup",
		Rail:            billing.RailNMI,
		Environment:     "test",
		CardVault:       "owned",
		PSPAccount:      billing.PSPAccount{GatewayID: "gw-backup"},
		TokenizationKey: "collect-backup",
		Credentials:     map[string]string{"security_key": failoverNMIBackupKey, "webhook_signing_secret": "whsec-backup"},
	})
	pspStripe := takingPSP(t, a.alphaRemote, stripeVaultPSPInput("stripe-bt", "owned"))

	t.Cleanup(func() {
		require.Empty(t, nmiPrimary.Unexpected())
		require.Empty(t, nmiBackup.Unexpected())
		require.Empty(t, nmiNative.Unexpected())
		require.Empty(t, stripeCore.Unexpected())
	})

	return &failoverHarness{
		a:          a,
		vendor:     vendor,
		nmiPrimary: nmiPrimary,
		nmiBackup:  nmiBackup,
		nmiNative:  nmiNative,
		stripe:     stripeCore,
		pspPrimary: pspPrimary,
		pspBackup:  pspBackup,
		pspStripe:  pspStripe,
	}
}

func (h *failoverHarness) configureFailover(t *testing.T, prefer []string, fc *billing.PaymentFailoverSettings) {
	t.Helper()
	var routing *[]billing.PSPRoutingRule
	if len(prefer) > 0 {
		rules := []billing.PSPRoutingRule{{Prefer: prefer}}
		routing = &rules
	}
	_, err := h.a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{
		MerchantSettings: &billing.MerchantSettings{
			PSPRouting:      routing,
			PaymentFailover: fc,
		},
	})
	require.NoError(t, err)
}

func paymentFailedEvents(t *testing.T, a *authorityWorld) []billing.Event {
	t.Helper()
	page, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{
		Types: []string{string(billing.HostEventPaymentFailed)},
		Limit: 200,
	})
	require.NoError(t, err)
	return page.Data
}

func sortedAttemptsByIndex(items []billing.PaymentAttempt) []billing.PaymentAttempt {
	out := slices.Clone(items)
	slices.SortFunc(out, func(a, b billing.PaymentAttempt) int {
		if a.AttemptIndex != b.AttemptIndex {
			return a.AttemptIndex - b.AttemptIndex
		}
		return a.AttemptedAt.Compare(b.AttemptedAt)
	})
	return out
}

func saleAttemptCount(m *nmimock.Mock) int {
	n := 0
	for _, form := range m.Attempts() {
		if form.Get("type") == "sale" {
			n++
		}
	}
	return n
}

func interceptNMISale(m *nmimock.Mock, match func(url.Values) bool, reply func(url.Values) string) {
	m.Intercept(func(r *http.Request) bool {
		return strings.Contains(r.URL.Path, "transact.php")
	}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
			_ = r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		if form, err := url.ParseQuery(string(body)); err == nil && form.Get("type") == "sale" && match(form) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/x-www-form-urlencoded")
			_, _ = rec.WriteString(reply(form))
			res := rec.Result()
			res.Request = r
			return res, nil
		}
		return serve(), nil
	})
}

func TestPaymentFailover(t *testing.T) {
	t.Run("OR-J12-S261/cit-new-card-cascade-nmi-primary-to-nmi-backup", func(t *testing.T) {
		h := newFailoverHarness(t)
		h.configureFailover(t, []string{"nmi-primary", "nmi-backup"}, &billing.PaymentFailoverSettings{
			Enabled:         true,
			MaxHops:         ptr(1),
			FailoverPSPKeys: []string{"nmi-backup"},
		})

		product, err := invoke[*billing.Product](t.Context(), h.a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "failover-sub-nmi", DisplayName: "Failover NMI Sub", Entitlements: []string{"failover:pro"},
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), h.a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID:       product.ID,
			Currency:        "USD",
			Kind:            "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(19_000_000), BillingIntervalHours: ptr(24)},
		})
		require.NoError(t, err)

		// Primary NMI declines with do_not_honor (201); backup NMI approves.
		h.nmiPrimary.SetDecline("4242", "201")
		tokenIntent := h.vendor.collect(merchantBTTenant)

		status, raw := h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			ExpectedTotal: ptr(decUSD(19_000_000)),
			Payment:       &billing.PaymentParams{Token: tokenIntent, PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001")},
		}, map[string]string{"Idempotency-Key": "cit-cascade-nmi-1"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, session.Status)
		require.NotNil(t, session.InvoiceID)

		require.Equal(t, 1, saleAttemptCount(h.nmiPrimary), "primary NMI should receive hop 0")
		require.Equal(t, 1, saleAttemptCount(h.nmiBackup), "backup NMI should receive hop 1")
		require.NotNil(t, h.nmiBackup.LastSale())

		// Subscription and recurring mandate must be bound to nmi-backup.
		customerID := billing.CustomerID(uuid.MustParse(h.a.alice.ID))
		subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), h.a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customerID})
		require.NoError(t, err)
		require.Len(t, subs.Items, 1)
		require.Equal(t, billing.SubscriptionActive, subs.Items[0].Status)
		require.Equal(t, h.pspBackup.ID, subs.Items[0].PSPID)

		var mandatePSPID uuid.UUID
		require.NoError(t, h.a.pool.QueryRow(t.Context(),
			"SELECT psp_id FROM "+pgx.Identifier{h.a.schema, "mandates"}.Sanitize()+" WHERE merchant_id=$1 AND subscription_id=$2 AND kind='recurring' AND status='active'",
			h.a.alpha.MerchantID().UUID(), subs.Items[0].ID.UUID()).Scan(&mandatePSPID))
		require.Equal(t, h.pspBackup.ID.UUID(), mandatePSPID)

		// Payment attempts must show 2 linked rows in one failover group.
		attemptsPage, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), h.a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{CustomerID: customerID})
		require.NoError(t, err)
		attempts := sortedAttemptsByIndex(attemptsPage.Items)
		require.Len(t, attempts, 2)
		require.NotNil(t, attempts[0].FailoverGroupID)
		require.NotNil(t, attempts[1].FailoverGroupID)
		require.Equal(t, *attempts[0].FailoverGroupID, *attempts[1].FailoverGroupID)
		require.Equal(t, 0, attempts[0].AttemptIndex)
		require.Nil(t, attempts[0].FailoverFromAttemptID)
		require.Equal(t, h.pspPrimary.ID, attempts[0].PSPID)
		require.Equal(t, billing.AttemptDeclined, attempts[0].Outcome)
		require.Equal(t, billing.AttemptCertaintyDefinitive, attempts[0].OutcomeCertainty)

		require.Equal(t, 1, attempts[1].AttemptIndex)
		require.NotNil(t, attempts[1].FailoverFromAttemptID)
		require.Equal(t, attempts[0].ID, *attempts[1].FailoverFromAttemptID)
		require.Equal(t, h.pspBackup.ID, attempts[1].PSPID)
		require.Equal(t, billing.AttemptApproved, attempts[1].Outcome)
		require.Equal(t, billing.AttemptCertaintyDefinitive, attempts[1].OutcomeCertainty)

		// Filtering by failover_group_id returns the exact chain.
		grouped, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), h.a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{
			FailoverGroupID: attempts[0].FailoverGroupID,
		})
		require.NoError(t, err)
		require.Len(t, grouped.Items, 2)

		// Intermediate failover failure must NOT emit payment.failed host events.
		require.Empty(t, paymentFailedEvents(t, h.a), "cascaded intermediate decline must emit 0 payment.failed host events")

		payDisconnected := func(t *testing.T, session billing.CheckoutSession, pay billing.PayParams, key string) {
			t.Helper()
			op := checkout.CollectionID(h.a.alpha.MerchantID().UUID(), session.ID.UUID(), "pay:"+key)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			restore := failpoint.Set(func(_ context.Context, site failpoint.Site) error {
				if site.Point == failpoint.BeforeComplete && site.Kind == "card_sale" && site.Operation == op {
					cancel()
				}
				return nil
			})
			defer restore()
			body, err := json.Marshal(pay)
			require.NoError(t, err)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, h.a.server.URL+checkoutPath(session)+"/pay", bytes.NewReader(body))
			present(t, h.a.auth, req, h.a.aliceToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", key)
			reply := httptest.NewRecorder()
			h.a.server.Config.Handler.ServeHTTP(reply, req)
			require.ErrorIs(t, ctx.Err(), context.Canceled, "pay returned %d: %s", reply.Code, reply.Body)
			var status string
			require.NoError(t, h.a.pool.QueryRow(t.Context(),
				"SELECT status FROM "+pgx.Identifier{h.a.schema, "actions"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2",
				h.a.alpha.MerchantID().UUID(), op).Scan(&status))
			require.Equal(t, intents.StatusFailedTerminal, status)
		}

		t.Run("disconnected-token-releases-payable", func(t *testing.T) {
			item := oneTimePrice(t, h.a, "disconnected-token", amount("14 USD"))
			opened := newCheckout(t, h.a, "disconnected-token", item)
			const pan = "4111111111111111"
			card := nmimock.Card{Brand: "visa", Last4: "1111", Exp: "1235"}
			h.nmiPrimary.AddNumber(pan, card)
			h.nmiBackup.AddNumber(pan, card)
			h.nmiPrimary.SetDecline("1111", "201")
			pay := billing.PayParams{ExpectedTotal: opened.AmountDue, Reusable: ptr(false),
				Payment: billing.PaymentParams{Token: h.vendor.collectCard(merchantBTTenant, pan, basistheory.CardDetails{
					Last4: "1111", Brand: "visa", ExpirationMonth: 12, ExpirationYear: 2035,
				}), PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001")}}
			backupBefore := saleAttemptCount(h.nmiBackup)
			key := "disconnect-token-pay"
			payDisconnected(t, opened, pay, key)
			current, err := h.a.alpha.Checkouts().Get(t.Context(), opened.ID)
			require.NoError(t, err)
			require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, current.Payment.Status, "the known decline must release the checkout")
			h.a.request(t, http.MethodPost, checkoutPath(opened)+"/pay", h.a.aliceToken, pay, map[string]string{"Idempotency-Key": key})
			require.Equal(t, backupBefore, saleAttemptCount(h.nmiBackup))
			h.a.clock.advanceTo(opened.ExpiresAt.Add(time.Second))
			status, raw := h.a.request(t, http.MethodPost, checkoutPath(opened)+"/expire", h.a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Equal(t, billing.CheckoutSessionExpired, readCheckout(t, raw).Status)
		})

		t.Run("disconnected-saved-card-settles-on-backup", func(t *testing.T) {
			h.nmiPrimary.SetDecline("4242", "")
			seedPrice := oneTimePrice(t, h.a, "saved-cascade-seed", amount("14 USD"))
			seed := newCheckout(t, h.a, "saved-cascade-seed", seedPrice)
			status, raw := h.a.request(t, http.MethodPost, checkoutPath(seed)+"/pay", h.a.aliceToken,
				billing.PayParams{ExpectedTotal: seed.AmountDue, Reusable: ptr(true),
					Payment: billing.PaymentParams{Token: h.vendor.collect(merchantBTTenant), PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001")}},
				map[string]string{"Idempotency-Key": "saved-cascade-seed-pay"})
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
			methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), h.a.alpha, "ListPaymentMethods", customerID, billing.PaymentMethodListParams{})
			require.NoError(t, err)
			require.Len(t, methods.Items, 1)
			item := oneTimePrice(t, h.a, "disconnected-saved", amount("14 USD"))
			opened := newCheckout(t, h.a, "disconnected-saved", item)
			pay := billing.PayParams{ExpectedTotal: opened.AmountDue, Payment: billing.PaymentParams{PaymentMethodID: &methods.Items[0].ID}}
			backupBefore := saleAttemptCount(h.nmiBackup)
			h.nmiPrimary.SetDecline("4242", "201")
			key := "disconnect-saved-pay"
			payDisconnected(t, opened, pay, key)
			var boundPSP uuid.UUID
			require.NoError(t, h.a.pool.QueryRow(t.Context(),
				"SELECT psp_id FROM "+pgx.Identifier{h.a.schema, "checkout_sessions"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2",
				h.a.alpha.MerchantID().UUID(), opened.ID.UUID()).Scan(&boundPSP))
			require.Equal(t, h.pspBackup.ID.UUID(), boundPSP, "the terminal decline must commit with the backup attached")

			fleet := quietFleet(t, h.a.world)
			eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.provider_operation")
				current, err := h.a.alpha.Checkouts().Get(t.Context(), opened.ID)
				return err == nil && current.Status == billing.CheckoutSessionComplete
			}, 20*time.Second, 50*time.Millisecond, "the worker must finish the saved-card continuation without a browser replay")
			status, raw = h.a.request(t, http.MethodPost, checkoutPath(opened)+"/pay", h.a.aliceToken, pay, map[string]string{"Idempotency-Key": key})
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
			require.Equal(t, backupBefore+1, saleAttemptCount(h.nmiBackup))
		})
	})

	t.Run("OR-J12-S262/cit-cross-rail-cascade-nmi-primary-to-stripe-backup-direct-and-3ds", func(t *testing.T) {
		h := newFailoverHarness(t)
		h.configureFailover(t, []string{"nmi-primary", "stripe-bt", "nmi-backup"}, &billing.PaymentFailoverSettings{
			Enabled:         true,
			MaxHops:         ptr(2),
			FailoverPSPKeys: []string{"stripe-bt", "nmi-backup"},
		})

		oneOff := oneTimePrice(t, h.a, "cross-rail-oneoff", amount("15 USD"))

		// Part A: Direct approval on Stripe backup after NMI primary gateway refusal (410).
		interceptNMISale(h.nmiPrimary, func(form url.Values) bool {
			return form.Get("ccnumber") == "4242424242424242"
		}, func(form url.Values) string {
			return "response=3&responsetext=Invalid+merchant+configuration&authcode=&transactionid=&orderid=" + url.QueryEscape(form.Get("orderid")) + "&type=sale&response_code=410"
		})

		status, raw := h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: oneOff}},
			ExpectedTotal: ptr(decUSD(15_000_000)),
			Payment:       &billing.PaymentParams{Token: h.vendor.collect(merchantBTTenant), PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001")},
			Reusable:      ptr(false),
		}, map[string]string{"Idempotency-Key": "cit-cross-rail-direct"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		directSession := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, directSession.Status)
		require.Len(t, h.stripe.Submitted("/v1/payment_intents"), 1)
		require.Equal(t, 0, saleAttemptCount(h.nmiBackup), "second backup should not be called once Stripe approves")
		require.Empty(t, paymentFailedEvents(t, h.a))

		// Part B: 3DS requires_action on Stripe backup halts cascade (0 calls to nmi-backup)
		// and completes cleanly via POST /v1/me/checkout-sessions/{id}/confirm.
		const card3DS = "4000000000003155"
		oneOff3DS := oneTimePrice(t, h.a, "cross-rail-oneoff-3ds", amount("15 USD"))
		h.nmiPrimary.ClearIntercepts()
		h.nmiPrimary.Issue(card3DS, nmimock.Card{Brand: "visa", Last4: "3155", Exp: "1235", Decline: "201"})
		h.stripe.SetRawCardDecline(card3DS, "auth")
		ti3DS := h.vendor.collectCard(merchantBTTenant, card3DS, basistheory.CardDetails{
			Last4: "3155", Brand: "visa", ExpirationMonth: 12, ExpirationYear: 2035,
		})

		status, raw = h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: oneOff3DS}},
			ExpectedTotal: ptr(decUSD(15_000_000)),
			Payment:       &billing.PaymentParams{Token: ti3DS, PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001")},
			Reusable:      ptr(false),
		}, map[string]string{"Idempotency-Key": "cit-cross-rail-3ds"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		waiting := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, waiting.Status)
		require.Equal(t, billing.PaymentIntentRequiresAction, waiting.Payment.Status)
		require.NotNil(t, waiting.Payment.NextAction)
		require.Equal(t, "authenticate", waiting.Payment.NextAction.Type)
		require.Equal(t, 0, saleAttemptCount(h.nmiBackup), "3DS requires_action must halt cascade and never hit nmi-backup")

		piID, _, ok := strings.Cut(waiting.Payment.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok)
		require.True(t, h.stripe.Authenticate(piID))

		status, raw = h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+waiting.ID.String()+"/confirm", h.a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		completed := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, completed.Status)
		require.NotNil(t, completed.InvoiceID)
		require.Equal(t, 0, saleAttemptCount(h.nmiBackup))
	})

	t.Run("OR-J12-S263/hard-safety-fences-never-cascade", func(t *testing.T) {
		h := newFailoverHarness(t)
		h.configureFailover(t, []string{"nmi-primary", "nmi-backup"}, &billing.PaymentFailoverSettings{
			Enabled:         true,
			MaxHops:         ptr(1),
			FailoverPSPKeys: []string{"nmi-backup"},
		})

		price := oneTimePrice(t, h.a, "fence-oneoff", amount("14 USD"))

		// A. Ambiguous transport drop -> unknown_needs_verify -> 0 calls to backup.
		h.vendor.mu.Lock()
		h.vendor.dropSaleReply = true
		h.vendor.mu.Unlock()
		status, raw := h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price}},
			ExpectedTotal: ptr(decUSD(14_000_000)),
			Payment:       &billing.PaymentParams{Token: h.vendor.collect(merchantBTTenant), PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001")},
			Reusable:      ptr(false),
		}, map[string]string{"Idempotency-Key": "fence-drop-1"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		dropped := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, dropped.Status)
		require.Equal(t, billing.PaymentIntentProcessing, dropped.Payment.Status)
		require.Equal(t, 0, saleAttemptCount(h.nmiBackup), "ambiguous dropped reply must never cascade")

		// Verify the action row is unknown_needs_verify.
		var droppedStatus string
		require.NoError(t, h.a.pool.QueryRow(t.Context(),
			"SELECT status FROM "+pgx.Identifier{h.a.schema, "actions"}.Sanitize()+" WHERE merchant_id=$1 AND psp_id=$2 ORDER BY created_at DESC LIMIT 1",
			h.a.alpha.MerchantID().UUID(), h.pspPrimary.ID.UUID()).Scan(&droppedStatus))
		require.Equal(t, intents.StatusUnknownNeedsVerify, droppedStatus)

		t.Run("forwarded-proxy-response-without-destination-status", func(t *testing.T) {
			h := newFailoverHarness(t)
			h.configureFailover(t, []string{"nmi-primary", "nmi-backup"}, &billing.PaymentFailoverSettings{
				Enabled: true, MaxHops: ptr(1), FailoverPSPKeys: []string{"nmi-backup"},
			})
			price := oneTimePrice(t, h.a, "missing-proxy-status", amount("14 USD"))
			opened := newCheckout(t, h.a, "missing-proxy-status", price)
			h.vendor.mu.Lock()
			h.vendor.omitSaleDestinationStatus = true
			h.vendor.mu.Unlock()
			pay := billing.PayParams{ExpectedTotal: opened.AmountDue, Reusable: ptr(false), Payment: billing.PaymentParams{
				Token: h.vendor.collect(merchantBTTenant), PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001"),
			}}
			primaryBefore, backupBefore := saleAttemptCount(h.nmiPrimary), saleAttemptCount(h.nmiBackup)
			status, raw := h.a.request(t, http.MethodPost, checkoutPath(opened)+"/pay", h.a.aliceToken, pay,
				map[string]string{"Idempotency-Key": "missing-proxy-status-pay"})
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Equal(t, primaryBefore+1, saleAttemptCount(h.nmiPrimary))
			require.Equal(t, backupBefore, saleAttemptCount(h.nmiBackup), "a possibly forwarded sale must not cascade")
			operations := actionCollectionsOf(t, h.a.world, "checkout_session_id", opened.ID.UUID())
			require.Len(t, operations, 1)
			require.Equal(t, intents.StatusUnknownNeedsVerify, operations[0].Status)
			runToEnd(t, h.a.world, operations[0].ID, intents.StatusSucceeded)
			settled, err := h.a.alpha.Checkouts().Get(t.Context(), opened.ID)
			require.NoError(t, err)
			require.Equal(t, billing.CheckoutSessionComplete, settled.Status)
			require.NotNil(t, settled.Payment.PaymentID)
			require.Equal(t, primaryBefore+1, saleAttemptCount(h.nmiPrimary))
			require.Equal(t, backupBefore, saleAttemptCount(h.nmiBackup))
		})

		// B. Ambiguous NMI 420 communication error -> unknown_needs_verify -> 0 calls to backup.
		interceptNMISale(h.nmiPrimary, func(url.Values) bool { return true }, func(form url.Values) string {
			return "response=3&responsetext=Communication+error&authcode=&transactionid=&orderid=" + url.QueryEscape(form.Get("orderid")) + "&type=sale&response_code=420"
		})
		price420 := oneTimePrice(t, h.a, "fence-oneoff-420", amount("14 USD"))
		status, raw = h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.bobToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price420}},
			ExpectedTotal: ptr(decUSD(14_000_000)),
			Payment:       &billing.PaymentParams{Token: h.vendor.collect(merchantBTTenant), PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001")},
			Reusable:      ptr(false),
		}, map[string]string{"Idempotency-Key": "fence-nmi-420"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		ambig420 := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, ambig420.Status)
		require.Equal(t, billing.PaymentIntentProcessing, ambig420.Payment.Status)
		require.Equal(t, 0, saleAttemptCount(h.nmiBackup), "ambiguous NMI 420 must never cascade")
		h.nmiPrimary.ClearIntercepts()

		// C. Hard-blocked declines (fraudulent 253, stolen_card 252, incorrect_cvc 225,
		// insufficient_funds 202 default off, stop_recurring 261) and Stripe MAC 03 NoReattempt -> 0 calls to backup.
		hardCases := []struct {
			name string
			code string
			last string
			pan  string
		}{
			{"fraudulent", "253", "4253", "4242424242424253"},
			{"stolen_card", "252", "4252", "4242424242424252"},
			{"incorrect_cvc", "225", "4225", "4242424242424225"},
			{"insufficient_funds", "202", "4202", "4242424242424202"},
			{"stop_recurring", "261", "4261", "4242424242424261"},
		}
		for _, tc := range hardCases {
			h.nmiPrimary.Issue(tc.pan, nmimock.Card{Brand: "visa", Last4: tc.last, Exp: "1235", Decline: tc.code})
			ti := h.vendor.collectCard(merchantBTTenant, tc.pan, basistheory.CardDetails{
				Last4: tc.last, Brand: "visa", ExpirationMonth: 12, ExpirationYear: 2035,
			})
			tcPrice := oneTimePrice(t, h.a, "fence-hard-"+tc.name, amount("14 USD"))
			status, raw = h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.bobToken, billing.CreateMyCheckoutSessionParams{
				Lines:         []billing.LineParams{{PriceID: tcPrice}},
				ExpectedTotal: ptr(decUSD(14_000_000)),
				Payment:       &billing.PaymentParams{Token: ti, PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001")},
				Reusable:      ptr(false),
			}, map[string]string{"Idempotency-Key": "fence-hard-" + tc.name})
			require.Equal(t, http.StatusPaymentRequired, status, "case=%s body=%s", tc.name, string(raw))
			require.Equal(t, 0, saleAttemptCount(h.nmiBackup), "hard-blocked decline %s must never cascade", tc.name)
		}

		// Also verify Stripe MAC 03 (NoReattempt) refuses cascade onto nmi-backup.
		h.configureFailover(t, []string{"stripe-bt", "nmi-backup"}, &billing.PaymentFailoverSettings{
			Enabled:         true,
			MaxHops:         ptr(1),
			FailoverPSPKeys: []string{"nmi-backup"},
		})
		const cardMAC03 = "4000000000000303"
		h.stripe.SetRawCardDecline(cardMAC03, "do_not_try_again")
		tiMAC := h.vendor.collectCard(merchantBTTenant, cardMAC03, basistheory.CardDetails{
			Last4: "0303", Brand: "mastercard", ExpirationMonth: 12, ExpirationYear: 2035,
		})
		priceMAC := oneTimePrice(t, h.a, "fence-mac03-item", amount("14 USD"))
		status, raw = h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.bobToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: priceMAC}},
			ExpectedTotal: ptr(decUSD(14_000_000)),
			Payment:       &billing.PaymentParams{Token: tiMAC, PSPID: &h.pspStripe.ID, BillingDetails: billedTo("US", "10001")},
			Reusable:      ptr(false),
		}, map[string]string{"Idempotency-Key": "fence-mac03"})
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))
		require.Equal(t, 0, saleAttemptCount(h.nmiBackup), "NoReattempt / do_not_try_again must never cascade")

		// D. Native PSP-vault card must never cascade. Use a fresh world for
		// the remaining probes, which would exceed the address purchase limit.
		h = newFailoverHarness(t)
		pspNative := takingPSP(t, h.a.alphaRemote, billing.CreatePSPParams{
			Key:             "nmi-native",
			Rail:            billing.RailNMI,
			Environment:     "test",
			PSPAccount:      billing.PSPAccount{GatewayID: "gw-native"},
			TokenizationKey: "collect-native",
			Credentials:     map[string]string{"security_key": failoverNMINativeKey, "webhook_signing_secret": "whsec-native"},
		})
		h.configureFailover(t, []string{"nmi-native", "nmi-backup"}, &billing.PaymentFailoverSettings{
			Enabled:         true,
			MaxHops:         ptr(1),
			FailoverPSPKeys: []string{"nmi-backup"},
		})
		priceNative := oneTimePrice(t, h.a, "fence-native-item", amount("14 USD"))
		nativeTok := h.nmiNative.Tokenize(nmimock.Card{Brand: "visa", Last4: "7777", Exp: "1235", Decline: "201"})
		status, raw = h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: priceNative}},
			ExpectedTotal: ptr(decUSD(14_000_000)),
			Payment:       &billing.PaymentParams{Token: nativeTok, PSPID: &pspNative.ID, BillingDetails: billedTo("US", "10001")},
			Reusable:      ptr(false),
		}, map[string]string{"Idempotency-Key": "fence-native-vault"})
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))
		require.Equal(t, 1, saleAttemptCount(h.nmiNative))
		require.Equal(t, 0, saleAttemptCount(h.nmiBackup), "native PSP-vault card must never cascade")

		h.configureFailover(t, []string{"stripe-bt", "nmi-backup"}, &billing.PaymentFailoverSettings{
			Enabled: true, MaxHops: ptr(1), FailoverPSPKeys: []string{"nmi-backup"}, CascadeInsufficientFunds: true,
		})
		for _, tc := range []struct{ advice, code, pan string }{
			{"40", "generic_decline", "5555555555554444"},
			{"41", "generic_decline", "5200828282828210"},
			{"25", "insufficient_funds", "5105105105105100"},
		} {
			t.Run("mac-"+tc.advice, func(t *testing.T) {
				last4 := tc.pan[len(tc.pan)-4:]
				h.nmiBackup.AddNumber(tc.pan, nmimock.Card{Brand: "mastercard", Last4: last4, Exp: "1235"})
				h.stripe.SetRawCardDecline(tc.pan, tc.code, stripemock.Advice{NetworkAdviceCode: tc.advice})
				price := oneTimePrice(t, h.a, "fence-advice-"+tc.advice, amount("14 USD"))
				session := newCheckout(t, h.a, "advice-"+tc.advice, price)
				pay := billing.PayParams{ExpectedTotal: session.AmountDue, Reusable: ptr(false), Payment: billing.PaymentParams{
					Token: h.vendor.collectCard(merchantBTTenant, tc.pan, basistheory.CardDetails{
						Last4: last4, Brand: "mastercard", ExpirationMonth: 12, ExpirationYear: 2035,
					}), PSPID: &h.pspStripe.ID, BillingDetails: billedTo("US", "10001"),
				}}
				backupBefore := saleAttemptCount(h.nmiBackup)
				status, raw := h.a.request(t, http.MethodPost, checkoutPath(session)+"/pay", h.a.aliceToken, pay, map[string]string{"Idempotency-Key": "mac-" + tc.advice})
				var advice, code string
				require.NoError(t, h.a.pool.QueryRow(t.Context(),
					"SELECT result_evidence->>'network_advice_code', result_evidence->>'decline_code' FROM "+pgx.Identifier{h.a.schema, "actions"}.Sanitize()+" WHERE merchant_id=$1 AND checkout_session_id=$2 AND failover_hop=0",
					h.a.alpha.MerchantID().UUID(), session.ID.UUID()).Scan(&advice, &code))
				require.Equal(t, tc.advice, advice)
				require.Equal(t, tc.code, code)
				require.Equal(t, backupBefore, saleAttemptCount(h.nmiBackup), "network advice bars immediate backup authorization")
				require.Equal(t, http.StatusPaymentRequired, status, string(raw))
			})
		}
	})

	t.Run("OR-J12-S264/idempotent-replay-across-cascade-issues-zero-extra-gateway-calls", func(t *testing.T) {
		h := newFailoverHarness(t)
		h.configureFailover(t, []string{"nmi-primary", "nmi-backup"}, &billing.PaymentFailoverSettings{
			Enabled:         true,
			MaxHops:         ptr(1),
			FailoverPSPKeys: []string{"nmi-backup"},
		})

		price := oneTimePrice(t, h.a, "replay-oneoff", amount("21 USD"))
		status, raw := h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price}},
			ExpectedTotal: ptr(decUSD(21_000_000)),
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		opened := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, opened.Status)

		h.nmiPrimary.SetDecline("4242", "201")
		payBody := billing.PayParams{
			ExpectedTotal: decUSD(21_000_000),
			Payment:       billing.PaymentParams{Token: h.vendor.collect(merchantBTTenant), PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001")},
			Reusable:      ptr(false),
		}
		headers := map[string]string{"Idempotency-Key": "cascade-pay-replay-key"}

		status, raw = h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+opened.ID.String()+"/pay", h.a.aliceToken, payBody, headers)
		require.Equal(t, http.StatusOK, status, string(raw))
		first := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, first.Status)
		require.NotNil(t, first.InvoiceID)
		require.Equal(t, 1, saleAttemptCount(h.nmiPrimary))
		require.Equal(t, 1, saleAttemptCount(h.nmiBackup))

		// Replaying POST /pay with the exact same Idempotency-Key returns hop 1's
		// completed result with zero additional gateway calls.
		status, raw = h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+opened.ID.String()+"/pay", h.a.aliceToken, payBody, headers)
		require.Equal(t, http.StatusOK, status, string(raw))
		second := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, second.Status)
		require.Equal(t, first.InvoiceID, second.InvoiceID)
		require.Equal(t, 1, saleAttemptCount(h.nmiPrimary), "replay must issue 0 extra calls to primary")
		require.Equal(t, 1, saleAttemptCount(h.nmiBackup), "replay must issue 0 extra calls to backup")
	})

	t.Run("OR-J12-S265/mit-renewal-failover-and-mandate-gate", func(t *testing.T) {
		h := newFailoverHarness(t)
		// A product rule beats the default backup: the renewal must route by the product it charges.
		h.configureFailover(t, []string{"nmi-primary", "stripe-bt", "nmi-backup"}, &billing.PaymentFailoverSettings{
			Enabled:         true,
			MaxHops:         ptr(1),
			AllowMIT:        true,
			FailoverPSPKeys: []string{"nmi-backup"},
			Rules:           []billing.PaymentFailoverRule{{Match: billing.PSPRoutingMatch{Product: "mit-sub-stripe"}, FailoverPSPKeys: []string{"stripe-bt"}}},
		})

		productA, err := invoke[*billing.Product](t.Context(), h.a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "mit-sub-stripe", DisplayName: "MIT Stripe Failover", Entitlements: []string{"mit:stripe"},
		})
		require.NoError(t, err)
		priceA, err := invoke[*billing.Price](t.Context(), h.a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID:       productA.ID,
			Currency:        "USD",
			Kind:            "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(25_000_000), BillingIntervalHours: ptr(24)},
		})
		require.NoError(t, err)

		// Part A: Start subscription on nmi-primary with a neutral Basis Theory card
		// (captures scheme network_transaction_id on card & recurring mandate).
		status, raw := h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: priceA.ID}},
			ExpectedTotal: ptr(decUSD(25_000_000)),
			Payment:       &billing.PaymentParams{Token: h.vendor.collect(merchantBTTenant), PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001")},
		}, map[string]string{"Idempotency-Key": "mit-init-a"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)

		aliceID := billing.CustomerID(uuid.MustParse(h.a.alice.ID))
		subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), h.a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: aliceID})
		require.NoError(t, err)
		require.Len(t, subs.Items, 1)
		subA := subs.Items[0]
		require.Equal(t, h.pspPrimary.ID, subA.PSPID)
		require.NotNil(t, subA.CurrentPeriodEndsAt)
		dueA := *subA.CurrentPeriodEndsAt

		// Verify network_transaction_id was persisted from the initial NMI sale.
		var cardNTID string
		require.NoError(t, h.a.pool.QueryRow(t.Context(),
			"SELECT COALESCE(network_transaction_id, '') FROM "+pgx.Identifier{h.a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id=$1 AND customer_id=$2 LIMIT 1",
			h.a.alpha.MerchantID().UUID(), aliceID.UUID()).Scan(&cardNTID))
		require.True(t, strings.HasPrefix(cardNTID, "ntid_"), "NMI initial CIT sale must persist network_transaction_id, got %q", cardNTID)

		// Script nmi-primary to decline the renewal; backup stripe-bt should take it via mit_exemption.
		h.nmiPrimary.SetDecline("4242", "201")
		fleet := startFleet(t, h.a.world)
		h.a.clock.advanceTo(dueA)
		runRegistered(t, fleet, "openrails.billing_pass", 2)

		eventually(t, func() bool {
			cur, err := h.a.alpha.Subscriptions().Get(t.Context(), subA.ID)
			return err == nil && cur.Status == billing.SubscriptionActive && cur.CurrentPeriodEndsAt != nil && cur.CurrentPeriodEndsAt.After(dueA)
		}, 15*time.Second, 20*time.Millisecond, "MIT renewal should cascade from nmi-primary to stripe-bt without entering past_due")

		pis := h.stripe.Submitted("/v1/payment_intents")
		require.Len(t, pis, 1)
		require.Equal(t, 0, saleAttemptCount(h.nmiBackup), "the product rule, not the default backup, takes the renewal")
		require.Equal(t, "true", pis[0].Form.Get("off_session"))
		require.Equal(t, cardNTID, pis[0].Form.Get("payment_method_options[card][mit_exemption][network_transaction_id]"))

		paymentsPage, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), h.a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: aliceID})
		require.NoError(t, err)
		var stripePaymentFound bool
		for _, pay := range paymentsPage.Items {
			if pay.PSPID != nil && *pay.PSPID == h.pspStripe.ID {
				stripePaymentFound = true
			}
		}
		require.True(t, stripePaymentFound, "renewal payment must be recorded on stripe-bt")

		// Cancel subA cleanly before Part B advances the clock by 30 days.
		status, raw = h.a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subA.ID.String()+"/cancel", h.a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))

		// Part B: NMI A -> NMI B mandate gate.
		// Bob starts a subscription on nmi-primary; card has NO mandate on nmi-backup.
		h.nmiPrimary.SetDecline("4242", "")
		h.configureFailover(t, []string{"nmi-primary", "nmi-backup"}, &billing.PaymentFailoverSettings{
			Enabled:         true,
			MaxHops:         ptr(1),
			AllowMIT:        true,
			FailoverPSPKeys: []string{"nmi-backup"},
		})
		productB, err := invoke[*billing.Product](t.Context(), h.a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "mit-sub-nmi-b", DisplayName: "MIT NMI Backup Gate", Entitlements: []string{"mit:nmi"},
		})
		require.NoError(t, err)
		priceB, err := invoke[*billing.Price](t.Context(), h.a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID:       productB.ID,
			Currency:        "USD",
			Kind:            "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(17_000_000), BillingIntervalHours: ptr(720)},
		})
		require.NoError(t, err)

		status, raw = h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.bobToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: priceB.ID}},
			ExpectedTotal: ptr(decUSD(17_000_000)),
			Payment:       &billing.PaymentParams{Token: h.vendor.collect(merchantBTTenant), PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001")},
		}, map[string]string{"Idempotency-Key": "mit-init-b"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)

		bobID := billing.CustomerID(uuid.MustParse(h.a.bob.ID))
		bobSubs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), h.a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: bobID})
		require.NoError(t, err)
		require.Len(t, bobSubs.Items, 1)
		subB := bobSubs.Items[0]
		require.NotNil(t, subB.CurrentPeriodEndsAt)
		dueB := *subB.CurrentPeriodEndsAt

		// Script nmi-primary to decline; without an nmi-backup mandate, nmi-backup must get 0 calls
		// and subB enters normal dunning (past_due).
		h.nmiPrimary.SetDecline("4242", "201")
		h.a.clock.advanceTo(dueB)
		runRegistered(t, fleet, "openrails.billing_pass", 2)

		eventually(t, func() bool {
			cur, err := h.a.alpha.Subscriptions().Get(t.Context(), subB.ID)
			return err == nil && cur.Status == billing.SubscriptionPastDue
		}, 15*time.Second, 20*time.Millisecond, "without an nmi-backup mandate, renewal must fall into dunning (past_due)")
		require.Equal(t, 0, saleAttemptCount(h.nmiBackup), "nmi-backup without mandate must receive 0 calls")

		// Now Bob establishes an active recurring mandate on nmi-backup for the same saved card
		// (by purchasing a second subscription through nmi-backup with the saved card).
		status, raw = h.a.request(t, http.MethodGet, "/v1/me/payment-methods", h.a.bobToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var bobMethods billing.ListPage[billing.PaymentMethod]
		require.NoError(t, json.Unmarshal(raw, &bobMethods))
		require.Len(t, bobMethods.Items, 1)
		bobCardID := bobMethods.Items[0].ID

		productC, err := invoke[*billing.Product](t.Context(), h.a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "mit-sub-nmi-b-anchor", DisplayName: "MIT NMI Backup Anchor", Entitlements: []string{"mit:anchor"},
		})
		require.NoError(t, err)
		priceC, err := invoke[*billing.Price](t.Context(), h.a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID:       productC.ID,
			Currency:        "USD",
			Kind:            "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(9_000_000), BillingIntervalHours: ptr(240)},
		})
		require.NoError(t, err)

		// Route productC to nmi-backup so Bob's existing saved card (same fingerprint
		// "card-4242") obtains an active recurring mandate on nmi-backup.
		h.configureFailover(t, []string{"nmi-backup"}, &billing.PaymentFailoverSettings{
			Enabled:         true,
			MaxHops:         ptr(1),
			AllowMIT:        true,
			FailoverPSPKeys: []string{"nmi-backup"},
		})
		status, raw = h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.bobToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: priceC.ID}},
			ExpectedTotal: ptr(decUSD(9_000_000)),
			Payment:       &billing.PaymentParams{Token: h.vendor.collect(merchantBTTenant), PSPID: &h.pspBackup.ID, BillingDetails: billedTo("US", "10001")},
		}, map[string]string{"Idempotency-Key": "mit-bob-backup-mandate"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
		// Confirm the mandate was attached to Bob's existing saved card on nmi-backup.
		var backupMandates int
		require.NoError(t, h.a.pool.QueryRow(t.Context(),
			"SELECT COUNT(*) FROM "+pgx.Identifier{h.a.schema, "mandates"}.Sanitize()+" WHERE merchant_id=$1 AND payment_method_id=$2 AND psp_id=$3 AND kind='recurring' AND status='active'",
			h.a.alpha.MerchantID().UUID(), bobCardID.UUID(), h.pspBackup.ID.UUID()).Scan(&backupMandates))
		require.Equal(t, 1, backupMandates, "Bob's existing saved card must now hold an active recurring mandate on nmi-backup")
		backupBeforeRetry := saleAttemptCount(h.nmiBackup)
		require.Equal(t, 1, backupBeforeRetry)

		// Advance clock past dunning retry delay; now subB's retry declines on nmi-primary
		// and cascades cleanly to nmi-backup because the card holds an active recurring mandate there.
		var nextRetry *time.Time
		require.NoError(t, h.a.pool.QueryRow(t.Context(),
			"SELECT next_collection_attempt_at FROM "+pgx.Identifier{h.a.schema, "invoices"}.Sanitize()+" WHERE merchant_id=$1 AND subscription_id=$2 AND status='open' ORDER BY created_at DESC LIMIT 1",
			h.a.alpha.MerchantID().UUID(), subB.ID.UUID()).Scan(&nextRetry))
		require.NotNil(t, nextRetry)
		h.a.clock.advanceTo(nextRetry.Add(time.Minute))
		runRegistered(t, fleet, "openrails.billing_pass", 2)

		eventually(t, func() bool {
			cur, err := h.a.alpha.Subscriptions().Get(t.Context(), subB.ID)
			return err == nil && cur.Status == billing.SubscriptionActive && cur.CurrentPeriodEndsAt != nil && cur.CurrentPeriodEndsAt.After(dueB)
		}, 15*time.Second, 20*time.Millisecond, "with an active nmi-backup mandate, MIT renewal retry must cascade cleanly to nmi-backup")
		require.Equal(t, backupBeforeRetry+1, saleAttemptCount(h.nmiBackup))

		openSubscription := func(t *testing.T, h *failoverHarness, key string, hours int, psp billing.PSPID) {
			t.Helper()
			product, err := invoke[*billing.Product](t.Context(), h.a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key})
			require.NoError(t, err)
			price, err := invoke[*billing.Price](t.Context(), h.a.alpha, "CreatePrice", billing.CreatePriceParams{
				ProductID: product.ID, Currency: "USD", Kind: "fixed",
				FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(12_000_000), BillingIntervalHours: &hours},
			})
			require.NoError(t, err)
			status, raw := h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.aliceToken, billing.CreateMyCheckoutSessionParams{
				Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(12_000_000)),
				Payment: &billing.PaymentParams{Token: h.vendor.collect(merchantBTTenant), PSPID: &psp, BillingDetails: billedTo("US", "10001")},
			}, map[string]string{"Idempotency-Key": key})
			require.Equal(t, http.StatusCreated, status, string(raw))
			require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
		}

		checkFailedRounds := func(t *testing.T, cycleHours, rounds int) {
			h := newFailoverHarness(t)
			h.configureFailover(t, []string{"nmi-primary", "nmi-backup"}, &billing.PaymentFailoverSettings{
				Enabled: true, AllowMIT: true, MaxHops: ptr(1), FailoverPSPKeys: []string{"nmi-backup"},
			})
			openSubscription(t, h, "renewal-primary", cycleHours, h.pspPrimary.ID)
			openSubscription(t, h, "renewal-backup-mandate", 1440, h.pspBackup.ID)
			customer := customerOf(h.a.alice)
			subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), h.a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
			require.NoError(t, err)
			require.Len(t, subs.Items, 2)
			var target billing.Subscription
			for _, sub := range subs.Items {
				if sub.PSPID == h.pspPrimary.ID {
					target = sub
				}
			}
			require.NotNil(t, target.CurrentPeriodEndsAt)
			due := *target.CurrentPeriodEndsAt
			h.nmiPrimary.SetDecline("4242", "201")
			h.nmiBackup.SetDecline("4242", "201")
			fleet := quietFleet(t, h.a.world)
			database := internalengine.Graph(h.a.engine).Runtime.DB
			var invoiceID uuid.UUID
			next := due
			for round := 1; round <= rounds; round++ {
				arrived, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				t.Cleanup(unblock)
				var once sync.Once
				h.nmiBackup.Intercept(func(r *http.Request) bool {
					return strings.Contains(r.URL.Path, "transact.php")
				}, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
					once.Do(func() { close(arrived); <-release })
					return serve(), nil
				})
				h.a.clock.advanceTo(next)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				eventually(t, func() bool {
					wakeJobs(t, fleet, "openrails.provider_operation")
					select {
					case <-arrived:
						return true
					default:
						return false
					}
				}, 20*time.Second, 50*time.Millisecond, "the pending backup must receive the renewal")

				require.NoError(t, h.a.pool.QueryRow(t.Context(),
					"SELECT id FROM "+pgx.Identifier{h.a.schema, "invoices"}.Sanitize()+" WHERE merchant_id=$1 AND subscription_id=$2 AND period_starts_at=$3",
					h.a.alpha.MerchantID().UUID(), target.ID.UUID(), due).Scan(&invoiceID))
				operations := actionCollectionsOf(t, h.a.world, "invoice_id", invoiceID)
				require.Len(t, operations, 2*round)
				require.Equal(t, intents.StatusFailedTerminal, operations[len(operations)-2].Status)
				require.Equal(t, intents.StatusInFlight, operations[len(operations)-1].Status)
				derived, _, err := subscriptionderive.ExplainSubscription(t.Context(), database, h.a.alpha.MerchantID().UUID(), target.ID.UUID(), h.a.clock.Now())
				require.NoError(t, err)
				declines := 0
				if derived.Dunning != nil {
					declines = derived.Dunning.Declines
				}
				require.Equal(t, round-1, declines, "the unresolved backup leaves this round out of dunning")
				require.Len(t, paymentFailedEvents(t, h.a), round-1)

				unblock()
				runToEnd(t, h.a.world, operations[len(operations)-1].ID, intents.StatusFailedTerminal)
				attempts, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), h.a.alpha, "ListPaymentAttempts",
					billing.PaymentAttemptListParams{InvoiceID: billing.InvoiceID(invoiceID)})
				require.NoError(t, err)
				require.Len(t, attempts.Items, 2*round)
				require.Len(t, paymentFailedEvents(t, h.a), round)
				require.NoError(t, h.a.pool.QueryRow(t.Context(),
					"SELECT dunning_declines, next_collection_attempt_at FROM "+pgx.Identifier{h.a.schema, "invoices"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2",
					h.a.alpha.MerchantID().UUID(), invoiceID).Scan(&declines, &next))
				require.Equal(t, round, declines, "each failed round must consume one retry")
				derived, _, err = subscriptionderive.ExplainSubscription(t.Context(), database, h.a.alpha.MerchantID().UUID(), target.ID.UUID(), h.a.clock.Now())
				require.NoError(t, err)
				require.NotNil(t, derived.Dunning)
				require.Equal(t, round, derived.Dunning.Declines)
				require.NotNil(t, derived.Dunning.NextAttemptAt)
				sameInstant(t, next, *derived.Dunning.NextAttemptAt)
				parityHolds(t, h.a, target.ID, "reprojection must preserve the live dunning count and schedule")
			}
		}
		t.Run("monthly-failover-counts-once", func(t *testing.T) { checkFailedRounds(t, 720, 1) })
		t.Run("weekly-failover-keeps-the-second-retry", func(t *testing.T) { checkFailedRounds(t, 168, 2) })
		checkRenewalAdvice := func(t *testing.T, code, advice string) {
			h := newFailoverHarness(t)
			h.configureFailover(t, []string{"stripe-bt", "nmi-backup"}, &billing.PaymentFailoverSettings{
				Enabled: true, AllowMIT: true, MaxHops: ptr(1), FailoverPSPKeys: []string{"nmi-backup"}, CascadeInsufficientFunds: true,
			})
			// The first purchase saves the neutral card on Stripe. The backup
			// purchase adds an NMI mandate to the same card.
			openSubscription(t, h, "advice-stripe-renewal", 168, h.pspStripe.ID)
			openSubscription(t, h, "advice-backup-mandate", 1440, h.pspBackup.ID)
			subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), h.a.alpha, "ListSubscriptions",
				billing.SubscriptionListParams{CustomerID: customerOf(h.a.alice)})
			require.NoError(t, err)
			require.Len(t, subs.Items, 2)
			var target billing.Subscription
			for _, sub := range subs.Items {
				if sub.PSPID == h.pspStripe.ID {
					target = sub
				}
			}
			require.NotNil(t, target.CurrentPeriodEndsAt)
			method := chargedCard(t, h.a, &target)
			var methodRail billing.Rail
			require.NoError(t, h.a.pool.QueryRow(t.Context(),
				"SELECT rail FROM "+pgx.Identifier{h.a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2",
				h.a.alpha.MerchantID().UUID(), method.UUID()).Scan(&methodRail))
			require.Equal(t, target.Rail, methodRail)
			var backupMandate bool
			require.NoError(t, h.a.pool.QueryRow(t.Context(),
				"SELECT EXISTS (SELECT 1 FROM "+pgx.Identifier{h.a.schema, "mandates"}.Sanitize()+" WHERE merchant_id=$1 AND payment_method_id=$2 AND psp_id=$3 AND kind='recurring' AND status='active')",
				h.a.alpha.MerchantID().UUID(), method.UUID(), h.pspBackup.ID.UUID()).Scan(&backupMandate))
			require.True(t, backupMandate, "the saved card must be eligible for the backup")
			h.stripe.SetRawCardDecline("4242424242424242", code, stripemock.Advice{NetworkAdviceCode: advice})
			backupBefore := saleAttemptCount(h.nmiBackup)
			h.a.clock.advanceTo(*target.CurrentPeriodEndsAt)
			fleet := quietFleet(t, h.a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			attempt := awaitAttempt(t, h.a, target.ID, "rebill")
			require.Equal(t, h.pspStripe.ID, attempt.PSPID)
			require.Equal(t, advice, attempt.NetworkAdviceCode)
			dunned := subscriptionState(t, h.a, target.ID, "past_due")
			require.Equal(t, backupBefore, saleAttemptCount(h.nmiBackup), "renewal advice bars immediate backup authorization")
			require.NotNil(t, dunned.Dunning)
			if advice == "25" {
				require.NotNil(t, dunned.Dunning.NextRetryAt)
				require.GreaterOrEqual(t, dunned.Dunning.NextRetryAt.Sub(attempt.AttemptedAt), 24*time.Hour)
			} else {
				require.True(t, dunned.Dunning.WaitingForNewCard)
				require.Nil(t, dunned.Dunning.NextRetryAt)
			}
		}
		t.Run("renewal-waits-for-new-card", func(t *testing.T) { checkRenewalAdvice(t, "generic_decline", "40") })
		t.Run("renewal-keeps-the-network-wait", func(t *testing.T) { checkRenewalAdvice(t, "insufficient_funds", "25") })

		checkRenewalBudgetHold := func(t *testing.T, cardAdvice bool) {
			profile := newStatementProfile()
			a, p, _ := usageBillingWorld(t, false, profile.traced(t))
			enableLifecycleMaintenance(t, a)
			sub := nmiEngineMembershipOn(t, a, p, 7*24)
			method := chargedCard(t, a, sub)
			due := *sub.CurrentPeriodEndsAt
			a.clock.advanceTo(due)
			p.core.SetDecline("4242", "201")
			fleet := quietFleet(t, a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			dunned := subscriptionState(t, a, sub.ID, "past_due")
			require.NotNil(t, dunned.Dunning)
			require.NotNil(t, dunned.Dunning.InvoiceID)
			require.NotNil(t, dunned.Dunning.NextRetryAt)
			bill := *dunned.Dunning.InvoiceID
			at := due.Add(49 * time.Hour)
			if dunned.Dunning.NextRetryAt.After(at) {
				at = *dunned.Dunning.NextRetryAt
			}
			a.clock.advanceTo(at)
			prior := 14
			if cardAdvice {
				prior++
				var advised atomic.Bool
				t.Cleanup(failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
					if site.Point != failpoint.BeforeComplete || site.Kind != "subscription_collection" || site.Subscription != sub.ID.UUID() || !advised.CompareAndSwap(false, true) {
						return nil
					}
					// Simulate advice arriving after the send fence rejects the retry,
					// just before the handler locks and updates the dunning case.
					_, err := a.pool.Exec(ctx, "UPDATE "+booksTable(a.world, "invoices")+
						" SET dunning_wait='payment_method', dunning_ends_at=$2, next_collection_attempt_at=NULL WHERE id=$1",
						bill.UUID(), at.Add(24*time.Hour))
					return err
				}))
			}
			seededAt := due.Add(time.Hour)
			for range prior {
				seedInvoiceAuthorization(t, a.world, bill, method, sub.PSPID, billing.RailNMI, seededAt, map[string]any{"released_unconfirmed": true})
			}
			p.core.SetDecline("4242", "410")
			// Keep the mock's sale record and put the refusal in NMI's 3xx/4xx response family.
			p.core.Intercept(nmiSaleRequest, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
				response := serve()
				if err := response.Body.Close(); err != nil {
					return nil, err
				}
				response.Body = io.NopCloser(strings.NewReader("response=3&response_code=410&transactionid=" + p.core.LastDecline().TransactionID + "&responsetext=Merchant+request+refused"))
				return response, nil
			})
			before := saleAttemptCount(p.core)
			stats, _ := profile.measure(func() {
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				eventually(t, func() bool {
					var count int
					err := a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(a.world, "actions")+
						" WHERE invoice_id=$1 AND intent_type='subscription_collection' AND status='failed_terminal'", bill.UUID()).Scan(&count)
					return err == nil && count == 2
				}, 20*time.Second, 20*time.Millisecond, "the capped renewal attempt must finish")
			})
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionPastDue, current.Status)
			c := mustInvoiceCase(t, a.world, bill.UUID())
			require.NotNil(t, c.declines)
			require.Equal(t, 1, *c.declines)
			if cardAdvice {
				require.Equal(t, 1, stats["RecordActionProgressIfAbsent"].n, "the capped renewal must win the fence before rolling it back")
				var submitted bool
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT result_evidence ? 'submitted_at' FROM "+booksTable(a.world, "actions")+
					" WHERE invoice_id=$1 AND intent_type='subscription_collection' AND result_evidence->>'not_executed_code'='not_executed'", bill.UUID()).Scan(&submitted))
				require.False(t, submitted)
				require.Equal(t, ptr("payment_method"), c.wait)
				require.Nil(t, c.next)
				require.Equal(t, before, saleAttemptCount(p.core))
			} else {
				require.NotNil(t, c.next)
				// Visa exempts the first send, so the oldest reattempt sets the wait.
				sameInstant(t, seededAt.Add(30*24*time.Hour), *c.next)
				require.Equal(t, before+1, saleAttemptCount(p.core))
			}
		}
		t.Run("a-merchant-refusal-at-the-network-cap-preserves-dunning", func(t *testing.T) {
			checkRenewalBudgetHold(t, false)
		})
		t.Run("card-advice-wins-over-an-exhausted-budget-deferral", func(t *testing.T) {
			checkRenewalBudgetHold(t, true)
		})

		t.Run("visa-window-exhaustion-stops-the-renewal-cascade", func(t *testing.T) {
			h := newFailoverHarness(t)
			h.configureFailover(t, []string{"nmi-primary", "nmi-backup"}, &billing.PaymentFailoverSettings{
				Enabled: true, MaxHops: ptr(1), FailoverPSPKeys: []string{"nmi-backup"},
			})
			openSubscription(t, h, "visa-budget-primary", 720, h.pspPrimary.ID)
			openSubscription(t, h, "visa-budget-backup-mandate", 1440, h.pspBackup.ID)
			subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), h.a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customerOf(h.a.alice)})
			require.NoError(t, err)
			var target *billing.Subscription
			for i := range subs.Items {
				if subs.Items[i].PSPID == h.pspPrimary.ID {
					target = &subs.Items[i]
				}
			}
			require.NotNil(t, target)
			method := chargedCard(t, h.a, target)
			due := *target.CurrentPeriodEndsAt
			h.a.clock.advanceTo(due)
			h.nmiPrimary.SetDecline("4242", "201")
			fleet := quietFleet(t, h.a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			dunned := subscriptionState(t, h.a, target.ID, "past_due")
			require.NotNil(t, dunned.Dunning)
			require.NotNil(t, dunned.Dunning.InvoiceID)
			require.NotNil(t, dunned.Dunning.NextRetryAt)
			bill := *dunned.Dunning.InvoiceID
			for range 14 {
				seedInvoiceAuthorization(t, h.a.world, bill, method, h.pspBackup.ID, billing.RailNMI, due.Add(time.Hour), map[string]any{"declined": true})
			}
			backupBefore := saleAttemptCount(h.nmiBackup)
			primaryBefore := saleAttemptCount(h.nmiPrimary)
			h.configureFailover(t, []string{"nmi-primary", "nmi-backup"}, &billing.PaymentFailoverSettings{
				Enabled: true, AllowMIT: true, MaxHops: ptr(1), FailoverPSPKeys: []string{"nmi-backup"},
			})
			at := due.Add(3 * 24 * time.Hour)
			if dunned.Dunning.NextRetryAt.After(at) {
				at = *dunned.Dunning.NextRetryAt
			}
			h.a.clock.advanceTo(at)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			subscriptionState(t, h.a, target.ID, "ended")
			require.Equal(t, primaryBefore+1, saleAttemptCount(h.nmiPrimary), "Visa still permits the fifteenth reattempt")
			require.Equal(t, backupBefore, saleAttemptCount(h.nmiBackup), "the sixteenth reattempt is outside the remaining renewal window")
		})

	})

	t.Run("OR-J12-S266/mit-usage-invoice-collection-failover", func(t *testing.T) {
		t.Run("customer-retry-shares-the-usage-invoice-budget", func(t *testing.T) {
			a, p, customer := usageBillingWorld(t, true)
			mandate := unscheduledMandate(t, a)
			require.NotNil(t, mandate.PaymentMethodID)
			method := *mandate.PaymentMethodID
			oneUsage(t, a.alpha, usageInput(customer, "customer-retry-budget", 3))
			fleet := quietFleet(t, a.world)
			postUsageMonth(t, a.world, fleet)
			runUsageDue(t, fleet)
			invoice := oneUsageInvoice(t, a, customer)
			require.Equal(t, billing.InvoiceOpen, invoice.Status)
			for range 9 {
				seedInvoiceAuthorization(t, a.world, invoice.ID, method, mandate.PSPID, billing.RailNMI,
					a.clock.Now().Add(-time.Minute), map[string]any{"declined": true})
			}

			before := saleAttemptCount(p.core)
			p.core.SetDecline("4242", "201")
			status, raw := payMyRenewal(t, a, invoice, method, "last-allowed-customer-payment")
			require.Equal(t, http.StatusPaymentRequired, status, string(raw))
			require.Equal(t, before+1, saleAttemptCount(p.core), "the tenth authorization reaches NMI")

			status, raw = payMyRenewal(t, a, invoice, method, "over-budget-customer-payment")
			require.Equal(t, http.StatusPaymentRequired, status, string(raw))
			var failure struct {
				Error billing.ErrorDetails `json:"error"`
			}
			require.NoError(t, json.Unmarshal(raw, &failure))
			require.Equal(t, billing.CodePaymentFailed, failure.Error.Code)
			var reason string
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT last_failure_reason FROM "+booksTable(a.world, "actions")+
				" WHERE merchant_id=$1 AND invoice_id=$2 AND origin='user' AND intent_type='invoice_collection' AND result_evidence->>'not_executed'='true'",
				a.alpha.MerchantID().UUID(), invoice.ID.UUID()).Scan(&reason))
			require.Equal(t, "card authorization retry budget spent", reason)
			require.Equal(t, before+1, saleAttemptCount(p.core), "the eleventh authorization is refused before dispatch")
		})

		t.Run("an-unsent-attempt-cannot-defer-usage-past-dunning", func(t *testing.T) {
			a, p, customer := usageBillingWorld(t, false)
			mandate := unscheduledMandate(t, a)
			require.NotNil(t, mandate.PaymentMethodID)
			arrived, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var first sync.Once
			p.core.Intercept(func(r *http.Request) bool {
				return strings.Contains(r.URL.Path, "transact.php")
			}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
				first.Do(func() { close(arrived); <-release })
				return answer(r, http.StatusTooManyRequests, ""), nil
			})

			fleet := quietFleet(t, a.world)
			oneUsage(t, a.alpha, usageInput(customer, "budget-after-unsent", 3))
			a.clock.Advance(time.Second)
			runUsageDue(t, fleet)
			eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.provider_operation")
				select {
				case <-arrived:
					return true
				default:
					return false
				}
			}, 20*time.Second, 20*time.Millisecond, "the first collection has taken its fence")
			invoice := oneUsageInvoice(t, a, customer)
			for range 16 {
				seedInvoiceAuthorization(t, a.world, invoice.ID, *mandate.PaymentMethodID, mandate.PSPID, billing.RailNMI,
					a.clock.Now().Add(-time.Hour), map[string]any{"released_unconfirmed": true})
			}
			unblock()
			eventually(t, func() bool {
				c, err := readInvoiceCase(t.Context(), a.world, invoice.ID.UUID())
				return err == nil && c.status == string(billing.InvoiceUncollectible) && c.next == nil && c.declines != nil && *c.declines == 0
			}, 20*time.Second, 20*time.Millisecond, "the remaining budget wait overruns the dunning window")
		})

		h := newFailoverHarness(t, func(w *world) {
			w.clock.advanceTo(dayOfMonth(w.clock.Now(), 24).Add(12 * time.Hour))
		})
		_, err := h.a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{
			MerchantSettings: &billing.MerchantSettings{
				UsageBilling: &billing.UsageBillingSettings{
					BillingDay: 25,
					Currencies: []billing.UsageBillingCurrency{{
						Currency:             "USD",
						CreditLimit:          money("30 USD"),
						MinimumInvoiceAmount: money("1 USD"),
						DelinquencyGraceDays: ptr(0),
						DelinquencyFloor:     ptr(catalog.Decimal("0")),
					}},
				},
				PSPRouting: &[]billing.PSPRoutingRule{{Prefer: []string{"nmi-primary", "stripe-bt", "nmi-backup"}}},
				PaymentFailover: &billing.PaymentFailoverSettings{
					Enabled:         true,
					MaxHops:         ptr(2),
					AllowMIT:        true,
					FailoverPSPKeys: []string{"stripe-bt", "nmi-backup"},
				},
			},
		})
		require.NoError(t, err)

		usageMeter(t, h.a.alpha, 10_000_000)
		aliceID := billing.CustomerID(uuid.MustParse(h.a.alice.ID))

		// Purchase a reusable one-off on nmi-primary to save the neutral Basis Theory card
		// with both an active NMI mandate AND a persisted scheme network_transaction_id.
		setupPrice := oneTimePrice(t, h.a, "usage-setup-card", amount("5 USD"))
		status, raw := h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: setupPrice}},
			ExpectedTotal: ptr(decUSD(5_000_000)),
			Payment:       &billing.PaymentParams{Token: h.vendor.collect(merchantBTTenant), PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001")},
			Reusable:      ptr(true),
		}, map[string]string{"Idempotency-Key": "usage-setup-card"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)

		backupPrice := oneTimePrice(t, h.a, "usage-backup-card", amount("5 USD"))
		status, raw = h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: backupPrice}}, ExpectedTotal: ptr(decUSD(5_000_000)),
			Payment:  &billing.PaymentParams{Token: h.vendor.collect(merchantBTTenant), PSPID: &h.pspBackup.ID, BillingDetails: billedTo("US", "10001")},
			Reusable: ptr(true),
		}, map[string]string{"Idempotency-Key": "usage-backup-mandate"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
		status, raw = h.a.request(t, http.MethodGet, "/v1/me/payment-methods", h.a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var methods billing.ListPage[billing.PaymentMethod]
		require.NoError(t, json.Unmarshal(raw, &methods))
		require.Len(t, methods.Items, 1)
		setDefaultCard(t, h.a, h.a.aliceToken, methods.Items[0].ID)

		// Hold the first provider answer while we load prior submission evidence
		// for the usage bill the worker has just bound.
		arrived, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		t.Cleanup(unblock)
		var once sync.Once
		h.nmiPrimary.Intercept(func(r *http.Request) bool {
			return strings.Contains(r.URL.Path, "transact.php")
		}, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
			once.Do(func() { close(arrived); <-release })
			return serve(), nil
		})
		h.nmiPrimary.SetDecline("4242", "200")
		h.nmiPrimary.SetIssuerCode("4242", "19")
		fleet := quietFleet(t, h.a.world)
		oneUsage(t, h.a.alpha, usageInput(aliceID, "failover-usage-1", 3))
		h.a.clock.Advance(time.Second)
		runUsageDue(t, fleet)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			select {
			case <-arrived:
				return true
			default:
				return false
			}
		}, 20*time.Second, 20*time.Millisecond, "primary has dispatched")

		findUsageInvoice := func() (billing.Invoice, bool) {
			page, lerr := invoke[*billing.ListPage[billing.Invoice]](t.Context(), h.a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: aliceID})
			require.NoError(t, lerr)
			for _, item := range page.Items {
				if item.Origin == billing.InvoiceOriginUsage {
					return item, true
				}
			}
			return billing.Invoice{}, false
		}

		usageBill, ok := findUsageInvoice()
		require.True(t, ok)
		sent := h.a.clock.Now().Add(-time.Minute).Truncate(time.Microsecond)
		for n := range 8 {
			seedInvoiceAuthorization(t, h.a.world, usageBill.ID, methods.Items[0].ID, h.pspStripe.ID, billing.RailStripe,
				sent.Add(time.Duration(n)*time.Second), map[string]any{
					"declined": true, "resent_1_at": sent.Add(10 * time.Second).Format(time.RFC3339Nano),
				})
		}
		seedInvoiceAuthorization(t, h.a.world, usageBill.ID, methods.Items[0].ID, h.pspBackup.ID, billing.RailNMI,
			sent.Add(15*time.Second), map[string]any{"not_dispatched": true})
		seedInvoiceAuthorization(t, h.a.world, usageBill.ID, methods.Items[0].ID, h.pspBackup.ID, billing.RailNMI, sent, map[string]any{"released_unconfirmed": true})
		unblock()
		firstAllowed := sent.Add(24 * time.Hour)
		eventually(t, func() bool {
			c, err := readInvoiceCase(t.Context(), h.a.world, usageBill.ID.UUID())
			return err == nil && c.next != nil && c.next.Equal(firstAllowed)
		}, 20*time.Second, 20*time.Millisecond, "ten authorizations including the uncertain send stop this round and set the next slot")
		require.Empty(t, h.stripe.Submitted("/v1/payment_intents"))
		require.Equal(t, 1, saleAttemptCount(h.nmiBackup), "only the backup mandate setup reached the backup")

		before := saleAttemptCount(h.nmiPrimary)

		// The schedule may already be due when other uncertain sends are
		// learned, with no decline to update it. The send fence must move it.
		primarySent := h.a.clock.Now().Truncate(time.Microsecond)
		h.a.clock.advanceTo(firstAllowed)
		for range 2 {
			seedInvoiceAuthorization(t, h.a.world, usageBill.ID, methods.Items[0].ID, h.pspBackup.ID, billing.RailNMI,
				primarySent, map[string]any{"released_unconfirmed": true})
		}
		runUsageDue(t, fleet)
		secondAllowed := firstAllowed.Add(time.Second)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			c, err := readInvoiceCase(t.Context(), h.a.world, usageBill.ID.UUID())
			return err == nil && c.next != nil && c.next.Equal(secondAllowed)
		}, 20*time.Second, 20*time.Millisecond, "a capped send fence defers the invoice without another decline")
		require.Equal(t, before, saleAttemptCount(h.nmiPrimary))
		require.Equal(t, 1, saleAttemptCount(h.nmiBackup))
		require.Empty(t, h.stripe.Submitted("/v1/payment_intents"))

		h.a.clock.advanceTo(primarySent.Add(24 * time.Hour).Add(time.Millisecond))
		runUsageDue(t, fleet)

		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			inv, ok := findUsageInvoice()
			return ok && inv.Status == billing.InvoicePaid
		}, 20*time.Second, 20*time.Millisecond, "due usage invoice cascades to Stripe in the next allowed slot")
		require.Equal(t, before+1, saleAttemptCount(h.nmiPrimary))
		require.Equal(t, 1, saleAttemptCount(h.nmiBackup))

		inv, ok := findUsageInvoice()
		require.True(t, ok)
		require.Equal(t, billing.InvoicePaid, inv.Status)
		require.Equal(t, decUSD(30_000_000), inv.Usage.AmountPaid)

		pis := h.stripe.Submitted("/v1/payment_intents")
		require.Len(t, pis, 1)
		require.Equal(t, "3000", pis[0].Form.Get("amount"))
		require.Equal(t, "true", pis[0].Form.Get("off_session"))
		require.True(t, strings.HasPrefix(pis[0].Form.Get("payment_method_options[card][mit_exemption][network_transaction_id]"), "ntid_"))

		invAttempts, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), h.a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{
			InvoiceID: inv.ID,
		})
		require.NoError(t, err)
		sorted := sortedAttemptsByIndex(invAttempts.Items)
		require.Len(t, sorted, 3)
		for _, primary := range sorted[:2] {
			require.Equal(t, h.pspPrimary.ID, primary.PSPID)
			require.Equal(t, billing.AttemptDeclined, primary.Outcome)
		}
		require.Equal(t, h.pspStripe.ID, sorted[2].PSPID)
		require.Equal(t, billing.AttemptApproved, sorted[2].Outcome)
		require.NotNil(t, sorted[2].FailoverFromAttemptID)
		require.Equal(t, sorted[1].ID, *sorted[2].FailoverFromAttemptID)
	})

	t.Run("OR-J12-S267/circuit-breaker-auto-skip-and-half-open-recovery", func(t *testing.T) {
		h := newFailoverHarness(t, func(w *world) {
			w.deps.Redis = criticalRedis(t)
			w.cfg.RateLimits.Purchase = &billing.RateLimit{}
		})
		h.configureFailover(t, []string{"nmi-primary", "nmi-backup"}, &billing.PaymentFailoverSettings{
			Enabled:         true,
			MaxHops:         ptr(1),
			FailoverPSPKeys: []string{"nmi-backup"},
			CircuitBreaker: &billing.PSPCircuitBreakerSettings{
				Enabled:          true,
				WindowSeconds:    60,
				MinSamples:       5,
				ErrorRatePercent: 50,
				CooldownSeconds:  30,
			},
		})

		// Script nmi-primary to return 410 (merchant_config, a PSP health failure
		// that both cascades and increments the breaker failure window).
		failPrimary := true
		primarySaleReqs := 0
		h.nmiPrimary.Intercept(func(r *http.Request) bool {
			return strings.Contains(r.URL.Path, "transact.php")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			var body []byte
			if r.Body != nil {
				body, _ = io.ReadAll(r.Body)
				_ = r.Body.Close()
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
			if form, err := url.ParseQuery(string(body)); err == nil && form.Get("type") == "sale" {
				primarySaleReqs++
				if failPrimary {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/x-www-form-urlencoded")
					_, _ = rec.WriteString("response=3&responsetext=Invalid+merchant+configuration&authcode=&transactionid=&orderid=" + url.QueryEscape(form.Get("orderid")) + "&type=sale&response_code=410")
					res := rec.Result()
					res.Request = r
					return res, nil
				}
			}
			return serve(), nil
		})

		buyOne := func(key string) billing.CheckoutSession {
			itemPrice := oneTimePrice(t, h.a, "breaker-oneoff-"+key, amount("11 USD"))
			status, raw := h.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", h.a.aliceToken, billing.CreateMyCheckoutSessionParams{
				Lines:         []billing.LineParams{{PriceID: itemPrice}},
				ExpectedTotal: ptr(decUSD(11_000_000)),
				Payment:       &billing.PaymentParams{Token: h.vendor.collect(merchantBTTenant), PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001")},
				Reusable:      ptr(false),
			}, map[string]string{"Idempotency-Key": key})
			require.Equal(t, http.StatusCreated, status, "key=%s body=%s", key, string(raw))
			return readCheckout(t, raw)
		}

		// 5 consecutive PSP health failures on nmi-primary open the circuit breaker,
		// while every checkout still succeeds on nmi-backup.
		for i := range 5 {
			sess := buyOne("breaker-trip-" + string(rune('1'+i)))
			require.Equal(t, billing.CheckoutSessionComplete, sess.Status)
		}
		require.Equal(t, 5, primarySaleReqs)
		require.Equal(t, 5, saleAttemptCount(h.nmiBackup))

		// 6th checkout: breaker is OPEN -> skips nmi-primary completely (0 requests to nmi-primary)
		// and succeeds directly on nmi-backup.
		sixth := buyOne("breaker-skip-6")
		require.Equal(t, billing.CheckoutSessionComplete, sixth.Status)
		require.Equal(t, 5, primarySaleReqs, "open circuit breaker must skip nmi-primary with 0 gateway calls")
		require.Equal(t, 6, saleAttemptCount(h.nmiBackup))

		// Recover nmi-primary and advance fake clock past the 30s cooldown -> Half-Open probe
		// dispatches to nmi-primary, succeeds, and closes the breaker.
		failPrimary = false
		h.a.clock.Advance(35 * time.Second)

		seventh := buyOne("breaker-probe-7")
		require.Equal(t, billing.CheckoutSessionComplete, seventh.Status)
		require.Equal(t, 6, primarySaleReqs, "half-open probe must dispatch to nmi-primary")
		require.Equal(t, 6, saleAttemptCount(h.nmiBackup), "successful half-open probe must not touch nmi-backup")

		// 8th checkout confirms the breaker is closed and traffic stays on nmi-primary.
		eighth := buyOne("breaker-closed-8")
		require.Equal(t, billing.CheckoutSessionComplete, eighth.Status)
		require.Equal(t, 7, primarySaleReqs, "closed breaker must route traffic back to nmi-primary")
		require.Equal(t, 6, saleAttemptCount(h.nmiBackup))

		t.Run("a-probe-taken-after-admission-cascades-to-the-healthy-backup", func(t *testing.T) {
			breaker := internalengine.Graph(h.a.engine).Runtime.Collector.Breaker()
			cfg := psphealth.DefaultBreakerConfig()
			merchant, psp := h.a.alpha.MerchantID().UUID(), h.pspPrimary.ID.UUID()
			breaker.RecordFailure(t.Context(), merchant, psp, cfg, 0, true)
			// The shared breaker deadline rounds up to a whole millisecond.
			h.a.clock.advanceTo(breaker.Status(t.Context(), merchant, psp).OpenUntil)
			var claimed atomic.Bool
			var probe atomic.Uint64
			defer func() { breaker.ReleaseProbe(merchant, psp, probe.Load()) }()
			remove := failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
				if site.Point == failpoint.BeforeInline && site.Kind == "card_sale" && claimed.CompareAndSwap(false, true) {
					ok, _, token := breaker.AllowDispatch(ctx, merchant, psp, cfg, false)
					if !ok || token == 0 {
						return errors.New("could not take the competing half-open probe")
					}
					probe.Store(token)
				}
				return nil
			})
			defer remove()
			primaryBefore, backupBefore := primarySaleReqs, saleAttemptCount(h.nmiBackup)
			session := buyOne("breaker-lost-probe-race")
			require.NotZero(t, probe.Load())
			require.Equal(t, billing.CheckoutSessionComplete, session.Status)
			var code string
			require.NoError(t, h.a.pool.QueryRow(t.Context(), "SELECT result_evidence->>'not_executed_code' FROM "+booksTable(h.a.world, "actions")+
				" WHERE merchant_id=$1 AND checkout_session_id=$2 AND psp_id=$3 AND failover_hop=0", merchant, session.ID.UUID(), psp).Scan(&code))
			require.Equal(t, intents.NonexecutionPSPUnavailable, code)
			require.Equal(t, primaryBefore, primarySaleReqs)
			require.Equal(t, backupBefore+1, saleAttemptCount(h.nmiBackup))
		})

		t.Run("all-open-shares-the-dispatch-probe", func(t *testing.T) {
			set := newReplicaSet(t, h.a.world, 2, nil)
			set.mount(t, embedded.Routes{Auth: h.a.auth.Authenticator()})
			replica := *h.a
			replica.server = &httptest.Server{URL: set.replicas[1].url}

			breaker := internalengine.Graph(h.a.engine).Runtime.Collector.Breaker()
			cfg := psphealth.DefaultBreakerConfig()
			merchantID := h.a.alpha.MerchantID().UUID()
			breaker.RecordFailure(t.Context(), merchantID, h.pspPrimary.ID.UUID(), cfg, 0, true)
			breaker.RecordFailure(t.Context(), merchantID, h.pspBackup.ID.UUID(), cfg, 0, true)
			h.nmiPrimary.ClearIntercepts()
			arrived, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var count atomic.Int32
			h.nmiPrimary.Intercept(func(r *http.Request) bool {
				return strings.Contains(r.URL.Path, "transact.php")
			}, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
				if count.Add(1) == 1 {
					close(arrived)
					<-release
				}
				return serve(), nil
			})

			p1 := oneTimePrice(t, h.a, "all-open-first", amount("11 USD"))
			p2 := oneTimePrice(t, h.a, "all-open-second", amount("11 USD"))
			buy := func(a *authorityWorld, price billing.PriceID, key string, token string) (int, []byte, error) {
				return a.doWith(t.Context(), http.DefaultClient, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
					Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decUSD(11_000_000)),
					Payment:  &billing.PaymentParams{Token: token, PSPID: &h.pspPrimary.ID, BillingDetails: billedTo("US", "10001")},
					Reusable: ptr(false),
				}, map[string]string{"Idempotency-Key": key})
			}
			type reply struct {
				status int
				body   []byte
				err    error
			}
			first := make(chan reply, 1)
			token := h.vendor.collect(merchantBTTenant)
			backupBefore := saleAttemptCount(h.nmiBackup)
			go func() {
				status, body, err := buy(h.a, p1, "all-open-first", token)
				first <- reply{status, body, err}
			}()
			select {
			case <-arrived:
			case <-time.After(10 * time.Second):
				t.Fatal("the first checkout did not reach the recovery probe")
			}

			status, raw, err := buy(&replica, p2, "all-open-second", h.vendor.collect(merchantBTTenant))
			require.NoError(t, err)
			require.Equal(t, http.StatusCreated, status, string(raw))
			session := readCheckout(t, raw)
			require.Equal(t, billing.CheckoutSessionOpen, session.Status)
			var parked string
			require.NoError(t, h.a.pool.QueryRow(t.Context(), "SELECT last_failure_reason FROM "+pgx.Identifier{h.a.schema, "actions"}.Sanitize()+
				" WHERE merchant_id=$1 AND payload->>'checkout_session_id'=$2 AND intent_type='card_sale'",
				merchantID, session.ID.UUID().String()).Scan(&parked))
			require.Equal(t, "PSP recovery probe unavailable", parked)
			require.EqualValues(t, 1, count.Load(), "the second replica cannot send a second probe")
			require.Equal(t, backupBefore, saleAttemptCount(h.nmiBackup))
			unblock()
			select {
			case result := <-first:
				require.NoError(t, result.err)
				require.Equal(t, http.StatusCreated, result.status, string(result.body))
				require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, result.body).Status)
			case <-time.After(10 * time.Second):
				t.Fatal("the recovery probe did not finish")
			}
			require.Equal(t, psphealth.StateClosed, breaker.Status(t.Context(), merchantID, h.pspPrimary.ID.UUID()).State)
		})
	})
}
