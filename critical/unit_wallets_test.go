//go:build integration

package critical_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/stripemock"
)

// Wallets hold only a merchant's own units: a product grants credit in a
// declared unit, bought once at a pack's price or topped up at the unit's
// list price, never in a real currency and never by a recurring price.
func TestUnitWallets(t *testing.T) {
	t.Run("OR-J05-S40/a-credit-grant-in-a-real-currency-is-refused-with-a-hint-to-declare-a-unit", realCurrencyCreditRefused)
	t.Run("OR-J05-S41/a-second-pay-any-amount-product-for-one-unit-and-currency-is-refused", secondListPriceRefused)
	t.Run("OR-J22-S305/a-recurring-price-carrying-a-credit-grant-is-refused-at-catalog-apply", recurringCreditRefused)
	t.Run("OR-J22-S306/a-top-up-grants-what-was-paid-divided-by-its-unit-price", topUpAtUnitPrice)
	t.Run("OR-J05-S42/a-real-currency-credit-grant-is-refused-over-http-and-by-the-go-client-on-create-and-update", realCurrencyProductRefusedEverywhere)
	t.Run("OR-J22-S307/a-staff-grant-in-a-real-currency-is-refused-over-http-and-by-the-go-client", realCurrencyStaffGrantRefused)
	t.Run("OR-J22-S308/a-top-up-declared-over-http-takes-its-unit-price-and-grants-what-was-paid-divided-by-it", topUpDeclaredOverHTTP)
}

// $10 of USD credit is no unit: the catalog refuses it, as the API does,
// naming the fix.
func realCurrencyCreditRefused(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	doc, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  usd-credit:\n    display_name: USD credit\n    credit_grant: {currency: USD, amount: \"10000000\"}\n    prices: {usd: {kind: fixed, fixed: {amount: 10 USD}}}\n"))
	require.NoError(t, err)
	receipt, err := declare(t, a.alpha, doc)
	requireCode(t, err, billing.CodeCatalogApplyFailed)
	require.Contains(t, applyFailure(t, receipt, "usd-credit"), "declare a unit")
	_, err = invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "usd-credit", DisplayName: "USD credit",
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(int64(10_000_000))}})
	refusal := requireCode(t, err, billing.CodeInvalidParam)
	require.Contains(t, refusal.Message, "declare a unit")
	products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alpha, "ListProducts", billing.ProductListParams{Keys: []string{"usd-credit"}})
	require.NoError(t, err)
	require.Empty(t, products.Items)
}

// CREDITS' list price in USD is one pay-any-amount product: a second in USD
// is refused at apply and on create; one in EUR is the EUR list price.
func secondListPriceRefused(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	topUp := func(key, price string) string {
		return "  " + key + ":\n    display_name: " + key + "\n    credit_grant: {currency: CREDITS, from_payment: true, unit_price: \"" + price + "\"}\n"
	}
	doc, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n" + topUp("credits-usd", "1 USD") + topUp("credits-eur", "0.90 EUR")))
	require.NoError(t, err)
	_, err = declare(t, a.alpha, doc)
	require.NoError(t, err)
	doc, err = catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n" + topUp("more-credits-usd", "0.50 USD")))
	require.NoError(t, err)
	receipt, err := declare(t, a.alpha, doc)
	requireCode(t, err, billing.CodeCatalogApplyFailed)
	require.Contains(t, applyFailure(t, receipt, "more-credits-usd"), `"credits-usd" is already the list price of CREDITS in USD`)
	_, err = invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "more-credits-usd", DisplayName: "More credits",
		CreditGrant: &catalog.CreditGrantSpec{Currency: "CREDITS", FromPayment: true, UnitPrice: "0.50 USD"}})
	refusal := requireCode(t, err, billing.CodeInvalidParam)
	require.Contains(t, refusal.Message, "list price")
}

// Credits a plan delivers each period are an allowance: a recurring price on
// a credit product is refused, naming the allowance to declare instead.
func recurringCreditRefused(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	doc, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  monthly-credits:\n    display_name: Monthly credits\n    credit_grant: {currency: CREDITS, amount: \"10000\"}\n    prices: {monthly: {kind: fixed, fixed: {amount: 20 USD, billing_interval: 30 days}}}\n"))
	require.NoError(t, err)
	receipt, err := declare(t, a.alpha, doc)
	requireCode(t, err, billing.CodeCatalogApplyFailed)
	failed := applyFailure(t, receipt, "monthly-credits")
	require.Contains(t, failed, "allowance")
	require.Contains(t, failed, "entitlement: level")
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "pack", DisplayName: "Pack",
		CreditGrant: &catalog.CreditGrantSpec{Currency: "CREDITS", Amount: ptr(int64(10_000))}})
	require.NoError(t, err)
	_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 20_000_000, BillingIntervalMonths: ptr(1)}})
	refusal := requireCode(t, err, billing.CodeInvalidParam)
	require.Contains(t, refusal.Message, "allowance")
}

