//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/dashboard"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/metrics"
	"github.com/open-rails/openrails/internal/sqlschema"
)

// Revenue on both bases over a known history: recognized_revenue and
// balance computed on read, cash the payments, gross of processor fees.
func TestRevenueBases(t *testing.T) {
	t.Run("OR-J53-S10/a-subscription-a-purchase-a-refund-and-a-won-dispute-equal-the-books-and-the-payments", subscriptionsOnBothBases)
	t.Run("OR-J53-S11/credits-spent-and-lapsed-and-usage-owed-and-collected-equal-the-books", creditsAndUsageOnBothBases)
	t.Run("OR-J53-S12/the-accounting-basis-leads-the-overview-and-a-balance-names-its-account", accountingBasis)
}

// The membership (a day, $10.00), a monthly plan ($10.00) and a lifetime
// purchase ($5.00), all on 15 June for a merchant keeping its books in
// New York; the membership charged back and the dispute won, $2.00 of the
// purchase refunded. June's revenue is the membership whole, the plan's 378
// of 720 hours to New York's 1 July and the purchase less its refund.
func subscriptionsOnBothBases(t *testing.T) {
	york, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	start := nextYearly(time.Date(2026, time.June, 15, 10, 0, 0, 0, time.UTC), 1)
	y := start.Year()
	m := newDisputedMembership(t, atClock(start), inZone("America/New_York"))
	a, w := m.a, m.a.world
	armDestructive(t, a, true)
	buy(t, a, m.p, "bases-monthly", []billing.LineParams{{PriceID: calendarPrice(t, a, "bases-monthly", amount("10 USD"), 1)}}, 10_000_000)
	lifetime := buy(t, a, m.p, "bases-lifetime", []billing.LineParams{{PriceID: oneOffPrice(t, a, "bases-lifetime", amount("5 USD"), nil)}}, 5_000_000)
	fleet := quietFleet(t, w)
	require.False(t, runPass(t, fleet))

	// Six hours in the membership is charged back; three days on the
	// dispute is won; five days on $2.00 of the purchase is refunded.
	a.clock.Advance(6 * time.Hour)
	m.notice(t, "evt_bases_dispute", "charge.dispute.created", m.p.core.ChargeDispute("dp_bases", m.charge, "needs_response", "fraudulent"))
	require.False(t, runPass(t, fleet))
	a.clock.Advance(3 * 24 * time.Hour)
	m.notice(t, "evt_bases_won", "charge.dispute.closed", m.p.core.ChargeDispute("dp_bases", m.charge, "won", "fraudulent"))
	require.False(t, runPass(t, fleet))
	a.clock.Advance(2 * 24 * time.Hour)
	refund, err := a.alpha.Payments().Refund(t.Context(), *lifetime.Payment.PaymentID, billing.RefundPaymentParams{Amount: decUSD(2_000_000), Reason: "Partial refund"}, openrails.WithIdempotencyKey("bases-refund"))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)
	require.False(t, runPass(t, fleet))

	// The plan's deferred revenue runs off at New York's 1 July (378 of its
	// 720 hours, dated on 30 June there) and at its end.
	month := func(mo time.Month) string {
		return time.Date(y, mo, 1, 0, 0, 0, 0, york).UTC().Format(time.RFC3339)
	}
	ahead := billing.QueryMetricsParams{Measures: []string{"scheduled_revenue"}, By: []string{"time", "account"}, Grain: "month",
		Range: &billing.MetricsRange{From: isoDay(y, time.June, 20), To: isoDay(y, time.July, 31)}}
	require.Equal(t, map[string]int64{month(time.June) + "|subscription_revenue": 5_250_000, month(time.July) + "|subscription_revenue": 4_750_000},
		keyed(t, metricTable(t, a.alpha, ahead), "scheduled_revenue", "time", "account"))

	// The pass after New York's 1 July posts what the waterfall said.
	july := time.Date(y, time.July, 1, 0, 0, 0, 0, york)
	a.clock.advanceTo(july.Add(2 * time.Hour))
	require.False(t, runPass(t, fleet))

	from, to := time.Date(y, time.June, 1, 0, 0, 0, 0, york), time.Date(y, time.August, 1, 0, 0, 0, 0, york)
	window := &billing.MetricsRange{From: isoDay(y, time.June, 1), To: isoDay(y, time.July, 31)}
	revenue := keyed(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"recognized_revenue"}, By: []string{"time", "account"}, Grain: "month", Range: window}),
		"recognized_revenue", "time", "account")
	june := month(time.June)
	require.Equal(t, map[string]int64{
		june + "|subscription_revenue": 15_250_000, june + "|one_time_revenue": 5_000_000, june + "|refunds": -2_000_000,
	}, revenue, "the membership whole, the plan's June in New York, the purchase less its refund; the chargeback's contra came back")
	net := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"recognized_revenue"}, Range: window, Filters: map[string][]string{"currency": {"USD"}}}))
	require.EqualValues(t, 18_250_000, whole(t, net["recognized_revenue"]), "net revenue")

	// Cash: what came in and went out and the dispute's money back, as the
	// payments hold them, gross of the fees Stripe took: cash has no fee kind.
	cash := keyed(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"time", "cash_kind"}, Grain: "month", Range: window}),
		"cash", "time", "cash_kind")
	require.Equal(t, cashOf(t, w, york, from, to), cash, "cash is the payments")
	require.Equal(t, map[string]int64{june + "|payment": 25_000_000, june + "|chargeback": -10_000_000, june + "|dispute_reversal": 10_000_000,
		june + "|refund": -2_000_000}, cash, "gross of Stripe's fees")
	require.Equal(t, map[string]int64{"subscription_revenue": 20_000_000, "one_time_revenue": 3_000_000},
		keyed(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"account"}, Range: window}), "cash", "account"),
		"both bases split by the revenue account the money funds")
	_, err = invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"cash"}, Range: window, Filters: map[string][]string{"cash_kind": {"fee"}}})
	require.Equal(t, "invalid_filter_value", metricRefusals(t, err)["filters.cash_kind"]["code"], "cash has no fee kind")

	// Deferred revenue as each month ends (the months ahead as of now), each
	// named by its start: as June ended, the plan's July.
	balances := keyed(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"balance"}, By: []string{"time", "account"}, Grain: "month",
		Range: &billing.MetricsRange{From: isoDay(y, time.June, 1), To: isoDay(y, time.August, 31)}, Filters: map[string][]string{"account": {"deferred_revenue"}}}), "balance", "time", "account")
	require.EqualValues(t, 4_750_000, balances[from.UTC().Format(time.RFC3339)+"|deferred_revenue"])
	// The months not yet over hold what is deferred now: nothing is
	// recognised ahead of the clock.
	require.EqualValues(t, 4_750_000, balances[july.UTC().Format(time.RFC3339)+"|deferred_revenue"])
	require.EqualValues(t, 4_750_000, balances[to.UTC().Format(time.RFC3339)+"|deferred_revenue"])
	require.EqualValues(t, 4_750_000, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.June, 30)), "as New York's June ends")
	now := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"balance"}, Range: &billing.MetricsRange{Last: "1d"},
		Filters: map[string][]string{"account": {"deferred_revenue"}, "currency": {"USD"}}}))
	require.EqualValues(t, 4_750_000, whole(t, now["balance"]))
	require.Equal(t, map[string]int64{month(time.July) + "|subscription_revenue": 4_750_000},
		keyed(t, metricTable(t, a.alpha, ahead), "scheduled_revenue", "time", "account"), "the waterfall keeps what is still to post")
	booksAudited(t, w)
}

