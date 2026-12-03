//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/stripemock"
)

func TestCheckoutSessionRenewal(t *testing.T) {
	t.Run("OR-J14-S73/a-renewal-reuses-checkout-attribution-without-creating-a-session", func(t *testing.T) {
		a, provider := newPaymentWorld(t, func(w *world) {
			w.clock.Advance(-30 * 24 * time.Hour)
		})
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "renewal-checkout", DisplayName: "Membership with a checkout",
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Key: "daily", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{
				UnitAmount: 10_000_000, BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24),
				Quantity: &catalog.Quantity{Min: 1, Max: 5},
			},
		})
		require.NoError(t, err)

		input := billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID, Quantity: ptr(3)}},
			ExpectedTotal: ptr(int64(30_000_000)),
			Attribution:   &billing.Attribution{Source: ptr("newsletter")},
			Reusable:      ptr(true),
			Payment: &billing.PaymentParams{
				Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"}),
			},
		}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input,
			map[string]string{"Idempotency-Key": "renewal-origin-purchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var checkout billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &checkout))
		require.Equal(t, billing.CheckoutSessionComplete, checkout.Status)
		require.NotNil(t, checkout.InvoiceID)

		initial, err := a.alpha.Invoices().Get(t.Context(), *checkout.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, initial.Status)
		require.Len(t, initial.Lines, 1)
		require.Equal(t, ptr(3), initial.Lines[0].Quantity)
		require.NotNil(t, initial.Lines[0].SubscriptionID)
		require.EqualValues(t, 3_000, lastCharge(t, provider, 1))
		status, raw = a.request(t, http.MethodGet, "/v1/me/invoices?origin=checkout", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var purchases billing.ListPage[billing.Invoice]
		require.NoError(t, json.Unmarshal(raw, &purchases))
		require.Len(t, purchases.Items, 1)
		require.Equal(t, initial.ID, purchases.Items[0].ID)
		sub, err := a.alpha.Subscriptions().Get(t.Context(), *initial.Lines[0].SubscriptionID)
		require.NoError(t, err)
		require.NotNil(t, sub.CurrentPeriodEndsAt)

		fleet := startFleet(t, a.world)
		due := *sub.CurrentPeriodEndsAt
		renewedAt(t, a, fleet, sub.ID, due, due)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.EqualValues(t, 3_000, lastCharge(t, provider, 2), "the same three seats renew at the purchased unit price")

		renewals, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{
			SubscriptionID: sub.ID, Origin: billing.InvoiceOriginSubscription,
		})
		require.NoError(t, err)
		require.Len(t, renewals.Items, 1)
		renewal := renewals.Items[0]
		require.NotEqual(t, initial.ID, renewal.ID)
		require.Equal(t, billing.InvoicePaid, renewal.Status)
		require.EqualValues(t, 30_000_000, renewal.Total)
		require.Equal(t, &checkout.ID, renewal.CheckoutSessionID)
		require.NotNil(t, renewal.Renewal)

		sessions, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alpha, "ListCheckoutSessions", billing.CheckoutSessionListParams{})
		require.NoError(t, err)
		require.Len(t, sessions.Items, 1)
		require.Equal(t, checkout.ID, sessions.Items[0].ID)
	})
}
