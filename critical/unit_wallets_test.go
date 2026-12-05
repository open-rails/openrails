//go:build integration

package critical_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/stripemock"
)

// Wallets hold only a merchant's own units: a product grants credit in a
// declared unit, bought once at a pack's price or topped up at the unit's
// list price, never in a real currency and never by a recurring price.
func TestUnitWallets(t *testing.T) {
	t.Run("OR-J05-S40/a-credit-grant-in-a-real-currency-is-refused-with-a-hint-to-declare-a-unit", realCurrencyCreditRefused)
	t.Run("OR-J05-S41/a-second-pay-any-amount-product-for-one-unit-and-currency-is-refused", secondListPriceRefused)
	t.Run("OR-J05-S43/unarchiving-a-units-list-price-while-another-took-its-place-is-refused", unarchivedListPriceRefused)
	t.Run("OR-J05-S44/one-document-moves-a-units-list-price-from-one-product-to-another", listPriceMoved)
	t.Run("OR-J22-S305/a-recurring-price-carrying-a-credit-grant-is-refused-at-catalog-apply", recurringCreditRefused)
	t.Run("OR-J22-S306/a-top-up-grants-what-was-paid-divided-by-its-unit-price", topUpAtUnitPrice)
	t.Run("OR-J05-S42/a-real-currency-credit-grant-is-refused-over-http-and-by-the-go-client-on-create-and-update", realCurrencyProductRefusedEverywhere)
	t.Run("OR-J22-S307/a-staff-grant-in-a-real-currency-is-refused-over-http-and-by-the-go-client", realCurrencyStaffGrantRefused)
	t.Run("OR-J22-S308/a-top-up-declared-over-http-takes-its-unit-price-and-grants-what-was-paid-divided-by-it", topUpDeclaredOverHTTP)
	t.Run("OR-J48-S24/a-unit-shortfall-is-bought-on-account-at-the-list-price-up-to-the-policy-line-and-the-rest-forgiven", shortfallOnAccount)
	t.Run("OR-J48-S25/dollar-and-credits-usage-on-one-dollar-line-together-admit-at-most-the-line", oneLineShared)
	t.Run("OR-J24-S197/a-dollar-price-drop-after-issue-comes-off-the-unpaid-invoice", func(t *testing.T) { priceDropAfterIssue(t, false) })
	t.Run("OR-J24-S198/a-dollar-price-drop-after-issue-on-a-paid-invoice-is-refunded-on-its-payment", func(t *testing.T) { priceDropAfterIssue(t, true) })
}

// $10 of USD credit is no unit: a document refuses it as it decodes, as the
// API does, naming the fix.
func realCurrencyCreditRefused(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	_, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  usd-credit:\n    display_name: USD credit\n    credit_grant: {amount: 10 USD}\n    prices: {usd: {kind: fixed, fixed: {amount: 10 USD}}}\n"))
	require.ErrorContains(t, err, "declare one in the merchant configuration's currencies")
	_, err = invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "usd-credit", DisplayName: "USD credit",
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(amount("10 USD"))}})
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
		CreditGrant: &catalog.CreditGrantSpec{Currency: "CREDITS", FromPayment: true, UnitPrice: &catalog.UnitPrice{Amount: amount("0.5 USD"), Currency: "USD"}}})
	refusal := requireCode(t, err, billing.CodeInvalidParam)
	require.Contains(t, refusal.Message, "list price")
}

// CREDITS' USD list price is archived and a second takes its place:
// unarchiving the first would make two live list prices in USD, and is
// refused, whatever path the change takes.
func unarchivedListPriceRefused(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	create := func(key string, amount int64) *billing.Product {
		t.Helper()
		p, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key,
			CreditGrant: &catalog.CreditGrantSpec{Currency: "CREDITS", FromPayment: true, UnitPrice: &catalog.UnitPrice{Amount: amount, Currency: "USD"}}})
		require.NoError(t, err)
		return p
	}
	first := create("credits-usd", 1_000_000)
	_, err := invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", first.ID, billing.UpdateProductParams{Archived: catalog.Value(true)})
	require.NoError(t, err)
	create("credits-usd-again", 500_000)
	_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", first.ID, billing.UpdateProductParams{Archived: catalog.Value(false)})
	refusal := requireCode(t, err, billing.CodeInvalidParam)
	require.Contains(t, refusal.Message, "list price")
	read, err := invoke[*billing.Product](t.Context(), a.alpha, "GetProduct", first.ID)
	require.NoError(t, err)
	require.True(t, read.Archived, "the first stays archived")
}

