//go:build integration

package critical_test

import (
	"encoding/json"
	"math"
	"math/big"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/open-rails/authkit/authtest"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/modules/dashboard"
	"github.com/open-rails/openrails/internal/stripemock"
)

// Forward revenue: committed MRR as known at each instant, the renewals
// expected in the next 30 days with the rates they assume, and the
// overview's new top row reaching saved layouts nobody customised.
func TestForwardRevenue(t *testing.T) {
	t.Run("OR-J53-S13/committed-mrr-is-mrr-less-the-cancels-and-downgrades-scheduled-as-known-at-each-instant", committedMRR)
	t.Run("OR-J53-S14/expected-renewal-revenue-is-the-renewals-due-at-the-voluntary-cancel-and-rebill-rates-of-the-three-months-before", expectedRenewals)
	t.Run("OR-J53-S15/a-saved-layout-nobody-customised-takes-the-new-top-row-a-customised-one-is-kept", savedTopRow)
}

// Alice holds plans A and High, Bob plan B, $10 a month each. An hour apart:
// Alice cancels A at its period's end, Bob cancels B, the merchant schedules
// High down to $4 at its renewal, Bob resumes B. MRR stays $30 throughout;
// committed MRR read at each instant is what was committed then: Bob's
// cancel counts while it stood, though he took it back later.
func committedMRR(t *testing.T) {
	a, p := newPaymentWorld(t, func(w *world) { w.clock.Advance(-30 * 24 * time.Hour) })
	monthly := func(key string, amount int64) billing.PriceID {
		return mrrPlan(t, a.alpha, key, billing.CreatePriceParams{UnitAmount: amount, Currency: "USD", BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)})
	}
	planA, planB, high := monthly("cmrr-a", 10_000_000), monthly("cmrr-b", 10_000_000), monthly("cmrr-high", 10_000_000)
	a1 := buyAs(t, a, p, a.aliceToken, planA, 10_000_000, "cmrr-alice-a")
	h := buyAs(t, a, p, a.aliceToken, high, 10_000_000, "cmrr-alice-high")
	b := buyAs(t, a, p, a.bobToken, planB, 10_000_000, "cmrr-bob-b")
	_, err := a.alpha.UpdateProduct(t.Context(), h.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("cmrr-level"), TierRank: catalog.Value(2)})
	require.NoError(t, err)
	lower, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "cmrr-low", DisplayName: "Low", TierGroup: ptr("cmrr-level"), TierRank: 1, Entitlements: []string{"cmrr-low:paid"}})
	require.NoError(t, err)
	low, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: lower.ID, Key: "cmrr-low", UnitAmount: 4_000_000, Currency: "USD", BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)})
	require.NoError(t, err)

	var instants []time.Time
	mark := func() {
		a.clock.Advance(30 * time.Minute)
		instants = append(instants, a.clock.Now())
		a.clock.Advance(30 * time.Minute)
	}
	mark()
	customerCancel(t, a, a1.ID)
	mark()
	status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+b.ID.String()+"/cancel", a.bobToken, map[string]any{"reason": "Bob stops renewing"})
	require.Equal(t, http.StatusOK, status, string(raw))
	mark()
	changed, err := a.alpha.ChangeSubscription(t.Context(), "cmrr-downgrade", h.ID, billing.ChangeSubscriptionParams{PriceID: &low.ID, Reason: "Customer asked for the smaller plan"})
	require.NoError(t, err)
	require.Equal(t, "period_end", changed.Effective)
	mark()
	_, err = a.alpha.ResumeSubscription(t.Context(), b.ID)
	require.NoError(t, err)
	mark()

	at := func(when time.Time) map[string]any {
		return only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr", "cmrr"}, Filters: map[string][]string{"currency": {"USD"}},
			Range: &billing.MetricsRange{From: when.Add(-time.Hour).Format(time.RFC3339), To: when.Format(time.RFC3339)}}))
	}
	var mrr, cmrr []int64
	for _, when := range instants {
		row := at(when)
		mrr, cmrr = append(mrr, whole(t, row["mrr"])), append(cmrr, whole(t, row["cmrr"]))
	}
	require.Equal(t, []int64{30_000_000, 30_000_000, 30_000_000, 30_000_000, 30_000_000}, mrr, "nothing has ended")
	require.Equal(t, []int64{30_000_000, 20_000_000, 10_000_000, 4_000_000, 14_000_000}, cmrr,
		"A's cancel, then B's, then High's $6 downgrade; B's resume takes its cancel back from then on only")

	// By currency, the committed MRR of each.
	byCurrency := split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cmrr"}, By: []string{"currency"},
		Range: &billing.MetricsRange{From: instants[3].Format(time.RFC3339), To: instants[4].Format(time.RFC3339)}}), "currency", "cmrr")
	require.Equal(t, map[string]int64{"USD": 14_000_000}, byCurrency)
}

