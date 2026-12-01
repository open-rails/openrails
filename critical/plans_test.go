//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/authtest"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

// The Plans section: how customers already paying move between plans and
// products, for a merchant selling more than one recurring plan.
func TestPlans(t *testing.T) {
	t.Run("OR-J53-S40/existing-customers-upgrades-less-downgrades-are-net-expansion-new-and-returning-customers-none", netExpansion)
	t.Run("OR-J53-S41/an-opening-beside-a-customers-known-subscription-is-no-expansion", openingIsNoExpansion)
	t.Run("OR-J38-S61/console-plans-section-reads-net-expansion-with-its-change-and-info", consolePlans)
}

// tierPlans is a tier group of two products, Basic ($10 MRR, rank 1) and
// Pro ($25 MRR, rank 2), each with one price billed every hours: a month
// (720) or a year (8760).
func tierPlans(t *testing.T, a *authorityWorld, hours int) (basic, pro billing.PriceID) {
	t.Helper()
	months := map[int]int64{720: 1, 8760: 12}[hours]
	require.NotZero(t, months)
	plan := func(key string, rank int, mrr int64) billing.PriceID {
		product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: key, DisplayName: key, TierGroup: ptr("level"), TierRank: rank, Entitlements: []string{"level:" + key}})
		require.NoError(t, err)
		price, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: product.ID, Key: key + "-plan", UnitAmount: mrr * months, Currency: "USD",
			BillingIntervalHours: ptr(hours), AccessDurationHours: ptr(hours)})
		require.NoError(t, err)
		return price.ID
	}
	return plan("basic", 1, 10_000_000), plan("pro", 2, 25_000_000)
}

// upgradeAs is the customer signed in with token moving sub to price now.
func upgradeAs(t *testing.T, a *authorityWorld, token string, sub billing.SubscriptionID, price billing.PriceID, key string) {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.String()+"/change", token, map[string]any{"price_id": price},
		map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusOK, status, string(raw))
	var changed billing.SubscriptionChange
	require.NoError(t, json.Unmarshal(raw, &changed))
	require.Equal(t, "succeeded", changed.Status, string(raw))
}

// sumOf is a measure's total over a result's rows: no row is none.
func sumOf(t *testing.T, rows []map[string]any, measure string) int64 {
	t.Helper()
	var n int64
	for _, row := range rows {
		n += whole(t, row[measure])
	}
	return n
}

