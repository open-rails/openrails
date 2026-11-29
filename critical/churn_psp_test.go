//go:build integration

package critical_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
)

// Churn per PSP counts each PSP's subscriptions: of those adding MRR on it as
// the period began, the share whose MRR there went to none in it. A cancel
// its movement replaces on another PSP is churn on neither; the overall rate
// still counts customers.
func TestChurnByPSP(t *testing.T) {
	t.Run("OR-J53-S16/churn-per-psp-is-each-psps-subscriptions-and-a-move-between-psps-is-churn-on-neither", churnByPSP)
}

// Five customers, a month: on NMI, Xavier, Yara and Zoe hold Gold ($20) as
// it begins; on CCBill, Wes and Val hold a membership ($10). On its 15th
// Yara and Wes cancel, and Xavier moves from NMI's Gold to a CCBill
// membership at the same instant, one movement. NMI loses one of three, CCBill
// one of two; the customers lose two of five, Xavier staying one.
func churnByPSP(t *testing.T) {
	iw := bootImportWorld(t, "nmi", "ccbill")
	iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
	_, err := iw.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "gold", DisplayName: "Gold", Entitlements: []string{"member:gold"}})
	require.NoError(t, err)
	gold, err := iw.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductKey: "gold", Key: "nmi-gold", PSP: "nmi", PlanID: "gold"})
	require.NoError(t, err)
	member := ccbillMemberPrice(t, iw.alpha)

	now := iw.clock.Now().UTC().Truncate(time.Second)
	month := time.Date(now.Year(), now.Month()-10, 1, 0, 0, 0, 0, time.UTC)
	before, moved, after := month.AddDate(0, 0, -200), month.Add(14*24*time.Hour+12*time.Hour), month.AddDate(0, 0, 60)
	xavier, yara, zoe, wes, val := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
	n := 0
	stint := func(customer billing.CustomerID, rail billing.Rail, price billing.PriceID, from, to time.Time) billing.DeclaredSubscription {
		n++
		ref := fmt.Sprintf("41000000%02d", n)
		if rail == "ccbill" {
			ref = fmt.Sprintf("9100000000000000%02d", n)
		}
		end := to
		return billing.DeclaredSubscription{SourceID: fmt.Sprintf("stint-%d", n), Customer: customer, Price: price, Rail: rail, RailSubscriptionID: ref,
			StartedAt: from, PaidThrough: &end, Cancel: billing.CancelEvidence{Kind: "user_canceled", At: to}}
	}
	pass := func(psp string, customers []billing.CustomerID, subs ...billing.DeclaredSubscription) {
		t.Helper()
		declared := make([]billing.DeclaredCustomer, len(customers))
		for i, c := range customers {
			declared[i] = billing.DeclaredCustomer{Customer: c}
		}
		res, err := iw.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: psp}, Customers: declared, Subscriptions: subs})
		require.NoError(t, err)
		require.Len(t, res.Imported, len(subs), "%v", res.Reasons)
	}
	pass("nmi", []billing.CustomerID{xavier, yara, zoe},
		stint(xavier, "nmi", gold.ID, before, moved), stint(yara, "nmi", gold.ID, before, moved), stint(zoe, "nmi", gold.ID, before, after))
	pass("ccbill", []billing.CustomerID{xavier, wes, val},
		stint(xavier, "ccbill", member, moved, after), stint(wes, "ccbill", member, before, moved), stint(val, "ccbill", member, before, after))

	var move *mrrMove
	for _, m := range mrrMoves(t, iw.world, iw.alpha, xavier) {
		if m.OccurredAt.Equal(moved) {
			move = &m
		}
	}
	require.NotNil(t, move, "Xavier's move is a movement")
	require.Equal(t, "contraction", move.Kind)
	require.Equal(t, 2, move.Lines, "the NMI plan ends and the CCBill one begins in one movement")

	psps, err := iw.alpha.ListPSPs(t.Context(), billing.PSPListParams{})
	require.NoError(t, err)
	keys := map[string]string{}
	for _, p := range psps.Items {
		keys[p.ID.String()] = p.Key
	}
	window := &billing.MetricsRange{From: month.Format(time.DateOnly), To: month.AddDate(0, 1, -1).Format(time.DateOnly)}
	voluntary := map[string][]string{"churn_type": {"voluntary"}}
	rates := map[string]float64{}
	for _, row := range metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"subscriber_churn_rate"}, By: []string{"psp"}, Range: window, Filters: voluntary}) {
		rates[keys[fmt.Sprint(row["psp"])]] = fraction(t, row["subscriber_churn_rate"])
	}
	require.Equal(t, map[string]float64{"nmi": 1.0 / 3, "ccbill": 0.5}, rates, "Yara of NMI's three, Wes of CCBill's two; Xavier's move is churn on neither")
	overall := only(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"subscriber_churn_rate"}, Range: window, Filters: voluntary}))
	require.InDelta(t, 0.4, fraction(t, overall["subscriber_churn_rate"]), 1e-12, "two customers of five: the PSPs' rates do not sum to it")

	// Filtered to NMI, Xavier's replacement on CCBill still clears his loss.
	var nmi string
	for id, key := range keys {
		if key == "nmi" {
			nmi = id
		}
	}
	filtered := only(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"subscriber_churn_rate"}, Range: window,
		Filters: map[string][]string{"churn_type": {"voluntary"}, "psp": {nmi}}}))
	require.InDelta(t, 1.0/3, fraction(t, filtered["subscriber_churn_rate"]), 1e-12)
	byMonth := map[string]float64{}
	for _, row := range metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"subscriber_churn_rate"}, By: []string{"time"}, Grain: "month",
		Range: window, Filters: map[string][]string{"churn_type": {"voluntary"}, "psp": {nmi}}}) {
		byMonth[fmt.Sprint(row["time"])] = fraction(t, row["subscriber_churn_rate"])
	}
	require.Equal(t, map[string]float64{month.Format(time.RFC3339): 1.0 / 3}, byMonth, "by month the same")
}