// Alice, Bob and Carol subscribe at $10 every 30 days two days before the
// three calendar months that end at the start of last month's first day.
// Alice cancels at once at her period's end: the one voluntary churn of a
// base of three, a monthly rate of 1 - (2/3)^(1/3). Bob renews three times
// in those months; Carol's card declines at her first renewal and its
// dunning closes it lost: a rebill rate of 3/4. Dave subscribes five days
// before the range and cancels at his period's end, so his renewal is not
// due. Bob's next renewal falls in the 30 days from the range's start.
func expectedRenewals(t *testing.T) {
	now := time.Now().UTC()
	start := time.Date(now.Year(), now.Month()-1, 1, 0, 0, 0, 0, time.UTC)
	window := start.AddDate(0, -3, 0)
	a, p := newPaymentWorld(t, func(w *world) { w.clock.Advance(window.Add(-36 * time.Hour).Sub(w.clock.Now())) })
	plan := mrrPlan(t, a.alpha, "forecast-monthly", billing.CreatePriceParams{UnitAmount: 10_000_000, Currency: "USD", BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)})
	carol, dave := authtest.NewUser(t, a.auth), authtest.NewUser(t, a.auth)
	carolToken, daveToken := signIn(t, a.auth, carol).AccessToken, signIn(t, a.auth, dave).AccessToken
	alice := buyCard(t, a, p, a.aliceToken, plan, "forecast-alice", "1111")
	bob := buyCard(t, a, p, a.bobToken, plan, "forecast-bob", "2222")
	buyCard(t, a, p, carolToken, plan, "forecast-carol", "3333")
	a.clock.Advance(time.Hour)
	customerCancel(t, a, alice.ID)

	p.core.SetDecline("3333", "insufficient_funds")
	fleet := startFleet(t, a.world)
	renew := func() {
		t.Helper()
		current, err := a.alpha.GetSubscription(t.Context(), bob.ID)
		require.NoError(t, err)
		due := *current.CurrentPeriodEndsAt
		a.clock.Advance(due.Sub(a.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		require.Eventually(t, func() bool {
			renewed, err := a.alpha.GetSubscription(t.Context(), bob.ID)
			return err == nil && renewed.CurrentPeriodStartsAt != nil && renewed.CurrentPeriodStartsAt.Equal(due)
		}, 20*time.Second, 20*time.Millisecond, "Bob's renewal settles")
	}
	renew()
	renew()
	a.clock.Advance(start.AddDate(0, 0, -5).Sub(a.clock.Now()))
	daves := buyCard(t, a, p, daveToken, plan, "forecast-dave", "4444")
	status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+daves.ID.String()+"/cancel", daveToken, map[string]any{"reason": "Dave stops renewing"})
	require.Equal(t, http.StatusOK, status, string(raw))
	renew()
	a.clock.Advance(start.Add(12 * time.Hour).Sub(a.clock.Now()))
	next, err := a.alpha.GetSubscription(t.Context(), bob.ID)
	require.NoError(t, err)
	require.True(t, next.CurrentPeriodEndsAt.After(a.clock.Now()) && next.CurrentPeriodEndsAt.Before(start.AddDate(0, 0, 30)), "Bob renews in the 30 days")

	usd := map[string][]string{"currency": {"USD"}}
	query := billing.QueryMetricsParams{Measures: []string{"expected_renewal_revenue", "mrr", "cmrr", "renewals_due", "expected_cancel_rate", "expected_rebill_rate"},
		Range: &billing.MetricsRange{Next: "30d"}, Filters: usd}
	result, err := a.alpha.QueryMetrics(t.Context(), query)
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	cells, periods := map[string]any{}, map[string]string{}
	for i, c := range result.Columns {
		cells[c.Name] = result.Rows[0][i]
	}
	// The columns as the wire carries them.
	columnsJSON, err := json.Marshal(result.Columns)
	require.NoError(t, err)
	var columns []struct {
		Name   string `json:"name"`
		Period *struct {
			From time.Time `json:"from"`
			To   time.Time `json:"to"`
		} `json:"period"`
	}
	require.NoError(t, json.Unmarshal(columnsJSON, &columns))
	for _, c := range columns {
		if c.Period != nil {
			periods[c.Name] = c.Period.From.UTC().Format(time.RFC3339) + "/" + c.Period.To.UTC().Format(time.RFC3339)
		}
	}
	rates := window.Format(time.RFC3339) + "/" + start.Format(time.RFC3339)
	require.Equal(t, map[string]string{"expected_renewal_revenue": rates, "expected_cancel_rate": rates, "expected_rebill_rate": rates}, periods,
		"the rates name the three months before the range")
	require.EqualValues(t, 10_000_000, whole(t, cells["renewals_due"]), "Bob's renewal alone: Dave's is canceled")
	require.InDelta(t, 0.75, fraction(t, cells["expected_rebill_rate"]), 1e-12)
	cancel := -math.Expm1(math.Log1p(-1.0/3) / 3)
	require.InDelta(t, cancel, fraction(t, cells["expected_cancel_rate"]), 1e-12)
	stay := new(big.Rat).Sub(big.NewRat(1, 1), new(big.Rat).SetFloat64(cancel))
	expected := new(big.Rat).Mul(big.NewRat(10_000_000*3, 4), stay)
	require.EqualValues(t, roundHalfAway(expected), whole(t, cells["expected_renewal_revenue"]), "$10 × (2/3)^(1/3) × 3/4")
	held := mrrTotals(t, a.world, a.alpha, "USD", a.clock.Now())[0]
	require.EqualValues(t, held, whole(t, cells["mrr"]))
	require.EqualValues(t, held-10_000_000, whole(t, cells["cmrr"]), "Dave's cancel is committed")

	// The overview leads with the same query, read the same.
	board, err := a.alpha.GetDashboard(t.Context())
	require.NoError(t, err)
	require.Equal(t, "kpi-expected-renewals", board.Widgets[0].ID)
	require.Equal(t, "forecast", board.Widgets[0].Viz)
	answers := overviewAnswers(t, a.alpha, board.Widgets, "USD")
	require.Equal(t, cells["expected_renewal_revenue"], only(t, answers["kpi-expected-renewals"])["expected_renewal_revenue"])
	for _, id := range []string{"kpi-voluntary-churn", "kpi-involuntary-churn"} {
		require.NotEmpty(t, answers[id], id)
	}
	require.NotContains(t, answers, "kpi-mrr", "MRR is in the chain, not a tile of its own")
}

