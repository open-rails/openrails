//go:build integration

package critical_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// A metered price belongs to a product. One on a product in a tier group (a
// plan) rates the usage of the plan's holders, at the plan held when the
// usage occurred; the meter's one price on a product outside any (its
// default) rates every other customer's. The catalog refuses prices a
// customer could hold two of on one meter.
func TestPlanMeteredPrices(t *testing.T) {
	t.Run("OR-J24-S127/basic-and-pro-on-one-meter-bill-their-own-rates", planRates)
	t.Run("OR-J24-S128/a-mid-period-upgrade-splits-the-period-at-the-change", planUpgradeSplit)
	t.Run("OR-J24-S129/a-customer-with-no-plan-price-uses-the-meters-default", planDefault)
	t.Run("OR-J05-S35/a-declaration-a-customer-could-hold-two-prices-of-one-meter-under-is-refused", planOverlapRefused)
}

// computeMeter declares the compute meter, summing units.
func computeMeter(t *testing.T, client *openrails.Client) {
	t.Helper()
	_, err := invoke[*billing.Meter](t.Context(), client, "SetMeter", "compute", billing.SetMeterParams{EventType: "compute", ValueProperty: "units", Aggregation: catalog.AggregationSum})
	require.NoError(t, err)
}

// meteredProduct is a product, in tierGroup at rank when tierGroup is set,
// that prices compute at amount a unit.
func meteredProduct(t *testing.T, client *openrails.Client, key, tierGroup string, rank int, amount int64) (*billing.Product, billing.PriceID) {
	t.Helper()
	params := billing.CreateProductParams{Key: key, DisplayName: key, TierRank: rank}
	if tierGroup != "" {
		params.TierGroup = &tierGroup
	}
	product, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", params)
	require.NoError(t, err)
	price, err := meterPrice(t, client, product.ID, amount)
	require.NoError(t, err)
	return product, price
}

// meterPrice prices compute on a product at amount a unit.
func meterPrice(t *testing.T, client *openrails.Client, product billing.ProductID, amount int64) (billing.PriceID, error) {
	t.Helper()
	price, err := invoke[*billing.Price](t.Context(), client, "CreatePrice", billing.CreatePriceParams{ProductID: product, Key: "compute", Kind: catalog.PriceMetered, Currency: "USD",
		Metered: &catalog.MeteredPrice{Meter: "compute", MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: amount, DivideBy: 1}}}}})
	if err != nil {
		return "", err
	}
	return price.ID, nil
}

// planHolder is a funded customer holding product from now on.
func planHolder(t *testing.T, client *openrails.Client, product billing.ProductID) billing.CustomerID {
	t.Helper()
	customer := billing.CustomerID(uuid.New())
	fund(t, client, customer, "funded-"+customer.String(), 10_000)
	_, err := client.Access().Grant(t.Context(), "plan-"+customer.String(), []billing.CreateProductAccessParams{{CustomerID: customer, ProductID: product, Reason: billing.GrantReasonComp}})
	require.NoError(t, err)
	return customer
}

// computeLines are the metered lines of a customer's one usage invoice.
func computeLines(t *testing.T, client *openrails.Client, customer billing.CustomerID) []meteredLine {
	t.Helper()
	invoices := periodUsageInvoices(t, client, customer)
	require.Len(t, invoices, 1)
	return sortedLines(meteredLines(t, invoices[0]))
}

