package subscriptions

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
)

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }
func i32Ptr(v int32) *int32   { return &v }
func i64Ptr(v int64) *int64   { return &v }

func TestBuildDunningSummary_ThreeWaySplitAndAging(t *testing.T) {
	t.Parallel()

	recoverableRows := []gen.SummarizeRecoverableDunningRow{
		{
			Category:          strPtr("retry"),
			IsResumedBacklog:  boolPtr(false),
			AgeBucket:         strPtr("0_3d"),
			Currency:          strPtr("USD"),
			SubscriptionCount: i32Ptr(3),
			MonthlyMrr:        i64Ptr(30_000_000), // $30.00
		},
		{
			Category:          strPtr("retry"),
			IsResumedBacklog:  boolPtr(true),
			AgeBucket:         strPtr("15d_plus"),
			Currency:          strPtr("USD"),
			SubscriptionCount: i32Ptr(5),
			MonthlyMrr:        i64Ptr(50_000_000), // $50.00
		},
		{
			Category:          strPtr("fix_payment_method"),
			IsResumedBacklog:  boolPtr(false),
			AgeBucket:         strPtr("4_7d"),
			Currency:          strPtr("USD"),
			SubscriptionCount: i32Ptr(2),
			MonthlyMrr:        i64Ptr(25_000_000), // $25.00
		},
		{
			Category:          strPtr("fix_payment_method"),
			IsResumedBacklog:  boolPtr(false),
			AgeBucket:         strPtr("8_14d"),
			Currency:          strPtr("EUR"),
			SubscriptionCount: i32Ptr(1),
			MonthlyMrr:        i64Ptr(15_000_000), // €15.00
		},
		// Unpriced past_due sub still increments count without adding a currency entry.
		{
			Category:          strPtr("retry"),
			IsResumedBacklog:  boolPtr(false),
			AgeBucket:         strPtr("0_3d"),
			Currency:          nil,
			SubscriptionCount: i32Ptr(1),
			MonthlyMrr:        i64Ptr(0),
		},
	}

	nonRecoverableRows := []gen.SummarizeNonRecoverableChurn30dRow{
		{
			Currency:          strPtr("USD"),
			SubscriptionCount: i32Ptr(4),
			MonthlyMrr:        i64Ptr(40_000_000), // $40.00
		},
	}

	summary, err := buildDunningSummary(recoverableRows, nonRecoverableRows)
	require.NoError(t, err)

	// Recoverable total excludes non-recoverable 30d churn completely.
	require.Equal(t, 12, summary.Recoverable.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("15"), Currency: catalog.Currency("EUR")},
		{Amount: catalog.Decimal("105"), Currency: catalog.Currency("USD")},
	}, summary.Recoverable.MRR)

	// Auto-retrying includes resumed_backlog + unpriced retry.
	require.Equal(t, 9, summary.AutoRetrying.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("80"), Currency: catalog.Currency("USD")},
	}, summary.AutoRetrying.MRR)

	// Resumed backlog subset.
	require.Equal(t, 5, summary.ResumedBacklog.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("50"), Currency: catalog.Currency("USD")},
	}, summary.ResumedBacklog.MRR)

	// Waiting on new card (fix_payment_method).
	require.Equal(t, 3, summary.WaitingOnNewCard.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("15"), Currency: catalog.Currency("EUR")},
		{Amount: catalog.Decimal("25"), Currency: catalog.Currency("USD")},
	}, summary.WaitingOnNewCard.MRR)

	// Non-recoverable involuntary churn reported separately.
	require.Equal(t, 4, summary.NonRecoverable30d.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("40"), Currency: catalog.Currency("USD")},
	}, summary.NonRecoverable30d.MRR)

	// Aging buckets always appear in canonical order.
	require.Len(t, summary.Aging, 4)
	require.Equal(t, billing.DunningAge0To3Days, summary.Aging[0].Bucket)
	require.Equal(t, 4, summary.Aging[0].Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("30"), Currency: catalog.Currency("USD")}}, summary.Aging[0].MRR)

	require.Equal(t, billing.DunningAge4To7Days, summary.Aging[1].Bucket)
	require.Equal(t, 2, summary.Aging[1].Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("25"), Currency: catalog.Currency("USD")}}, summary.Aging[1].MRR)

	require.Equal(t, billing.DunningAge8To14Days, summary.Aging[2].Bucket)
	require.Equal(t, 1, summary.Aging[2].Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("15"), Currency: catalog.Currency("EUR")}}, summary.Aging[2].MRR)

	require.Equal(t, billing.DunningAge15Plus, summary.Aging[3].Bucket)
	require.Equal(t, 5, summary.Aging[3].Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("50"), Currency: catalog.Currency("USD")}}, summary.Aging[3].MRR)
}

func TestBuildDunningSummary_EmptyReturnsNonNilSlices(t *testing.T) {
	t.Parallel()

	summary, err := buildDunningSummary(nil, nil)
	require.NoError(t, err)
	require.Equal(t, 0, summary.Recoverable.Count)
	require.NotNil(t, summary.Recoverable.MRR)
	require.NotNil(t, summary.AutoRetrying.MRR)
	require.NotNil(t, summary.ResumedBacklog.MRR)
	require.NotNil(t, summary.WaitingOnNewCard.MRR)
	require.NotNil(t, summary.NonRecoverable30d.MRR)
	require.Len(t, summary.Aging, 4)
	for _, b := range summary.Aging {
		require.Equal(t, 0, b.Count)
		require.NotNil(t, b.MRR)
	}
}
