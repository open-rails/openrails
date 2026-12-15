package observed

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
)

func TestCycleAndBoundarySkewTolerance(t *testing.T) {
	t.Parallel()

	anchor := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	monthlyTerms := gen.ListSubscriptionTermsRow{
		AnchorAt:      anchor,
		FromDueAt:     anchor,
		CadenceMonths: 1,
	}

	t.Run("approved_receipt_one_day_before_FromDueAt_due_to_UTC_skew", func(t *testing.T) {
		receipt := ScheduleReceipt{
			TransactionID: "tx_skew_1",
			Approved:      true,
			OccurredAt:    time.Date(2026, 5, 31, 23, 30, 0, 0, time.UTC),
			NextBillingAt: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
		}
		due, err := approvedReceiptCycle(monthlyTerms, receipt, true)
		require.NoError(t, err)
		require.True(t, due.Equal(anchor), "got %v, want %v", due, anchor)
	})

	t.Run("approved_receipt_NextBillingAt_plus_minus_one_day_skew", func(t *testing.T) {
		for _, next := range []time.Time{
			time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC),
		} {
			receipt := ScheduleReceipt{
				TransactionID: "tx_skew_next",
				Approved:      true,
				OccurredAt:    time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
				NextBillingAt: next,
			}
			due, err := approvedReceiptCycle(monthlyTerms, receipt, true)
			require.NoError(t, err)
			require.True(t, due.Equal(anchor), "next=%v got %v, want %v", next, due, anchor)
		}
	})

	t.Run("declined_receipt_one_day_before_FromDueAt_and_skewed_DueAt", func(t *testing.T) {
		due, err := declinedReceiptCycle(monthlyTerms, 0, ScheduleReceipt{
			TransactionID: "tx_dec_early",
			Approved:      false,
			OccurredAt:    time.Date(2026, 5, 31, 23, 0, 0, 0, time.UTC),
		}, true)
		require.NoError(t, err)
		require.True(t, due.Equal(anchor))

		due, err = declinedReceiptCycle(monthlyTerms, 0, ScheduleReceipt{
			TransactionID: "tx_dec_due_skew",
			Approved:      false,
			OccurredAt:    time.Date(2026, 6, 1, 1, 0, 0, 0, time.UTC),
			DueAt:         time.Date(2026, 5, 31, 0, 0, 0, 0, time.UTC),
		}, true)
		require.NoError(t, err)
		require.True(t, due.Equal(anchor))
	})

	t.Run("two_days_before_FromDueAt_still_rejected", func(t *testing.T) {
		_, err := approvedReceiptCycle(monthlyTerms, ScheduleReceipt{
			TransactionID: "tx_too_early",
			Approved:      true,
			OccurredAt:    time.Date(2026, 5, 30, 23, 0, 0, 0, time.UTC),
			NextBillingAt: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
		}, true)
		require.ErrorIs(t, err, errNoCycle)
	})

	t.Run("daily_24h_cycle_never_applies_day_skew", func(t *testing.T) {
		dailyTerms := gen.ListSubscriptionTermsRow{
			AnchorAt:     anchor,
			FromDueAt:    anchor,
			CadenceHours: 24,
		}
		_, err := approvedReceiptCycle(dailyTerms, ScheduleReceipt{
			TransactionID: "tx_daily_early",
			Approved:      true,
			OccurredAt:    time.Date(2026, 5, 31, 23, 0, 0, 0, time.UTC),
			NextBillingAt: time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC),
		}, true)
		require.ErrorIs(t, err, errNoCycle)
	})

	t.Run("ValidTimebase_remains_strict", func(t *testing.T) {
		require.Error(t, ValidTimebase(anchor, time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC), 0, 1))
	})
}

func TestLeadBoundaryIndex(t *testing.T) {
	t.Parallel()

	t.Run("hourly_cadence_multi_cycle_lead", func(t *testing.T) {
		anchor := time.Date(2027, 1, 9, 0, 0, 0, 0, time.UTC)

		idx, ok := leadBoundaryIndex(anchor, 720, 0, 0, time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC))
		require.True(t, ok)
		require.Equal(t, -1, idx)

		idx, ok = leadBoundaryIndex(anchor, 720, 0, 0, time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC))
		require.True(t, ok)
		require.Equal(t, -2, idx)

		idx, ok = leadBoundaryIndex(anchor, 720, 0, 0, time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC))
		require.True(t, ok)
		require.Equal(t, -3, idx)

		// On or after offset is not a lead boundary.
		_, ok = leadBoundaryIndex(anchor, 720, 0, 0, anchor)
		require.False(t, ok)
		_, ok = leadBoundaryIndex(anchor, 720, 0, 0, time.Date(2027, 2, 8, 0, 0, 0, 0, time.UTC))
		require.False(t, ok)

		// Off-cadence dates before anchor remain rejected.
		_, ok = leadBoundaryIndex(anchor, 720, 0, 0, time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC))
		require.False(t, ok)
	})

	t.Run("monthly_cadence_multi_cycle_lead", func(t *testing.T) {
		anchor := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)

		idx, ok := leadBoundaryIndex(anchor, 0, 1, 0, time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC))
		require.True(t, ok)
		require.Equal(t, -1, idx)

		idx, ok = leadBoundaryIndex(anchor, 0, 1, 0, time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC))
		require.True(t, ok)
		require.Equal(t, -2, idx)

		_, ok = leadBoundaryIndex(anchor, 0, 1, 0, time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC))
		require.False(t, ok)
	})
}