// Basic and Pro are plans of one tier group pricing compute at 100 and 60 a
// unit: a gate prices each holder at its plan, and five units of each
// holder's bill at its own plan's rate.
func planRates(t *testing.T) {
	w := newWorld(t, calendarMonthsAtMonthEnd)
	computeMeter(t, w.alpha)
	basic, basicRate := meteredProduct(t, w.alpha, "basic", "plans", 1, 100)
	pro, proRate := meteredProduct(t, w.alpha, "pro", "plans", 2, 60)
	onBasic, onPro := planHolder(t, w.alpha, basic.ID), planHolder(t, w.alpha, pro.ID)

	// A gate's views price each holder at its own plan.
	view := func(customer billing.CustomerID) billing.ViewParams {
		return billing.ViewParams{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD", EventType: ptr("compute")}
	}
	views := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{view(onBasic), view(onPro)}})
	priced := map[billing.CustomerID][]billing.PriceID{}
	for _, p := range views.Pricing {
		for _, card := range p.MeteredPrices {
			priced[p.CustomerID] = append(priced[p.CustomerID], card.PriceID)
		}
	}
	same(t, map[billing.CustomerID][]billing.PriceID{onBasic: {basicRate}, onPro: {proRate}}, priced)

	month, _ := monthOf(w.clock.Now())
	settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(onBasic, "on-basic", 5), usageInput(onPro, "on-pro", 5))...)

	fleet := startFleet(t, w)
	nextDay(w)
	postDays(t, fleet)
	same(t, []meteredLine{{meter: "compute", price: basicRate, period: month, quantity: 5, amount: 500}}, computeLines(t, w.alpha, onBasic), "Basic's rate")
	same(t, []meteredLine{{meter: "compute", price: proRate, period: month, quantity: 5, amount: 300}}, computeLines(t, w.alpha, onPro), "Pro's rate")
}

// Alice buys Basic, uses 2 units, upgrades to Pro an hour later and uses 3
// more; a unit reported after the upgrade but used before it is Basic's.
// The period's invoice bills each side of the change at its plan's rate.
func planUpgradeSplit(t *testing.T) {
	a, p := newPaymentWorld(t, calendarMonthsAtMonthEnd)
	basicPlan, proPlan := tierPlans(t, a, 720)
	computeMeter(t, a.alpha)
	basicRate, err := meterPrice(t, a.alpha, productByKey(t, a.alpha, "basic").ID, 100)
	require.NoError(t, err)
	proRate, err := meterPrice(t, a.alpha, productByKey(t, a.alpha, "pro").ID, 60)
	require.NoError(t, err)
	alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
	month, _ := monthOf(a.clock.Now())
	sub := buyAs(t, a, p, a.aliceToken, basicPlan, 10_000_000, "metered-basic")
	fund(t, a.alpha, alice, "funded-alice", 10_000)
	stream := newStream()
	settleUsage(t, a.alpha, stream, numbered(1, usageInput(alice, "on-basic", 2))...)

	a.clock.Advance(time.Hour)
	upgradedAt := a.clock.Now()
	upgradeAs(t, a, a.aliceToken, sub.ID, proPlan, "metered-upgrade")
	a.clock.Advance(time.Hour)
	late := usageInput(alice, "late-on-basic", 1)
	late.OccurredAt = upgradedAt.Add(-30 * time.Minute)
	settleUsage(t, a.alpha, stream, numbered(2, usageInput(alice, "on-pro", 3), late)...)

	fleet := startFleet(t, a.world)
	nextDay(a.world)
	postDays(t, fleet)
	same(t, []meteredLine{{meter: "compute", price: proRate, period: month, quantity: 3, amount: 180},
		{meter: "compute", price: basicRate, period: month, quantity: 3, amount: 300}}, computeLines(t, a.alpha, alice),
		"the usage before the upgrade at Basic's rate, after it at Pro's")
}

