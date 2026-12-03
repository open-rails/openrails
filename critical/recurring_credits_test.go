//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// The money charged and the service credit granted are deliberately different.
// Exercise the public purchase API and registered renewal/expiry workers.
func TestRecurringCredits(t *testing.T) {
	t.Run("OR-J22-S05/recurring-payment-grants-independent-service-credit", recurringCredits)
}

func recurringCredits(t *testing.T) {
	a, provider := newPaymentWorld(t, func(w *world) { w.clock.Advance(-800 * 24 * time.Hour) })
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "monthly-credit", DisplayName: "Monthly service credits", Ownership: catalog.OwnershipUnique,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(int64(25_000_000)), ExpiresAfterDays: ptr(365)},
	})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 20_000_000, BillingIntervalHours: ptr(720)},
	})
	require.NoError(t, err)
	token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(int64(20_000_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: token}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "monthly-credit-purchase"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	balance(t, a.alpha, customer, 25_000_000, 0, 25_000_000)
	grants, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Len(t, grants.Items, 1)
	first := grants.Items[0]
	require.EqualValues(t, 25_000_000, first.Amount)
	require.Equal(t, first.StartsAt.AddDate(0, 0, 365), *first.ExpiresAt)
	require.Len(t, provider.effects(t), 1)
	require.EqualValues(t, 2000, provider.effects(t)[0].Amount, "Stripe charged $20, not the 25 service credits")

	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	// Existing accepted benefits survive a catalog edit before renewal.
	_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", product.ID, billing.UpdateProductParams{
		CreditGrant: catalog.Value(catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(int64(99_000_000)), ExpiresAfterDays: ptr(10)}),
	})
	require.NoError(t, err)
	due := *sub.CurrentPeriodEndsAt
	_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", product.ID, billing.UpdateProductParams{CreditGrant: catalog.Null[catalog.CreditGrantSpec]()})
	require.Error(t, err, "an accepted credit subscription must not become an access product")
	_, err = invoke[*billing.Price](t.Context(), a.alpha, "UpdatePrice", price.ID, billing.UpdatePriceParams{Archived: catalog.Value(true)})
	require.NoError(t, err)
	_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", product.ID, billing.UpdateProductParams{CreditGrant: catalog.Null[catalog.CreditGrantSpec]()})
	require.Error(t, err, "archiving the sale price cannot erase existing subscribers' credit promise")
	_, err = invoke[*billing.SubscriptionChangePreview](t.Context(), a.alpha, "PreviewSubscriptionChange", sub.ID, billing.ChangeSubscriptionParams{Quantity: ptr(2)})
	require.Error(t, err, "credit-plan changes are refused before charging")
	require.Len(t, provider.effects(t), 1)
	require.Equal(t, 30*24*time.Hour, due.Sub(*sub.CurrentPeriodStartsAt))
	provider.core.SetDecline("4242", "insufficient_funds")
	a.clock.Advance(due.Sub(a.clock.Now()))
	fleet := startFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	declined := subscriptionState(t, a, sub.ID, "past_due")
	require.NotNil(t, declined.Dunning)
	require.NotNil(t, declined.Dunning.NextRetryAt)
	balance(t, a.alpha, customer, 25_000_000, 0, 25_000_000)
	require.Len(t, provider.effects(t), 1, "a failed renewal grants no credit and collects no money")
	provider.core.SetDecline("4242", "")
	a.clock.Advance(declined.Dunning.NextRetryAt.Sub(a.clock.Now()))
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	require.Eventually(t, func() bool {
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		return err == nil && current.CurrentPeriodStartsAt != nil && current.CurrentPeriodStartsAt.Equal(due)
	}, 20*time.Second, 20*time.Millisecond)
	balance(t, a.alpha, customer, 50_000_000, 0, 50_000_000)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	balance(t, a.alpha, customer, 50_000_000, 0, 50_000_000)
	grants, err = invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Len(t, grants.Items, 2, "each paid cycle funds exactly one credit lot")
	for _, grant := range grants.Items {
		require.EqualValues(t, 25_000_000, grant.Amount)
		require.Equal(t, grant.StartsAt.AddDate(0, 0, 365), *grant.ExpiresAt)
	}
	require.Len(t, provider.effects(t), 2)
	for _, effect := range provider.effects(t) {
		require.Equal(t, "charge", effect.Kind)
		require.EqualValues(t, 2000, effect.Amount)
	}

	// A full cash refund returns $20 and reverses the matching 25-credit lot.
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Len(t, payments.Items, 2)
	var renewalPayment billing.PaymentID
	for _, payment := range payments.Items {
		if payment.ID != *invoice.Payment.PaymentID {
			renewalPayment = payment.ID
		}
	}
	refund, err := a.alpha.Payments().Refund(t.Context(), "credit-renewal-refund", renewalPayment, billing.RefundPaymentParams{Full: true, Reason: "Refund renewal"})
	require.NoError(t, err)
	require.EqualValues(t, -20_000_000, refund.Amount)
	balance(t, a.alpha, customer, 25_000_000, 0, 25_000_000)
	replay, err := a.alpha.Payments().Refund(t.Context(), "credit-renewal-refund", renewalPayment, billing.RefundPaymentParams{Full: true, Reason: "Refund renewal"})
	require.NoError(t, err)
	require.Equal(t, refund.ID, replay.ID)
	balance(t, a.alpha, customer, 25_000_000, 0, 25_000_000)

	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
	require.Equal(t, http.StatusOK, status, string(raw))
	balance(t, a.alpha, customer, 25_000_000, 0, 25_000_000)
	a.clock.Advance(first.ExpiresAt.Sub(a.clock.Now()))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	balance(t, a.alpha, customer, 0, 0, 0)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	require.Len(t, provider.effects(t), 3, "cancellation stops future payments without taking away paid credits")
}
