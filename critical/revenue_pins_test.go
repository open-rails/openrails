//go:build integration

package critical_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// Public reads of the money figures: recognised revenue, balances, credits
// sold and fees through the metrics API, and a customer's balance
// transactions. They pin what the scenarios also read from stored rows.

// window spans the world's clock and the database's, ninety days back and
// three ahead: a range holding every point event of a scenario whose
// services are over or none.
func window(w *world) *billing.MetricsRange {
	from, to := w.clock.Now(), time.Now()
	if to.Before(from) {
		from, to = to, from
	}
	return &billing.MetricsRange{From: from.Add(-90 * 24 * time.Hour).UTC().Format(time.RFC3339), To: to.Add(72 * time.Hour).UTC().Format(time.RFC3339)}
}

// instants is the range [from, to) of two instants.
func instants(from, to time.Time) *billing.MetricsRange {
	return &billing.MetricsRange{From: from.UTC().Format(time.RFC3339), To: to.UTC().Format(time.RFC3339)}
}

// revenueIn is recognized_revenue in currency over r, by account.
func revenueIn(t *testing.T, client *openrails.Client, r *billing.MetricsRange, currency string) map[string]int64 {
	t.Helper()
	return keyed(t, metricTable(t, client, billing.QueryMetricsParams{Measures: []string{"recognized_revenue"}, By: []string{"account"}, Range: r,
		Filters: map[string][]string{"currency": {currency}}}), "recognized_revenue", "account")
}

// netRevenueIn is net revenue in currency over r: every account summed.
func netRevenueIn(t *testing.T, client *openrails.Client, r *billing.MetricsRange, currency string) int64 {
	t.Helper()
	var net int64
	for _, row := range metricTable(t, client, billing.QueryMetricsParams{Measures: []string{"recognized_revenue"}, Range: r,
		Filters: map[string][]string{"currency": {currency}}}) {
		net += whole(t, row["recognized_revenue"])
	}
	return net
}

// revenueByMonth is recognized_revenue in currency by accounting month and
// account ("2006-01|account") over the inclusive days from..to.
func revenueByMonth(t *testing.T, client *openrails.Client, zone *time.Location, from, to, currency string) map[string]int64 {
	t.Helper()
	rows := metricTable(t, client, billing.QueryMetricsParams{Measures: []string{"recognized_revenue"}, By: []string{"time", "account"}, Grain: "month",
		Range: &billing.MetricsRange{From: from, To: to}, Filters: map[string][]string{"currency": {currency}}})
	out := map[string]int64{}
	for _, row := range rows {
		at, err := time.Parse(time.RFC3339, fmt.Sprint(row["time"]))
		require.NoError(t, err)
		if n := whole(t, row["recognized_revenue"]); n != 0 {
			out[at.In(zone).Format("2006-01")+"|"+fmt.Sprint(row["account"])] += n
		}
	}
	return out
}

// held is a balance account's value in currency as r ends.
func held(t *testing.T, client *openrails.Client, account, currency string, r *billing.MetricsRange) int64 {
	t.Helper()
	var total int64
	for _, row := range metricTable(t, client, billing.QueryMetricsParams{Measures: []string{"balance"}, Range: r,
		Filters: map[string][]string{"account": {account}, "currency": {currency}}}) {
		total += whole(t, row["balance"])
	}
	return total
}

// heldAsDayEnds is held as day (YYYY-MM-DD) ends in the merchant's zone.
func heldAsDayEnds(t *testing.T, client *openrails.Client, account, currency, day string) int64 {
	t.Helper()
	return held(t, client, account, currency, &billing.MetricsRange{From: day, To: day})
}

// creditsSoldIn is credits_sold in currency over r.
func creditsSoldIn(t *testing.T, client *openrails.Client, r *billing.MetricsRange, currency string) int64 {
	t.Helper()
	return split(t, metricTable(t, client, billing.QueryMetricsParams{Measures: []string{"credits_sold"}, By: []string{"currency"}, Range: r}), "currency", "credits_sold")[currency]
}

// feesIn is the processor fees cash read in currency over r: negative, as
// they left the cash.
func feesIn(t *testing.T, client *openrails.Client, r *billing.MetricsRange, currency string) int64 {
	t.Helper()
	var total int64
	for _, row := range metricTable(t, client, billing.QueryMetricsParams{Measures: []string{"cash"}, Range: r,
		Filters: map[string][]string{"cash_kind": {"fee"}, "currency": {currency}}}) {
		total += whole(t, row["cash"])
	}
	return total
}

// balanceMoves sums a customer's balance transactions in currency by type,
// as ListBalanceTransactions signs them.
func balanceMoves(t *testing.T, client *openrails.Client, customer billing.CustomerID, currency catalog.Currency) map[billing.BalanceTransactionType]int64 {
	t.Helper()
	out := map[billing.BalanceTransactionType]int64{}
	params := billing.BalanceTransactionListParams{Currency: currency, PageRequest: billing.PageRequest{Limit: 100}}
	for {
		page, err := client.ListBalanceTransactions(t.Context(), customer, params)
		require.NoError(t, err)
		for _, tx := range page.Items {
			out[tx.Type] += tx.Amount
		}
		if page.Next == "" {
			return out
		}
		params.Cursor = page.Next
	}
}
