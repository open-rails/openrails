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

// Wallets hold closed-loop prepaid/promotional billing credits in either a
// registry ISO currency (USD, EUR, ...) or a merchant-defined virtual unit,
// redeemable solely against the issuing merchant's charges.
func TestUnitWallets(t *testing.T) {
	t.Run("OR-J05-S40/a-closed-loop-real-currency-credit-grant-is-accepted-in-yaml-and-api", realCurrencyCreditAccepted)
	t.Run("OR-J22-S305/a-recurring-price-carrying-a-credit-grant-is-refused-at-catalog-apply", recurringCreditRefused)
	t.Run("OR-J22-S306/a-top-up-grants-what-was-paid-divided-by-its-unit-price", topUpAtUnitPrice)
	t.Run("OR-J05-S42/a-real-currency-credit-grant-works-over-http-and-go-on-create-and-update", realCurrencyProductAcceptedEverywhere)
	t.Run("OR-J22-S307/a-staff-grant-in-a-real-currency-works-and-offsets-metered-usage", realCurrencyStaffGrantAccepted)
	t.Run("OR-J22-S308/a-top-up-declared-over-http-takes-its-unit-price-and-grants-what-was-paid-divided-by-it", topUpDeclaredOverHTTP)
	t.Run("OR-J48-S24/usd-billing-credits-offset-usage-first-and-remainder-spills-to-arrears", usdCreditAndArrearsShared)
	t.Run("OR-J48-S25/customer-risk-overrides-suspend-usage-and-override-refuse-allowances-only", customerRiskPolicyOverrides)
	t.Run("OR-J24-S197/a-dollar-price-drop-after-issue-comes-off-the-unpaid-invoice", func(t *testing.T) { priceDropAfterIssue(t, false) })
	t.Run("OR-J24-S198/a-dollar-price-drop-after-issue-on-a-paid-invoice-is-refunded-on-its-payment", func(t *testing.T) { priceDropAfterIssue(t, true) })
}

// $10 of USD closed-loop billing credit parses cleanly in YAML and creates over
// the API; a 1:1 USD from_payment top-up takes no unit_price.
func realCurrencyCreditAccepted(t *testing.T) {
	s, p := unitPaymentWorld(t)
	a := s.a
	doc, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  usd-credit:\n    display_name: USD billing credit\n    credit_grant: {amount: 10 USD}\n    prices: {usd: {kind: fixed, fixed: {amount: 8 USD}}}\n"))
	require.NoError(t, err)
	receipt, err := declare(t, a.alpha, doc)
	require.NoError(t, err)
	require.Empty(t, receipt.Failed)

	// 1:1 USD from_payment top-up without unit_price is accepted and grants 1:1.
	topup, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "usd-topup", DisplayName: "USD Top-up", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", FromPayment: true},
	})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: topup.ID, Key: "usd", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{CustomerAmount: &catalog.CustomerAmount{MinAmount: decUSD(5_000_000), MaxAmount: decUSD(500_000_000)}},
	})
	require.NoError(t, err)
	input := billing.CreateMyCheckoutSessionParams{
		Lines: []billing.LineParams{{PriceID: price.ID, Amount: ptr(decUSD(25_000_000))}}, ExpectedTotal: ptr(decUSD(25_000_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
	}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "s40-usd-top-up"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	require.Equal(t, billing.InvoicePaid, paidCheckoutInvoice(t, a, raw).Status)
	held := grants(t, a.alpha, s.alice, "USD")
	require.Len(t, held, 1)
	require.Equal(t, decUSD(25_000_000), held[0].Amount)
	require.Equal(t, decUSD(25_000_000), held[0].PaidAmount)

	// Specifying unit_price on a registry-currency from_payment grant is refused.
	_, err = invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "usd-bad-topup", DisplayName: "USD bad topup",
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", FromPayment: true, UnitPrice: &catalog.UnitPrice{Amount: decUSD(1_000_000), Currency: "USD"}},
	})
	requireCode(t, err, billing.CodeInvalidParam)
	booksAudited(t, a.world)
}