// A saved layout of the overview as it was (MRR first, one churn rate)
// that someone only moved takes the new top row exactly: the layout today's
// overview gives. One with a widget someone added, or with the MRR tile
// renamed, is kept as saved.
func savedTopRow(t *testing.T) {
	a, _ := newPaymentWorld(t)
	now := dashboard.DefaultWidgets(dashboard.Profile{Subscriptions: true}, billing.AccountingAccrual)
	tile := func(id, title, measure string, slot int) billing.DashboardWidget {
		return billing.DashboardWidget{ID: id, Title: title, Viz: "kpi", Grid: billing.DashboardGrid{X: slot % 4 * 3, Y: slot / 4 * 3, W: 3, H: 3},
			Query: billing.QueryMetricsParams{Measures: []string{measure}, Range: &billing.MetricsRange{Last: "30d"}, Compare: "previous_period"}}
	}
	kept := map[string]billing.DashboardWidget{}
	for _, w := range now {
		kept[w.ID] = w
	}
	before := []billing.DashboardWidget{tile("kpi-mrr", "MRR", "mrr", 0)}
	for i, id := range []string{"kpi-net-new-mrr", "kpi-subscribers", "", "kpi-nrr", "kpi-at-risk", "kpi-revenue", "kpi-first-try-rebill"} {
		if id == "" {
			before = append(before, tile("kpi-churn-rate", "Churn rate", "subscriber_churn_rate", i+1))
			continue
		}
		w := kept[id]
		w.Grid = billing.DashboardGrid{X: (i + 1) % 4 * 3, Y: (i + 1) / 4 * 3, W: 3, H: 3}
		before = append(before, w)
	}
	for _, w := range now {
		if w.Viz != "kpi" && w.Viz != "forecast" {
			w.Grid.Y -= 3
			before = append(before, w)
		}
	}
	save := func(merchant billing.MerchantID, widgets []billing.DashboardWidget) {
		t.Helper()
		layout, err := json.Marshal(widgets)
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+booksTable(a.world, "dashboard_configs")+" (merchant_id, layout) VALUES ($1, $2)"+
			" ON CONFLICT (merchant_id) DO UPDATE SET layout = EXCLUDED.layout", merchant.UUID(), layout)
		require.NoError(t, err)
	}
	upgrade := func() {
		t.Helper()
		migration, err := postgresmigrations.FS.ReadFile("0024_forward_revenue.up.sql")
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), mustRewrite(t, string(migration), a.schema))
		require.NoError(t, err)
	}
	read := func(merchant billing.MerchantID) any {
		t.Helper()
		client := a.alpha
		if merchant == a.beta.MerchantID() {
			client = a.beta
		}
		board, err := client.GetDashboard(t.Context())
		require.NoError(t, err)
		require.False(t, board.IsDefault)
		return layoutOf(t, board.Widgets)
	}

	renamed := slices.Clone(before)
	renamed[0].Title = "Monthly recurring revenue"
	added := append(slices.Clone(before), billing.DashboardWidget{ID: "widget-mf3k2", Title: "Cash", Viz: "line", Grid: billing.DashboardGrid{X: 0, Y: 80, W: 6, H: 4},
		Query: billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"time"}, Grain: "auto", Range: &billing.MetricsRange{Last: "30d"}}})
	save(a.alpha.MerchantID(), renamed)
	save(a.beta.MerchantID(), added)
	upgrade()
	require.Equal(t, layoutOf(t, renamed), read(a.alpha.MerchantID()), "an edited MRR tile is a customised layout")
	require.Equal(t, layoutOf(t, added), read(a.beta.MerchantID()), "an added widget is a customised layout")

	moved := slices.Clone(before)
	moved[1].Grid, moved[2].Grid = moved[2].Grid, moved[1].Grid
	save(a.alpha.MerchantID(), moved)
	upgrade()
	require.Equal(t, layoutOf(t, now), read(a.alpha.MerchantID()), "the overview's layout today")
	upgrade()
	require.Equal(t, layoutOf(t, now), read(a.alpha.MerchantID()), "once")
}

