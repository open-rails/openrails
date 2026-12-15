//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
)

func TestScopedCreditGrants(t *testing.T) {
	t.Run("OR-J22-S312/product-scoped-grant-draws-before-general-for-its-product-and-is-ignored-for-others", productScopedCreditGrant)
	t.Run("OR-J22-S313/origin-scoped-grants-restrict-checkout-subscription-and-usage-gate-capacity", originScopedCreditGrantAndGateExclusion)
	t.Run("OR-J22-S314/meter-scoped-usage-grant-draws-for-its-meter-before-general-and-skips-other-meters", meterScopedUsageCreditGrant)
	t.Run("OR-J22-S315/voided-checkout-preserves-grant-scope-and-create-credit-grant-enforces-scope-idempotency", scopedGrantAntiLaunderingAndIdempotency)
}

// Product-scoped credit draws ahead of older general credit at the same
// priority for its product, is ignored for other products on preview and
// checkout, and round-trips all scope fields over GET /v1/credit-grants/{id}.
func productScopedCreditGrant(t *testing.T) {
	a, journal := newNMIWorld(t)

	productA, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "scoped-prod-a", DisplayName: "Scoped Product A", Ownership: catalog.OwnershipConsumable,
	})
	require.NoError(t, err)
	priceA, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: productA.ID, Key: "price-a", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(8_000_000)},
	})
	require.NoError(t, err)

	productB, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "scoped-prod-b", DisplayName: "Scoped Product B", Ownership: catalog.OwnershipConsumable,
	})
	require.NoError(t, err)
	priceB, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: productB.ID, Key: "price-b", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(12_000_000)},
	})
	require.NoError(t, err)

	_, err = invoke[*billing.Meter](t.Context(), a.alpha, "SetMeter", "wire-tokens", billing.SetMeterParams{
		EventType: "wire_tokens", ValueProperty: "value", Aggregation: catalog.AggregationSum,
	})
	require.NoError(t, err)

	aliceID := customerOf(a.alice)
	bobID := customerOf(a.bob)

	// Issue unrestricted general credit first so it is older than the scoped
	// grant at the same priority; scoped must still burn first for product A.
	generalCreated, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
		CustomerID: aliceID, Currency: "USD", Amount: decUSD(10_000_000),
		Priority: ptr(1), Source: "critical", SourceID: "s312-general",
	}})
	require.NoError(t, err)
	require.Len(t, generalCreated, 1)
	generalGrant := generalCreated[0]

	a.clock.Advance(time.Second)

	scopedCreated, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
		CustomerID: aliceID, Currency: "USD", Amount: decUSD(10_000_000),
		Priority: ptr(1), Source: "critical", SourceID: "s312-prod-a",
		ApplicableProductIDs: []billing.ProductID{productA.ID},
	}})
	require.NoError(t, err)
	require.Len(t, scopedCreated, 1)
	scopedGrant := scopedCreated[0]

	// Also create a grant carrying all three scope axes on bob to verify wire
	// serialization of every scope field via GET /v1/credit-grants/{id}.
	allAxesCreated, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
		CustomerID: bobID, Currency: "USD", Amount: decUSD(5_000_000),
		Priority: ptr(1), Source: "critical", SourceID: "s312-all-axes",
		ApplicableProductIDs: []billing.ProductID{productA.ID},
		ApplicableMeterKeys:  []string{"wire-tokens"},
		ApplicableOrigins:    []billing.InvoiceOrigin{billing.InvoiceOriginUsage},
	}})
	require.NoError(t, err)
	require.Len(t, allAxesCreated, 1)

	getGrantWire := func(id billing.CreditGrantID) (billing.CreditGrant, map[string]any) {
		t.Helper()
		status, raw := a.request(t, http.MethodGet, "/v1/credit-grants/"+id.String(), a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var g billing.CreditGrant
		require.NoError(t, json.Unmarshal(raw, &g))
		var fields map[string]any
		require.NoError(t, json.Unmarshal(raw, &fields))
		return g, fields
	}

	gotGeneral, generalFields := getGrantWire(generalGrant.ID)
	require.Empty(t, gotGeneral.ApplicableProductIDs)
	require.Empty(t, gotGeneral.ApplicableMeterKeys)
	require.Empty(t, gotGeneral.ApplicableOrigins)
	require.Contains(t, generalFields, "applicable_product_ids")
	require.Empty(t, generalFields["applicable_product_ids"])
	require.Contains(t, generalFields, "applicable_meter_keys")
	require.Empty(t, generalFields["applicable_meter_keys"])
	require.Contains(t, generalFields, "applicable_origins")
	require.Empty(t, generalFields["applicable_origins"])

	gotScoped, scopedFields := getGrantWire(scopedGrant.ID)
	require.Equal(t, []billing.ProductID{productA.ID}, gotScoped.ApplicableProductIDs)
	require.Empty(t, gotScoped.ApplicableMeterKeys)
	require.Empty(t, gotScoped.ApplicableOrigins)
	require.Empty(t, scopedFields["applicable_meter_keys"])
	require.Empty(t, scopedFields["applicable_origins"])

	gotAllAxes, _ := getGrantWire(allAxesCreated[0].ID)
	require.Equal(t, []billing.ProductID{productA.ID}, gotAllAxes.ApplicableProductIDs)
	require.Equal(t, []string{"wire-tokens"}, gotAllAxes.ApplicableMeterKeys)
	require.Equal(t, []billing.InvoiceOrigin{billing.InvoiceOriginUsage}, gotAllAxes.ApplicableOrigins)

	// Preview and complete checkout for Product A ($8): draws from the Product A
	// scoped grant first, leaving the older general grant untouched.
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
		Lines: []billing.LineParams{{PriceID: priceA.ID}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	var previewA billing.Preview
	require.NoError(t, json.Unmarshal(raw, &previewA))
	require.Equal(t, decUSD(8_000_000), previewA.Total)
	require.Equal(t, decUSD(8_000_000), previewA.CreditedAmount)
	require.Equal(t, decUSD(0), previewA.AmountDue)

	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
		Lines: []billing.LineParams{{PriceID: priceA.ID}},
	})
	require.Equal(t, http.StatusCreated, status, string(raw))
	sessionA := readCheckout(t, raw)
	require.Equal(t, decUSD(8_000_000), sessionA.CreditedAmount)
	require.Equal(t, decUSD(0), sessionA.AmountDue)

	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+sessionA.ID.String()+"/pay", a.aliceToken,
		billing.PayParams{ExpectedTotal: decUSD(0)}, map[string]string{"Idempotency-Key": "s312-pay-a"})
	require.Equal(t, http.StatusOK, status, string(raw))
	paidA := readCheckout(t, raw)
	require.Equal(t, billing.CheckoutSessionComplete, paidA.Status)
	require.NotNil(t, paidA.InvoiceID)
	require.Empty(t, journal.core.Sales())

	invA, err := a.alphaRemote.Invoices().Get(t.Context(), *paidA.InvoiceID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoicePaid, invA.Status)
	require.Equal(t, decUSD(8_000_000), invA.CreditedAmount)
	require.Equal(t, decUSD(0), invA.AmountDue)

	gotScoped, _ = getGrantWire(scopedGrant.ID)
	require.Equal(t, decUSD(8_000_000), gotScoped.SpentAmount)
	require.Equal(t, decUSD(2_000_000), gotScoped.RemainingAmount)
	require.Equal(t, billing.CreditGrantActive, gotScoped.Status)

	gotGeneral, _ = getGrantWire(generalGrant.ID)
	require.Equal(t, decUSD(0), gotGeneral.SpentAmount)
	require.Equal(t, decUSD(10_000_000), gotGeneral.RemainingAmount)

	// Preview and complete checkout for Product B ($12): Alice's total wallet
	// balance is $12 ($2 left on Product A scoped + $10 general), yet Product B
	// ignores the $2 scoped to Product A and only offsets $10 from general.
	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
		Lines: []billing.LineParams{{PriceID: priceB.ID}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	var previewB billing.Preview
	require.NoError(t, json.Unmarshal(raw, &previewB))
	require.Equal(t, decUSD(12_000_000), previewB.Total)
	require.Equal(t, decUSD(10_000_000), previewB.CreditedAmount)
	require.Equal(t, decUSD(2_000_000), previewB.AmountDue)

	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
		Lines: []billing.LineParams{{PriceID: priceB.ID}},
	})
	require.Equal(t, http.StatusCreated, status, string(raw))
	sessionB := readCheckout(t, raw)
	require.Equal(t, decUSD(10_000_000), sessionB.CreditedAmount)
	require.Equal(t, decUSD(2_000_000), sessionB.AmountDue)

	payB := billing.PayParams{
		ExpectedTotal: decUSD(2_000_000),
		Payment: billing.PaymentParams{
			Token:          journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", CVV: "M", AVS: "Y"}),
			BillingDetails: billedTo("US", "10001"),
		},
		Reusable: ptr(false),
	}
	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+sessionB.ID.String()+"/pay", a.aliceToken,
		payB, map[string]string{"Idempotency-Key": "s312-pay-b"})
	require.Equal(t, http.StatusOK, status, string(raw))
	paidB := readCheckout(t, raw)
	require.Equal(t, billing.CheckoutSessionComplete, paidB.Status)
	require.NotNil(t, paidB.InvoiceID)

	sales := journal.core.Sales()
	require.Len(t, sales, 1)
	require.Equal(t, "2.00", sales[0].Amount)

	invB, err := a.alphaRemote.Invoices().Get(t.Context(), *paidB.InvoiceID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoicePaid, invB.Status)
	require.Equal(t, decUSD(12_000_000), invB.Total)
	require.Equal(t, decUSD(10_000_000), invB.CreditedAmount)
	require.Equal(t, decUSD(0), invB.AmountDue)

	gotGeneral, _ = getGrantWire(generalGrant.ID)
	require.Equal(t, billing.CreditGrantSpent, gotGeneral.Status)
	require.Equal(t, decUSD(0), gotGeneral.RemainingAmount)

	gotScoped, _ = getGrantWire(scopedGrant.ID)
	require.Equal(t, billing.CreditGrantActive, gotScoped.Status)
	require.Equal(t, decUSD(2_000_000), gotScoped.RemainingAmount, "Product B must leave Product A's remaining scoped credit untouched")
}

