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

// A wallet holds credit in a currency or in one of the merchant's units: a
// product grants it via a one-off pack, a one-off top-up (from_payment), or a
// fixed recurring credit_grant lot per settled cycle. Credit offsets the
// merchant's own charges only.
func TestUnitWallets(t *testing.T) {
	t.Run("OR-J05-S40/a-credit-grant-in-a-real-currency-is-declared-by-a-document-and-a-top-up-grants-what-was-paid", currencyCreditDeclared)
	t.Run("OR-J22-S305/a-recurring-price-carrying-a-from-payment-credit-grant-is-refused-at-catalog-apply", recurringFromPaymentRefused)
	t.Run("OR-J22-S306/a-top-up-grants-what-was-paid-divided-by-its-unit-price", topUpAtUnitPrice)
	t.Run("OR-J05-S42/a-real-currency-credit-grant-is-created-and-updated-over-http-and-by-the-go-client", currencyCreditProductEverywhere)
	t.Run("OR-J22-S307/a-staff-grant-in-a-real-currency-is-made-over-http-and-by-the-go-client", currencyStaffGrant)
	t.Run("OR-J22-S308/a-top-up-declared-over-http-takes-its-unit-price-and-grants-what-was-paid-divided-by-it", topUpDeclaredOverHTTP)
	t.Run("OR-J48-S24/dollar-credit-pays-dollar-usage-first-and-the-rest-is-owed", dollarCreditThenOwed)
	t.Run("OR-J48-S25/credits-usage-never-draws-the-dollar-line", creditsNeverDrawTheLine)
	t.Run("OR-J24-S197/a-dollar-price-drop-after-issue-comes-off-the-unpaid-invoice", func(t *testing.T) { priceDropAfterIssue(t, false) })
	t.Run("OR-J24-S198/a-dollar-price-drop-after-issue-on-a-paid-invoice-is-refunded-on-its-payment", func(t *testing.T) { priceDropAfterIssue(t, true) })
	t.Run("OR-J24-S239/a-dollar-price-drop-on-usage-credit-paid-gives-the-credit-back-never-cash", creditPaidPriceDrop)
}

// $10 of USD credit for $8 decodes and applies from a document; a USD top-up
// sold by checkout grants what was paid, and a unit price on it is refused.
func currencyCreditDeclared(t *testing.T) {
	s, p := unitPaymentWorld(t)
	a := s.a
	doc, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  usd-credit:\n    display_name: USD credit\n    credit_grant: {amount: 10 USD}\n    prices: {usd: {kind: fixed, fixed: {amount: 8 USD}}}\n"))
	require.NoError(t, err)
	receipt, err := declare(t, a.alpha, doc)
	require.NoError(t, err)
	require.Empty(t, receipt.Failed)

	topUp, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "usd-top-up", DisplayName: "USD top-up", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", FromPayment: true}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: topUp.ID, Key: "usd", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{CustomerAmount: &catalog.CustomerAmount{MinAmount: decUSD(5_000_000), MaxAmount: decUSD(500_000_000)}}})
	require.NoError(t, err)
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID, Amount: ptr(money("25 USD"))}}, ExpectedTotal: ptr(money("25 USD")), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "s40-usd-top-up"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	require.Equal(t, billing.InvoicePaid, paidCheckoutInvoice(t, a, raw).Status)
	held := grants(t, a.alpha, s.alice, "USD")
	require.Len(t, held, 1)
	require.Equal(t, [3]catalog.Decimal{"25", "25", "25"}, [3]catalog.Decimal{held[0].Amount, held[0].PaidAmount, held[0].RemainingAmount})
	require.Equal(t, billing.CreditFundingPurchase, held[0].FundingSource)

	_, err = invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "usd-priced-top-up", DisplayName: "USD top-up",
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", FromPayment: true, UnitPrice: &catalog.UnitPrice{Amount: decUSD(1_000_000), Currency: "USD"}}})
	require.Contains(t, requireCode(t, err, billing.CodeInvalidParam).Message, "grants what was paid")
	booksAudited(t, a.world)
}