// A pack of 11 credits for $10.00 spent one credit and lapsed with ten left;
// usage of $30.00 beyond a balance owed and remitted a day later.
func creditsAndUsageOnBothBases(t *testing.T) {
	t.Run("credits", func(t *testing.T) {
		s := newCreditShop(t)
		a, w := s.a, s.a.world
		bought := a.clock.Now()
		s.buy(t, s.pack(t, "bases-pack", 11_000_000, amount("10 USD"), 1), 10_000_000, "bases-pack")
		s.spend(t, 1_000_000, "bases-one")
		// A grant's money is dated when its movements happened.
		heldAt := a.clock.Now().Add(time.Hour)
		held := billing.QueryMetricsParams{Measures: []string{"balance"}, By: []string{"account"},
			Range:   &billing.MetricsRange{From: bought.Add(-time.Hour).Format(time.RFC3339), To: heldAt.Format(time.RFC3339)},
			Filters: map[string][]string{"account": {"deferred_revenue_credit"}}}
		require.Equal(t, map[string]int64{"deferred_revenue_credit": 9_090_910}, keyed(t, metricTable(t, a.alpha, held), "balance", "account"),
			"credit held, in money: ten credits at the pack's rate")

		a.clock.Advance(49 * time.Hour)
		expireLapsed(t, s)
		end := a.clock.Now().Add(2 * time.Hour)
		span := &billing.MetricsRange{From: bought.Add(-time.Hour).Format(time.RFC3339), To: end.Format(time.RFC3339)}
		require.Equal(t, map[string]int64{"usage_revenue": 909_090, "breakage_revenue": 9_090_910}, revenueIn(t, a.alpha, span, "USD"),
			"the credit spent is usage revenue, the ten lapsed breakage")
		require.Equal(t, map[string]int64{"USD": amount("10 USD")}, split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"credits_sold"}, Range: span}), "currency", "credits_sold"),
			"credits sold is the pack's price")
		require.Equal(t, map[string]int64{"usage_revenue": 10_000_000}, keyed(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"account"},
			Range: span, Filters: map[string][]string{"cash_kind": {"payment"}}}), "cash", "account"), "a pack's money funds usage")

		// Nothing is held once it lapsed, in money or in units.
		at := &billing.MetricsRange{From: bought.Format(time.RFC3339), To: end.Format(time.RFC3339)}
		now := keyed(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"balance"}, By: []string{"account"}, Range: at,
			Filters: map[string][]string{"account": {"deferred_revenue_credit", "customer_units"}}}), "balance", "account")
		require.Empty(t, now)
		booksAudited(t, w)
	})

	t.Run("usage", func(t *testing.T) {
		a, customer, invoice := openUsageInvoice(t)
		owed := a.clock.Now()
		require.Equal(t, map[string]int64{"usage_receivable": 30_000_000},
			keyed(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"balance"}, By: []string{"account"}, Range: &billing.MetricsRange{Last: "1d"},
				Filters: map[string][]string{"account": {"usage_receivable"}}}), "balance", "account"), "usage owed is receivable")
		owedIsReceivable(t, a, customer, 30_000_000)

		a.clock.Advance(24 * time.Hour)
		remit(t, a, invoice, 30_000_000, "bases-remit")
		span := &billing.MetricsRange{From: owed.AddDate(0, -1, 0).Format(time.RFC3339), To: a.clock.Now().Add(time.Hour).Format(time.RFC3339)}
		require.Equal(t, map[string]int64{"usage_revenue": 30_000_000}, revenueIn(t, a.alpha, span, "USD"), "usage owed is revenue as it accrues")
		require.Equal(t, map[string]int64{"usage_revenue": 30_000_000},
			keyed(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"account"}, Range: span}), "cash", "account"),
			"and cash once collected")
		days := keyed(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"balance"}, By: []string{"time"}, Grain: "day",
			Range: &billing.MetricsRange{Last: "3d"}, Filters: map[string][]string{"account": {"usage_receivable"}, "currency": {"USD"}}}), "balance", "time")
		require.EqualValues(t, 30_000_000, days[owed.Truncate(24*time.Hour).UTC().Format(time.RFC3339)], "owed as the day it accrued ended")
		require.Empty(t, keyed(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"balance"}, By: []string{"account"}, Range: &billing.MetricsRange{Last: "1d"},
			Filters: map[string][]string{"account": {"usage_receivable"}}}), "balance", "account"), "collected, nothing is owed")
	})
}

