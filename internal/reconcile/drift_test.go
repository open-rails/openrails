package reconcile

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
)

func TestBuildBlastRadius(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	c1 := BlastRadiusInput{ID: uuid.New(), Amount: 23_000_000, Returned: 0, Currency: "USD", OccurredAt: t0, Rail: "nmi", TransactionID: "txn-3"}
	c2 := BlastRadiusInput{ID: uuid.New(), Amount: 23_000_000, Returned: 0, Currency: "USD", OccurredAt: t0.AddDate(0, -1, 0), Rail: "nmi", TransactionID: "txn-2"}
	c3 := BlastRadiusInput{ID: uuid.New(), Amount: 23_000_000, Returned: 23_000_000, Currency: "USD", OccurredAt: t0.AddDate(0, -2, 0), Rail: "nmi", TransactionID: "txn-1"}

	t.Run("latestOnly targets only the most recent refundable charge while summing full blast radius", func(t *testing.T) {
		br := BuildBlastRadius([]BlastRadiusInput{c1, c2, c3}, false, true, time.Time{})
		require.Equal(t, "USD", br.Currency)
		require.Equal(t, 3, br.MonthsBilled)
		require.Equal(t, int64(69_000_000), br.TotalBilled)
		require.Equal(t, int64(23_000_000), br.RecommendedRefundAmount)
		require.Equal(t, 3, br.ChargeCount)
		require.Equal(t, 1, br.RefundableCount)
		require.NotNil(t, br.LatestTargeted)
		require.Equal(t, c1.ID, br.LatestTargeted.PaymentID.UUID())
		require.True(t, br.Charges[0].Targeted)
		require.False(t, br.Charges[1].Targeted)
		require.True(t, br.Charges[1].Refundable)
		require.False(t, br.Charges[2].Refundable)
	})

	t.Run("all charges targeted when latestOnly is false", func(t *testing.T) {
		br := BuildBlastRadius([]BlastRadiusInput{c1, c2, c3}, false, false, time.Time{})
		require.Equal(t, int64(46_000_000), br.RecommendedRefundAmount)
		require.Equal(t, 2, br.RefundableCount)
		require.True(t, br.Charges[0].Targeted)
		require.True(t, br.Charges[1].Targeted)
		require.False(t, br.Charges[2].Targeted)
	})

	t.Run("refundCutoff excludes charges older than 31d while keeping full TotalBilled and MonthsBilled", func(t *testing.T) {
		now := t0.Add(10 * 24 * time.Hour)
		cutoff := now.Add(-IncidentRefundWindow) // 21d before t0: c1 (10d ago) is inside, c2 (40d ago) and c3 (71d ago) are outside.
		br := BuildBlastRadius([]BlastRadiusInput{c1, c2, c3}, false, true, cutoff)
		require.Equal(t, "USD", br.Currency)
		require.Equal(t, 3, br.MonthsBilled)
		require.Equal(t, int64(69_000_000), br.TotalBilled)
		require.Equal(t, map[string]int64{"USD": 69_000_000}, br.Totals)
		require.Equal(t, 3, br.ChargeCount)
		require.Len(t, br.Charges, 3)
		require.Equal(t, 1, br.RefundableCount)
		require.Equal(t, int64(23_000_000), br.RecommendedRefundAmount)
		require.Equal(t, map[string]int64{"USD": 23_000_000}, br.RefundableTotals)
		require.NotNil(t, br.LatestTargeted)
		require.Equal(t, c1.ID, br.LatestTargeted.PaymentID.UUID())
		require.True(t, br.Charges[0].Refundable)
		require.True(t, br.Charges[0].Targeted)
		require.False(t, br.Charges[1].Refundable, "40-day-old charge must not be refundable")
		require.False(t, br.Charges[1].Targeted)
		require.False(t, br.Charges[2].Refundable)
		require.False(t, br.Charges[2].Targeted)
	})

	t.Run("refundCutoff targets zero charges when all charges are older than 31d", func(t *testing.T) {
		now := t0.Add(40 * 24 * time.Hour)
		cutoff := now.Add(-IncidentRefundWindow) // 9d after t0: even c1 is >31d old.
		br := BuildBlastRadius([]BlastRadiusInput{c1, c2, c3}, false, true, cutoff)
		require.Equal(t, 3, br.MonthsBilled)
		require.Equal(t, int64(69_000_000), br.TotalBilled)
		require.Equal(t, 3, br.ChargeCount)
		require.Zero(t, br.RefundableCount)
		require.Zero(t, br.RecommendedRefundAmount)
		require.Empty(t, br.RefundableTotals)
		require.Nil(t, br.LatestTargeted)
		require.Empty(t, br.TargetedPaymentIDs())
		for _, ch := range br.Charges {
			require.False(t, ch.Refundable)
			require.False(t, ch.Targeted)
		}
	})

	t.Run("ccbill multi-charge subscription marks charges non-refundable via DataLink", func(t *testing.T) {
		cc1 := c1
		cc1.Rail = "ccbill"
		cc2 := c2
		cc2.Rail = "ccbill"
		br := BuildBlastRadius([]BlastRadiusInput{cc1, cc2}, false, false, time.Time{})
		require.Zero(t, br.RefundableCount)
		require.Zero(t, br.RecommendedRefundAmount)
		require.Nil(t, br.LatestTargeted)
	})
}