// A grant scoped to subscription origin is ignored on checkout preview/session
// and drawn on subscription renewals and upgrades. A grant scoped to checkout
// origin is excluded from Gate balance capacity and ignored on usage posting.
func originScopedCreditGrantAndGateExclusion(t *testing.T) {
	a, journal, sub := nmiEngineMembership(t, calendarMonths, withRedis(t))
	aliceID := sub.CustomerID
	bobID := customerOf(a.bob)

	oneOffProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "s313-oneoff", DisplayName: "One-off S313", Ownership: catalog.OwnershipConsumable,
	})
	require.NoError(t, err)
	oneOffPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: oneOffProd.ID, Key: "once-s313", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)},
	})
	require.NoError(t, err)

	// Add a higher-ranked weekly tier in the same tier group for upgrade coverage.
	_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{
		TierGroup: catalog.Value("s313-tier"), TierRank: catalog.Value(1),
	})
	require.NoError(t, err)
	higherProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "s313-higher-membership", DisplayName: "Higher membership S313",
		TierGroup: ptr("s313-tier"), TierRank: 2, Entitlements: []string{"nmi:engine:plus"},
	})
	require.NoError(t, err)
	higherPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: higherProd.ID, Key: "nmi-engine-weekly-plus", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(15_000_000), BillingIntervalHours: ptr(7 * 24), AccessDurationHours: ptr(7 * 24)},
	})
	require.NoError(t, err)

	// Set up a metered usage product ($10 USD per compute unit) for Gate & posting checks.
	usageMeter(t, a.alpha, 10_000_000)

	// Part 1: $20 grant scoped to subscription origin.
	subGrants, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
		CustomerID: aliceID, Currency: "USD", Amount: decUSD(20_000_000),
		Source: "critical", SourceID: "s313-sub-only",
		ApplicableOrigins: []billing.InvoiceOrigin{billing.InvoiceOriginSubscription},
	}})
	require.NoError(t, err)
	require.Len(t, subGrants, 1)
	subGrant := subGrants[0]

	// Checkout preview and session must ignore the subscription-scoped grant.
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
		Lines: []billing.LineParams{{PriceID: oneOffPrice.ID}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	var preview billing.Preview
	require.NoError(t, json.Unmarshal(raw, &preview))
	require.Equal(t, decUSD(0), preview.CreditedAmount, "subscription-scoped grant must not offset checkout preview")
	require.Equal(t, decUSD(10_000_000), preview.AmountDue)

	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
		Lines: []billing.LineParams{{PriceID: oneOffPrice.ID}},
	})
	require.Equal(t, http.StatusCreated, status, string(raw))
	session := readCheckout(t, raw)
	require.Equal(t, decUSD(0), session.CreditedAmount, "subscription-scoped grant must not offset checkout session")
	require.Equal(t, decUSD(10_000_000), session.AmountDue)
	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/expire", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))

	// Advance to renewal boundary: the $10 weekly renewal draws $10 from the
	// subscription-scoped grant with zero additional card charge.
	require.Len(t, journal.core.Sales(), 1, "only initial enrollment charged the card")
	due := *sub.CurrentPeriodEndsAt
	a.clock.advanceTo(due)
	fleet := quietFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 1)

	renewed, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
	require.NoError(t, err)
	require.Equal(t, billing.SubscriptionActive, renewed.Status)
	require.NotNil(t, renewed.CurrentPeriodStartsAt)
	sameInstant(t, due, *renewed.CurrentPeriodStartsAt)
	require.Len(t, journal.core.Sales(), 1, "fully credited renewal charges no card")

	renInv := renewalInvoice(t, a, sub.ID, due)
	require.Equal(t, billing.InvoicePaid, renInv.Status)
	require.Equal(t, decUSD(10_000_000), renInv.CreditedAmount)
	require.Equal(t, decUSD(0), renInv.AmountDue)

	gotSubGrant, err := invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", subGrant.ID)
	require.NoError(t, err)
	require.Equal(t, decUSD(10_000_000), gotSubGrant.SpentAmount)
	require.Equal(t, decUSD(10_000_000), gotSubGrant.RemainingAmount)

	// Customer self-service upgrade right after renewal ($10 -> $15 weekly = $5
	// proration) also draws from the remaining $10 subscription-scoped grant.
	changePath := "/v1/me/subscriptions/" + sub.ID.String() + "/change"
	status, raw = a.request(t, http.MethodPost, changePath+"/preview", a.aliceToken, map[string]any{"price_id": higherPrice.ID})
	require.Equal(t, http.StatusOK, status, string(raw))
	var upPreview billing.SubscriptionChangePreview
	require.NoError(t, json.Unmarshal(raw, &upPreview))
	require.Equal(t, decUSD(5_000_000), upPreview.CreditedAmount)
	require.Equal(t, decUSD(0), upPreview.AmountDue)

	status, raw = a.request(t, http.MethodPost, changePath, a.aliceToken, map[string]any{"price_id": higherPrice.ID},
		map[string]string{"Idempotency-Key": "s313-upgrade"})
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Len(t, journal.core.Sales(), 1, "fully credited upgrade charges no card")

	gotSubGrant, err = invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", subGrant.ID)
	require.NoError(t, err)
	require.Equal(t, decUSD(15_000_000), gotSubGrant.SpentAmount)
	require.Equal(t, decUSD(5_000_000), gotSubGrant.RemainingAmount)

	// Part 2: $20 grant scoped to checkout origin on Bob -> excluded from Gate
	// capacity and ignored on usage posting.
	checkoutGrants, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
		CustomerID: bobID, Currency: "USD", Amount: decUSD(20_000_000),
		Source: "critical", SourceID: "s313-checkout-only",
		ApplicableOrigins: []billing.InvoiceOrigin{billing.InvoiceOriginCheckout},
	}})
	require.NoError(t, err)
	require.Len(t, checkoutGrants, 1)
	checkoutGrant := checkoutGrants[0]

	bobFunds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", bobID, billing.GetCreditBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, decUSD(20_000_000), bobFunds.Balance)

	// Gate sync view must report 0 usable balance capacity for Bob.
	balLine := balanceLineOf(t, a.world, newStream(), computeView(bobID))
	require.Equal(t, decUSD(0), balLine.Capacity, "checkout-only grant must be excluded from Gate balance capacity")
	require.Equal(t, decUSD(0), balLine.Remaining)

	// Gate admission for $10 compute work must be denied with insufficient balance.
	refused := admitOne(t, a.alpha, computeWork(bobID, "s313-bob-admit", 1))
	require.False(t, refused.Allowed(), "checkout-only credit must not admit usage through Gate")
	require.Equal(t, billing.DenyInsufficientBalance, refused.Refusal().DenyCode)

	// Direct usage ingestion + period posting must ignore the checkout-only grant
	// and leave the $10 usage owed on the usage invoice.
	oneUsage(t, a.alpha, usageInput(bobID, "s313-bob-usage", 1))
	nextMonth(a.world)
	postDays(t, fleet)

	gotCheckoutGrant, err := invoke[*billing.CreditGrant](t.Context(), a.alpha, "GetCreditGrant", checkoutGrant.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CreditGrantActive, gotCheckoutGrant.Status)
	require.Equal(t, decUSD(0), gotCheckoutGrant.SpentAmount, "usage posting must not draw checkout-only grant")
	require.Equal(t, decUSD(20_000_000), gotCheckoutGrant.RemainingAmount)

	usageInvs := periodUsageInvoices(t, a.alpha, bobID)
	require.Len(t, usageInvs, 1)
	require.Equal(t, decUSD(10_000_000), usageInvs[0].Total)
	require.Equal(t, decUSD(0), usageInvs[0].CreditedAmount)
	require.Equal(t, decUSD(10_000_000), usageInvs[0].AmountDue)

	bobFunds, err = invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", bobID, billing.GetCreditBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, decUSD(20_000_000), bobFunds.Balance)
	require.NotNil(t, bobFunds.Receivable)
	require.Equal(t, decUSD(10_000_000), bobFunds.Receivable.AmountDue)
}

