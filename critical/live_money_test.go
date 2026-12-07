//go:build integration

package critical_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
)

// A merchant's test PSPs' money counts until it has a live PSP, then never:
// not as cash, revenue, MRR or a subscriber.
func TestLiveMoneyOnly(t *testing.T) {
	t.Run("OR-J53-S48/a-test-psps-sale-is-no-cash-revenue-or-mrr-once-the-merchant-has-a-live-psp", liveMoneyOnly)
}

// The membership ($10) sells on one test NMI account and Gold ($20) on
// another, three months each: before launch both are the merchant's books.
// Gold's account then goes live: the membership's MRR leaves the projected
// rollups, and Gold is all cash, revenue and MRR count.
func liveMoneyOnly(t *testing.T) {
	c := newNMIAccounts(t, nil, "nmi-two")
	a := c.a
	ids := pspIDs(t, a.alpha)
	testPSP, livePSP := billing.PSPID(ids["nmi"]), billing.PSPID(ids["nmi-two"])
	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
	// project runs the background projector's passes until none has work.
	project := func() {
		for range 20 {
			n, err := mrrhistory.RunProjectorPass(t.Context(), database.DataPool(), 100, mrrhistory.DefaultProjectorBatchSize)
			require.NoError(t, err)
			if n == 0 {
				return
			}
		}
		t.Fatal("the projector never caught up")
	}
	// rolled is the PSP's MRR in the hourly rollups, all products together.
	rolled := func(psp billing.PSPID) int64 {
		var n int64
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT COALESCE(sum(mrr_delta), 0)::bigint FROM "+pgx.Identifier{a.schema, "mrr_rollup_hourly"}.Sanitize()+
			" WHERE merchant_id = $1 AND psp_id = $2 AND product_id = $3", a.alpha.MerchantID().UUID(), psp.UUID(), uuid.Nil).Scan(&n)) // uuid.Nil: all products
		return n
	}

	from := c.now.AddDate(0, 0, -70)
	next := from.AddDate(0, 0, 90)
	usd := map[string][]string{"currency": {"USD"}}
	window := &billing.MetricsRange{From: from.AddDate(0, 0, -1).Format(time.RFC3339), To: c.now.Format(time.RFC3339)}
	sell := func(psp, plan, amount string, price billing.PriceID) {
		buyer := billing.CustomerID(uuid.New())
		m := nmiStint(c, buyer, plan, amount, 30, from, next, time.Time{})
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: buyer}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "stint-" + plan, Customer: buyer, Price: price, Rail: "nmi", RailSubscriptionID: m.schedule, PSP: billing.PSPRef{Key: psp}}}})
		require.Len(t, res.Imported, 1, "%v", res.Reasons)
		readNMI(t, c)
	}

	member := nmiPlanPrice(t, c, "nmi", "member", "10.00", 30)
	sell("nmi", "member", "10.00", member)
	gold := nmiPlanPrice(t, c, "nmi-two", "gold", "20.00", 30)
	sell("nmi-two", "gold", "20.00", gold)
	require.Equal(t, 6, c.count(t, "payments", "reversal_kind IS NULL AND amount > 0"), "both accounts' three sales are recorded")
	project()
	require.EqualValues(t, 10_000_000, rolled(testPSP), "before launch the membership's MRR is projected")
	row := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash", "mrr", "subscribers"}, Filters: usd, Range: window}))
	require.EqualValues(t, 90_000_000, whole(t, row["cash"]), "with no live PSP the test accounts' sales are the books")
	require.EqualValues(t, 30_000_000, whole(t, row["mrr"]))

	// A live PSP is refused beside the fake NMI (declared or taking a sale),
	// so Gold's account goes live in its row, in a transaction that runs the
	// first live PSP's registration step: test subscriptions project again.
	require.NoError(t, database.DataPool().MerchantTx(t.Context(), a.alpha.MerchantID(), func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "UPDATE billing.psps SET environment = 'live', created_at = now() WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), livePSP.UUID()); err != nil {
			return err
		}
		return gen.New(tx).EnqueueTestPSPMRRRecompute(ctx, gen.EnqueueTestPSPMRRRecomputeParams{MerchantID: a.alpha.MerchantID().UUID(), PspID: livePSP.UUID()})
	}))
	project()
	require.Zero(t, rolled(testPSP), "the first live PSP projects the membership's MRR out of the rollups")
	require.EqualValues(t, 20_000_000, rolled(livePSP))

	// Another plan: a result is cached for metrics.CacheTTL, writes or not.
	row = only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"subscribers", "mrr", "cash"}, Filters: usd, Range: window}))
	require.EqualValues(t, 60_000_000, whole(t, row["cash"]), "Gold's three sales, none of the test account's")
	require.EqualValues(t, 20_000_000, whole(t, row["mrr"]), "Gold's MRR alone")
	require.EqualValues(t, 1, whole(t, row["subscribers"]), "the test account's subscriber is none")

	goldPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", gold)
	require.NoError(t, err)
	products := map[string]bool{}
	for _, r := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"recognized_revenue"}, By: []string{"product_id"}, Filters: usd, Range: window}) {
		if whole(t, r["recognized_revenue"]) != 0 {
			products[r["product_id"].(string)] = true
		}
	}
	require.Equal(t, map[string]bool{goldPrice.ProductID.String(): true}, products, "revenue is Gold's alone")
}