func TestProviderEndedAutoConvergeable(t *testing.T) {
	floor := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	require.True(t, (ProviderEndedDrift{
		ProviderStatus:     ProviderScheduleCanceled,
		ProviderObservedAt: floor.Add(time.Hour),
	}).AutoConvergeable(floor))

	require.False(t, (ProviderEndedDrift{
		ProviderStatus:     ProviderScheduleCanceled,
		ProviderObservedAt: floor.Add(-time.Hour),
	}).AutoConvergeable(floor), "pre-floor canceled observation must not auto-converge")

	require.False(t, (ProviderEndedDrift{
		ProviderStatus:     ProviderScheduleAbsent,
		ProviderObservedAt: floor.Add(time.Hour),
	}).AutoConvergeable(floor), "unconfirmed absent observation must not auto-converge")

	require.False(t, (ProviderEndedDrift{
		ProviderStatus:     ProviderSchedulePaused,
		ProviderObservedAt: floor.Add(time.Hour),
	}).AutoConvergeable(floor), "paused schedule must not auto-converge")
}

func TestEvaluateTermsMismatchRow(t *testing.T) {
	usd := "USD"
	price19 := int64(19_000_000)
	price23 := int64(23_000_000)
	raw19 := "19.00"
	raw23 := "23.00"
	oneMonth := int32(1)
	threeMonths := int32(3)

	t.Run("exact NMI raw_amount match is not reported as drift", func(t *testing.T) {
		_, ok := evaluateTermsMismatchRow(gen.ListDriftTermsMismatchRow{
			ID:                     uuid.New(),
			Rail:                   "nmi",
			PriceAmount:            &price19,
			PriceCurrency:          &usd,
			PriceCadenceMonths:     &oneMonth,
			ProviderStatus:         "active",
			ProviderRawAmount:      &raw19,
			ProviderIntervalMonths: &oneMonth,
			ProviderObservedAt:     time.Now().UTC(),
		})
		require.False(t, ok)
	})

	t.Run("NMI raw_amount mismatch is reported as drift", func(t *testing.T) {
		d, ok := evaluateTermsMismatchRow(gen.ListDriftTermsMismatchRow{
			ID:                     uuid.New(),
			Rail:                   "nmi",
			PriceAmount:            &price19,
			PriceCurrency:          &usd,
			PriceCadenceMonths:     &oneMonth,
			ProviderStatus:         "active",
			ProviderRawAmount:      &raw23,
			ProviderIntervalMonths: &oneMonth,
			ProviderObservedAt:     time.Now().UTC(),
		})
		require.True(t, ok)
		require.True(t, d.AmountMismatch)
		require.False(t, d.Paused)
		require.False(t, d.CadenceMismatch)
	})

	t.Run("paused schedule and cadence mismatch both detected", func(t *testing.T) {
		d, ok := evaluateTermsMismatchRow(gen.ListDriftTermsMismatchRow{
			ID:                     uuid.New(),
			Rail:                   "stripe",
			PriceAmount:            &price23,
			PriceCurrency:          &usd,
			PriceCadenceMonths:     &oneMonth,
			ProviderStatus:         "paused",
			ProviderAmount:         &price23,
			ProviderCurrency:       &usd,
			ProviderIntervalMonths: &threeMonths,
			ProviderObservedAt:     time.Now().UTC(),
		})
		require.True(t, ok)
		require.True(t, d.Paused)
		require.True(t, d.CadenceMismatch)
		require.False(t, d.AmountMismatch)
	})
}

func TestNMIFirstMonthPaidThrough(t *testing.T) {
	now := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	d := ProviderEndedDrift{Rail: string(models.RailNMI)}

	t.Run("preserves delayed first renewal start_date in the future", func(t *testing.T) {
		futureStart := time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)
		got := nmiFirstMonthPaidThrough(&models.Subscription{Rail: models.RailNMI, StartedAt: &futureStart}, d, now)
		require.NotNil(t, got)
		require.True(t, got.Equal(futureStart))
	})

	t.Run("preserves first billing cycle when started within 30 days", func(t *testing.T) {
		recentStart := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
		got := nmiFirstMonthPaidThrough(&models.Subscription{Rail: models.RailNMI, StartedAt: &recentStart}, d, now)
		require.NotNil(t, got)
		require.True(t, got.Equal(recentStart.Add(30*24*time.Hour)))
	})

	t.Run("does not preserve access for older subscriptions past first cycle", func(t *testing.T) {
		oldStart := time.Date(2026, 2, 26, 0, 0, 0, 0, time.UTC)
		got := nmiFirstMonthPaidThrough(&models.Subscription{Rail: models.RailNMI, StartedAt: &oldStart}, d, now)
		require.Nil(t, got)
	})

	t.Run("does not preserve access on chargeback or when CurrentPeriodEndsAt already exists", func(t *testing.T) {
		futureStart := time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)
		cb := ProviderEndedDrift{Rail: string(models.RailNMI), ProviderCancelKind: string(lifecycle.CancelChargeback)}
		require.Nil(t, nmiFirstMonthPaidThrough(&models.Subscription{Rail: models.RailNMI, StartedAt: &futureStart}, cb, now))
		cpe := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
		require.Nil(t, nmiFirstMonthPaidThrough(&models.Subscription{Rail: models.RailNMI, StartedAt: &futureStart, CurrentPeriodEndsAt: &cpe}, d, now))
	})
}