// One document archives CREDITS' USD top-up and declares a new one at the
// same unit and currency: the list price moves, the product giving it up
// written first, so the apply never holds two and refuses neither.
func listPriceMoved(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	topUp := func(key, price string, archived bool) string {
		out := "  " + key + ":\n    display_name: " + key + "\n    credit_grant: {currency: CREDITS, from_payment: true, unit_price: \"" + price + "\"}\n"
		if archived {
			out += "    archived: true\n"
		}
		return out
	}
	apply := func(products string) {
		t.Helper()
		doc, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n" + products))
		require.NoError(t, err)
		receipt, err := declare(t, a.alpha, doc)
		require.NoError(t, err)
		require.Empty(t, receipt.Failed)
	}
	apply(topUp("z-old-credits", "1 USD", false))
	apply(topUp("a-new-credits", "0.50 USD", false) + topUp("z-old-credits", "1 USD", true))
	keys := func(archived bool) []string {
		t.Helper()
		page, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alpha, "ListProducts", billing.ProductListParams{Keys: []string{"a-new-credits", "z-old-credits"}, Archived: ptr(archived)})
		require.NoError(t, err)
		out := []string{}
		for _, p := range page.Items {
			out = append(out, p.Key)
		}
		return out
	}
	require.Equal(t, []string{"a-new-credits"}, keys(false), "the new top-up is the list price")
	require.Equal(t, []string{"z-old-credits"}, keys(true))
}

// Credits a plan delivers each period are an allowance: a recurring price on
// a credit product is refused, naming the allowance to declare instead.
func recurringCreditRefused(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	doc, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  monthly-credits:\n    display_name: Monthly credits\n    credit_grant: {amount: 100 CREDITS}\n    prices: {monthly: {kind: fixed, fixed: {amount: 20 USD, billing_interval: 30 days}}}\n"))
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
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: amount("20 USD"), BillingIntervalMonths: ptr(1)}})
	refusal := requireCode(t, err, billing.CodeInvalidParam)
	require.Contains(t, refusal.Message, "allowance")
}

// At "1 USD" a credit, Alice's $37.50 top-up grants 37.5 CREDITS (3750 at
// CREDITS' scale of 2), paid $37.50.
func topUpAtUnitPrice(t *testing.T) {
	s, p := unitPaymentWorld(t)
	a := s.a
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "credits-topup", DisplayName: "Credits", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "CREDITS", FromPayment: true, UnitPrice: &catalog.UnitPrice{Amount: amount("1 USD"), Currency: "USD"}}})
	require.NoError(t, err)
	require.Equal(t, &catalog.UnitPrice{Amount: amount("1 USD"), Currency: "USD"}, product.CreditGrant.UnitPrice)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "usd", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{CustomerAmount: &catalog.CustomerAmount{MinAmount: amount("5 USD"), MaxAmount: amount("500 USD")}}})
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
	usd := catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(amount("10 USD"))}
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
		_, err := client.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: s.alice, Currency: "USD", Amount: amount("5 USD"), Source: "critical", SourceID: "s307-usd-" + name}})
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
		CreditGrant: &catalog.CreditGrantSpec{Currency: "CREDITS", FromPayment: true, UnitPrice: &catalog.UnitPrice{Amount: amount("0.25 USD"), Currency: "USD"}}})
	require.NoError(t, err)
	require.Equal(t, &catalog.UnitPrice{Amount: amount("0.25 USD"), Currency: "USD"}, product.CreditGrant.UnitPrice)
	price, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "usd", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{CustomerAmount: &catalog.CustomerAmount{MinAmount: amount("5 USD"), MaxAmount: amount("500 USD")}}})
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
		if f.Object == billing.CatalogObjectProduct && f.Key == key || f.ProductKey != nil && *f.ProductKey == key {
			out = append(out, f.Message)
		}
	}
	require.NotEmpty(t, out, "no failure of %s in %+v", key, receipt.Failed)
	return strings.Join(out, "; ")
}

