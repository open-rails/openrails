//go:build integration

package critical_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

// A plan sold through several PSPs is one plan: its provider prices on its
// terms are its variants.
func TestPlanVariants(t *testing.T) {
	t.Run("OR-J53-S32/a-providers-price-on-a-plans-terms-is-that-plan", providerVariants)
}

// The member product sells $10 a month as the merchant's own price and as
// two CCBill FlexForms on the same terms: one plan, so the overview has no
// Plans section, and a member imported on a FlexForm began on the
// merchant's plan and holds it. A FlexForm at $15 is a second plan.
func providerVariants(t *testing.T) {
	day := 24 * time.Hour
	iw := bootImportWorld(t, "ccbill")
	flex := ccbillMemberPrice(t, iw.alpha)
	read, err := iw.alpha.GetPrice(t.Context(), flex)
	require.NoError(t, err)
	_, err = iw.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: read.ProductID, Key: "member-monthly", UnitAmount: 10_000_000, Currency: "USD",
		BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)})
	require.NoError(t, err)
	_, err = iw.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: read.ProductID, Key: "ccbill-monthly-b", PSP: "ccbill", FlexID: "critical-flex-b",
		Currency: "USD", UnitAmount: ptr(int64(10_000_000)), BillingIntervalHours: ptr(720)})
	require.NoError(t, err)
	plans := func() bool {
		t.Helper()
		board, err := iw.alpha.GetDashboard(t.Context())
		require.NoError(t, err)
		for _, w := range board.Widgets {
			if w.ID == "section-plans" || strings.HasPrefix(w.ID, "kpi-net-expansion") || w.ID == "entry-plans" {
				return true
			}
		}
		return false
	}
	require.False(t, plans(), "one plan sold three ways: no Plans section")

	now := iw.clock.Now().UTC().Truncate(time.Second)
	customer := billing.CustomerID(uuid.New())
	member, sale := legacyCCBillMember(customer, flex, "910000000000005001", "081000000000005001", now.Add(20*day))
	res, err := iw.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "ccbill"},
		Customers: []billing.DeclaredCustomer{{Customer: customer}}, Subscriptions: []billing.DeclaredSubscription{member}, Transactions: []billing.DeclaredTransaction{sale}})
	require.NoError(t, err)
	require.Len(t, res.Imported, 1, "%v", res.Reasons)

	month := &billing.MetricsRange{From: now.Add(-30 * day).Format(time.RFC3339), To: now.Add(time.Hour).Format(time.RFC3339)}
	entry := only(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"entries"}, By: []string{"plan"}, Range: month, Filters: usdOnly}))
	require.Equal(t, "ccbill-member:member-monthly", entry["plan"], "began on the merchant's plan, not its FlexForm")
	require.EqualValues(t, 1, whole(t, entry["entries"]))
	since := &billing.MetricsRange{From: now.Add(-5 * day).Format(time.RFC3339), To: now.Add(time.Hour).Format(time.RFC3339)}
	held := only(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"plan_holders"}, By: []string{"from_plan"}, Range: since}))
	require.Equal(t, "ccbill-member:member-monthly", held["from_plan"])
	require.EqualValues(t, 1, whole(t, held["plan_holders"]))

	_, err = iw.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: read.ProductID, Key: "ccbill-monthly-15", PSP: "ccbill", FlexID: "critical-flex-15",
		Currency: "USD", UnitAmount: ptr(int64(15_000_000)), BillingIntervalHours: ptr(720)})
	require.NoError(t, err)
	require.True(t, plans(), "a second price point is a second plan")
}