// A recurring price may carry a fixed credit_grant (amount + expires_after_days),
// but credit_grant.from_payment only applies to one-off deposit prices and is
// refused at catalog apply and on CreatePrice.
func recurringFromPaymentRefused(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	doc, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  monthly-topup:\n    display_name: Monthly top-up\n    credit_grant: {currency: CREDITS, from_payment: true, unit_price: 1 USD}\n    prices: {monthly: {kind: fixed, fixed: {amount: 20 USD, billing_interval: 30 days}}}\n"))
	require.NoError(t, err)
	receipt, err := declare(t, a.alpha, doc)
	requireCode(t, err, billing.CodeCatalogApplyFailed)
	failed := applyFailure(t, receipt, "monthly-topup")
	require.Contains(t, failed, "credit_grant.from_payment only applies to one-off deposit prices")

	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "usd-topup", DisplayName: "USD top-up",
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", FromPayment: true}})
	require.NoError(t, err)
	_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalMonths: ptr(1)}})
	refusal := requireCode(t, err, billing.CodeInvalidParam)
	require.Contains(t, refusal.Message, "credit_grant.from_payment only applies to one-off deposit prices")

	// Fixed recurring credit_grant lots (real currency and declared unit) are accepted,
	// while explicit sell_via: [solana] is refused because recurring credit requires an engine-owned card rail.
	solanaDoc, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  monthly-solana:\n    display_name: Monthly Solana credits\n    credit_grant: {amount: 25 USD, expires_after_days: 90}\n    prices: {monthly: {kind: fixed, fixed: {amount: 20 USD, billing_interval: 30 days, sell_via: [solana]}}}\n"))
	require.NoError(t, err)
	solanaReceipt, err := declare(t, a.alpha, solanaDoc)
	requireCode(t, err, billing.CodeCatalogApplyFailed)
	require.Contains(t, applyFailure(t, solanaReceipt, "monthly-solana"), "cannot sell via solana")

	okDoc, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  monthly-credits:\n    display_name: Monthly credits\n    credit_grant: {amount: 100 CREDITS, expires_after_days: 90}\n    prices: {monthly: {kind: fixed, fixed: {amount: 20 USD, billing_interval: 30 days}}}\n  monthly-usd:\n    display_name: Monthly USD credits\n    credit_grant: {amount: 25 USD, expires_after_days: 90}\n    prices: {monthly: {kind: fixed, fixed: {amount: 20 USD, billing_interval: 1 month}}}\n"))
	require.NoError(t, err)
	okReceipt, err := declare(t, a.alpha, okDoc)
	require.NoError(t, err)
	require.Empty(t, okReceipt.Failed)
}

// At "1 USD" a credit, Alice's $37.50 top-up grants 37.5 CREDITS (3750 at
// CREDITS' scale of 2), paid $37.50.
func topUpAtUnitPrice(t *testing.T) {
	s, p := unitPaymentWorld(t)
	a := s.a
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "credits-topup", DisplayName: "Credits", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "CREDITS", FromPayment: true, UnitPrice: &catalog.UnitPrice{Amount: decUSD(1_000_000), Currency: "USD"}}})
	require.NoError(t, err)
	require.Equal(t, &catalog.UnitPrice{Amount: decUSD(1_000_000), Currency: "USD"}, product.CreditGrant.UnitPrice)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "usd", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{CustomerAmount: &catalog.CustomerAmount{MinAmount: decUSD(5_000_000), MaxAmount: decUSD(500_000_000)}}})
	require.NoError(t, err)
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID, Amount: ptr(decUSD(37_500_000))}}, ExpectedTotal: ptr(decUSD(37_500_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "s306-top-up"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	require.Equal(t, billing.InvoicePaid, paidCheckoutInvoice(t, a, raw).Status)
	held := grants(t, a.alpha, s.alice, "CREDITS")
	require.Len(t, held, 1)
	require.Equal(t, decCredits(3750), held[0].Amount, "37.5 CREDITS")
	require.Equal(t, decUSD(37_500_000), held[0].PaidAmount)
	require.Equal(t, catalog.Currency("USD"), *held[0].PaidCurrency)
	require.Equal(t, billing.CreditFundingPurchase, held[0].FundingSource)
	booksAudited(t, a.world)
}

// A product granting USD credit is created and updated over HTTP (the
// remote client) as by the in-process client.
func currencyCreditProductEverywhere(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	for name, client := range map[string]*openrails.Client{"http": a.alphaRemote, "go": a.alpha} {
		created, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: "usd-credit-" + name, DisplayName: "USD credit",
			CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(money("10 USD"))}})
		require.NoError(t, err, name)
		require.Equal(t, catalog.Currency("USD"), created.CreditGrant.Currency)
		updated, err := invoke[*billing.Product](t.Context(), client, "UpdateProduct", created.ID, billing.UpdateProductParams{
			CreditGrant: catalog.Value(catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(money("20 USD"))})})
		require.NoError(t, err, name)
		require.Equal(t, decUSD(20_000_000), *updated.CreditGrant.Amount, name)
	}
}