// A merchant keeping its books on the cash basis leads its revenue charts
// with cash collected, one on the accrual basis (the default) with recognised
// revenue; both show both, and neither has a revenue tile. A balance read
// across accounts is refused.
func accountingBasis(t *testing.T) {
	a, p := newPaymentWorld(t, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.Accounting = &billing.AccountingSettings{Basis: billing.AccountingCash}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	sellOnce(t, a, p, "bases-basis", "USD", 10_000_000)

	leads := func(board *ops.Dashboard) []string {
		var chart []string
		for _, w := range board.Widgets {
			require.NotContains(t, []string{"kpi-cash", "kpi-revenue"}, w.ID, "no revenue tile")
			if w.ID == "revenue-vs-cash" {
				chart = w.Query.Measures
			}
		}
		return chart
	}
	cash, err := invoke[*ops.Dashboard](t.Context(), a.alpha, "GetDashboard")
	require.NoError(t, err)
	require.Equal(t, []string{"cash", "recognized_revenue"}, leads(cash))
	require.Equal(t, len(dashboard.DefaultWidgets(*cash.Profile, billing.AccountingCash)), len(cash.Widgets))
	accrual := dashboard.DefaultWidgets(*cash.Profile, billing.AccountingAccrual)
	require.Equal(t, []string{"recognized_revenue", "cash"}, leads(&ops.Dashboard{Widgets: accrual}), "accrual is the default")

	// Both bases answer on either merchant.
	both := metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"recognized_revenue", "cash"}, Range: &billing.MetricsRange{Last: "1d"},
		Filters: map[string][]string{"currency": {"USD"}}})
	require.EqualValues(t, 10_000_000, whole(t, only(t, both)["cash"]))
	require.EqualValues(t, 10_000_000, whole(t, only(t, both)["recognized_revenue"]), "a consumable is earned when paid")

	_, err = invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"balance"}, Range: &billing.MetricsRange{Last: "1d"}})
	refused := metricRefusals(t, err)
	require.Equal(t, "dimension_required", refused["by"]["code"], "%v", refused)
	_, err = invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"balance"}, Range: &billing.MetricsRange{Last: "1d"},
		Filters: map[string][]string{"account": {"deferred_revenue", "usage_receivable"}}})
	require.Equal(t, "dimension_required", metricRefusals(t, err)["by"]["code"])
	schema, err := invoke[*billing.MetricsSchema](t.Context(), a.alpha, "GetMetricsSchema")
	require.NoError(t, err)
	per := map[string]string{}
	for _, m := range schema.Measures {
		per[m.Name] = m.Per
	}
	require.Equal(t, "account", per["balance"])
	require.NotContains(t, per, "outstanding_credit_liability")
	require.NotContains(t, per, "outstanding_owed")
}