// Alice's policy bills USD with a $10 line, and CREDITS list at $0.50. She
// holds 5 CREDITS and uses 30: her wallet pays 5, 20 more ($10) are bought on
// account, owed on her USD usage invoice, and the last 5 are forgiven. Her
// line spent, admission refuses more CREDITS usage. CREDITS has no usage
// terms: its usage posts at the end of the merchant's calendar month.
func shortfallOnAccount(t *testing.T) {
	a, _, customer := usageBillingAccountAt(t, false, 12*time.Hour, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.BillingPeriodBoundary = "calendar_month"
		m.Currencies = []billing.MerchantCurrency{creditsUnit}
		m.BillingPolicy = &billing.BillingPolicy{PolicyCurrency: "USD", BillingPolicyTerms: billing.BillingPolicyTerms{OutstandingCapAmount: ptr(amount("10 USD"))}}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	w := a.world
	_, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "credits", DisplayName: "Credits", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "CREDITS", FromPayment: true, UnitPrice: &catalog.UnitPrice{Amount: amount("0.5 USD"), Currency: "USD"}}})
	require.NoError(t, err)
	priceMeter(t, a.alpha, "compute", "compute", "units", "CREDITS", catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: 100}})
	_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: "CREDITS", Amount: 500, Source: "critical", SourceID: "s24-gift"}})
	require.NoError(t, err)
	require.EqualValues(t, 2500, creditsLine(t, a, customer).Capacity, "5 held and 20 on account")
	use := usageInput(customer, "s24-usage", 30)
	use.Currency = "CREDITS"
	settleUsage(t, a.alpha, newStream(), use)
	fleet := quietFleet(t, w)
	nextMonth(w)
	require.False(t, runPass(t, fleet))
	// Each step of the posting, so the first missing one names the gap: the
	// CREDITS account posted, drew the wallet, bought the shortfall on account
	// and billed the purchase on the USD draft.
	var creditsInvoices, dollarInvoices []billing.Invoice
	all, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
	require.NoError(t, err)
	for _, invoice := range all.Items {
		switch invoice.Currency {
		case "CREDITS":
			creditsInvoices = append(creditsInvoices, invoice)
		case "USD":
			dollarInvoices = append(dollarInvoices, invoice)
		}
	}
	require.NotEmpty(t, creditsInvoices, "the pass posted no CREDITS invoice: the CREDITS account did not post")
	require.NotEmpty(t, usageDeductions(t, a.alpha, customer), "the CREDITS posting drew nothing from the wallet")
	var onAccount int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(w, "wallet_grants")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND currency = 'CREDITS' AND source = 'on_account'", a.alpha.MerchantID().UUID(), customer.UUID()).Scan(&onAccount))
	require.Equal(t, 1, onAccount, "the CREDITS posting bought no shortfall on account: it saw none")
	require.NotEmpty(t, dollarInvoices, "no USD invoice, draft or issued, holds the purchase")
	var drafted int64
	for _, row := range dollarInvoices {
		invoice, err := a.alpha.Invoices().Get(t.Context(), row.ID)
		require.NoError(t, err)
		drafted += usageLines(invoice)["units:CREDITS"]
	}
	require.EqualValues(t, 10_000_000, drafted, "the USD invoices' units:CREDITS line")
	owedIsReceivable(t, a, customer, 10_000_000)
	var bought int64
	for _, row := range usageInvoices(t, a.alpha, customer) {
		if row.Currency == "USD" {
			invoice, err := a.alpha.Invoices().Get(t.Context(), row.ID)
			require.NoError(t, err)
			bought += usageLines(invoice)["units:CREDITS"]
		}
	}
	require.EqualValues(t, 10_000_000, bought, "20 CREDITS at $0.50 on the USD invoice")
	held := grants(t, a.alpha, customer, "CREDITS")
	require.Len(t, held, 2)
	for _, g := range held {
		require.Zero(t, g.RemainingAmount, "spent")
		if g.FundingSource == billing.WalletFundingPurchase {
			require.EqualValues(t, 2000, g.Amount)
			require.EqualValues(t, 10_000_000, g.PaidAmount)
		}
	}
	var forgiven []lineForgiveness
	for _, invoice := range periodUsageInvoices(t, a.alpha, customer) {
		if invoice.Currency == "CREDITS" {
			for _, l := range meteredLines(t, invoice) {
				forgiven = append(forgiven, lineForgiveness{l.meter, l.amount, l.forgiven})
			}
		}
	}
	require.Equal(t, []lineForgiveness{{"compute", 3000, 500}}, forgiven, "the last 5 forgiven")
	require.Zero(t, creditsLine(t, a, customer).Capacity, "the line is spent")
	refused := reservation(customer, "s24-more", 100)
	refused.Currency = "CREDITS"
	requireDenied(t, admitOne(t, a.alpha, refused), billing.DenyInsufficientBalance)
	booksAudited(t, w)
}

// creditsLine is the customer's CREDITS balance line.
func creditsLine(t *testing.T, a *authorityWorld, customer billing.CustomerID) billing.CustomerAllowance {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), a.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
	require.NoError(t, err)
	for _, line := range page.Items {
		if line.Allowance == catalog.BalanceAllowance && line.Unit == "CREDITS" {
			return line
		}
	}
	t.Fatalf("no CREDITS balance line")
	return billing.CustomerAllowance{}
}

