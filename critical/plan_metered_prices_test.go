//go:build integration

package critical_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/nmimock"
)

// A metered price belongs to a product. One on a product in a tier group (a
// plan) rates the usage of the plan's holders, at the plan held when the
// usage occurred; the meter's one price on a product outside any (its
// default) rates every other customer's. The catalog refuses prices a
// customer could hold two of on one meter.
func TestPlanMeteredPrices(t *testing.T) {
	t.Run("OR-J24-S135/basic-and-pro-on-one-meter-bill-their-own-rates", planRates)
	t.Run("OR-J24-S136/a-mid-period-upgrade-splits-the-period-at-the-change", planUpgradeSplit)
	t.Run("OR-J24-S137/a-customer-with-no-plan-price-uses-the-meters-default", planDefault)
	t.Run("OR-J05-S35/a-declaration-a-customer-could-hold-two-prices-of-one-meter-under-is-refused", planOverlapRefused)
	t.Run("OR-J24-S152/a-plan-change-judges-each-plans-usage-at-the-amount-held-when-used-and-rates-it-on-its-own-tiers-whenever-it-posts", planChangeOwnTerms)
	t.Run("OR-J24-S153/a-customer-whose-plan-lapsed-or-was-revoked-is-refused-on-a-meter-only-plans-price", planOnlyRefused)
	t.Run("OR-J05-S36/a-document-renaming-a-tier-group-and-swapping-its-ranks-applies", planGroupRenamed)
	t.Run("OR-J24-S246/imported-access-history-does-not-affect-usage-rating-or-allowance-levels", planImportedHistoryIgnored)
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
	return meterTerms(t, client, product, catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(amount), DivideBy: 1}}})
}

// meterTerms prices compute on a product with terms.
func meterTerms(t *testing.T, client *openrails.Client, product billing.ProductID, terms catalog.MeteredTerms) (billing.PriceID, error) {
	t.Helper()
	price, err := invoke[*billing.Price](t.Context(), client, "CreatePrice", billing.CreatePriceParams{ProductID: product, Key: "compute", Kind: catalog.PriceMetered, Currency: "USD",
		Metered: &catalog.MeteredPrice{Meter: "compute", MeteredTerms: terms}})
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
	_, err := client.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product, Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("plan-"+customer.String()))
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
		return billing.ViewParams{CustomerID: customer, Invoker: customer.String(), Currency: "USD", EventType: ptr("compute")}
	}
	views := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(), Views: []billing.ViewParams{view(onBasic), view(onPro)}})
	priced := map[billing.CustomerID][]billing.PriceID{}
	for _, p := range views.Pricing {
		for _, card := range p.MeteredPrices {
			priced[p.CustomerID] = append(priced[p.CustomerID], card.PriceID)
		}
	}
	same(t, map[billing.CustomerID][]billing.PriceID{onBasic: {basicRate}, onPro: {proRate}}, priced)

	month, _ := monthOf(w.clock.Now())
	settleUsage(t, w.alpha, newStream(), usageInput(onBasic, "on-basic", 5), usageInput(onPro, "on-pro", 5))

	fleet := quietFleet(t, w)
	nextDay(w)
	postDays(t, fleet)
	same(t, []meteredLine{{meter: "compute", price: basicRate, period: month, quantity: qty("5"), amount: 500}}, computeLines(t, w.alpha, onBasic), "Basic's rate")
	same(t, []meteredLine{{meter: "compute", price: proRate, period: month, quantity: qty("5"), amount: 300}}, computeLines(t, w.alpha, onPro), "Pro's rate")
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
	settleUsage(t, a.alpha, stream, usageInput(alice, "on-basic", 2))

	a.clock.Advance(time.Hour)
	upgradedAt := a.clock.Now()
	upgradeAs(t, a, a.aliceToken, sub.ID, proPlan, "metered-upgrade")
	a.clock.Advance(time.Hour)
	late := usageInput(alice, "late-on-basic", 1)
	late.Timestamp = upgradedAt.Add(-30 * time.Minute)
	settleUsage(t, a.alpha, stream, usageInput(alice, "on-pro", 3), late)

	fleet := quietFleet(t, a.world)
	nextDay(a.world)
	postDays(t, fleet)
	same(t, []meteredLine{{meter: "compute", price: proRate, period: month, quantity: qty("3"), amount: 180},
		{meter: "compute", price: basicRate, period: month, quantity: qty("3"), amount: 300}}, computeLines(t, a.alpha, alice),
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
	settleUsage(t, w.alpha, newStream(), usageInput(onBasic, "basic", 4), usageInput(onFree, "free", 4), usageInput(nobody, "nobody", 4))

	fleet := quietFleet(t, w)
	nextDay(w)
	postDays(t, fleet)
	same(t, []meteredLine{{meter: "compute", price: basicRate, period: month, quantity: qty("4"), amount: 400}}, computeLines(t, w.alpha, onBasic), "Basic's plan price")
	for name, customer := range map[string]billing.CustomerID{"a plan without a compute price": onFree, "no plan": nobody} {
		same(t, []meteredLine{{meter: "compute", price: fallback, period: month, quantity: qty("4"), amount: 600}}, computeLines(t, w.alpha, customer), name)
	}
}

