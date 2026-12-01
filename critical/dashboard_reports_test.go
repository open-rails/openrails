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
	t.Run("OR-J38-S64/console-explorer-reads-plain-names-and-picks-a-product-by-name", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "gold", DisplayName: "Gold membership", Entitlements: []string{"gold:paid"}})
		require.NoError(t, err)
		_, err = a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: product.ID, Key: "gold-monthly", UnitAmount: 10_000_000, Currency: "USD",
			BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)})
		require.NoError(t, err)
		staff := consoleStaff(t, a, "console-explorer", billing.MerchantMetricsRead)
		consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}, "product": "Gold membership"}, nil,
			"console-explorer-reads-plain-names-and-picks-a-product-by-name")
	})
	t.Run("OR-J38-S65/console-marks-figures-resting-on-legacy-records", legacyMarks)
}

// A weekly NMI member's renewals 22 and 15 days ago are known only from what
// a legacy book reported (approved; declined, then approved two days later),
// unread at NMI: the overview's first-try tile and the Monthly renewals
// report carry the legacy records mark.
func legacyMarks(t *testing.T) {
	c := newClaimWorld(t)
	m := c.schedule(t, c.now.Add(-120*claimDay), c.now.Add(3*claimDay))
	due := func(k int) time.Time { return m.start.Add(time.Duration(7*k) * claimDay) }
	res := c.importBook(t, c.reportedBook(m, c.now.Add(3*claimDay), nil, []billing.DeclaredReportedAttempt{
		renewal(m, "1", "7100001", true, due(14).Add(time.Hour)),
		renewal(m, "2", "7100002", false, due(15).Add(time.Hour)), renewal(m, "3", "7100003", true, due(15).Add(2*claimDay))}))
	require.Empty(t, res.Blocked, "%v", res.Reasons)
	staff := consoleStaff(t, c.a, "console-legacy", billing.MerchantMetricsRead)
	consoleBrowser(t, c.a, map[string]any{"tokens": map[string]string{"staff": staff}}, nil, "console-marks-figures-resting-on-legacy-records")
}

// Alice's monthly renewal comes due at noon on a month's last day and is
// declined; the retry two days later, in the next month, collects it. The
// Monthly renewals report counts it paid in the month it came due, as the
// renewal measures count it recovered there, not in the month its payment
// went through.
func renewalsReport(t *testing.T) {
	day := 24 * time.Hour
	first := monthsAgo(2)
	due := first.AddDate(0, 1, 0).Add(-12 * time.Hour)
	a, p, sub := purchasedMembershipWith(t, 30*24, func(w *world) { w.clock.Advance(due.Add(-30 * day).Sub(w.clock.Now())) })
	require.True(t, sub.CurrentPeriodEndsAt.Equal(due))
	enableLifecycleMaintenance(t, a)
	p.core.SetDecline("4242", "insufficient_funds")
	a.clock.Advance(due.Sub(a.clock.Now()))
	fleet := startFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	require.Eventually(t, func() bool {
		declined, err := a.alpha.GetSubscription(t.Context(), sub.ID)
		return err == nil && declined.Dunning != nil && declined.Dunning.NextRetryAt != nil && declined.Dunning.NextRetryAt.Equal(due.Add(2*day))
	}, 20*time.Second, 20*time.Millisecond, "the renewal is declined and retried in two days")
	p.core.SetDecline("4242", "")
	a.clock.Advance(due.Add(2 * day).Sub(a.clock.Now()))
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	require.Eventually(t, func() bool {
		renewed, err := a.alpha.GetSubscription(t.Context(), sub.ID)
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
