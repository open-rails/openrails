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
	a, provider := newPaymentWorld(t)
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "monthly-credit", DisplayName: "Monthly service credits", Ownership: catalog.OwnershipUnique,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(money("25 USD")), ExpiresAfterDays: ptr(90)},
	})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: money("20 USD"), BillingIntervalHours: ptr(720)},
	})
	require.NoError(t, err)
	token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(money("20 USD")), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: token}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "monthly-credit-purchase"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	balance(t, a.alpha, customer, amount("25 USD"), 0, amount("25 USD"))
	grantsPage, err := invoke[*billing.ListPage[billing.WalletGrant]](t.Context(), a.alpha, "ListWalletGrants", billing.WalletGrantListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Len(t, grantsPage.Items, 1)
	first := grantsPage.Items[0]
	require.Equal(t, billing.WalletFundingRecurring, first.FundingSource)
	require.Equal(t, money("25 USD"), first.Amount)
	require.Equal(t, money("20 USD"), first.PaidAmount)
	require.Equal(t, catalog.Currency("USD"), *first.PaidCurrency)
	sameInstant(t, first.EffectiveAt.AddDate(0, 0, 90), *first.ExpiresAt)
	require.Len(t, provider.effects(t), 1)
	require.EqualValues(t, 2000, provider.effects(t)[0].Amount, "Stripe charged $20, not the $25 service credit")

	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	// Existing accepted benefits survive a catalog edit before renewal.
	_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", product.ID, billing.UpdateProductParams{
		CreditGrant: catalog.Value(catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(money("99 USD")), ExpiresAfterDays: ptr(10)}),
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
	a.clock.advanceTo(due)
	fleet := startFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	declined := subscriptionState(t, a, sub.ID, "past_due")
	require.NotNil(t, declined.Dunning)
	require.NotNil(t, declined.Dunning.NextRetryAt)
	balance(t, a.alpha, customer, amount("25 USD"), 0, amount("25 USD"))
	require.Len(t, provider.effects(t), 1, "a failed renewal grants no credit and collects no money")
	provider.core.SetDecline("4242", "")
	a.clock.advanceTo(*declined.Dunning.NextRetryAt)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	eventually(t, func() bool {
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		return err == nil && current.CurrentPeriodStartsAt != nil && current.CurrentPeriodStartsAt.Equal(due)
	}, 20*time.Second, 20*time.Millisecond)
	balance(t, a.alpha, customer, amount("50 USD"), 0, amount("50 USD"))
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	balance(t, a.alpha, customer, amount("50 USD"), 0, amount("50 USD"))
	grantsPage, err = invoke[*billing.ListPage[billing.WalletGrant]](t.Context(), a.alpha, "ListWalletGrants", billing.WalletGrantListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Len(t, grantsPage.Items, 2, "each paid cycle funds exactly one wallet grant")
	for _, grant := range grantsPage.Items {
		require.Equal(t, billing.WalletFundingRecurring, grant.FundingSource)
		require.Equal(t, money("25 USD"), grant.Amount)
		require.Equal(t, money("20 USD"), grant.PaidAmount)
		sameInstant(t, grant.EffectiveAt.AddDate(0, 0, 90), *grant.ExpiresAt)
	}
	require.Len(t, provider.effects(t), 2)
	for _, effect := range provider.effects(t) {
		require.Equal(t, "charge", effect.Kind)
		require.EqualValues(t, 2000, effect.Amount)
	}

	// A full cash refund returns $20 and withdraws only the renewal cycle's own $25 grant.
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
	require.Equal(t, catalog.Decimal("-20"), refund.Amount)
	balance(t, a.alpha, customer, amount("25 USD"), 0, amount("25 USD"))
	replay, err := a.alpha.Payments().Refund(t.Context(), "credit-renewal-refund", renewalPayment, billing.RefundPaymentParams{Full: true, Reason: "Refund renewal"})
	require.NoError(t, err)
	require.Equal(t, refund.ID, replay.ID)
	balance(t, a.alpha, customer, amount("25 USD"), 0, amount("25 USD"))
	grantsAfterRefund, err := invoke[*billing.ListPage[billing.WalletGrant]](t.Context(), a.alpha, "ListWalletGrants", billing.WalletGrantListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Len(t, grantsAfterRefund.Items, 2)
	for _, grant := range grantsAfterRefund.Items {
		if grant.ID == first.ID {
			require.Equal(t, billing.WalletGrantActive, grant.State)
			require.Equal(t, money("25 USD"), grant.RemainingAmount, "initial cycle's lot is untouched by renewal refund")
		} else {
			require.Equal(t, billing.WalletGrantRefunded, grant.State)
			require.Equal(t, catalog.Decimal("0"), grant.RemainingAmount)
			require.Equal(t, money("25 USD"), grant.RefundedAmount)
		}
	}

	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
	require.Equal(t, http.StatusOK, status, string(raw))
	balance(t, a.alpha, customer, amount("25 USD"), 0, amount("25 USD"))
	// Advance past two 30-day billing periods while the initial 90-day grant is
	// still unexpired: single-wallet read and staff customer reads all count it.
	a.clock.advanceTo(first.EffectiveAt.AddDate(0, 0, 65))
	balance(t, a.alpha, customer, amount("25 USD"), 0, amount("25 USD"))
	gotCustomer, err := a.alpha.Customers().Get(t.Context(), customer)
	require.NoError(t, err)
	var foundWallet *billing.Wallet
	for i := range gotCustomer.Wallets {
		if gotCustomer.Wallets[i].Currency == "USD" {
			foundWallet = &gotCustomer.Wallets[i]
		}
	}
	require.NotNil(t, foundWallet)
	require.Equal(t, money("25 USD"), foundWallet.Balance, "staff customer read counts unexpired grant two periods old")
	require.Equal(t, money("25 USD"), foundWallet.AvailableAmount)
	listedCustomers, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), a.alpha, "ListCustomers", billing.CustomerListParams{PageRequest: billing.PageRequest{Limit: 10}})
	require.NoError(t, err)
	var listedWallet *billing.Wallet
	for _, c := range listedCustomers.Items {
		if c.ID == customer {
			for i := range c.Wallets {
				if c.Wallets[i].Currency == "USD" {
					listedWallet = &c.Wallets[i]
				}
			}
		}
	}
	require.NotNil(t, listedWallet)
	require.Equal(t, money("25 USD"), listedWallet.Balance, "staff customer list counts unexpired grant two periods old")
	require.Equal(t, money("25 USD"), listedWallet.AvailableAmount)
	a.clock.advanceTo(*first.ExpiresAt)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	balance(t, a.alpha, customer, 0, 0, 0)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	require.Len(t, provider.effects(t), 3, "cancellation stops future payments without taking away paid credits")
	booksAudited(t, a.world)
}