// The catalog refuses what would let one customer hold two metered prices of
// compute: a second product outside any tier group, a plan of another tier
// group, a plan at a rank its group already prices compute at, a product
// moved out of its group beside the default, and a document leaving two
// defaults, refused whole. A plan at its own rank of the one group applies.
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

	// Establish rating history, then check that the overlap still takes precedence.
	customer := billing.CustomerID(uuid.New())
	fund(t, w.alpha, customer, "funded-overlap-check", 10_000)
	settleUsage(t, w.alpha, newStream(), usageInput(customer, "before-overlap", 1))
	team := productByKey(t, w.alpha, "team")
	past := w.clock.Now().Add(-time.Hour).Truncate(time.Microsecond)
	_, err = w.alpha.Catalog().CreatePrice(t.Context(), billing.CreatePriceParams{
		ProductID: team.ID, Key: "compute", Kind: catalog.PriceMetered, Currency: "USD", EffectiveFrom: &past,
		Metered: &catalog.MeteredPrice{Meter: "compute", MeteredTerms: catalog.MeteredTerms{
			Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(70)}},
		}},
	})
	requireCode(t, err, billing.CodeMeteredPriceOverlap)

	// A document leaving a second default is refused whole: nothing applies.
	doc := catalogFile(t, `schema_version: 1
products:
  team:
    display_name: team
    prices:
      compute: {kind: metered, currency: USD, metered: {meter: compute, pricing: {model: per_unit, per_unit: {unit_amount: '0.00007 USD'}}}}
`)
	_, err = declare(t, w.alpha, doc)
	refusal := requireCode(t, err, billing.CodeMeteredPriceOverlap)
	require.Contains(t, refusal.Message, `both price meter "compute"`)
	for _, price := range collect(t, w.alpha.Catalog().ListPrices(t.Context(), billing.PriceListParams{ProductKey: "team", Key: "compute"})) {
		require.True(t, price.Archived, "the refused document applied nothing: %s", price.ID)
	}
}

