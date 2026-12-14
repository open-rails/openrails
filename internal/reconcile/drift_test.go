package reconcile

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/subscriptionderive"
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

	require.False(t, (ProviderEndedDrift{
		ProviderStatus:     ProviderScheduleCanceled,
		CancelAtPeriodEnd:  true,
		ProviderObservedAt: floor.Add(time.Hour),
	}).AutoConvergeable(floor), "already scheduled cancel_at_period_end must not auto-end early")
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

func TestResolveHistoricalEndedAt(t *testing.T) {
	observed := time.Date(2026, 12, 9, 20, 22, 0, 0, time.UTC)
	started := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	deriveEnded := func(periodEnd, lastPay *time.Time, months int) time.Time {
		var periodStart *time.Time
		if periodEnd != nil && months > 0 {
			s := periodEnd.AddDate(0, -months, 0)
			periodStart = &s
		}
		in := subscriptionderive.Input{
			SubscriptionID:     uuid.New(),
			CustomerID:         uuid.New(),
			Rail:               models.RailNMI,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			RailSubscriptionID: "sched-hist",
			CreatedAt:          started,
			Now:                observed,
			Policy:             collection.DefaultPolicy,
			PriceCadence:       subscriptionderive.PriceCadence{CycleMonths: months},
			Controls:           subscriptionderive.MerchantControls{TerminalCancelsArmed: true, EvidenceFloor: started},
			Facts: []subscriptionderive.Fact{
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactOpeningAgreement,
					EffectiveAt: started,
					Opening: &subscriptionderive.OpeningAgreementPayload{
						CollectionPolicy:   models.CollectionPolicyNMISchedule,
						Rail:               models.RailNMI,
						RailSubscriptionID: "sched-hist",
						PeriodStart:        periodStart,
						PeriodEnd:          periodEnd,
					},
				},
				{
					ID:           uuid.New(),
					Type:         subscriptionderive.FactProviderReadSettled,
					EffectiveAt:  observed,
					ProviderRead: &subscriptionderive.ProviderReadPayload{ReadAt: observed, StartedAt: &started},
				},
			},
			Observations: []subscriptionderive.ObservationFact{{
				ID:                 uuid.New(),
				ObservedAt:         observed,
				Status:             subscriptionderive.ObsStatusCanceled,
				RailSubscriptionID: "sched-hist",
			}},
		}
		if lastPay != nil {
			in.Payments = []subscriptionderive.PaymentFact{{
				ID: uuid.New(), TransactionID: "tx_hist", OccurredAt: *lastPay, Succeeded: true,
			}}
		}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndedAt)
		return got.EndedAt.UTC()
	}

	t.Run("prefers past CurrentPeriodEndsAt over discovery time", func(t *testing.T) {
		pastPeriodEnd := time.Date(2026, 5, 15, 0, 0, 0, 0, time.UTC)
		lastPay := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)
		got := deriveEnded(&pastPeriodEnd, &lastPay, 1)
		require.True(t, got.Equal(pastPeriodEnd), "got %s want %s", got, pastPeriodEnd)
	})

	t.Run("uses last settled payment plus billing interval when undated", func(t *testing.T) {
		lastPay := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
		want := time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC)
		got := deriveEnded(nil, &lastPay, 1)
		require.True(t, got.Equal(want), "got %s want %s", got, want)
	})

	t.Run("ignores future-rolled CurrentPeriodEndsAt when historical payment ended earlier", func(t *testing.T) {
		futureEnd := observed.Add(15 * 24 * time.Hour)
		oldPay := observed.AddDate(0, -6, 0)
		want := oldPay.AddDate(0, 1, 0)
		got := deriveEnded(&futureEnd, &oldPay, 1)
		require.True(t, got.Equal(want), "got %s want %s", got, want)
	})

	t.Run("does not backdate when recent payment period is still active", func(t *testing.T) {
		futureEnd := observed.Add(15 * 24 * time.Hour)
		recentPay := observed.Add(-10 * 24 * time.Hour)
		got := deriveEnded(&futureEnd, &recentPay, 1)
		require.False(t, got.Before(observed), "must not backdate before observed %s, got %s", observed, got)
	})

	t.Run("falls back to ProviderObservedAt when no earlier boundary exists", func(t *testing.T) {
		got := deriveEnded(nil, nil, 0)
		require.True(t, got.Equal(observed), "got %s want %s", got, observed)
	})
}