// Staff grant Alice $5 of USD credit and 5 CREDITS, over HTTP and in process:
// each wallet holds both grants.
func currencyStaffGrant(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	for name, client := range map[string]*openrails.Client{"http": a.alphaRemote, "go": a.alpha} {
		_, err := client.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.alice, Currency: "USD", Amount: decUSD(5_000_000), Source: "critical", SourceID: "s307-usd-" + name}})
		require.NoError(t, err, name)
		_, err = client.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.alice, Currency: "CREDITS", Amount: decCredits(500), Source: "critical", SourceID: "s307-credits-" + name}})
		require.NoError(t, err, name)
	}
	require.Len(t, grants(t, a.alpha, s.alice, "USD"), 2)
	require.Len(t, grants(t, a.alpha, s.alice, "CREDITS"), 2)
	balance(t, a.alpha, s.alice, amount("10 USD"), 0, amount("10 USD"))
	booksAudited(t, a.world)
}

// A top-up product declared over HTTP at "0.25 USD" a credit: Alice's $10.00
// buys 40 CREDITS (4000 at CREDITS' scale of 2), paid $10.00.
func topUpDeclaredOverHTTP(t *testing.T) {
	s, p := unitPaymentWorld(t)
	a := s.a
	product, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "credits-topup", DisplayName: "Credits", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "CREDITS", FromPayment: true, UnitPrice: &catalog.UnitPrice{Amount: decUSD(250_000), Currency: "USD"}}})
	require.NoError(t, err)
	require.Equal(t, &catalog.UnitPrice{Amount: decUSD(250_000), Currency: "USD"}, product.CreditGrant.UnitPrice)
	price, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "usd", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{CustomerAmount: &catalog.CustomerAmount{MinAmount: decUSD(5_000_000), MaxAmount: decUSD(500_000_000)}}})
	require.NoError(t, err)
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID, Amount: ptr(decUSD(10_000_000))}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "s308-top-up"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	require.Equal(t, billing.InvoicePaid, paidCheckoutInvoice(t, a, raw).Status)
	held := grants(t, a.alpha, s.alice, "CREDITS")
	require.Len(t, held, 1)
	require.Equal(t, decCredits(4000), held[0].Amount, "40 CREDITS")
	require.Equal(t, decUSD(10_000_000), held[0].PaidAmount)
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