// A recurring price on a credit product is refused on catalog apply and on
// CreatePrice: billing credits are purchased via one-off prices or granted directly.
func recurringCreditRefused(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	doc, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  monthly-credits:\n    display_name: Monthly credits\n    credit_grant: {amount: 100 CREDITS}\n    prices: {monthly: {kind: fixed, fixed: {amount: 20 USD, billing_interval: 30 days}}}\n"))
	require.NoError(t, err)
	receipt, err := declare(t, a.alpha, doc)
	requireCode(t, err, billing.CodeCatalogApplyFailed)
	failed := applyFailure(t, receipt, "monthly-credits")
	require.Contains(t, failed, "recurring")
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "pack", DisplayName: "Pack",
		CreditGrant: &catalog.CreditGrantSpec{Currency: "CREDITS", Amount: ptr(decCredits(10_000))}})
	require.NoError(t, err)
	_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalMonths: ptr(1)}})
	refusal := requireCode(t, err, billing.CodeInvalidParam)
	require.Contains(t, refusal.Message, "recurring")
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
	require.Equal(t, billing.WalletFundingPurchase, held[0].FundingSource)
	booksAudited(t, a.world)
}

// A product granting closed-loop USD billing credits works over both HTTP and
// the in-process Go client on create and update.
func realCurrencyProductAcceptedEverywhere(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	usd := catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(decUSD(10_000_000))}
	for name, client := range map[string]*openrails.Client{"http": a.alphaRemote, "go": a.alpha} {
		created, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: "usd-credit-" + name, DisplayName: "USD credit", CreditGrant: &usd})
		require.NoError(t, err, name)
		require.Equal(t, catalog.Currency("USD"), created.CreditGrant.Currency)
		updated, err := invoke[*billing.Product](t.Context(), client, "UpdateProduct", created.ID, billing.UpdateProductParams{
			CreditGrant: catalog.Value(catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(decUSD(20_000_000))}),
		})
		require.NoError(t, err, name)
		require.Equal(t, decUSD(20_000_000), *updated.CreditGrant.Amount)
	}
}

// Staff grant Alice $5 of closed-loop USD billing credits over HTTP and in
// process, plus CREDITS in a merchant unit.
func realCurrencyStaffGrantAccepted(t *testing.T) {
	s, _ := unitPaymentWorld(t)
	a := s.a
	for name, client := range map[string]*openrails.Client{"http": a.alphaRemote, "go": a.alpha} {
		_, err := client.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: s.alice, Currency: "USD", Amount: decUSD(5_000_000), Source: "critical", SourceID: "s307-usd-" + name}})
		require.NoError(t, err, name)
		_, err = client.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: s.alice, Currency: "CREDITS", Amount: decCredits(500), Source: "critical", SourceID: "s307-credits-" + name}})
		require.NoError(t, err, name)
	}
	require.Len(t, grants(t, a.alpha, s.alice, "USD"), 2)
	require.Len(t, grants(t, a.alpha, s.alice, "CREDITS"), 2)
	balance(t, a.alpha, s.alice, 10_000_000, 0, 10_000_000)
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

// Alice has a $10 USD arrears credit limit and $5 of closed-loop USD billing
// credits. $12 of USD metered usage draws her $5 billing credits first and
// spills the $7 remainder onto her USD receivable.
func usdCreditAndArrearsShared(t *testing.T) {
	a, _, customer := usageBillingAccountAt(t, true, 12*time.Hour, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.BillingPeriodBoundary = "calendar_month"
		m.UsageBilling.Currencies[0].CreditLimit = decUSD(10_000_000)
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	w := a.world
	priceMeter(t, a.alpha, "compute", "compute", "units", "USD", catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(1_000_000)}})
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: "USD", Amount: decUSD(5_000_000), Source: "critical", SourceID: "s24-usd-credit"}})
	require.NoError(t, err)

	// Gate sees $5 prepaid + $10 credit line = $15 total capacity.
	settleUsage(t, a.alpha, newStream(), usageInput(customer, "s24-usage", 12))
	b, err := invoke[*billing.Wallet](t.Context(), a.alpha, "GetWallet", customer, billing.GetWalletParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("0"), b.AvailableAmount, "available never goes negative")
	require.Equal(t, decUSD(12_000_000), b.PendingAmount)
	require.NotNil(t, b.Receivable)
	require.Equal(t, decUSD(7_000_000), b.Receivable.EstimatedUnbilledDue, "$12 pending less $5 billing credits")

	fleet := quietFleet(t, w)
	nextMonth(w)
	require.False(t, runPass(t, fleet))
	owedIsReceivable(t, a, customer, 7_000_000)
	balance(t, a.alpha, customer, 0, 0, 0)
	booksAudited(t, w)
}