// inZone keeps alpha's books in zone.
func inZone(zone string) func(*world) {
	return func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.Accounting = &billing.AccountingSettings{Timezone: zone}
		setCfgMerchant(&w.cfg, "alpha", m)
	}
}

// expireLapsed expires the shop's customer's lapsed credit, as the balance
// watch does.
func expireLapsed(t *testing.T, s *creditShop) {
	t.Helper()
	w := s.a.world
	require.NoError(t, booksTx(t, w, func(ctx context.Context, q *gen.Queries) error {
		_, err := ledger.NewBook(q, w.alpha.MerchantID().UUID(), w.clock.Now).ExpireLapsed(ctx, s.customer.UUID(), walletUnit)
		return err
	}))
}

// keyed totals a measure's rows by the named columns, joined by "|"; a key
// with nothing is absent.
func keyed(t *testing.T, rows []map[string]any, measure string, cols ...string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, row := range rows {
		parts := make([]string, len(cols))
		for i, c := range cols {
			parts[i] = fmt.Sprint(row[c])
		}
		out[strings.Join(parts, "|")] += whole(t, row[measure])
	}
	for k, v := range out {
		if v == 0 {
			delete(out, k)
		}
	}
	return out
}

// cashOf is the settled payments and reversals by month in zone and kind.
func cashOf(t *testing.T, w *world, zone *time.Location, from, to time.Time) map[string]int64 {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT date_trunc('month', p.occurred_at, $2), CASE WHEN p.refunded_payment_id IS NULL THEN 'payment'"+
		" WHEN p.reversal_kind = 'refund' THEN 'refund' WHEN p.reversal_kind = 'chargeback' THEN 'chargeback' ELSE 'dispute_reversal' END, sum(p.amount)::bigint"+
		" FROM "+booksTable(w, "payments")+" p WHERE p.merchant_id = $1 AND (p.reversal_kind IS NULL OR p.status = 'succeeded') AND p.occurred_at >= $3 AND p.occurred_at < $4 GROUP BY 1, 2",
		w.alpha.MerchantID().UUID(), zone.String(), from, to)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var at time.Time
		var kind string
		var amount int64
		require.NoError(t, rows.Scan(&at, &kind, &amount))
		if amount != 0 {
			out[at.UTC().Format(time.RFC3339)+"|"+kind] += amount
		}
	}
	require.NoError(t, rows.Err())
	return out
}

// Revenue, deferred revenue and credit figures are computed on read from the
// billing record: each measure plans by index over the payments, invoices and
// their lines, wallet grants and wallet transactions, and a past month reads
// the same once later activity lands.
func TestRevenueOnRead(t *testing.T) {
	t.Run("OR-J53-S19/revenue-figures-plan-by-index-and-a-past-month-stays", revenueFiguresPlanByIndex)
}