// Pay-as-you-go, a product in no tier group, prices compute at 150 a unit:
// the meter's default. A customer holding no plan, and one holding a plan
// that does not price compute, bill at it; Basic's holder at Basic's 100.
func planDefault(t *testing.T) {
	w := newWorld(t, calendarMonthsAtMonthEnd)
	computeMeter(t, w.alpha)
	_, fallback := meteredProduct(t, w.alpha, "payg", "", 0, 150)
	basic, basicRate := meteredProduct(t, w.alpha, "basic", "plans", 1, 100)
	free, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "free", DisplayName: "free", TierGroup: ptr("plans"), TierRank: 0})
	require.NoError(t, err)
	onBasic, onFree := planHolder(t, w.alpha, basic.ID), planHolder(t, w.alpha, free.ID)
	meter, err := invoke[*billing.Meter](t.Context(), w.alpha, "GetMeter", "compute")
	require.NoError(t, err)
	same(t, &fallback, meter.PriceID, "the meter's default")
	same(t, []billing.PriceID{basicRate}, meter.PlanPriceIDs, "its plans' prices")
	nobody := billing.CustomerID(uuid.New())
	fund(t, w.alpha, nobody, "funded-nobody", 10_000)
	month, _ := monthOf(w.clock.Now())
	settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(onBasic, "basic", 4), usageInput(onFree, "free", 4), usageInput(nobody, "nobody", 4))...)

	fleet := startFleet(t, w)
	nextDay(w)
	postDays(t, fleet)
	same(t, []meteredLine{{meter: "compute", price: basicRate, period: month, quantity: 4, amount: 400}}, computeLines(t, w.alpha, onBasic), "Basic's plan price")
	for name, customer := range map[string]billing.CustomerID{"a plan without a compute price": onFree, "no plan": nobody} {
		same(t, []meteredLine{{meter: "compute", price: fallback, period: month, quantity: 4, amount: 600}}, computeLines(t, w.alpha, customer), name)
	}
}

// The catalog refuses what would let one customer hold two metered prices of
// compute: a second product outside any tier group, a plan of another tier
// group, a plan at a rank its group already prices compute at, a product
// moved out of its group beside the default, and a document declaring two
// defaults. A plan at its own rank of the one group applies.
func planOverlapRefused(t *testing.T) {
	w := newWorld(t)
	computeMeter(t, w.alpha)
	meteredProduct(t, w.alpha, "payg", "", 0, 150)
	meteredProduct(t, w.alpha, "basic", "plans", 1, 100)
	for _, refused := range []billing.CreateProductParams{
		{Key: "team", DisplayName: "team"},
		{Key: "addon", DisplayName: "addon", TierGroup: ptr("extras"), TierRank: 1},
		{Key: "pro-twin", DisplayName: "pro-twin", TierGroup: ptr("plans"), TierRank: 1},
	} {
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", refused)
		require.NoError(t, err)
		_, err = meterPrice(t, w.alpha, product.ID, 80)
		requireCode(t, err, billing.CodeMeteredPriceOverlap)
	}
	pro, _ := meteredProduct(t, w.alpha, "pro", "plans", 2, 60)

	// Moving Pro out of its group would make it a second default.
	_, err := invoke[*billing.Product](t.Context(), w.alpha, "UpdateProduct", pro.ID, billing.UpdateProductParams{TierGroup: catalog.Null[string]()})
	requireCode(t, err, billing.CodeMeteredPriceOverlap)
	require.Equal(t, ptr("plans"), productByKey(t, w.alpha, "pro").TierGroup)

	// A document declaring a second default fails that price alone.
	doc := catalogFile(t, `schema_version: 1
products:
  team:
    display_name: team
    prices:
      compute: {kind: metered, currency: USD, metered: {meter: compute, pricing: {model: per_unit, per_unit: {unit_amount: '70'}}}}
`)
	receipt, err := declare(t, w.alpha, doc)
	requireCode(t, err, billing.CodeCatalogApplyFailed)
	require.Len(t, receipt.Failed, 1, fmt.Sprintf("%+v", receipt.Failed))
	require.Equal(t, billing.CatalogObjectPrice, receipt.Failed[0].Object)
	require.Equal(t, "compute", receipt.Failed[0].Key)
	require.Equal(t, ptr("team"), receipt.Failed[0].ProductKey)
	require.Contains(t, receipt.Failed[0].Message, `both price meter "compute"`)
}