// Basic is $10 a month and Pro $25, two products of one tier group. Alice
// (Basic), Bob, Carol and Fay (Pro) pay from day 0 and Dave (Basic) until
// the merchant ends him on day 1. From day 5: Alice upgrades to Pro on day
// 10; the merchant moves Bob and Carol down to Basic at their renewal, day
// 30; Erin is new on day 12 and upgrades on day 13; Dave comes back on day
// 14 and upgrades on day 15. To day 20 net expansion is Alice's $15; to day
// 30 it is her $15 less Bob's and Carol's, -$15: of the opening base's $85,
// nrr less its churn. Erin's and Dave's upgrades are none of it (by day each
// day has its own base, and they were paying as theirs began). The tier
// group reads as one product, as nrr does: the whole; each product apart
// has none. The plan movement matrix reads Basic to Pro for all
// of Basic's one and Pro to Basic for two of Pro's three. Erin is the one
// new customer, on Basic: her $10 is the entry ARPA (Dave came back). Alice,
// Erin and Dave first upgraded 10, 1 and 15 days after they first paid: the
// median is 10. The Plans section shows once a second plan exists, its tiles
// reading the same.
func netExpansion(t *testing.T) {
	day := 24 * time.Hour
	a, p := newPaymentWorld(t, func(w *world) { w.clock.Advance(-45 * day) })
	t0 := a.clock.Now()
	plans := func() []string {
		t.Helper()
		board, err := a.alpha.GetDashboard(t.Context())
		require.NoError(t, err)
		var ids []string
		for _, w := range board.Widgets {
			if w.ID == "section-plans" || strings.HasPrefix(w.ID, "kpi-net-expansion") || w.ID == "kpi-entry-arpa" || w.ID == "kpi-first-upgrade" ||
				w.ID == "plan-moves" || w.ID == "entry-plans" || w.ID == "net-expansion" {
				ids = append(ids, w.ID)
			}
		}
		return ids
	}
	basicProduct, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "solo", DisplayName: "Solo", Entitlements: []string{"solo:paid"}})
	require.NoError(t, err)
	_, err = a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: basicProduct.ID, Key: "solo-monthly", UnitAmount: 10_000_000, Currency: "USD",
		BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)})
	require.NoError(t, err)
	_, err = a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: basicProduct.ID, Key: "solo-once", UnitAmount: 10_000_000, Currency: "USD"})
	require.NoError(t, err)
	require.Empty(t, plans(), "one recurring plan and a one-off price: no Plans section")

	basic, pro := tierPlans(t, a, 720)
	require.Equal(t, []string{"section-plans", "kpi-net-expansion", "kpi-net-expansion-rate", "kpi-entry-arpa", "kpi-first-upgrade", "plan-moves", "entry-plans", "net-expansion"}, plans())
	token := func() string { return signIn(t, a.auth, authtest.NewUser(t, a.auth)).AccessToken }
	carolToken, daveToken, erinToken, fayToken := token(), token(), token(), token()
	alice := buyAs(t, a, p, a.aliceToken, basic, 10_000_000, "plans-alice")
	bob := buyAs(t, a, p, a.bobToken, pro, 25_000_000, "plans-bob")
	carol := buyAs(t, a, p, carolToken, pro, 25_000_000, "plans-carol")
	dave := buyAs(t, a, p, daveToken, basic, 10_000_000, "plans-dave")
	buyAs(t, a, p, fayToken, pro, 25_000_000, "plans-fay")
	at := func(n time.Duration) { a.clock.Advance(t0.Add(n).Sub(a.clock.Now())) }

	at(day)
	_, err = a.alpha.CancelSubscription(t.Context(), dave.ID, billing.CancelSubscriptionParams{Reason: "Merchant ends Dave's plan", RevokeAccess: true})
	require.NoError(t, err)
	at(10 * day)
	upgradeAs(t, a, a.aliceToken, alice.ID, pro, "plans-alice-up")
	at(11 * day)
	for _, sub := range []*billing.Subscription{bob, carol} {
		changed, err := a.alpha.ChangeSubscription(t.Context(), "plans-down-"+sub.ID.String(), sub.ID, billing.ChangeSubscriptionParams{PriceID: &basic, Reason: "Customer asked for the smaller plan"})
		require.NoError(t, err)
		require.Equal(t, "period_end", changed.Effective)
	}
	at(12 * day)
	erin := buyAs(t, a, p, erinToken, basic, 10_000_000, "plans-erin")
	at(13 * day)
	upgradeAs(t, a, erinToken, erin.ID, pro, "plans-erin-up")
	at(14 * day)
	back := buyAs(t, a, p, daveToken, basic, 10_000_000, "plans-dave-back")
	at(15 * day)
	upgradeAs(t, a, daveToken, back.ID, pro, "plans-dave-up")

	usd := map[string][]string{"currency": {"USD"}}
	from := t0.Add(5 * day).Format(time.RFC3339)
	early := &billing.MetricsRange{From: from, To: t0.Add(20 * day).Format(time.RFC3339)}
	byMovement := func(rng *billing.MetricsRange) map[string]int64 {
		t.Helper()
		out := map[string]int64{}
		for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"net_expansion_mrr"}, By: []string{"movement"}, Range: rng, Filters: usd}) {
			out[row["movement"].(string)] += whole(t, row["net_expansion_mrr"])
		}
		return out
	}
	require.Equal(t, map[string]int64{"expansion": 15_000_000}, byMovement(early), "Alice's upgrade alone: Erin is new, Dave came back")
	moved := map[string]int64{}
	for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr_movements"}, By: []string{"movement"}, Range: early, Filters: usd}) {
		moved[row["movement"].(string)] += whole(t, row["mrr_movements"])
	}
	require.EqualValues(t, 45_000_000, moved["expansion"], "three upgrades moved MRR; two were not existing customers'")

	due := *bob.CurrentPeriodEndsAt
	require.True(t, due.Equal(*carol.CurrentPeriodEndsAt))
	a.clock.Advance(due.Sub(a.clock.Now()))
	fleet := startFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	for _, sub := range []*billing.Subscription{bob, carol} {
		require.Eventually(t, func() bool {
			current, err := a.alpha.GetSubscription(t.Context(), sub.ID)
			return err == nil && *current.PriceID == basic && current.CurrentPeriodStartsAt.Equal(due)
		}, 20*time.Second, 20*time.Millisecond, "the renewal bills Basic")
	}
	a.clock.Advance(time.Hour)
	late := &billing.MetricsRange{From: from, To: a.clock.Now().Format(time.RFC3339)}
	require.Equal(t, map[string]int64{"expansion": 15_000_000, "contraction": -30_000_000}, byMovement(late), "downgrades win")
	row := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"net_expansion_mrr", "net_expansion_rate", "nrr"}, Range: late, Filters: usd}))
	require.EqualValues(t, -15_000_000, whole(t, row["net_expansion_mrr"]))
	require.InDelta(t, -15.0/85, fraction(t, row["net_expansion_rate"]), 1e-9, "of the opening base's $85")
	require.InDelta(t, 1+fraction(t, row["net_expansion_rate"]), fraction(t, row["nrr"]), 1e-9, "no one in the base churned: nrr is one and net expansion")

	// The plan movement matrix: of each plan's subscriptions as day 5 began,
	// the share that moved to the other. Erin's and Dave's subscriptions
	// were not yet on a plan; Fay stayed.
	matrix := map[string]string{}
	for _, r := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"plan_move_rate", "plan_moves"}, By: []string{"from_plan", "to_plan"}, Range: late}) {
		matrix[r["from_plan"].(string)+" > "+r["to_plan"].(string)] = fmt.Sprintf("%d %.4f", whole(t, r["plan_moves"]), fraction(t, r["plan_move_rate"]))
	}
	require.Equal(t, map[string]string{"basic:basic-plan > pro:pro-plan": "1 1.0000", "pro:pro-plan > basic:basic-plan": "2 0.6667"}, matrix)
	holders := map[string]int64{}
	for _, r := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"plan_holders"}, By: []string{"from_plan"}, Range: late}) {
		holders[r["from_plan"].(string)] = whole(t, r["plan_holders"])
	}
	require.Equal(t, map[string]int64{"basic:basic-plan": 1, "pro:pro-plan": 3}, holders)
	kinds := map[string]int64{}
	for _, r := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"plan_moves"}, By: []string{"plan_move"}, Range: late}) {
		kinds[r["plan_move"].(string)] = whole(t, r["plan_moves"])
	}
	require.Equal(t, map[string]int64{"upgrade": 1, "downgrade": 2}, kinds)

	// New customers by the plan they began on, and what they began with.
	entry := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"entries", "entry_mrr", "entry_arpa"}, By: []string{"plan"}, Range: late, Filters: usd}))
	require.Equal(t, "basic:basic-plan", entry["plan"])
	require.EqualValues(t, 1, whole(t, entry["entries"]), "Erin; Dave came back")
	require.EqualValues(t, 10_000_000, whole(t, entry["entry_mrr"]))
	require.EqualValues(t, 10_000_000, whole(t, entry["entry_arpa"]))
	upgraded := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"first_upgrade_days"}, Range: late}))
	require.InDelta(t, 10, fraction(t, upgraded["first_upgrade_days"]), 1e-6, "of Alice's 10, Erin's 1 and Dave's 15 days since they first paid")
	none := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"first_upgrade_days"},
		Range: &billing.MetricsRange{From: t0.Add(20 * day).Format(time.RFC3339), To: a.clock.Now().Format(time.RFC3339)}}))
	require.Nil(t, none["first_upgrade_days"], "no first upgrade from day 20: unknown, never zero")
	basicUp := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"plan_move_rate"}, Range: early,
		Filters: map[string][]string{"from_plan": {"basic:basic-plan"}, "plan_move": {"upgrade"}}}))
	require.InDelta(t, 1, fraction(t, basicUp["plan_move_rate"]), 1e-9, "Basic's upgrade rate to day 20")

	// As nrr reads products: Basic and Pro are one tier group, one product
	// to the picker, whose figures are the whole; by product_id each
	// customer's holding of each, so a move between them is churn on one
	// and new on the other, no expansion of either.
	level := map[string][]string{"currency": {"USD"}, "product_group": {"tier_group:level"}}
	grouped := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"net_expansion_mrr", "net_expansion_rate", "nrr", "entries", "entry_arpa"},
		By: []string{"product_group"}, Range: late, Filters: usd}))
	require.Equal(t, "tier_group:level", grouped["product_group"])
	require.EqualValues(t, -15_000_000, whole(t, grouped["net_expansion_mrr"]))
	require.InDelta(t, -15.0/85, fraction(t, grouped["net_expansion_rate"]), 1e-9)
	require.InDelta(t, 1+fraction(t, grouped["net_expansion_rate"]), fraction(t, grouped["nrr"]), 1e-9)
	require.EqualValues(t, 1, whole(t, grouped["entries"]), "Erin; Dave came back to the group")
	require.EqualValues(t, 10_000_000, whole(t, grouped["entry_arpa"]))
	require.InDelta(t, 10, fraction(t, only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"first_upgrade_days"}, Range: late,
		Filters: map[string][]string{"product_group": {"tier_group:level"}}}))["first_upgrade_days"]), 1e-6)
	require.EqualValues(t, -15_000_000, sumOf(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"net_expansion_mrr"}, Range: late, Filters: level}), "net_expansion_mrr"))
	require.Zero(t, sumOf(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"net_expansion_mrr"}, By: []string{"product_id"}, Range: late, Filters: usd}), "net_expansion_mrr"),
		"each product apart: the moves between them are churn and new")
	require.Zero(t, sumOf(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"net_expansion_mrr"}, Range: late,
		Filters: map[string][]string{"currency": {"USD"}, "product_id": {productOf(t, a, pro)}}}), "net_expansion_mrr"))

	// The section's tiles read the same over the range, against nothing
	// the period before.
	board, err := a.alpha.GetDashboard(t.Context())
	require.NoError(t, err)
	for id, want := range map[string]float64{"kpi-net-expansion": -15_000_000, "kpi-net-expansion-rate": -15.0 / 85, "kpi-entry-arpa": 10_000_000, "kpi-first-upgrade": 10} {
		q := widget(t, board.Widgets, id).Query
		q.Range = late
		if id != "kpi-first-upgrade" {
			q.Filters = usd
		}
		now, before := compared(t, a.alpha, q)
		measure := q.Measures[0]
		switch measure {
		case "net_expansion_mrr", "entry_arpa":
			require.EqualValues(t, want, whole(t, now[measure]), id)
		default:
			require.InDelta(t, want, fraction(t, now[measure]), 1e-6, id)
		}
		if measure == "net_expansion_mrr" {
			require.Zero(t, whole(t, before[measure]), "%s: nothing moved before day 5", id)
		}
	}
	moves := widget(t, board.Widgets, "plan-moves")
	require.Equal(t, "matrix", moves.Viz)
	require.Equal(t, []string{"from_plan", "to_plan"}, moves.Query.By)
	chart := widget(t, board.Widgets, "net-expansion").Query
	require.Equal(t, []string{"net_expansion_mrr"}, chart.Measures)
	require.Equal(t, []string{"time", "movement"}, chart.By)
	require.Equal(t, "month", chart.Grain)

	// By time each period has its own base: by day Erin and Dave were
	// paying as the days of their upgrades began.
	daily := map[string]int64{}
	for _, r := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"net_expansion_mrr"}, By: []string{"time"}, Grain: "day", Range: late, Filters: usd}) {
		if n := whole(t, r["net_expansion_mrr"]); n != 0 {
			daily[r["time"].(string)] = n
		}
	}
	require.Equal(t, map[string]int64{dayOf(t0.Add(10 * day)): 15_000_000, dayOf(t0.Add(13 * day)): 15_000_000, dayOf(t0.Add(15 * day)): 15_000_000,
		dayOf(due): -30_000_000}, daily)
}

