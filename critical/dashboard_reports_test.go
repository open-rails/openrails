//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

// The dashboard's Reports page and range picker as a merchant reads them.
func TestDashboardReports(t *testing.T) {
	t.Run("OR-J38-S62/console-reports-count-renewals-paid-by-the-month-they-came-due", renewalsReport)
	t.Run("OR-J38-S63/console-range-presets-count-back-in-their-own-unit", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		staff := consoleStaff(t, a, "console-ranges", billing.MerchantMetricsRead)
		consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}}, nil, "console-range-presets-count-back-in-their-own-unit")
	})
	t.Run("OR-J38-S64/console-widget-editor-reads-plain-names-and-picks-a-product-by-name", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "gold", DisplayName: "Gold membership", Entitlements: []string{"gold:paid"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "gold-monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000),
			BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
		require.NoError(t, err)
		staff := consoleStaff(t, a, "console-widget-editor", billing.MerchantMetricsRead, billing.MerchantConfigRead, billing.MerchantConfigManage)
		consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}, "product": "Gold membership"}, nil,
			"console-widget-editor-reads-plain-names-and-picks-a-product-by-name")
	})
}

// Alice's monthly renewal comes due at noon on a month's last day and is
// declined; the retry two days later, in the next month, collects it. The
// Monthly renewals report counts it paid in the month it came due, as the
// renewal measures count it recovered there, not in the month its payment
// went through.
func renewalsReport(t *testing.T) {
	day := 24 * time.Hour
	var next time.Time
	a, p, sub := purchasedMembershipWith(t, 30*24, beforeMonthStart(&next, 30*day+12*time.Hour))
	first, due := next.AddDate(0, -1, 0), next.Add(-12*time.Hour)
	require.True(t, sub.CurrentPeriodEndsAt.Equal(due))
	enableLifecycleMaintenance(t, a)
	p.core.SetDecline("4242", "insufficient_funds")
	a.clock.advanceTo(due)
	fleet := startFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	var nextRetry time.Time
	eventually(t, func() bool {
		declined, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		if err != nil || declined.Dunning == nil || declined.Dunning.NextRetryAt == nil {
			return false
		}
		nextRetry = *declined.Dunning.NextRetryAt
		return true
	}, 20*time.Second, 20*time.Millisecond, "the renewal is declined and its smart retry is scheduled")
	require.False(t, nextRetry.Before(next), "the retry lands in the next month")
	p.core.SetDecline("4242", "")
	a.clock.advanceTo(nextRetry)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	eventually(t, func() bool {
		renewed, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		return err == nil && renewed.Status == billing.SubscriptionActive && renewed.CurrentPeriodStartsAt != nil && renewed.CurrentPeriodStartsAt.Equal(due)
	}, 20*time.Second, 20*time.Millisecond, "the retry collects the renewal")

	months := &billing.MetricsRange{From: first.Format(time.DateOnly), To: first.AddDate(0, 2, -1).Format(time.DateOnly)}
	paid := map[string][]string{"outcome": {"approved", "recovered"}}
	require.Equal(t, map[string]int64{first.Format(time.RFC3339): 1}, split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"rebills"},
		By: []string{"time"}, Grain: "month", Range: months, Filters: paid}), "time", "rebills"), "paid in the month it came due")

	staff := consoleStaff(t, a, "console-reports", billing.MerchantMetricsRead)
	consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff},
		"from": months.From, "to": months.To, "due": first.Format("2006-01"), "paid": first.AddDate(0, 1, 0).Format("2006-01")},
		nil, "console-reports-count-renewals-paid-by-the-month-they-came-due")
}