// layoutOf is widgets as JSON values, without nulls or empty lists: the
// dashboard reads an absent list back empty.
func layoutOf(t *testing.T, widgets []billing.DashboardWidget) any {
	t.Helper()
	raw, err := json.Marshal(widgets)
	require.NoError(t, err)
	var v any
	require.NoError(t, json.Unmarshal(raw, &v))
	var prune func(any) any
	prune = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				if e = prune(e); e == nil {
					delete(x, k)
				} else if list, ok := e.([]any); ok && len(list) == 0 {
					delete(x, k)
				} else {
					x[k] = e
				}
			}
		case []any:
			for i := range x {
				x[i] = prune(x[i])
			}
		}
		return v
	}
	return prune(v)
}

// buyCard is the customer signed in with token buying price with a new card
// ending last4.
func buyCard(t *testing.T, a *authorityWorld, provider *providerLedger, token string, price billing.PriceID, key, last4 string) *billing.Subscription {
	t.Helper()
	card := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: last4})
	input := billing.CreateMyInvoiceParams{Lines: []billing.InvoiceLineParams{{PriceID: price}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true), Payment: &billing.InvoicePaymentParams{Token: card}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/invoices", token, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var invoice billing.Invoice
	require.NoError(t, json.Unmarshal(raw, &invoice))
	require.Equal(t, billing.InvoiceComplete, invoice.Status, string(raw))
	sub, err := a.alpha.GetSubscription(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	return sub
}

// roundHalfAway is q to a whole unit, half away from zero.
func roundHalfAway(q *big.Rat) int64 {
	twice := new(big.Int).Abs(q.Num())
	twice.Mul(twice, big.NewInt(2)).Add(twice, q.Denom())
	out := twice.Quo(twice, new(big.Int).Mul(q.Denom(), big.NewInt(2))).Int64()
	if q.Sign() < 0 {
		return -out
	}
	return out
}
