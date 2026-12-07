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
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/embedded"
	httproutes "github.com/open-rails/openrails/internal/http/routes"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

type bindingAuthenticator struct {
	auth.Authenticator
	calls atomic.Int64
}

func (a *bindingAuthenticator) Authenticate(r *http.Request) (auth.Verified, error) {
	a.calls.Add(1)
	return a.Authenticator.Authenticate(r)
}

func TestCustomerBindingContracts(t *testing.T) {
	t.Run("OR-J01-S09/host-mapping-preserves-source-and-owned-customer-views", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		customer := billing.CustomerID(uuid.New())
		_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{})
		require.NoError(t, err)
		price := hostProduct(t, a.alpha, "mapped-customer")
		invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID}}}, openrails.WithIdempotencyKey("mapped-invoice"))
		require.NoError(t, err)
		link := uuid.NewString()
		credential := &bindingAuthenticator{Authenticator: a.auth.Authenticator()}
		var active atomic.Bool
		active.Store(true)
		_, err = a.beta.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{})
		require.NoError(t, err)
		missing := billing.CustomerID(uuid.New())
		selection := embedded.CustomerRoutes{Prefix: "/account/links/{link_id}/me", Auth: credential, Resolve: func(r *http.Request, verified auth.Verified) (embedded.CustomerBinding, error) {
			actor, err := a.auth.ResolveTenantActor(r.Context(), verified)
			if err != nil {
				return embedded.CustomerBinding{}, err
			}
			if !active.Load() || actor.AccountID != a.alice.ID || actor.TenantID != a.tenant {
				return embedded.CustomerBinding{}, billing.ErrNotFound
			}
			switch r.PathValue("link_id") {
			case link:
				return embedded.CustomerBinding{MerchantID: a.alpha.MerchantID(), CustomerID: customer}, nil
			case "other-merchant":
				return embedded.CustomerBinding{MerchantID: a.beta.MerchantID(), CustomerID: customer}, nil
			case "missing-customer":
				return embedded.CustomerBinding{MerchantID: a.alpha.MerchantID(), CustomerID: missing}, nil
			case "resolver-outage":
				return embedded.CustomerBinding{}, errors.Join(auth.ErrUnavailable, errors.New("private resolver failure"))
			case "empty-binding":
				return embedded.CustomerBinding{}, nil
			default:
				return embedded.CustomerBinding{}, billing.ErrNotFound
			}
		}}
		routes, err := a.engine.CustomerRoutes(selection)
		require.NoError(t, err)
		declared := map[string]httproutes.Route{}
		for _, route := range httproutes.Catalog() {
			declared[route.Key()] = route
		}
		emittedPaths := map[string]bool{}
		for _, route := range routes {
			if route.Method != http.MethodOptions {
				emittedPaths[route.Path] = true
			}
		}
		mux := http.NewServeMux()
		for _, route := range routes {
			require.NotContains(t, route.Path, "network-link")
			// Each is a customer route of the catalog (or its CORS preflight OPTIONS), mapped under the prefix.
			rest, ok := strings.CutPrefix(route.Path, selection.Prefix)
			require.True(t, ok, "%s %s is not under the prefix", route.Method, route.Path)
			if route.Method == http.MethodOptions {
				require.True(t, emittedPaths[route.Path], "%s %s has no mapped customer route", route.Method, route.Path)
			} else {
				catalog, ok := declared[route.Method+" /v1/me"+rest]
				require.True(t, ok, "%s %s maps no catalog route", route.Method, route.Path)
				require.Equal(t, httproutes.Customer, catalog.Group, catalog.Key())
				require.Equal(t, httproutes.AuthCustomer, catalog.Auth, catalog.Key())
			}
			mux.Handle(route.Method+" "+route.Path, route.Handler)
		}
		request := httptest.NewRequest(http.MethodGet, "/account/links/"+link+"/me/invoices/"+invoice.ID.String(), nil)
		present(t, a.auth, request, a.aliceToken)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		require.EqualValues(t, 1, credential.calls.Load(), "the actual credential is authenticated once")
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var got billing.Invoice
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &got))
		require.Equal(t, customer, got.CustomerID)
		require.NotEqual(t, a.alice.ID, got.CustomerID.String())
		require.Equal(t, invoice.ID, got.ID)
		// The built SDK in node is a browser holding alice's key.
		server := httptest.NewServer(browserSession(t, a.auth, mux))
		defer server.Close()
		a.server = server
		status, raw := a.request(t, http.MethodGet, request.URL.Path, a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &got))
		require.Equal(t, customer, got.CustomerID)
		sdk := os.Getenv("OPENRAILS_CRITICAL_SDK_CLIENT")
		if sdk == "" {
			sdk, err = filepath.Abs("../web/billing-ui/dist/client.js")
			require.NoError(t, err)
		}
		sdkInput, err := json.Marshal(map[string]string{"sdk": sdk, "base": server.URL + "/account/links/" + link, "token": a.aliceToken, "invoice": invoice.ID.String(), "customer": customer.String()})
		require.NoError(t, err)
		sdkCall := exec.CommandContext(t.Context(), "node", "customer_binding_sdk.mjs")
		sdkCall.Stdin = bytes.NewReader(sdkInput)
		output, err := sdkCall.CombinedOutput()
		require.NoError(t, err, string(output))
		require.Contains(t, string(output), "/account/links/"+link+"/me/invoices/"+invoice.ID.String())
		status, raw = a.request(t, http.MethodGet, request.URL.Path, a.bobToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		require.NotContains(t, string(raw), customer.String())
		for _, foreign := range []string{"other-merchant", "missing-customer", "unknown-link"} {
			status, raw = a.request(t, http.MethodGet, "/account/links/"+foreign+"/me/invoices/"+invoice.ID.String(), a.aliceToken, nil)
			require.Equal(t, http.StatusNotFound, status, string(raw))
			require.NotContains(t, string(raw), customer.String())
		}
		for _, unavailable := range []string{"resolver-outage", "empty-binding"} {
			status, raw = a.request(t, http.MethodGet, "/account/links/"+unavailable+"/me/invoices/"+invoice.ID.String(), a.aliceToken, nil)
			require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
			require.NotContains(t, string(raw), "private resolver failure")
			require.NotContains(t, string(raw), customer.String())
		}
		_, err = a.alpha.Customers().Get(t.Context(), missing)
		require.ErrorIs(t, err, billing.ErrNotFound, "mapping does not provision a customer")
		otherCustomer := billing.CustomerID(uuid.New())
		otherInvoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: otherCustomer, Lines: []billing.LineParams{{PriceID: price.ID}}}, openrails.WithIdempotencyKey("other-customer-invoice"))
		require.NoError(t, err)
		payment, err := invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: decUSD(10_000_000), TransactionID: "mapped-owned-receipt"})
		require.NoError(t, err)
		foreignPayment, err := invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: otherInvoice.ID, Amount: decUSD(10_000_000), TransactionID: "mapped-foreign-receipt"})
		require.NoError(t, err)
		for _, view := range []string{"config", "payments", "entitlements"} {
			path := "/account/links/" + link + "/me/" + view
			status, raw = a.request(t, http.MethodGet, path, a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, view+": "+string(raw))
			switch view {
			case "config":
				var config billing.CustomerConfig
				require.NoError(t, json.Unmarshal(raw, &config))
				require.Len(t, config.Payment.PSPs, 1)
				require.Equal(t, billing.RailStripe, config.Payment.PSPs[0].Rail)
				require.NotContains(t, string(raw), "sk_test_critical")
			case "payments":
				var payments billing.ListPage[billing.Payment]
				require.NoError(t, json.Unmarshal(raw, &payments))
				require.Len(t, payments.Items, 1)
				require.Equal(t, payment.ID, payments.Items[0].ID)
				require.Equal(t, customer, payments.Items[0].CustomerID)
				require.NotContains(t, string(raw), foreignPayment.ID.String())
			case "entitlements":
				var access billing.ListPage[billing.CustomerEntitlement]
				require.NoError(t, json.Unmarshal(raw, &access))
				require.Len(t, access.Items, 1)
				require.Equal(t, "mapped-customer:owned", access.Items[0].Entitlement)
				require.Equal(t, customer, access.Items[0].CustomerID)
			}
			status, raw = a.request(t, http.MethodGet, path, a.bobToken, nil)
			require.Equal(t, http.StatusNotFound, status, view+": "+string(raw))
			require.NotContains(t, string(raw), customer.String())
		}
		status, raw = a.request(t, http.MethodGet, "/account/links/"+link+"/me/invoices/"+otherInvoice.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		status, raw = a.request(t, http.MethodGet, request.URL.Path, a.aliceToken, nil, map[string]string{"OpenRails-Expected-Merchant": a.beta.MerchantID().String()})
		require.Equal(t, http.StatusPreconditionFailed, status, string(raw))
		require.Contains(t, string(raw), "merchant_mismatch")
		status, raw = a.request(t, http.MethodPost, "/account/links/"+link+"/me/invoices", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusMethodNotAllowed, status, "unclassified writes are unavailable: "+string(raw))
		expired := a.signedToken(t, func(_ map[string]any, claims map[string]any) {
			claims["exp"], claims["iat"], claims["nbf"] = time.Now().Add(-time.Hour).Unix(), time.Now().Add(-2*time.Hour).Unix(), time.Now().Add(-2*time.Hour).Unix()
		})
		for _, token := range []string{"", "malformed", expired} {
			status, raw = a.request(t, http.MethodGet, request.URL.Path, token, nil)
			require.Equal(t, http.StatusUnauthorized, status, string(raw))
		}
		status, raw = a.request(t, http.MethodGet, request.URL.Path, a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		active.Store(false)
		status, raw = a.request(t, http.MethodGet, request.URL.Path, a.aliceToken, nil)
		require.Equal(t, http.StatusNotFound, status, "revoked host relationship is read live: "+string(raw))
		for _, view := range []string{"config", "payments", "entitlements"} {
			status, raw = a.request(t, http.MethodGet, "/account/links/"+link+"/me/"+view, a.aliceToken, nil)
			require.Equal(t, http.StatusNotFound, status, "revoked mapping: "+string(raw))
		}
		active.Store(true)
		_, err = a.auth.RevokeAccountSessions(t.Context(), iam.UserIdentity(a.alice.ID), a.alice.ID)
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodGet, request.URL.Path, a.aliceToken, nil)
		require.Equal(t, http.StatusUnauthorized, status, string(raw))
		invalid := selection
		invalid.Prefix = "/mapped/{id}"
		_, err = a.engine.CustomerRoutes(invalid)
		require.Error(t, err, "prefix wildcards must not collide with operation parameters")
		invalid = selection
		invalid.Resolve = nil
		_, err = a.engine.CustomerRoutes(invalid)
		require.Error(t, err)
		require.NoError(t, a.engine.Close(context.Background()))
		status, raw = a.request(t, http.MethodGet, request.URL.Path, a.bobToken, nil)
		require.Equal(t, http.StatusServiceUnavailable, status, "retained mount obeys engine lifetime: "+string(raw))
	})
	t.Run("OR-J01-S63/standalone-mapping-remains-independent-of-hosted-account-owner", func(t *testing.T) {
		w := newStandaloneWorld(t, func(settings map[string]any) { settings["MappedCustomers"] = true })
		// A new merchant is readonly and takes no bill until its operator turns writes on.
		require.Empty(t, w.hostResult(t, map[string]any{"Op": "host-writes", "Merchant": w.Merchants["alpha"].ID.String(), "ID": string(ops.ProviderWritesFull)}, nil))
		customer := w.Merchants["alpha"].CustomerID
		_, err := w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{})
		require.NoError(t, err)
		price := hostProduct(t, w.alpha, "standalone-mapped")
		invoice, err := w.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID}}}, openrails.WithIdempotencyKey("standalone-mapped-invoice"))
		require.NoError(t, err)
		path := "/__mapped/alpha/me/invoices/" + invoice.ID.String()
		status, raw := w.request(t, http.MethodGet, path, w.AliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var got billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &got))
		require.Equal(t, customer, got.CustomerID)
		require.NotEqual(t, w.AliceID, got.CustomerID.String())
		status, raw = w.request(t, http.MethodGet, path, w.BobToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		status, raw = w.request(t, http.MethodGet, "/v1/network/links", w.AliceToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw), "the removed hosted account route is not a fallback enrollment path")
		removeMerchant := map[string]any{"Op": "host-delete", "Merchant": w.Merchants["alpha"].ID.String()}
		require.Contains(t, w.hostResult(t, removeMerchant, nil), "open invoices")
		voided, err := invoke[*billing.Invoice](t.Context(), w.alpha, "VoidInvoice", invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceVoid, voided.Status)
		session, err := w.alpha.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{
			CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID}},
		}, openrails.WithIdempotencyKey("standalone-mapped-checkout"))
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Contains(t, w.hostResult(t, removeMerchant, nil), "open checkouts")
		expired, err := invoke[*billing.CheckoutSession](t.Context(), w.alpha, "ExpireCheckoutSession", session.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionExpired, expired.Status)
		require.Empty(t, w.hostResult(t, removeMerchant, nil))
		status, raw = w.request(t, http.MethodGet, path, w.AliceToken, nil)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), "merchant_unresolved")
	})
	t.Run("OR-J01-S10/mapped-customer-keeps-next-action-idempotency-and-original-step-up", func(t *testing.T) {
		a, provider := newPaymentWorld(t)
		foreignCard := saveMethod(t, a, provider, a.bobToken, "5555", "auth")
		customer := billing.CustomerID(uuid.New())
		_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{})
		require.NoError(t, err)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "mapped-membership", DisplayName: "Mapped membership"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID}}}, openrails.WithIdempotencyKey("mapped-membership-invoice"))
		require.NoError(t, err)
		routes, err := a.engine.CustomerRoutes(embedded.CustomerRoutes{Prefix: "/mapped", Auth: a.auth.Authenticator(), Resolve: func(r *http.Request, v auth.Verified) (embedded.CustomerBinding, error) {
			actor, err := a.auth.ResolveTenantActor(r.Context(), v)
			if err != nil {
				return embedded.CustomerBinding{}, err
			}
			if actor.AccountID != a.alice.ID || actor.TenantID != a.tenant {
				return embedded.CustomerBinding{}, billing.ErrNotFound
			}
			return embedded.CustomerBinding{MerchantID: a.alpha.MerchantID(), CustomerID: customer}, nil
		}})
		require.NoError(t, err)
		mux := http.NewServeMux()
		for _, route := range routes {
			mux.Handle(route.Method+" "+route.Path, route.Handler)
		}
		a.server = httptest.NewServer(mux)
		defer a.server.Close()
		stale := authtest.StaleSession(t, a.auth, a.aliceToken)
		path := "/mapped/invoices/" + invoice.ID.String()
		status, raw := a.request(t, http.MethodGet, path, stale, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		payment := billing.PayParams{Payment: billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242", Decline: "auth"})}, ExpectedTotal: decUSD(10_000_000), Reusable: ptr(true)}
		status, raw = a.request(t, http.MethodPost, path+"/pay", stale, payment, map[string]string{"Idempotency-Key": "mapped-pay"})
		require.Equal(t, http.StatusUnauthorized, status, string(raw))
		require.Contains(t, string(raw), "step_up_required")
		require.Empty(t, provider.effects(t))
		fresh := signIn(t, a.auth, a.alice).AccessToken
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		status, raw = a.request(t, http.MethodPost, "/mapped/payment-methods", fresh, billing.CreatePaymentMethodParams{
			PSPID: psps.Items[0].ID,
			Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242", Decline: "auth"}),
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var saved billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &saved))
		require.Equal(t, customer, saved.CustomerID)
		require.Equal(t, billing.PaymentMethodRequiresAction, saved.Status)
		require.NotNil(t, saved.NextAction)
		setup, _, ok := strings.Cut(saved.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok)
		require.True(t, provider.core.AuthenticateSetup(setup), "the bank completes the saved card's authentication")
		cardPath := "/mapped/payment-methods/" + saved.ID.String() + "/confirm"
		status, raw = a.request(t, http.MethodPost, cardPath, stale, billing.ConfirmPaymentMethodParams{})
		require.Equal(t, http.StatusUnauthorized, status, string(raw))
		require.Contains(t, string(raw), "step_up_required")
		status, raw = a.request(t, http.MethodPost, cardPath, a.bobToken, billing.ConfirmPaymentMethodParams{})
		require.Equal(t, http.StatusNotFound, status, string(raw))
		status, raw = a.request(t, http.MethodPost, "/mapped/payment-methods/"+foreignCard.ID.String()+"/confirm", fresh, billing.ConfirmPaymentMethodParams{})
		require.Equal(t, http.StatusNotFound, status, string(raw))
		for range 2 {
			status, raw = a.request(t, http.MethodPost, cardPath, fresh, billing.ConfirmPaymentMethodParams{})
			require.Equal(t, http.StatusOK, status, string(raw))
			var confirmed billing.PaymentMethod
			require.NoError(t, json.Unmarshal(raw, &confirmed))
			require.Equal(t, saved.ID, confirmed.ID)
			require.Equal(t, customer, confirmed.CustomerID)
			require.Equal(t, billing.PaymentMethodActive, confirmed.Status)
			require.Nil(t, confirmed.NextAction)
		}
		require.Empty(t, provider.effects(t), "saved-card authentication must never collect money")
		var waiting billing.Invoice
		for range 2 {
			status, raw = a.request(t, http.MethodPost, path+"/pay", fresh, payment, map[string]string{"Idempotency-Key": "mapped-pay"})
			require.Equal(t, http.StatusOK, status, string(raw))
			require.NoError(t, json.Unmarshal(raw, &waiting))
			require.Equal(t, customer, waiting.CustomerID)
			require.Equal(t, billing.PaymentIntentRequiresAction, waiting.Payment.Status)
		}
		status, raw = a.request(t, http.MethodGet, path, fresh, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &waiting))
		require.NotNil(t, waiting.Payment.NextAction, "customer view carries its own provider continuation")
		staff, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Nil(t, staff.Payment.NextAction)
		secret := waiting.Payment.NextAction.Payload["client_secret"]
		status, raw = a.request(t, http.MethodGet, path, a.bobToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		require.NotContains(t, string(raw), secret)
		intent, _, ok := strings.Cut(secret, "_secret_")
		require.True(t, ok)
		require.True(t, provider.core.Authenticate(intent))
		var completed billing.Invoice
		for range 2 {
			status, raw = a.request(t, http.MethodPost, path+"/confirm", fresh, map[string]any{})
			require.Equal(t, http.StatusOK, status, string(raw))
			require.NoError(t, json.Unmarshal(raw, &completed))
			require.Equal(t, billing.InvoicePaid, completed.Status)
		}
		require.Len(t, provider.effects(t), 1)
		require.EqualValues(t, 1000, provider.effects(t)[0].Amount)
		require.NotNil(t, completed.Lines[0].SubscriptionID)
		subPath := "/mapped/subscriptions/" + completed.Lines[0].SubscriptionID.String()
		status, raw = a.request(t, http.MethodGet, subPath, stale, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var subscription billing.Subscription
		require.NoError(t, json.Unmarshal(raw, &subscription))
		require.Equal(t, customer, subscription.CustomerID)
		// Each mapped mutation has an explicit sensitivity decision. A valid
		// older sign-in may read its customer, but cannot mutate it through an
		// alias that accidentally lost the linked-customer step-up gate.
		for _, mutation := range []struct{ method, path string }{
			{http.MethodPost, path + "/pay"},
			{http.MethodPost, path + "/confirm"},
			{http.MethodPost, subPath + "/cancel"},
			{http.MethodPost, subPath + "/resume"},
			{http.MethodPut, subPath + "/payment-method"},
			{http.MethodPost, "/mapped/payment-methods"},
			{http.MethodPost, cardPath},
			{http.MethodDelete, "/mapped/payment-methods/" + uuid.NewString()},
			{http.MethodPost, "/mapped/mandates/" + uuid.NewString() + "/revoke"},
		} {
			status, raw = a.request(t, mutation.method, mutation.path, stale, map[string]any{})
			require.Equal(t, http.StatusUnauthorized, status, mutation.method+" "+mutation.path+": "+string(raw))
			require.Contains(t, string(raw), "step_up_required")
		}
		status, raw = a.request(t, http.MethodPost, subPath+"/cancel", stale, map[string]any{})
		require.Equal(t, http.StatusUnauthorized, status, string(raw))
		require.Contains(t, string(raw), "step_up_required")
		status, raw = a.request(t, http.MethodPost, subPath+"/cancel", fresh, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		var canceled billing.Subscription
		require.NoError(t, json.Unmarshal(raw, &canceled))
		require.Equal(t, billing.SubscriptionActive, canceled.Status)
		require.True(t, canceled.CancelAtPeriodEnd)
		require.True(t, canceled.Resumable)
		same(t, subscription.CurrentPeriodEndsAt, canceled.CurrentPeriodEndsAt)
		require.Len(t, provider.effects(t), 1)
	})
	t.Run("OR-J01-S70/an-oauth-token-without-the-self-scope-is-no-customer-even-bound-to-no-merchant", func(t *testing.T) {
		const console, resource = "critical-console", "https://critical.invalid"
		a := newAuthorityWorldWithAuth(t, func(c *authkit.Config) {
			c.Resource = authkit.ResourceConfig{ID: resource}
			// The deployment's own client, no group's: its tokens are bound to
			// no merchant, so alpha's declared issuer names their customer.
			c.AuthorizationServer = authkit.AuthorizationServerConfig{
				Clients:   []authkit.OAuthClientConfig{{ID: console, Name: "Console", GrantTypes: []authkit.OAuthGrantType{authkit.GrantTokenExchange}, Resources: []string{resource}}},
				Resources: []authkit.ResourceServerConfig{{ID: resource, Scopes: []string{billing.ScopeMerchant, billing.ScopeSelf}}},
			}
		})
		mapped := billing.CustomerID(uuid.New())
		_, err := a.alpha.Customers().Update(t.Context(), mapped, billing.UpdateCustomerParams{})
		require.NoError(t, err)
		routes, err := a.engine.CustomerRoutes(embedded.CustomerRoutes{Prefix: "/mapped", Auth: a.auth.Authenticator(), Resolve: func(r *http.Request, v auth.Verified) (embedded.CustomerBinding, error) {
			actor, err := a.auth.ResolveTenantActor(r.Context(), v)
			if err != nil {
				return embedded.CustomerBinding{}, err
			}
			if actor.AccountID != a.alice.ID {
				return embedded.CustomerBinding{}, billing.ErrNotFound
			}
			return embedded.CustomerBinding{MerchantID: a.alpha.MerchantID(), CustomerID: mapped}, nil
		}})
		require.NoError(t, err)
		mux := http.NewServeMux()
		for _, route := range routes {
			mux.Handle(route.Method+" "+route.Path, route.Handler)
		}
		host := httptest.NewServer(mux)
		defer host.Close()
		held, ok := sessionKeys.Load(confirmation(a.aliceToken))
		require.True(t, ok)
		browser := held.(*authtest.DPoPKey)
		alice := customerOf(a.alice)

		// The console's token for alice, exchanged from her own sign-in, acts
		// as staff: neither the customer routes nor a host's mapping take it.
		staff := exchangeToken(t, a.auth, browser, console, a.aliceToken, resource, billing.ScopeMerchant)
		status, raw := presentResource(t, browser, a.server.URL, resource, http.MethodGet, "/v1/me", staff)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodePermissionRequired))
		_, err = a.alpha.Customers().Get(t.Context(), alice)
		require.ErrorIs(t, err, billing.ErrNotFound, "the refused token admitted no customer")
		status, raw = presentResource(t, browser, host.URL, resource, http.MethodGet, "/mapped/invoices", staff)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodePermissionRequired))

		// One granted openrails:self is her customer on both.
		self := exchangeToken(t, a.auth, browser, console, a.aliceToken, resource, billing.ScopeSelf)
		status, raw = presentResource(t, browser, a.server.URL, resource, http.MethodGet, "/v1/me", self)
		require.Equal(t, http.StatusOK, status, string(raw))
		_, err = a.alpha.Customers().Get(t.Context(), alice)
		require.NoError(t, err)
		status, raw = presentResource(t, browser, host.URL, resource, http.MethodGet, "/mapped/invoices", self)
		require.Equal(t, http.StatusOK, status, string(raw))
	})
}

