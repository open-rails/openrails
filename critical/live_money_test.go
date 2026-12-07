//go:build integration

package critical_test

import (
	"maps"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/db/gen"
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
// spent. The fleet tiles count live money only, before launch too.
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
	span := func() *billing.MetricsRange {
		return &billing.MetricsRange{From: start.Format(time.RFC3339), To: a.clock.Now().Add(time.Minute).Format(time.RFC3339)}
	}

	plan := mrrPlan(t, a.alpha, "live-plan", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalMonths: ptr(1)}})
	buyMRRPlan(t, a, s.p, plan, 20_000_000, "live-plan")
	pack, _ := s.buy(t, s.pack(t, "live-pack", 10_000_000, 10_000_000, 30), 10_000_000, "live-pack")
	invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: s.customer, Lines: []billing.LineParams{{PriceID: oneTimePrice(t, a, "transfer", 5_000_000)}}},
		openrails.WithIdempotencyKey("live-transfer"))
	require.NoError(t, err)
	_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: decUSD(5_000_000), TransactionID: "live-transfer"})
	require.NoError(t, err)
	s.spend(t, 1_000_000, "live-spend-before")
	project()

	// Before launch the test account's money is the books.
	assert.Equal(t, map[string]int64{"cash": 35_000_000, "mrr": 20_000_000, "credits_sold": 10_000_000}, money("cash", "mrr", "credits_sold"))
	before := revenueIn(t, a.alpha, span(), "USD")
	assert.EqualValues(t, 5_000_000, before["one_time_revenue"], "the transfer")
	assert.Positive(t, before["usage_revenue"], "the credit spent: %v", before)
	assert.EqualValues(t, 20_000_000, rolled(), "the plan's MRR is projected")
	assert.EqualValues(t, 5_000_000, fleetUSD(), "a fleet tile counts no test money, before launch either")

	// Go live: the declaration registers a live CCBill account. A live PSP
	// is refused beside a test seam, so the engine boots once without them.
	seams := a.deps
	a.deps.Clock, a.deps.StripeTransport, a.deps.NMITransport, a.deps.FXTransport, a.deps.BasisTheoryTransport = nil, nil, nil, nil, nil
	a.deps.ProviderEndpoints = embedded.ProviderEndpoints{}
	a.restartWith(t, func(cfg *embedded.Config) {
		m := cfgMerchant(*cfg, "alpha")
		m.PSPs = maps.Clone(m.PSPs)
		m.PSPs["ccbill-live"] = embedded.CCBillPSP{ClientAccnum: "999999", ClientSubacc: "0000", Environment: billing.EnvironmentLive, Salt: "critical-ccbill-salt"}.PSPConfig()
		setCfgMerchant(cfg, "alpha", m)
	})
	var live int
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "psps"}.Sanitize()+" WHERE merchant_id = $1 AND live", a.alpha.MerchantID().UUID()).Scan(&live))
	require.Equal(t, 1, live, "the declaration registered the live account")
	a.deps = seams
	a.restartWith(t, func(cfg *embedded.Config) {
		m := cfgMerchant(*cfg, "alpha")
		m.PSPs = maps.Clone(m.PSPs)
		delete(m.PSPs, "ccbill-live")
		setCfgMerchant(cfg, "alpha", m)
	})
	project()
	assert.Zero(t, rolled(), "the first live PSP projects the plan's MRR out of the rollups")

	// After launch: a refund of the pack and a credit it bought spent.
	_, err = a.alpha.Payments().Refund(t.Context(), pack, billing.RefundPaymentParams{Amount: decUSD(4_000_000), Reason: "Part of the pack"}, openrails.WithIdempotencyKey("live-pack-refund"))
	require.NoError(t, err)
	s.spend(t, 1_000_000, "live-spend-after")

	assert.Equal(t, map[string]int64{"cash": 5_000_000, "mrr": 0, "credits_sold": 0}, money("credits_sold", "mrr", "cash"), "the transfer alone: no test sale, refund, MRR or credit sold")
	assert.Equal(t, map[string]int64{"one_time_revenue": 5_000_000}, revenueIn(t, a.alpha, span(), "USD"), "the transfer alone: no credit the test money bought earns any")
	assert.EqualValues(t, 5_000_000, fleetUSD())
}