// A legacy CCBill member paying since 25 days ago holds a second membership
// whose start the book did not record, first paid 10 days ago. Over the last
// 15 days its MRR opens, which is no expansion: net expansion is none and
// the customer's revenue is retained whole. The membership of unknown start
// is in no plan's base for the plan movement matrix, and no entry: the
// customer entered once, 25 days ago.
func openingIsNoExpansion(t *testing.T) {
	day := 24 * time.Hour
	iw := bootImportWorld(t, "ccbill")
	price := ccbillMemberPrice(t, iw.alpha)
	now := iw.clock.Now().UTC().Truncate(time.Second)
	product, err := iw.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "ccbill-extra", DisplayName: "CCBill extra", Entitlements: []string{"ccbill:extra"}})
	require.NoError(t, err)
	extra, err := iw.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: product.ID, Key: "ccbill-extra-monthly", PSP: "ccbill", FlexID: "critical-flex-extra",
		Currency: "USD", UnitAmount: ptr(int64(10_000_000)), BillingIntervalHours: ptr(720)})
	require.NoError(t, err)
	customer := billing.CustomerID(uuid.New())
	known, knownSale := legacyCCBillMember(customer, price, "910000000000004001", "081000000000004001", now.Add(5*day))
	opened, openedSale := legacyCCBillMember(customer, extra.ID, "910000000000004002", "081000000000004002", now.Add(20*day))
	opened.StartedAt = time.Time{}
	res, err := iw.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "ccbill"},
		Customers:     []billing.DeclaredCustomer{{Customer: customer}},
		Subscriptions: []billing.DeclaredSubscription{known, opened}, Transactions: []billing.DeclaredTransaction{knownSale, openedSale}})
	require.NoError(t, err)
	require.Len(t, res.Imported, 2, "%v", res.Reasons)

	window := &billing.MetricsRange{From: now.Add(-15 * day).Format(time.RFC3339), To: now.Add(time.Hour).Format(time.RFC3339)}
	moved := map[string]int64{}
	for _, row := range metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"mrr_movements"}, By: []string{"movement"}, Range: window, Filters: usdOnly}) {
		moved[row["movement"].(string)] += whole(t, row["mrr_movements"])
	}
	require.Equal(t, map[string]int64{"opening": ccbillMemberMRR}, moved, "the second membership opens at its first sale")
	rows := metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"net_expansion_mrr"}, By: []string{"movement"}, Range: window, Filters: usdOnly})
	require.Zero(t, sumOf(t, rows, "net_expansion_mrr"), "an opening is never expansion: %v", rows)
	row := only(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"net_expansion_rate", "nrr"}, Range: window, Filters: usdOnly}))
	require.InDelta(t, 0, fraction(t, row["net_expansion_rate"]), 1e-9)
	require.InDelta(t, 1, fraction(t, row["nrr"]), 1e-9)

	// Both memberships add MRR now; the one of unknown start is in no
	// plan's base.
	since := &billing.MetricsRange{From: now.Add(-5 * day).Format(time.RFC3339), To: now.Add(time.Hour).Format(time.RFC3339)}
	require.EqualValues(t, 2*ccbillMemberMRR, whole(t, only(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"mrr"}, Range: since, Filters: usdOnly}))["mrr"]))
	held := only(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"plan_holders"}, By: []string{"from_plan"}, Range: since}))
	require.Equal(t, "ccbill-member:ccbill-monthly", held["from_plan"])
	require.EqualValues(t, 1, whole(t, held["plan_holders"]))

	// The customer entered once, on the membership of known start; the
	// opening is no entry.
	month := &billing.MetricsRange{From: now.Add(-30 * day).Format(time.RFC3339), To: now.Add(time.Hour).Format(time.RFC3339)}
	entry := only(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"entries", "entry_mrr"}, By: []string{"plan"}, Range: month, Filters: usdOnly}))
	require.Equal(t, "ccbill-member:ccbill-monthly", entry["plan"])
	require.EqualValues(t, 1, whole(t, entry["entries"]))
	require.EqualValues(t, ccbillMemberMRR, whole(t, entry["entry_mrr"]))
}

// Alice pays for Basic from 40 days ago, billed yearly, and upgrades to Pro
// five days ago. The console's Plans section reads her $15 as net expansion
// over the last 30 days, from nothing before, and 150% of what she paid as
// they began; each tile says what it counts. A one-plan merchant's overview
// has no such section (OR-J38-S41).
func consolePlans(t *testing.T) {
	day := 24 * time.Hour
	a, p := newPaymentWorld(t, func(w *world) { w.clock.Advance(-40 * day) })
	basic, pro := tierPlans(t, a, 8760)
	alice := buyAs(t, a, p, a.aliceToken, basic, 120_000_000, "console-plans-alice")
	a.clock.Advance(35 * day)
	upgradeAs(t, a, a.aliceToken, alice.ID, pro, "console-plans-alice-up")
	staff := consoleStaff(t, a, "console-plans", billing.MerchantMetricsRead, billing.MerchantConfigRead)
	counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}}, nil, "console-plans-section-reads-net-expansion")
	require.NotZero(t, counts["POST /v1/metrics/batch"], "the overview reads its board in one batch")
}