// A meter-scoped usage grant draws for its meter ahead of older general credit
// at the same priority, and is skipped by usage on any other meter even when
// general credit is exhausted.
func meterScopedUsageCreditGrant(t *testing.T) {
	w := newWorld(t, calendarMonths)
	customer := billing.CustomerID(uuid.New())

	applyAllowances(t, w.alpha, `schema_version: 1
meters:
  m1: {event_type: m1_ev, aggregation: sum, value_property: units}
  m2: {event_type: m2_ev, aggregation: sum, value_property: units}
products:
  metered:
    display_name: Metered Services
    prices:
      m1_usage: {kind: metered, currency: USD, metered: {meter: m1, pricing: {model: per_unit, per_unit: {unit_amount: '1 USD'}}}}
      m2_usage: {kind: metered, currency: USD, metered: {meter: m2, pricing: {model: per_unit, per_unit: {unit_amount: '1 USD'}}}}
`)

	// Issue unrestricted general credit ($10) first so it is older than the
	// meter-scoped grant ($15) at the same priority.
	generalCreated, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
		CustomerID: customer, Currency: "USD", Amount: decUSD(10_000_000),
		Priority: ptr(1), Source: "critical", SourceID: "s314-general",
	}})
	require.NoError(t, err)
	require.Len(t, generalCreated, 1)
	generalGrant := generalCreated[0]

	w.clock.Advance(time.Second)

	m1Created, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
		CustomerID: customer, Currency: "USD", Amount: decUSD(15_000_000),
		Priority: ptr(1), Source: "critical", SourceID: "s314-m1-only",
		ApplicableMeterKeys: []string{"m1"},
	}})
	require.NoError(t, err)
	require.Len(t, m1Created, 1)
	m1Grant := m1Created[0]

	fleet := quietFleet(t, w)

	// Period 1: $10 on M1 and $8 on M2. M1 must burn the M1-scoped grant ($15 -> $5),
	// while M2 skips the M1-scoped grant and draws from general ($10 -> $2).
	settleUsage(t, w.alpha, newStream(),
		billing.UsageEvent{
			CustomerID: customer, Invoker: customer.String(), Currency: "USD",
			EventType: "m1_ev", Properties: billing.UsageProperties{"units": 10}, Source: "critical", ID: "p1-m1",
		},
		billing.UsageEvent{
			CustomerID: customer, Invoker: customer.String(), Currency: "USD",
			EventType: "m2_ev", Properties: billing.UsageProperties{"units": 8}, Source: "critical", ID: "p1-m2",
		},
	)
	nextMonth(w)
	postDays(t, fleet)

	gotM1, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", m1Grant.ID)
	require.NoError(t, err)
	require.Equal(t, decUSD(10_000_000), gotM1.SpentAmount, "M1 usage must draw M1-scoped grant ahead of older general credit")
	require.Equal(t, decUSD(5_000_000), gotM1.RemainingAmount)

	gotGeneral, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", generalGrant.ID)
	require.NoError(t, err)
	require.Equal(t, decUSD(8_000_000), gotGeneral.SpentAmount, "M2 usage must skip M1 grant and draw general credit")
	require.Equal(t, decUSD(2_000_000), gotGeneral.RemainingAmount)

	// Period 2: $5 on M2 only. Customer holds $5 on M1-scoped + $2 on general.
	// M2 must take only the $2 general credit, leave $3 owed, and leave the $5
	// M1-scoped grant completely untouched.
	oneUsage(t, w.alpha, billing.UsageEvent{
		CustomerID: customer, Invoker: customer.String(), Currency: "USD",
		EventType: "m2_ev", Properties: billing.UsageProperties{"units": 5}, Source: "critical", ID: "p2-m2",
	})
	nextMonth(w)
	postDays(t, fleet)

	gotM1, err = invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", m1Grant.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CreditGrantActive, gotM1.Status)
	require.Equal(t, decUSD(10_000_000), gotM1.SpentAmount, "M2 must never draw M1-scoped credit even when general is exhausted")
	require.Equal(t, decUSD(5_000_000), gotM1.RemainingAmount)

	gotGeneral, err = invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", generalGrant.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CreditGrantSpent, gotGeneral.Status)
	require.Equal(t, decUSD(0), gotGeneral.RemainingAmount)

	funds, err := invoke[*billing.CreditBalance](t.Context(), w.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, decUSD(5_000_000), funds.Balance)
	require.NotNil(t, funds.Receivable)
	require.Equal(t, decUSD(3_000_000), funds.Receivable.AmountDue)
}

