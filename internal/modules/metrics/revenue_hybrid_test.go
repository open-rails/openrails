package metrics

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHybridUsageRevenueSQLSplitsUsageAndNonUsageLines(t *testing.T) {
	// revenueScope admits paid usage invoices that carry non-usage lines with a
	// service period (consolidated subscription renewals and commit true-ups).
	require.Contains(t, revenueScope, "cl.service_starts_at IS NOT NULL")
	require.Contains(t, revenueScope, "cl.metered_quantity IS NULL")
	require.Contains(t, revenueScope, "cl.usage_session_id IS NULL")

	// revenueLinesSQL must exclude usage-posted lines on hybrid usage invoices
	// so UsageRevenue (from usage_line_postings) is never double-counted, and
	// must NOT classify commit true-up lines as recurring subscription revenue
	// solely because origin = 'usage' invoices carry period_starts_at.
	require.Contains(t, revenueLinesSQL, "(b.origin = 'usage')")
	require.Contains(t, revenueLinesSQL, "(b.origin <> 'usage' AND b.period_starts_at IS NOT NULL)")
	require.Contains(t, revenueLinesSQL, "l.metered_quantity IS NULL AND l.usage_session_id IS NULL")

	// revenueUsageLinesSQL continues reading strictly from usage_line_postings.
	require.True(t, strings.Contains(revenueUsageLinesSQL, "FROM billing.usage_line_postings p"))

	// revenueReceivableSQL accounts for non-usage consolidated lines added to
	// origin = 'usage' invoices alongside usage_line_postings.
	require.Contains(t, revenueReceivableSQL, "l.metered_quantity IS NULL AND l.usage_session_id IS NULL")
	require.Contains(t, revenueReceivableSQL, "NOT IN ('chargeback', 'price_drop', 'forgiven')")

	// revenueMovesSQL excludes consolidated non-usage draws from the
	// usage_line_postings credit-offset branch so free/discounted credit
	// paying a consolidated subscription or MARC line never reduces UsageRevenue.
	require.Contains(t, revenueMovesSQL, "x.source_id NOT LIKE 'consolidate:%'")
}