// exchangeToken trades subject, a sign-in's access token bound to key, for
// client's access token to resource with scopes (RFC 8693) at ak's token
// endpoint, proving key: the token stays bound to it.
func exchangeToken(t *testing.T, ak *authkit.Client, key *authtest.DPoPKey, client, subject, resource string, scopes ...string) string {
	t.Helper()
	server := httptest.NewServer(ak.Handler())
	defer server.Close()
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"}, "client_id": {client}, "subject_token": {subject},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:access_token"}, "resource": {resource}, "scope": {strings.Join(scopes, " ")}}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+iam.OAuthTokenPath, strings.NewReader(form.Encode()))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// A proof names the issuer's token endpoint, wherever it is served.
	request.Header.Set("DPoP", key.Proof(t, http.MethodPost, authtest.Issuer+iam.OAuthTokenPath, "", ""))
	response, err := server.Client().Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
	var tokens struct {
		AccessToken string `json:"access_token"`
	}
	require.NoError(t, json.Unmarshal(raw, &tokens))
	require.Equal(t, key.Thumbprint(), confirmation(tokens.AccessToken))
	return tokens.AccessToken
}

// presentResource sends token, an access token for resource bound to key, to
// base+path as its client does: with a proof naming resource's origin, and
// once more with the nonce the resource server asks for (RFC 9449 §9).
func presentResource(t *testing.T, key *authtest.DPoPKey, base, resource, method, path, token string) (int, []byte) {
	t.Helper()
	nonce := ""
	for attempt := 0; ; attempt++ {
		request, err := http.NewRequestWithContext(t.Context(), method, base+path, nil)
		require.NoError(t, err)
		request.Header.Set("Authorization", "DPoP "+token)
		request.Header.Set("DPoP", key.Proof(t, method, resource+path, token, nonce))
		response, err := (&http.Client{Timeout: 15 * time.Second}).Do(request)
		require.NoError(t, err)
		raw, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		require.NoError(t, err)
		if next := response.Header.Get("DPoP-Nonce"); attempt == 0 && response.StatusCode == http.StatusUnauthorized && next != "" {
			nonce = next
			continue
		}
		return response.StatusCode, raw
	}
}