// Basic includes 100 units of compute a billing period and Pro 1000, each
// plan pricing its own usage. 150 used on Basic are judged at Basic's 100,
// so 50 bill at Basic's rate; from the upgrade the period includes 1000, of
// which its 150 used leave 850, so 850 of Pro's 1700 bill on Pro's tiers.
// One customer's usage is folded and billed before the upgrade and after it,
// the other's only at the period's end: both bill the same.
func planChangeOwnTerms(t *testing.T) {
	w := newWorld(t, calendarMonthsAtMonthEnd)
	computeMeter(t, w.alpha)
	basic, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "basic", DisplayName: "basic", TierGroup: ptr("plans"), TierRank: 1,
		Entitlements: []string{"basic"}})
	require.NoError(t, err)
	pro, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "pro", DisplayName: "pro", TierGroup: ptr("plans"), TierRank: 2,
		Entitlements: []string{"pro"}})
	require.NoError(t, err)
	proRate, err := meterTerms(t, w.alpha, pro.ID, catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelTiered,
		Tiered: &catalog.TieredPrice{Mode: catalog.TierModeGraduated, Tiers: []catalog.RateTier{{UpTo: ptr(decQty(500 * catalog.Unit)), UnitAmount: decUSD(60)}, {UnitAmount: decUSD(40)}}}}})
	require.NoError(t, err)
	basicRate, err := meterTerms(t, w.alpha, basic.ID, catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(100), DivideBy: 1}}})
	require.NoError(t, err)
	_, err = invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "included-compute", billing.SetAllowanceParams{Meter: "compute", Amount: "0",
		Overage: catalog.OverageCharge, UsagePeriod: &catalog.UsagePeriod{Interval: catalog.BillingPeriodInterval},
		Levels: []catalog.AllowanceLevel{{Entitlement: "basic", Amount: "100"}, {Entitlement: "pro", Amount: "1000"}}})
	require.NoError(t, err)
	fleet := quietFleet(t, w)
	month, _ := monthOf(w.clock.Now())
	billed, atEnd := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
	customers := []billing.CustomerID{billed, atEnd}
	onBasic := map[billing.CustomerID]billing.EntitlementGrantID{}
	for _, c := range customers {
		fund(t, w.alpha, c, "funded-"+c.String(), 1_000_000)
		granted, err := w.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: c, ProductID: basic.ID, Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("basic-"+c.String()))
		require.NoError(t, err)
		onBasic[c] = granted[0].ID
	}
	stream := newStream()
	settleUsage(t, w.alpha, stream, usageInput(billed, "billed-on-basic", 150), usageInput(atEnd, "at-end-on-basic", 150))
	for _, c := range customers {
		require.Equal(t, decQty(-50*catalog.Unit), customerAllowance(t, w.alpha, c, "included-compute").Remaining, "Basic's hundred, 50 past it")
	}
	runRegistered(t, fleet, "openrails.allowance_folds", 1)
	billNow(t, w, billed, "USD")

	w.clock.Advance(time.Hour)
	for _, c := range customers {
		{
			_, err := w.alpha.Entitlements().Revoke(t.Context(), onBasic[c], billing.RevokeEntitlementGrantParams{Reason: "moves to Pro"})
			require.NoError(t, err)
		}
		_, err = w.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: c, ProductID: pro.ID, Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("pro-"+c.String()))
		require.NoError(t, err)
	}
	w.clock.Advance(time.Minute)
	settleUsage(t, w.alpha, stream, usageInput(billed, "billed-on-pro", 1700), usageInput(atEnd, "at-end-on-pro", 1700))
	runRegistered(t, fleet, "openrails.allowance_folds", 1)
	billNow(t, w, billed, "USD")

	nextDay(w)
	postDays(t, fleet)
	for _, c := range customers {
		same(t, []meteredLine{{meter: "compute", price: basicRate, period: month, quantity: qty("50"), amount: 5_000},
			{meter: "compute", price: proRate, period: month, quantity: qty("850"), amount: 44_000}}, billedComputeLines(t, w.alpha, c),
			"each plan's usage is judged at the amount held when it was used, and bills on its own tiers")
	}
}

// billedComputeLines are a customer's metered lines over all its usage
// invoices, each price's and period's summed, cheapest first.
func billedComputeLines(t *testing.T, client *openrails.Client, customer billing.CustomerID) []meteredLine {
	t.Helper()
	var out []meteredLine
	for _, invoice := range periodUsageInvoices(t, client, customer) {
		for _, l := range meteredLines(t, invoice) {
			i := slices.IndexFunc(out, func(o meteredLine) bool { return o.meter == l.meter && o.price == l.price && o.period.Equal(l.period) })
			if i < 0 {
				out = append(out, l)
				continue
			}
			out[i].quantity, out[i].amount = out[i].quantity+l.quantity, out[i].amount+l.amount
		}
	}
	return sortedLines(out)
}