// At "1 USD" a credit, Alice's $37.50 top-up grants 37.5 CREDITS (3750 at
// CREDITS' scale of 2), paid $37.50.
func topUpAtUnitPrice(t *testing.T) {
	s, p := unitPaymentWorld(t)
	a := s.a
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "credits-topup", DisplayName: "Credits", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "CREDITS", FromPayment: true, UnitPrice: "1 USD"}})
	require.NoError(t, err)
	require.Equal(t, "1.00 USD", product.CreditGrant.UnitPrice)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "usd", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{CustomerAmount: &catalog.CustomerAmount{MinAmount: 5_000_000, MaxAmount: 500_000_000}}})
	require.NoError(t, err)
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID, Amount: ptr(int64(37_500_000))}}, ExpectedTotal: ptr(int64(37_500_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "s306-top-up"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	require.Equal(t, billing.InvoicePaid, paidCheckoutInvoice(t, a, raw).Status)
	held := grants(t, a.alpha, s.alice, "CREDITS")
	require.Len(t, held, 1)
	require.EqualValues(t, 3750, held[0].Amount, "37.5 CREDITS")
	require.EqualValues(t, 37_500_000, held[0].PaidAmount)
	require.Equal(t, catalog.Currency("USD"), *held[0].PaidCurrency)
	require.Equal(t, billing.WalletFundingPurchase, held[0].FundingSource)
	booksAudited(t, a.world)
}

// A product granting USD is refused over HTTP (the remote client) as by the
// in-process client, on create and on update, naming the unit to declare; a
// pack of CREDITS keeps its grant.
func realCurrencyProductRefusedEverywhere(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	usd := catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(int64(10_000_000))}
	for name, client := range map[string]*openrails.Client{"http": a.alphaRemote, "go": a.alpha} {
		_, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: "usd-credit-" + name, DisplayName: "USD credit", CreditGrant: &usd})
		require.Contains(t, requireCode(t, err, billing.CodeInvalidParam).Message, "declare a unit", name)
	}
	pack, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "credits-pack", DisplayName: "Credits",
		CreditGrant: &catalog.CreditGrantSpec{Currency: "CREDITS", Amount: ptr(int64(10_000))}})
	require.NoError(t, err)
	for name, client := range map[string]*openrails.Client{"http": a.alphaRemote, "go": a.alpha} {
		_, err := invoke[*billing.Product](t.Context(), client, "UpdateProduct", pack.ID, billing.UpdateProductParams{CreditGrant: catalog.Value(usd)})
		require.Contains(t, requireCode(t, err, billing.CodeInvalidParam).Message, "declare a unit", name)
	}
	kept, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "GetProduct", pack.ID)
	require.NoError(t, err)
	require.Equal(t, catalog.Currency("CREDITS"), kept.CreditGrant.Currency)
	products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alpha, "ListProducts", billing.ProductListParams{Keys: []string{"usd-credit-http", "usd-credit-go"}})
	require.NoError(t, err)
	require.Empty(t, products.Items)
}

// Staff grant Alice $5 of USD credit, over HTTP and in process: no wallet
// holds a real currency, so both are refused naming the unit to declare, and
// nothing is granted; 500 CREDITS are granted both ways.
func realCurrencyStaffGrantRefused(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	for name, client := range map[string]*openrails.Client{"http": a.alphaRemote, "go": a.alpha} {
		_, err := client.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: s.alice, Currency: "USD", Amount: 5_000_000, Source: "critical", SourceID: "s307-usd-" + name}})
		require.Contains(t, requireCode(t, err, billing.CodeInvalidParam).Message, "declare a unit", name)
		_, err = client.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: s.alice, Currency: "CREDITS", Amount: 500, Source: "critical", SourceID: "s307-credits-" + name}})
		require.NoError(t, err, name)
	}
	require.Empty(t, grants(t, a.alpha, s.alice, "USD"))
	require.Len(t, grants(t, a.alpha, s.alice, "CREDITS"), 2)
	booksAudited(t, a.world)
}

// A top-up product declared over HTTP at "0.25 USD" a credit: Alice's $10.00
// buys 40 CREDITS (4000 at CREDITS' scale of 2), paid $10.00.
func topUpDeclaredOverHTTP(t *testing.T) {
	s, p := unitPaymentWorld(t)
	a := s.a
	product, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "credits-topup", DisplayName: "Credits", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "CREDITS", FromPayment: true, UnitPrice: "0.25 USD"}})
	require.NoError(t, err)
	require.Equal(t, "0.25 USD", product.CreditGrant.UnitPrice)
	price, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "usd", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{CustomerAmount: &catalog.CustomerAmount{MinAmount: 5_000_000, MaxAmount: 500_000_000}}})
	require.NoError(t, err)
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID, Amount: ptr(int64(10_000_000))}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "s308-top-up"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	require.Equal(t, billing.InvoicePaid, paidCheckoutInvoice(t, a, raw).Status)
	held := grants(t, a.alpha, s.alice, "CREDITS")
	require.Len(t, held, 1)
	require.EqualValues(t, 4000, held[0].Amount, "40 CREDITS")
	require.EqualValues(t, 10_000_000, held[0].PaidAmount)
	booksAudited(t, a.world)
}

// applyFailure is what a refused apply said of product key and its prices.
func applyFailure(t *testing.T, receipt *billing.CatalogApplicationReceipt, key string) string {
	t.Helper()
	require.NotNil(t, receipt)
	var out []string
	for _, f := range receipt.Failed {
		if f.ProductKey != nil && *f.ProductKey == key {
			out = append(out, f.Message)
		}
	}
	require.NotEmpty(t, out, "no failure of %s in %+v", key, receipt.Failed)
	return strings.Join(out, "; ")
}
