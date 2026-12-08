//go:build integration

package critical_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
)

// A merchant's test PSPs' money counts until it has a live PSP, then never:
// not as cash, revenue, MRR, credit sold or a fleet tile. Money with no PSP
// always counts.
func TestLiveMoneyOnly(t *testing.T) {
	t.Run("OR-J53-S48/a-test-psps-sale-is-no-cash-revenue-or-mrr-once-the-merchant-has-a-live-psp", liveMoneyOnly)
}

// Before launch Alice buys a $20 monthly plan and a $10 credit pack on the
// merchant's test Stripe account, spends a credit, and pays a $5 invoice by
// bank transfer (no PSP). The merchant then declares a live CCBill account. From then on
// only the $5 counts: the plan's MRR leaves the projected rollups, a refund
// of the pack moves no cash, and the credit it bought earns no revenue when
// spent, given back or not. Usage owed on the test account is no receivable
// and its credit no liability. The fleet tiles count live money only, before
// launch too.
func liveMoneyOnly(t *testing.T) {
	s := newCreditShop(t)
	a := s.a
	start := a.clock.Now().Add(-time.Hour)
	testPSP := pspIDs(t, a.alpha)["stripe"]
	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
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
	// rolled is the test PSP's MRR in the hourly rollups, all products.
	rolled := func() int64 {
		var n int64
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT COALESCE(sum(mrr_delta), 0)::bigint FROM "+pgx.Identifier{a.schema, "mrr_rollup_hourly"}.Sanitize()+
			" WHERE merchant_id = $1 AND psp_id = $2 AND product_id = $3", a.alpha.MerchantID().UUID(), testPSP, uuid.Nil).Scan(&n)) // uuid.Nil: all products
		return n
	}
	fleetUSD := func() int64 {
		rows, err := database.GenDirectory().FleetRevenueByCurrency(t.Context(), gen.FleetRevenueByCurrencyParams{Since: start})
		require.NoError(t, err)
		for _, r := range rows {
			if r.Currency == "USD" {
				return r.SettledAmount
			}
		}
		return 0
	}
	// money reads measures over the range so far; a different order each
	// time, as a result is cached for metrics.CacheTTL.
	money := func(measures ...string) map[string]int64 {
		out := map[string]int64{}
		for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: measures, Filters: map[string][]string{"currency": {"USD"}},
			Range: &billing.MetricsRange{From: start.Format(time.RFC3339), To: a.clock.Now().Add(time.Minute).Format(time.RFC3339)}}) {
			for _, m := range measures {
				if row[m] != nil {
					out[m] += whole(t, row[m])
				}
			}
		}
		return out
	}
	// held is a balance account at the end of the last days, in currency; a
	// different days each time, as a result is cached.
	held := func(account, currency, last string) int64 {
		var n int64
		for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"balance"}, Range: &billing.MetricsRange{Last: last},
			Filters: map[string][]string{"account": {account}, "currency": {currency}}}) {
			if row["balance"] != nil {
				n += whole(t, row["balance"])
			}
		}
		return n
	}
	// railHealth is the fleet's rail health: each rail's attempts and chargebacks.
	railHealth := func() map[string][3]int64 {
		rows, err := database.GenDirectory().FleetRailHealth(t.Context(), gen.FleetRailHealthParams{Since: start})
		require.NoError(t, err)
		out := map[string][3]int64{}
		for _, r := range rows {
			out[r.Rail] = [3]int64{r.Succeeded, r.Failed, r.Chargebacks}
		}
		return out
	}
	span := func() *billing.MetricsRange {
		return &billing.MetricsRange{From: start.Format(time.RFC3339), To: a.clock.Now().Add(time.Minute).Format(time.RFC3339)}
	}

	plan := mrrPlan(t, a.alpha, "live-plan", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalMonths: ptr(1)}})
	buyMRRPlan(t, a, s.p, plan, 20_000_000, "live-plan")
	pack, packGrant := s.buy(t, s.pack(t, "live-pack", 10_000_000, 10_000_000, 30), 10_000_000, "live-pack")
	invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: s.customer, Lines: []billing.LineParams{{PriceID: oneTimePrice(t, a, "transfer", 5_000_000)}}},
		openrails.WithIdempotencyKey("live-transfer"))
	require.NoError(t, err)
	_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: decUSD(5_000_000), TransactionID: "live-transfer"})
	require.NoError(t, err)
	s.spend(t, 1_000_000, "live-spend-before")
	// $3 of usage owed on a usage invoice whose collection was tried on the
	// test account and failed, as a decline leaves it.
	s.owe(t, 3_000_000, "live-owe")
	_, err = a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+" SET psp_id = $2 WHERE merchant_id = $1 AND origin = 'usage' AND currency = 'USD'",
		a.alpha.MerchantID().UUID(), testPSP)
	require.NoError(t, err)
	project()

	// Before launch the test account's money is the test book's own metrics,
	// while live fleet tiles exclude test books completely.
	assert.Equal(t, map[string]int64{"cash": 35_000_000, "mrr": 20_000_000, "credits_sold": 10_000_000}, money("cash", "mrr", "credits_sold"))
	before := revenueIn(t, a.alpha, span(), "USD")
	assert.EqualValues(t, 5_000_000, before["one_time_revenue"], "the transfer")
	assert.Positive(t, before["usage_revenue"], "the credit spent: %v", before)
	assert.EqualValues(t, 20_000_000, rolled(), "the plan's MRR is projected")
	assert.Zero(t, fleetUSD(), "a fleet tile counts no test-environment money")
	assert.Empty(t, railHealth(), "nor rail health its attempts")
	assert.EqualValues(t, 3_000_000, held("usage_receivable", "USD", "1d"), "the usage owed")
	assert.EqualValues(t, 9_000_000, held("customer_units", walletUnit, "1d"), "the pack's nine credits left")

	// Defense-in-depth for pre-firewall upgraded books: once a live merchant
	// row holds a live PSP alongside historical test-PSP rows, livemoney
	// excludes the test PSP's MRR, cash, revenue, receivables and liabilities.
	_, err = a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "merchants"}.Sanitize()+" SET environment = 'live' WHERE id = $1", a.alpha.MerchantID().UUID())
	require.NoError(t, err)
	livePSPID := uuid.New()
	require.NoError(t, booksTx(t, a.world, func(ctx context.Context, q *gen.Queries) error {
		row, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: livePSPID, MerchantID: a.alpha.MerchantID().UUID(), Key: "ccbill-live", Rail: "ccbill", Environment: "live", AccountID: "999999-0000",
		})
		if err != nil {
			return err
		}
		return q.EnqueueTestPSPMRRRecompute(ctx, gen.EnqueueTestPSPMRRRecomputeParams{MerchantID: a.alpha.MerchantID().UUID(), PspID: row.ID})
	}))
	var live int
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "psps"}.Sanitize()+" WHERE merchant_id = $1 AND live", a.alpha.MerchantID().UUID()).Scan(&live))
	require.Equal(t, 1, live, "the live account is recorded")
	project()
	assert.Zero(t, rolled(), "the first live PSP projects the plan's MRR out of the rollups")

	// After launch: a refund of the pack and a credit it bought spent.
	_, err = a.alpha.Payments().Refund(t.Context(), pack, billing.RefundPaymentParams{Amount: decUSD(4_000_000), Reason: "Part of the pack"}, openrails.WithIdempotencyKey("live-pack-refund"))
	require.NoError(t, err)
	s.spend(t, 1_000_000, "live-spend-after")
	// Two credits of the pack's given back, one spent again: the given-back
	// grant is worth what the pack was.
	require.NoError(t, booksTx(t, a.world, func(ctx context.Context, q *gen.Queries) error {
		_, err := ledger.NewBook(q, a.alpha.MerchantID().UUID(), a.clock.Now).GiveBack(ctx, s.customer.UUID(), walletUnit, 2_000_000,
			ledger.Coord{Operation: ledger.OpCapture, Source: "critical"}, "live-given-back:"+packGrant.UUID().String(), nil, nil)
		return err
	}))
	s.spend(t, 1_000_000, "live-spend-given-back")
	// $10 of dollar credit bought on the test account: $4 spent, $2 of it
	// given back and $1 of that spent again.
	usdGrant := s.issue(t, "USD", 10_000_000, 10_000_000, s.cardPayment(t, 10_000_000, "live-usd-credit"))
	require.NoError(t, booksTx(t, a.world, func(ctx context.Context, q *gen.Queries) error {
		book := ledger.NewBook(q, a.alpha.MerchantID().UUID(), a.clock.Now)
		if _, err := book.Spend(ctx, s.customer.UUID(), "USD", 4_000_000, s.customer.String(), "critical", ledger.Coord{Operation: ledger.OpCapture, Source: "critical", SourceID: "live-usd-spend"}); err != nil {
			return err
		}
		if _, err := book.GiveBack(ctx, s.customer.UUID(), "USD", 2_000_000, ledger.Coord{Operation: ledger.OpCapture, Source: "critical"}, "live-usd-given-back:"+usdGrant.String(), nil, nil); err != nil {
			return err
		}
		_, err := book.Spend(ctx, s.customer.UUID(), "USD", 1_000_000, s.customer.String(), "critical", ledger.Coord{Operation: ledger.OpCapture, Source: "critical", SourceID: "live-usd-spend-again"})
		return err
	}))

	assert.Equal(t, map[string]int64{"cash": 5_000_000, "mrr": 0, "credits_sold": 0}, money("credits_sold", "mrr", "cash"), "the transfer alone: no test sale, refund, MRR or credit sold")
	assert.Equal(t, map[string]int64{"one_time_revenue": 5_000_000}, revenueIn(t, a.alpha, span(), "USD"), "the transfer alone: no credit the test money bought earns any, given back or not")
	assert.EqualValues(t, 5_000_000, fleetUSD())
	assert.Zero(t, held("usage_receivable", "USD", "2d"), "the test account's usage owed is no receivable")
	assert.Zero(t, held("customer_units", walletUnit, "2d"), "credit the test money bought, given back or not, is no liability")
}