// Alice owes on the merchant's dollar terms, a $10 line, invoiced to her,
// and holds $5 of dollar credit a gift gave her. $12 of dollar usage: at the
// bill date her credit pays $5 and the $7 left is owed on her receivable. A
// gift's credit is a discount: the usage is $7 of revenue.
func dollarCreditThenOwed(t *testing.T) {
	a, _, customer := usageBillingAccount(t, true, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.UsageBilling.Currencies[0].CreditLimit = decUSD(10_000_000)
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	w := a.world
	priceMeter(t, a.alpha, "compute", "compute", "units", "USD", catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(1_000_000)}})
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: decUSD(5_000_000), Source: "critical", SourceID: "s24-gift"}})
	require.NoError(t, err)
	require.Equal(t, money("15 USD"), balanceLine(t, a, customer, "USD").Capacity, "$5 held and the $10 line")
	settleUsage(t, a.alpha, newStream(), usageInput(customer, "s24-usage", 12))
	balance(t, a.alpha, customer, -amount("7 USD"), amount("12 USD"), amount("5 USD"))
	fleet := quietFleet(t, w)
	toBillDate(w)
	runUsageDue(t, fleet)
	invoice := oneUsageInvoice(t, a, customer)
	require.Equal(t, money("12 USD"), invoice.Total, "the usage billed in full")
	require.Equal(t, money("7 USD"), invoice.Usage.AmountDue, "less what the credit paid")
	require.Equal(t, []int64{-amount("5 USD")}, invoiceLegs(t, a.alpha, customer, "USD", invoice.ID))
	owedIsReceivable(t, a, customer, amount("7 USD"))
	balance(t, a.alpha, customer, 0, 0, 0)
	require.EqualValues(t, amount("7 USD"), netRevenueIn(t, a.alpha, window(w), "USD"), "$12 billed less the gift's $5")
	booksAudited(t, w)
}

// balanceLine is the customer's balance line in unit.
func balanceLine(t *testing.T, a *authorityWorld, customer billing.CustomerID, unit string) billing.CustomerAllowance {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), a.alpha, "ListCustomerAllowances", customer)
	require.NoError(t, err)
	for _, line := range page.Items {
		if line.Allowance == catalog.BalanceAllowance && line.Unit == unit {
			return line
		}
	}
	t.Fatalf("no %s balance line", unit)
	return billing.CustomerAllowance{}
}

// Alice's 8 units bill $80 at the first volume band on an issued invoice;
// 4 more of that period arrive late, and 12 units all cost $5: $20 less. No
// credit paid it, so the drop is never a grant: it comes off what the issued
// invoice still has due, or, paid, is refunded on its payment (a remittance:
// an item for staff).
func priceDropAfterIssue(t *testing.T, paid bool) {
	a, _, customer := usageBillingAccount(t, true, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		terms := *m.UsageBilling
		terms.Currencies = append([]billing.UsageBillingCurrency(nil), terms.Currencies...)
		terms.Currencies[0].CreditLimit = decUSD(1_000_000_000)
		m.UsageBilling = &terms
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	w := a.world
	pricedMeter(t, a.alpha, tiersIn("USD", catalog.TierModeVolume, 10_000_000, 5_000_000, 10))
	occurred := w.clock.Now()
	settleUsage(t, a.alpha, newStream(), usageInput(customer, "first", 8))
	fleet := quietFleet(t, w)
	toBillDate(w)
	runUsageDue(t, fleet)
	first := oneUsageInvoice(t, a, customer)
	require.Equal(t, decUSD(80_000_000), first.Total)
	if paid {
		remit(t, a, first.ID, 80_000_000, "drop-paid")
	}
	late := usageInput(customer, "late", 4)
	late.Timestamp = occurred
	settleUsage(t, a.alpha, newStream(), late)
	w.clock.advanceTo(billDate(w.clock.Now().AddDate(0, 1, 0)).Add(time.Hour + 10*time.Second))
	runUsageDue(t, fleet)
	after, err := a.alpha.Invoices().Get(t.Context(), first.ID)
	require.NoError(t, err)
	if paid {
		owedIsReceivable(t, a, customer, 0)
		overpaid := incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeOverpaid, "")
		require.Len(t, overpaid, 1, "no rail returns a remittance: staff refund the $20")
	} else {
		require.Equal(t, decUSD(60_000_000), after.Total, "the drop came off the issued invoice")
		require.Equal(t, decUSD(60_000_000), after.Usage.AmountDue)
		owedIsReceivable(t, a, customer, 60_000_000)
	}
	require.EqualValues(t, 60_000_000, netRevenueIn(t, a.alpha, window(w), "USD"), "$80 billed less the $20 drop, however it went back")
	booksAudited(t, w)
}