// Customer risk/policy overrides via PATCH /v1/admin/customers/{id}:
// 1. usage_suspended refuses gate views with DenyUsageSuspended, and clearing restores access.
// 2. allowance_overrides replaces the limit for an overage: refuse allowance.
// 3. allowance_overrides targeting an overage: charge (purchased plan) allowance is refused 400 invalid_param.
func customerRiskPolicyOverrides(t *testing.T) {
	a, _, customer := usageBillingAccount(t, true)
	const doc = `schema_version: 1
meters:
  calls: {event_type: call, aggregation: count}
allowances:
  abuse-cap: {meter: calls, overage: refuse, usage_period: {interval: "1 day"}, amount: "100"}
  plan-included: {meter: calls, overage: charge, usage_period: {interval: "1 day"}, amount: "50"}
`
	applyAllowances(t, a.alpha, doc)

	// Overriding an overage: charge (purchased plan) allowance is explicitly refused.
	_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{
		AllowanceOverrides: []billing.AllowanceOverrideInput{{Allowance: "plan-included", Amount: decQty(200 * catalog.Unit)}},
	})
	requireCode(t, err, billing.CodeInvalidParam)

	// Overriding an overage: refuse (abuse protection) allowance succeeds and updates the limit.
	updated, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{
		AllowanceOverrides: []billing.AllowanceOverrideInput{{Allowance: "abuse-cap", Amount: decQty(5 * catalog.Unit)}},
	})
	require.NoError(t, err)
	require.Equal(t, []billing.CustomerAllowanceOverride{{Allowance: "abuse-cap", Amount: decQty(5 * catalog.Unit)}}, updated.Settings.AllowanceOverrides)
	require.Equal(t, decQty(5*catalog.Unit), customerAllowance(t, a.alpha, customer, "abuse-cap").Capacity)

	// Suspending usage refuses gate views immediately with DenyUsageSuspended.
	updated, err = a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{
		UsageSuspended:        ptr(true),
		UsageSuspensionReason: ptr("fraud_review"),
	})
	require.NoError(t, err)
	require.True(t, updated.Settings.UsageSuspended)
	require.NotNil(t, updated.Settings.UsageSuspensionReason)
	require.Equal(t, "fraud_review", *updated.Settings.UsageSuspensionReason)

	out := syncUsage(t, a.alpha, billing.SyncUsageParams{
		StreamID: newStream(),
		Views:    []billing.ViewParams{{CustomerID: customer, Invoker: customer.String(), Currency: "USD", EventType: ptr("call")}},
	})
	require.NotNil(t, out.AllowanceSets[0].Refusal)
	require.Equal(t, billing.DenyUsageSuspended, out.AllowanceSets[0].Refusal.DenyCode)

	// Unsuspending and clearing the allowance override back to inherit restores defaults.
	updated, err = a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{
		UsageSuspended:     ptr(false),
		AllowanceOverrides: []billing.AllowanceOverrideInput{{Allowance: "abuse-cap", Inherit: true}},
	})
	require.NoError(t, err)
	require.False(t, updated.Settings.UsageSuspended)
	require.Empty(t, updated.Settings.AllowanceOverrides)
	require.Equal(t, decQty(100*catalog.Unit), customerAllowance(t, a.alpha, customer, "abuse-cap").Capacity)
}

// Alice's 8 units bill $80 at the first volume band on an issued invoice;
// 4 more of that period arrive late, and 12 units all cost $5: $20 less.
// The drop comes off what the issued invoice still has due, or, paid in cash,
// is refunded on its payment (a remittance: an item for staff).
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
	pricedMeter(t, a.alpha, tiers(catalog.TierModeVolume, 10_000_000, 5_000_000, 10))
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
	w.clock.advanceTo(billDate(w.clock.Now().AddDate(0, 1, 0)).Add(10 * time.Second))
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