// Only Basic prices compute: it has no default. A customer whose Basic grant
// lapsed, and one whose grant was revoked, are refused usage_not_priced, and
// a gate's view prices neither as free; Basic's holder is still priced.
func planOnlyRefused(t *testing.T) {
	w := newWorld(t)
	computeMeter(t, w.alpha)
	basic, basicRate := meteredProduct(t, w.alpha, "basic", "plans", 1, 100)
	holder := planHolder(t, w.alpha, basic.ID)
	lapsed, revoked := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
	fund(t, w.alpha, lapsed, "funded-lapsed", 10_000)
	fund(t, w.alpha, revoked, "funded-revoked", 10_000)
	_, err := w.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: lapsed, ProductID: basic.ID, Hours: ptr(1), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("lapsing"))
	require.NoError(t, err)
	grants, err := w.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: revoked, ProductID: basic.ID, Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("revoked"))
	require.NoError(t, err)
	settleUsage(t, w.alpha, newStream(), usageInput(lapsed, "lapsed-held", 1), usageInput(revoked, "revoked-held", 1), usageInput(holder, "holder-held", 1))

	{
		_, err := w.alpha.Entitlements().Revoke(t.Context(), grants[0].ID, billing.RevokeEntitlementGrantParams{Reason: "plan canceled"})
		require.NoError(t, err)
	}
	w.clock.Advance(2 * time.Hour)
	view := func(customer billing.CustomerID) billing.ViewParams {
		return billing.ViewParams{CustomerID: customer, Invoker: customer.String(), Currency: "USD", EventType: ptr("compute")}
	}
	out := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(),
		Events: []billing.UsageEvent{usageInput(lapsed, "lapsed", 1), usageInput(revoked, "revoked", 1), usageInput(holder, "holder", 1)},
		Views:  []billing.ViewParams{view(lapsed), view(holder)}})
	for i := range 2 {
		require.Equal(t, billing.CodeUsageNotPriced, refusedItem(t, out, i).Error.Code, "event %d", i)
	}
	require.Len(t, out.Refused, 2, "the holder's event is priced")
	for _, p := range out.Pricing {
		var prices []billing.PriceID
		for _, card := range p.MeteredPrices {
			prices = append(prices, card.PriceID)
		}
		switch p.CustomerID {
		case lapsed:
			require.False(t, p.Unpriced, "a lapsed plan's meter is not free")
			require.Empty(t, prices)
		case holder:
			require.Equal(t, []billing.PriceID{basicRate}, prices)
		}
	}
}

// Basic and Pro price compute in tier group plans at ranks 1 and 2. One
// document renames the group tiers and swaps the ranks: no state between its
// products' writes counts, only the catalog it leaves.
func planGroupRenamed(t *testing.T) {
	w := newWorld(t)
	file := func(group string, basicRank, proRank int) *catalog.Application {
		plan := func(key string, rank int, amount string) string {
			return fmt.Sprintf("  %s:\n    display_name: %s\n    tier_group: %s\n    tier_rank: %d\n    prices:\n      compute: {kind: metered, currency: USD, metered: {meter: compute, pricing: {model: per_unit, per_unit: {unit_amount: '%s'}}}}\n",
				key, key, group, rank, amount)
		}
		return catalogFile(t, "schema_version: 1\nmeters:\n  compute: {event_type: compute, value_property: units, aggregation: sum}\nproducts:\n"+
			plan("basic", basicRank, "0.0001 USD")+plan("pro", proRank, "0.00006 USD"))
	}
	receipt, err := declare(t, w.alpha, file("plans", 1, 2))
	require.NoError(t, err)
	require.Empty(t, receipt.Failed)

	receipt, err = declare(t, w.alpha, file("tiers", 2, 1))
	require.NoError(t, err)
	require.Empty(t, receipt.Failed)
	for key, rank := range map[string]int{"basic": 2, "pro": 1} {
		product := productByKey(t, w.alpha, key)
		require.Equal(t, ptr("tiers"), product.TierGroup, key)
		require.Equal(t, rank, product.TierRank, key)
		require.False(t, priceByKey(t, w.alpha, key, "compute").Archived, key)
	}
}