// Alice's usage terms bill USD with a $100 line. $60 of dollar usage and 30
// CREDITS beyond her empty wallet are pending: the dollar line keeps its $40,
// and the CREDITS past her wallet admit nothing more, whatever the line holds.
func creditsNeverDrawTheLine(t *testing.T) {
	a, _, customer := usageBillingAccountAt(t, false, 12*time.Hour, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.PricingUnits = []billing.PricingUnit{creditsUnit}
		m.UsageBilling.Currencies[0].CreditLimit = money("100 USD")
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	priceMeter(t, a.alpha, "usd-compute", "usd-compute", "units", "USD", catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: money("1 USD")}})
	priceMeter(t, a.alpha, "credit-compute", "credit-compute", "units", "CREDITS", catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decCredits(100)}})
	event := func(id, eventType string, currency catalog.Currency, units int64) billing.UsageEvent {
		return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: currency, EventType: eventType,
			Properties: billing.UsageProperties{"units": units}, Source: "critical", ID: id}
	}
	settleUsage(t, a.alpha, newStream(), event("s25-dollars", "usd-compute", "USD", 60), event("s25-credits", "credit-compute", "CREDITS", 30))
	require.Equal(t, money("40 USD"), balanceLine(t, a, customer, "USD").Remaining, "$100 less the $60 of dollars")
	require.Equal(t, decCredits(-3000), balanceLine(t, a, customer, "CREDITS").Remaining, "30 CREDITS past an empty wallet")
	over := walletReservation(customer, "s25-over", 100)
	requireDenied(t, admitOne(t, a.alpha, over), billing.DenyInsufficientBalance)
}

// Alice holds $100 of dollar credit. Her 8 units bill $80 at the first volume
// band, all paid by the credit; 4 more of that period arrive late, and 12
// units all cost $5: $20 less. The credit paid it, so the $20 comes back as
// credit, never as cash: no payment is refunded and staff are told nothing.
func creditPaidPriceDrop(t *testing.T) {
	a, _, customer := usageBillingAccount(t, true, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		terms := *m.UsageBilling
		terms.Currencies = append([]billing.UsageBillingCurrency(nil), terms.Currencies...)
		terms.Currencies[0].CreditLimit = money("1000 USD")
		m.UsageBilling = &terms
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	w := a.world
	pricedMeter(t, a.alpha, tiersIn("USD", catalog.TierModeVolume, 10_000_000, 5_000_000, 10))
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: money("100 USD"), Source: "critical", SourceID: "s239-credit"}})
	require.NoError(t, err)
	occurred := w.clock.Now()
	settleUsage(t, a.alpha, newStream(), usageInput(customer, "first", 8))
	fleet := quietFleet(t, w)
	toBillDate(w)
	runUsageDue(t, fleet)
	first := oneUsageInvoice(t, a, customer)
	require.Equal(t, money("80 USD"), first.Total)
	require.Equal(t, catalog.Decimal("0"), first.Usage.AmountDue, "the credit paid it")
	balance(t, a.alpha, customer, amount("20 USD"), 0, amount("20 USD"))
	late := usageInput(customer, "late", 4)
	late.Timestamp = occurred
	settleUsage(t, a.alpha, newStream(), late)
	w.clock.advanceTo(billDate(w.clock.Now().AddDate(0, 1, 0)).Add(time.Hour + 10*time.Second))
	runUsageDue(t, fleet)
	balance(t, a.alpha, customer, amount("40 USD"), 0, amount("40 USD"))
	owedIsReceivable(t, a, customer, 0)
	require.Empty(t, incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeOverpaid, ""), "nothing for staff to refund")
	held := grants(t, a.alpha, customer, "USD")
	require.Len(t, held, 2)
	require.Equal(t, [2]catalog.Decimal{"100", "20"}, [2]catalog.Decimal{held[0].Amount, held[1].Amount}, "the $20 came back as a grant of its own")
	booksAudited(t, w)
}