// Expiring a checkout that froze a product-scoped grant returns a grant with
// the exact same applicable_product_ids (preventing scope laundering), and
// CreateCreditGrant rejects scope mismatches on the same source_id with 422
// idempotency_key_reused while replaying reordered identical scopes cleanly.
func scopedGrantAntiLaunderingAndIdempotency(t *testing.T) {
	a, p := newPaymentWorld(t)

	productA, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "s315-prod-a", DisplayName: "Product A S315", Ownership: catalog.OwnershipConsumable,
	})
	require.NoError(t, err)
	priceA, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: productA.ID, Key: "once-a-s315", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)},
	})
	require.NoError(t, err)

	productB, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "s315-prod-b", DisplayName: "Product B S315", Ownership: catalog.OwnershipConsumable,
	})
	require.NoError(t, err)
	priceB, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: productB.ID, Key: "once-b-s315", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)},
	})
	require.NoError(t, err)

	for _, key := range []string{"m1-s315", "m2-s315"} {
		_, err = invoke[*billing.Meter](t.Context(), a.alpha, "SetMeter", key, billing.SetMeterParams{
			EventType: key, ValueProperty: "value", Aggregation: catalog.AggregationSum,
		})
		require.NoError(t, err)
	}

	aliceID := customerOf(a.alice)
	bobID := customerOf(a.bob)
	expiry := a.clock.Now().Add(10 * 24 * time.Hour)

	// Part 1: Anti-laundering on checkout void/expiry.
	created, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
		CustomerID: aliceID, Currency: "USD", Amount: decUSD(6_000_000),
		Source: "critical", SourceID: "s315-prod-a-scoped",
		ExpiresAt:            &expiry,
		ApplicableProductIDs: []billing.ProductID{productA.ID},
	}})
	require.NoError(t, err)
	require.Len(t, created, 1)
	original := created[0]

	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
		Lines: []billing.LineParams{{PriceID: priceA.ID}},
	})
	require.Equal(t, http.StatusCreated, status, string(raw))
	session := readCheckout(t, raw)
	require.Equal(t, decUSD(6_000_000), session.CreditedAmount)
	require.Equal(t, decUSD(4_000_000), session.AmountDue)

	pay := billing.PayParams{
		ExpectedTotal: decUSD(4_000_000),
		Payment:       billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242", Decline: "auth"})},
		Reusable:      ptr(false),
	}
	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken,
		pay, map[string]string{"Idempotency-Key": "s315-challenged"})
	require.Equal(t, http.StatusOK, status, string(raw))
	waiting := readCheckout(t, raw)
	require.Equal(t, billing.PaymentIntentRequiresAction, waiting.Payment.Status)

	funds, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, decUSD(0), funds.Balance, "challenged payment froze the product-scoped grant")

	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/expire", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Equal(t, billing.CheckoutSessionExpired, readCheckout(t, raw).Status)

	operations := actionCollectionsOf(t, a.world, "checkout_session_id", session.ID.UUID())
	require.Len(t, operations, 1)
	runToEnd(t, a.world, operations[0].ID, intents.StatusFailedTerminal)

	funds, err = invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", aliceID, billing.GetCreditBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, decUSD(6_000_000), funds.Balance)

	grantsPage, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), a.alpha, "ListCreditGrants", billing.CreditGrantListParams{
		CustomerID: aliceID, Currency: "USD",
	})
	require.NoError(t, err)
	var restored *billing.CreditGrant
	for i := range grantsPage.Items {
		g := &grantsPage.Items[i]
		if g.ID != original.ID && parseUSD(t, g.RemainingAmount) == 6_000_000 {
			restored = g
			break
		}
	}
	require.NotNil(t, restored, "voiding the checkout must return a replacement credit grant")
	require.Equal(t, []billing.ProductID{productA.ID}, restored.ApplicableProductIDs, "returned grant must preserve exact applicable_product_ids")
	require.Empty(t, restored.ApplicableMeterKeys)
	require.Empty(t, restored.ApplicableOrigins)
	require.NotNil(t, restored.ExpiresAt)
	sameInstant(t, expiry.Truncate(time.Microsecond), *restored.ExpiresAt)

	// Confirm the returned grant cannot be laundered onto Product B, while still
	// applying to Product A.
	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
		Lines: []billing.LineParams{{PriceID: priceB.ID}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	var previewB billing.Preview
	require.NoError(t, json.Unmarshal(raw, &previewB))
	require.Equal(t, decUSD(0), previewB.CreditedAmount, "returned product-A grant must not pay for product B")
	require.Equal(t, decUSD(10_000_000), previewB.AmountDue)

	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{
		Lines: []billing.LineParams{{PriceID: priceA.ID}},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	var previewA billing.Preview
	require.NoError(t, json.Unmarshal(raw, &previewA))
	require.Equal(t, decUSD(6_000_000), previewA.CreditedAmount)
	require.Equal(t, decUSD(4_000_000), previewA.AmountDue)

	// Part 2: CreateCreditGrant scope idempotency over HTTP.
	baseReq := billing.CreateCreditGrantParams{
		CustomerID:           bobID,
		Currency:             "USD",
		Amount:               decUSD(10_000_000),
		Source:               "critical",
		SourceID:             "s315-idem-scope",
		ApplicableProductIDs: []billing.ProductID{productB.ID, productA.ID},
		ApplicableMeterKeys:  []string{"m2-s315", "m1-s315"},
		ApplicableOrigins:    []billing.InvoiceOrigin{billing.InvoiceOriginUsage, billing.InvoiceOriginCheckout},
	}
	status, raw = a.request(t, http.MethodPost, "/v1/credit-grants", a.alphaKey.Secret, baseReq)
	require.Equal(t, http.StatusCreated, status, string(raw))
	var initial billing.CreditGrant
	require.NoError(t, json.Unmarshal(raw, &initial))
	require.False(t, initial.Replayed)

	// Reordered identical scopes (with duplicates) must replay cleanly with 200.
	reordered := baseReq
	reordered.ApplicableProductIDs = []billing.ProductID{productA.ID, productB.ID, productA.ID}
	reordered.ApplicableMeterKeys = []string{"m1-s315", "m2-s315", "m1-s315"}
	reordered.ApplicableOrigins = []billing.InvoiceOrigin{billing.InvoiceOriginCheckout, billing.InvoiceOriginUsage}
	status, raw = a.request(t, http.MethodPost, "/v1/credit-grants", a.alphaKey.Secret, reordered)
	require.Equal(t, http.StatusOK, status, string(raw))
	var replayed billing.CreditGrant
	require.NoError(t, json.Unmarshal(raw, &replayed))
	require.True(t, replayed.Replayed)
	require.Equal(t, initial.ID, replayed.ID)
	require.Equal(t, initial.ApplicableProductIDs, replayed.ApplicableProductIDs)
	require.Equal(t, initial.ApplicableMeterKeys, replayed.ApplicableMeterKeys)
	require.Equal(t, initial.ApplicableOrigins, replayed.ApplicableOrigins)

	// Retrying the same source_id with different scopes must fail with 422 idempotency_key_reused.
	diffProducts := baseReq
	diffProducts.ApplicableProductIDs = []billing.ProductID{productA.ID}

	diffMeters := baseReq
	diffMeters.ApplicableMeterKeys = []string{"m1-s315"}

	diffOrigins := baseReq
	diffOrigins.ApplicableOrigins = []billing.InvoiceOrigin{billing.InvoiceOriginUsage}

	unrestricted := baseReq
	unrestricted.ApplicableProductIDs = nil
	unrestricted.ApplicableMeterKeys = nil
	unrestricted.ApplicableOrigins = nil

	for name, mismatch := range map[string]billing.CreateCreditGrantParams{
		"different-products": diffProducts,
		"different-meters":   diffMeters,
		"different-origins":  diffOrigins,
		"unrestricted":       unrestricted,
	} {
		status, raw = a.request(t, http.MethodPost, "/v1/credit-grants", a.alphaKey.Secret, mismatch)
		require.Equal(t, http.StatusUnprocessableEntity, status, "%s: %s", name, string(raw))
		var refusal struct {
			Error billing.ErrorDetails `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &refusal), "%s: %s", name, string(raw))
		require.Equal(t, billing.CodeIdempotencyKeyReused, refusal.Error.Code, "%s", name)
	}
}