// Closed historical access windows landed from a legacy book import never
// rate usage under their product's plan price and never elevate allowance
// levels, while provisional book grace for an active imported subscription
// continues to grant both.
func planImportedHistoryIgnored(t *testing.T) {
	a, p := newNMIWorld(t, calendarMonthsAtMonthEnd)
	p.core.AddPlan(nmimock.Plan{ID: "weekly", Name: "Weekly", Amount: "10.00", Days: 7})
	require.NoError(t, p.persist(t.Context()))

	computeMeter(t, a.alpha)
	_, fallback := meteredProduct(t, a.alpha, "payg", "", 0, 150)
	pro, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "pro", DisplayName: "Pro", TierGroup: ptr("plans"), TierRank: 2, Entitlements: []string{"pro"},
	})
	require.NoError(t, err)
	proRate, err := meterPrice(t, a.alpha, pro.ID, 60)
	require.NoError(t, err)
	proWeekly, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{
		ProductID: pro.ID, Key: "pro-weekly", PSP: "nmi", PlanID: "weekly", Currency: "USD",
	})
	require.NoError(t, err)
	_, err = invoke[*billing.Allowance](t.Context(), a.alpha, "SetAllowance", "compute-weekly", billing.SetAllowanceParams{
		Meter:       "compute",
		Amount:      "10",
		Overage:     catalog.OverageCharge,
		UsagePeriod: &catalog.UsagePeriod{Interval: "1 week"},
		Levels:      []catalog.AllowanceLevel{{Entitlement: "pro", Amount: "100"}},
	})
	require.NoError(t, err)

	base := a.clock.Now().UTC()
	histStart := base.Add(time.Hour)
	asOfProvisional := base.Add(2 * time.Hour)
	eventAt := base.Add(3 * time.Hour)
	histEnd := base.Add(5 * time.Hour)
	a.clock.Advance(6 * time.Hour)
	importNow := a.clock.Now().UTC()

	histOnly := billing.CustomerID(uuid.New())
	livePro := billing.CustomerID(uuid.New())
	fund(t, a.alpha, histOnly, "funded-hist-only", 100_000)
	fund(t, a.alpha, livePro, "funded-live-pro", 100_000)

	// Land an active imported subscription first so its provisional grace
	// anchors at asOfProvisional (before eventAt).
	resLive, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
		AsOf:       asOfProvisional,
		DefaultPSP: billing.PSPRef{Key: "nmi"},
		Subscriptions: []billing.DeclaredSubscription{{
			SourceID:           "sub-live-pro",
			Customer:           livePro,
			Price:              proWeekly.ID,
			Rail:               billing.RailNMI,
			RailSubscriptionID: "sched-live-pro",
		}},
	})
	require.NoError(t, err)
	require.Empty(t, resLive.Blocked, "%v", resLive.Reasons)

	// Land an ended subscription with a closed historical access window
	// spanning [histStart, histEnd], which covers eventAt.
	resHist, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
		AsOf:       importNow,
		DefaultPSP: billing.PSPRef{Key: "nmi"},
		Subscriptions: []billing.DeclaredSubscription{{
			SourceID:           "sub-hist-only",
			Customer:           histOnly,
			Price:              proWeekly.ID,
			Rail:               billing.RailNMI,
			RailSubscriptionID: "sched-hist-only",
			StartedAt:          &histStart,
			End:                &billing.DeclaredEnd{At: histEnd, EndReason: billing.EndReasonUser},
			History:            []billing.DeclaredAccessWindow{{StartsAt: histStart, EndsAt: histEnd}},
		}},
	})
	require.NoError(t, err)
	require.Empty(t, resHist.Blocked, "%v", resHist.Reasons)

	// Point-in-time allowance level lookup at eventAt ignores the closed
	// historical grace window while honoring live provisional grace.
	q := internalengine.Graph(a.engine).Runtime.DB.Gen(t.Context())
	entitled, err := allowances.LoadEntitled(t.Context(), q, a.alpha.MerchantID().UUID(), eventAt, []uuid.UUID{histOnly.UUID(), livePro.UUID()})
	require.NoError(t, err)
	require.False(t, entitled[histOnly.UUID()].Entitlements["pro"], "closed historical grace must not grant allowance level entitlements")
	require.True(t, entitled[livePro.UUID()].Entitlements["pro"], "provisional book grace must grant allowance level entitlements")

	// Back-dated usage at eventAt falls inside both windows:
	// - histOnly used 20 units: default allowance (10) leaves 10 units billed at fallback (150/unit = 1500).
	// - livePro used 110 units: pro allowance (100) leaves 10 units billed at proRate (60/unit = 600).
	histUse := usageInput(histOnly, "hist-use", 20)
	histUse.Timestamp = eventAt
	liveUse := usageInput(livePro, "live-use", 110)
	liveUse.Timestamp = eventAt
	settleUsage(t, a.alpha, newStream(), histUse, liveUse)

	month, _ := monthOf(eventAt)
	fleet := quietFleet(t, a.world)
	nextDay(a.world)
	postDays(t, fleet)
	same(t, []meteredLine{{meter: "compute", price: fallback, period: month, quantity: qty("10"), amount: 1500}},
		computeLines(t, a.alpha, histOnly), "closed historical grace must not rate at Pro or apply Pro allowance")
	same(t, []meteredLine{{meter: "compute", price: proRate, period: month, quantity: qty("10"), amount: 600}},
		computeLines(t, a.alpha, livePro), "live provisional grace still rates at Pro and applies Pro allowance")
}