func revenueFiguresPlanByIndex(t *testing.T) {
	start := nextYearly(time.Date(2026, time.June, 15, 10, 0, 0, 0, time.UTC), 1)
	y := start.Year()
	s := newCreditShop(t, atClock(start))
	a, w := s.a, s.a.world
	buy(t, a, s.p, "s19-monthly", []billing.LineParams{{PriceID: calendarPrice(t, a, "s19-monthly", amount("10 USD"), 1)}}, 10_000_000)
	buy(t, a, s.p, "s19-pass", []billing.LineParams{{PriceID: oneOffPrice(t, a, "s19-pass", amount("6 USD"), ptr(240))}}, 6_000_000)
	s.buy(t, s.pack(t, "s19-pack", 11_000_000, amount("10 USD"), 30), 10_000_000, "s19-pack")
	s.spend(t, 2_000_000, "s19-spend")
	fleet := quietFleet(t, w)
	require.False(t, runPass(t, fleet))

	york, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	mid := a.alpha.MerchantID().UUID()
	indexed := []string{"payments", "invoices", "invoice_lines", "credit_grants", "credit_transactions", "credit_balances", "receivables"}
	planned := 0
	for _, zone := range []*time.Location{time.UTC, york} {
		for _, name := range []string{"recognized_revenue", "balance", "credits_sold", "cash", "scheduled_revenue"} {
			i := slices.IndexFunc(metrics.Measures, func(m metrics.Measure) bool { return m.Name == name && !m.Internal })
			require.GreaterOrEqual(t, i, 0, name)
			measure := metrics.Measures[i]
			variants := [][]string{nil}
			for _, d := range measure.Dims {
				variants = append(variants, []string{d})
			}
			for _, by := range variants {
				for _, timed := range []bool{false, true} {
					q := billing.QueryMetricsParams{Measures: []string{name}, By: by, Range: &billing.MetricsRange{From: isoDay(y, time.June, 1), To: isoDay(y, time.July, 31)}}
					if measure.Per != "" && !slices.Contains(by, measure.Per) {
						q.Filters = map[string][]string{measure.Per: {"deferred_revenue"}}
					}
					if timed {
						q.By, q.Grain = append([]string{"time"}, q.By...), "week"
					}
					plan, refused := metrics.ValidateIn(&q, a.clock.Now(), zone)
					require.Nil(t, refused, "%+v", q)
					statements, err := metrics.Statements(plan, mid)
					require.NoError(t, err)
					require.NotEmpty(t, statements, "%s reads the record", name)
					for _, st := range statements {
						sql, err := sqlschema.Rewrite(st.SQL, w.schema)
						require.NoError(t, err)
						explained := explainWithoutSeqScan(t, w.pool, sql, st.Args, "%s: %s", st.Family, sql)
						var plans []struct {
							Plan planNode `json:"Plan"`
						}
						require.NoError(t, json.Unmarshal([]byte(explained), &plans))
						for _, node := range plans[0].Plan.all() {
							where := fmt.Sprintf("%s by %v in %s, %s", name, q.By, zone, node.Relation)
							require.False(t, strings.HasPrefix(node.Relation, "ledger_") || node.Relation == "revenue_schedules", "%s reads a book", where)
							if slices.Contains(indexed, node.Relation) {
								require.NotEqual(t, "Seq Scan", node.Type, "%s is scanned whole: %s", where, explained)
							}
						}
						planned++
					}
				}
			}
		}
	}
	require.Greater(t, planned, 40)

	// The balances on 25 June, read on 25 June, and June, read once it
	// closed, read the same once a later sale and a spend have landed. June
	// was still open on 25 June: its share of the plan is recognised as it
	// ends.
	a.clock.Advance(10*24*time.Hour + time.Hour)
	require.False(t, runPass(t, fleet))
	june := billing.QueryMetricsParams{Measures: []string{"recognized_revenue", "cash"}, By: []string{"account"}, Range: &billing.MetricsRange{From: isoDay(y, time.June, 1), To: isoDay(y, time.June, 30)}}
	sold := billing.QueryMetricsParams{Measures: []string{"credits_sold"}, By: []string{"product_id"}, Range: june.Range}
	held := billing.QueryMetricsParams{Measures: []string{"balance"}, By: []string{"account"}, Range: &billing.MetricsRange{From: isoDay(y, time.June, 1), To: isoDay(y, time.June, 25)}}
	read := func(q billing.QueryMetricsParams) []map[string]any { return metricTable(t, a.alpha, q) }
	heldBefore := read(held)
	require.NotEmpty(t, keyed(t, heldBefore, "balance", "account"))

	a.clock.advanceTo(time.Date(y, time.July, 2, 0, 0, 0, 0, time.UTC))
	require.False(t, runPass(t, fleet))
	before, soldBefore := read(june), read(sold)
	require.NotZero(t, keyed(t, before, "recognized_revenue", "account")["subscription_revenue"], "June's share of the plan, recognised as June ended")
	s.buy(t, s.pack(t, "s19-later", 11_000_000, amount("10 USD"), 30), 10_000_000, "s19-later")
	s.spend(t, 1_000_000, "s19-later-spend")
	require.ElementsMatch(t, before, read(june), "a past month reads what it read then")
	require.ElementsMatch(t, soldBefore, read(sold), "a past month's credits sold read what they read then")
	require.ElementsMatch(t, heldBefore, read(held), "a past balance reads what it read then")
}