// Alice's 8 units bill $80 at the first volume band on an issued invoice;
// 4 more of that period arrive late, and 12 units all cost $5: $20 less. No
// wallet holds dollars, so the drop is never a grant: it comes off what the
// issued invoice still has due, or, paid, is refunded on its payment (a
// remittance: an item for staff).
func priceDropAfterIssue(t *testing.T, paid bool) {
	a, _, customer := usageBillingAccount(t, true, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		terms := *m.UsageBilling
		terms.Currencies = append([]billing.UsageBillingCurrency(nil), terms.Currencies...)
		terms.Currencies[0].CreditLimit = 1_000_000_000
		m.UsageBilling = &terms
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	w := a.world
	pricedMeter(t, a.alpha, tiers(catalog.TierModeVolume, 10_000_000, 5_000_000, 10))
	occurred := w.clock.Now()
	settleUsage(t, a.alpha, newStream(), usageInput(customer, "first", 8))
	fleet := quietFleet(t, w)
	toBillDate(w)
	runUsageDue(t, fleet)
	first := oneUsageInvoice(t, a, customer)
	require.EqualValues(t, amount("80 USD"), first.Total)
	if paid {
		remit(t, a, first.ID, 80_000_000, "drop-paid")
	}
	late := usageInput(customer, "late", 4)
	late.Timestamp = occurred
	settleUsage(t, a.alpha, newStream(), late)
	w.clock.advanceTo(billDate(w.clock.Now().AddDate(0, 1, 0)).Add(10 * time.Second))
	runUsageDue(t, fleet)
	after, err := a.alpha.Invoices().Get(t.Context(), first.ID)
	require.NoError(t, err)
	if paid {
		owedIsReceivable(t, a, customer, 0)
		overpaid := incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeOverpaid, "")
		require.Len(t, overpaid, 1, "no rail returns a remittance: staff refund the $20")
	} else {
		require.EqualValues(t, amount("60 USD"), after.Total, "the drop came off the issued invoice")
		require.EqualValues(t, amount("60 USD"), after.Usage.AmountDue)
		owedIsReceivable(t, a, customer, 60_000_000)
	}
	require.EqualValues(t, 60_000_000, netRevenueIn(t, a.alpha, window(w), "USD"), "$80 billed less the $20 drop, however it went back")
	booksAudited(t, w)
}

// Alice's policy bills USD with a $100 line, and CREDITS list at $1. $60 of
// dollar usage and 30 CREDITS beyond her empty wallet are pending: one line
// holds both, so each currency's admission has $10 left, not the whole line.
func oneLineShared(t *testing.T) {
	a, _, customer := usageBillingAccountAt(t, false, 12*time.Hour, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.Currencies = []billing.MerchantCurrency{creditsUnit}
		m.BillingPolicy = &billing.BillingPolicy{PolicyCurrency: "USD", BillingPolicyTerms: billing.BillingPolicyTerms{OutstandingCapAmount: ptr(amount("100 USD"))}}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	_, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "credits", DisplayName: "Credits", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "CREDITS", FromPayment: true, UnitPrice: &catalog.UnitPrice{Amount: amount("1 USD"), Currency: "USD"}}})
	require.NoError(t, err)
	priceMeter(t, a.alpha, "usd-compute", "usd-compute", "units", "USD", catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: 1_000_000}})
	priceMeter(t, a.alpha, "credit-compute", "credit-compute", "units", "CREDITS", catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: 100}})
	event := func(id, eventType string, currency catalog.Currency, units int64) billing.UsageEvent {
		return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: currency, EventType: eventType,
			Properties: billing.UsageProperties{"units": units}, Source: "critical", ID: id}
	}
	settleUsage(t, a.alpha, newStream(), event("s25-dollars", "usd-compute", "USD", 60), event("s25-credits", "credit-compute", "CREDITS", 30))
	line := func(unit string) billing.CustomerAllowance {
		t.Helper()
		page, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), a.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
		require.NoError(t, err)
		for _, l := range page.Items {
			if l.Allowance == catalog.BalanceAllowance && l.Unit == unit {
				return l
			}
		}
		t.Fatalf("no %s balance line", unit)
		return billing.CustomerAllowance{}
	}
	require.EqualValues(t, 10_000_000, line("USD").Remaining, "$100 less $60 of dollars and the $30 the credits take")
	require.EqualValues(t, 1000, line("CREDITS").Remaining, "10 CREDITS: the same $10")
	over := walletReservation(customer, "s25-over", 2000)
	requireDenied(t, admitOne(t, a.alpha, over), billing.DenyInsufficientCredit)
}
