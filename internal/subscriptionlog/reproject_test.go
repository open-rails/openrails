package subscriptionlog

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

func intPtr(v int) *int { return &v }

func TestApplyDerivedToModel_IdenticalRowNoDiff(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-30 * 24 * time.Hour)
	pStart := now.Add(-5 * 24 * time.Hour)
	pEnd := now.Add(25 * 24 * time.Hour)
	readAt := now.Add(-time.Hour)
	anchor := started
	priceID := uuid.New()
	prodID := uuid.New()
	pspID := uuid.New()
	subID := uuid.New()
	merchantID := uuid.New()
	custID := uuid.New()
	qty32 := int32(3)
	hours32 := int32(720)
	rs := "nmi_sub_1"

	// Non-UTC timezone + sub-microsecond nanoseconds must compare equal to Postgres microsecond UTC.
	pEndEDT := pEnd.In(time.FixedZone("EDT", -4*3600)).Add(400 * time.Nanosecond)
	readAtOlder := readAt.Add(-10 * time.Minute)

	cur := gen.BillingSubscription{
		ID:                            subID,
		MerchantID:                    merchantID,
		CustomerID:                    custID,
		PspID:                         pspID,
		Rail:                          string(models.RailNMI),
		CollectionPolicy:              string(models.CollectionPolicyEngine),
		RailSubscriptionID:            &rs,
		PriceID:                       &priceID,
		ProductID:                     prodID,
		Status:                        string(models.StatusActive),
		CancelAtPeriodEnd:             false,
		StartedAt:                     &started,
		CurrentPeriodStartsAt:         &pStart,
		CurrentPeriodEndsAt:           &pEnd,
		ProviderReadAt:                &readAt,
		Quantity:                      &qty32,
		CalendarAnchorAt:              &anchor,
		AccessDurationHoursSnapshot:   &hours32,
		ProviderAccessDefaultSnapshot: false,
		RowVersion:                    7,
	}

	derived := subscriptionderive.DerivedSubscription{
		SubscriptionID:                subID,
		MerchantID:                    merchantID,
		CustomerID:                    custID,
		PspID:                         pspID,
		Rail:                          models.RailNMI,
		CollectionPolicy:              models.CollectionPolicyEngine,
		RailSubscriptionID:            rs,
		PriceID:                       priceID,
		ProductID:                     prodID,
		Quantity:                      intPtr(3),
		CalendarAnchorAt:              &anchor,
		AccessDurationHoursSnapshot:   intPtr(720),
		ProviderAccessDefaultSnapshot: false,
		Status:                        models.StatusActive,
		CancelAtPeriodEnd:             false,
		StartedAt:                     &started,
		CurrentPeriodStartsAt:         &pStart,
		CurrentPeriodEndsAt:           &pEndEDT,
		ProviderReadAt:                &readAtOlder,
	}

	diff := applyDerivedToModel(cur, derived, now)
	require.False(t, diff.Changed())
	require.False(t, diff.CoreChanged)
	require.False(t, diff.ProviderReadChanged)
	require.False(t, diff.PendingChanged)
	require.False(t, diff.TermsChanged)
	require.Equal(t, int64(7), diff.UpdateParams.ExpectedVersion)
}

func TestApplyDerivedToModel_DetectsLifecycleAndMetadataDiffs(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-30 * 24 * time.Hour)
	pStart := now.Add(-5 * 24 * time.Hour)
	pEnd := now.Add(25 * 24 * time.Hour)
	priceID := uuid.New()
	newPriceID := uuid.New()
	prodID := uuid.New()
	pspID := uuid.New()
	subID := uuid.New()
	merchantID := uuid.New()
	custID := uuid.New()

	base := gen.BillingSubscription{
		ID:                    subID,
		MerchantID:            merchantID,
		CustomerID:            custID,
		PspID:                 pspID,
		Rail:                  string(models.RailNMI),
		CollectionPolicy:      string(models.CollectionPolicyNMISchedule),
		PriceID:               &priceID,
		ProductID:             prodID,
		Status:                string(models.StatusActive),
		StartedAt:             &started,
		CurrentPeriodStartsAt: &pStart,
		CurrentPeriodEndsAt:   &pEnd,
		RowVersion:            4,
	}

	baseDerived := subscriptionderive.DerivedSubscription{
		SubscriptionID:        subID,
		MerchantID:            merchantID,
		CustomerID:            custID,
		PspID:                 pspID,
		Rail:                  models.RailNMI,
		CollectionPolicy:      models.CollectionPolicyNMISchedule,
		PriceID:               priceID,
		ProductID:             prodID,
		Status:                models.StatusActive,
		StartedAt:             &started,
		CurrentPeriodStartsAt: &pStart,
		CurrentPeriodEndsAt:   &pEnd,
	}

	t.Run("status and end_reason change", func(t *testing.T) {
		d := baseDerived
		er := models.EndReasonDunningExhausted
		d.Status = models.StatusEnded
		d.CanceledAt = &now
		d.EndedAt = &now
		d.EndReason = &er

		diff := applyDerivedToModel(base, d, now)
		require.True(t, diff.Changed())
		require.True(t, diff.CoreChanged)
		require.Equal(t, string(models.StatusEnded), diff.UpdateParams.Status)
		require.NotNil(t, diff.UpdateParams.EndReason)
		require.Equal(t, string(models.EndReasonDunningExhausted), *diff.UpdateParams.EndReason)
		require.NotNil(t, diff.UpdateParams.EndedAt)
		require.True(t, now.Equal(*diff.UpdateParams.EndedAt))
	})

	t.Run("period end advances", func(t *testing.T) {
		d := baseDerived
		nextEnd := pEnd.Add(30 * 24 * time.Hour)
		d.CurrentPeriodStartsAt = &pEnd
		d.CurrentPeriodEndsAt = &nextEnd

		diff := applyDerivedToModel(base, d, now)
		require.True(t, diff.CoreChanged)
		require.NotNil(t, diff.UpdateParams.CurrentPeriodEndsAt)
		require.True(t, nextEnd.Equal(*diff.UpdateParams.CurrentPeriodEndsAt))
	})

	t.Run("provider_read_at advances without core change", func(t *testing.T) {
		d := baseDerived
		d.ProviderReadAt = &now

		diff := applyDerivedToModel(base, d, now)
		require.True(t, diff.Changed())
		require.False(t, diff.CoreChanged)
		require.True(t, diff.ProviderReadChanged)
		require.NotNil(t, diff.ProviderReadAt)
		require.True(t, now.Equal(*diff.ProviderReadAt))
	})

	t.Run("pending scheduled change added", func(t *testing.T) {
		d := baseDerived
		d.Pending = &models.ScheduledChange{
			FromPriceID: priceID,
			PriceID:     newPriceID,
			EffectiveAt: pEnd,
			CreatedAt:   now,
		}

		diff := applyDerivedToModel(base, d, now)
		require.True(t, diff.Changed())
		require.False(t, diff.CoreChanged)
		require.True(t, diff.PendingChanged)
	})

	t.Run("provider terms updated", func(t *testing.T) {
		d := baseDerived
		d.ProviderTerms = &models.ProviderTerms{
			Source:   "provider_record",
			PriceID:  priceID,
			Amount:   1999,
			Currency: "USD",
			Months:   1,
		}

		diff := applyDerivedToModel(base, d, now)
		require.True(t, diff.Changed())
		require.False(t, diff.CoreChanged)
		require.True(t, diff.TermsChanged)
	})

	t.Run("legacy row with terms does not spuriously diff when derived terms nil", func(t *testing.T) {
		cur := base
		src := "provider_record"
		cur.TermsSource = &src

		diff := applyDerivedToModel(cur, baseDerived, now)
		require.False(t, diff.Changed())
		require.False(t, diff.TermsChanged)
	})
}

func TestSkipFactDualEmitGuard(t *testing.T) {
	ctx := context.Background()
	require.False(t, shouldSkipFactDualEmit(ctx))

	projCtx := withSkipFactDualEmit(ctx)
	require.True(t, shouldSkipFactDualEmit(projCtx))

	// With skip flag active, emitFactsForChange short-circuits immediately
	// without touching q or emitting any facts.
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	sub := &gen.BillingSubscription{
		ID:         uuid.New(),
		MerchantID: uuid.New(),
		Status:     string(models.StatusEnded),
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	require.NoError(t, emitFactsForChange(projCtx, nil, nil, sub, now, Attribution{Decision: "reproject"}))
}

func TestDeferredReprojectCollector(t *testing.T) {
	baseCtx := context.Background()
	sub1 := uuid.New()
	sub2 := uuid.New()

	// No collector attached -> RecordDeferredReproject returns false, Flush returns nil.
	require.False(t, RecordDeferredReproject(baseCtx, sub1))
	res, err := FlushDeferredReproject(baseCtx, nil, uuid.New(), time.Now().UTC())
	require.NoError(t, err)
	require.Nil(t, res)

	ctx := WithDeferredReproject(baseCtx)
	// Calling WithDeferredReproject again reuses the same collector.
	ctx2 := WithDeferredReproject(ctx)
	require.False(t, RecordDeferredReproject(ctx, uuid.Nil))
	require.True(t, RecordDeferredReproject(ctx, sub1))
	require.True(t, RecordDeferredReproject(ctx2, sub2))
	require.True(t, RecordDeferredReproject(ctx2, sub1))

	c, ok := ctx.Value(deferredReprojectKey{}).(*deferredReprojectCollector)
	require.True(t, ok)
	require.Len(t, c.subs, 2)

	// Flush with nil txdb fails explicitly when non-empty, after draining collector.
	_, err = FlushDeferredReproject(ctx, nil, uuid.New(), time.Now().UTC())
	require.Error(t, err)
	require.Empty(t, c.subs)

	// Subsequent empty flush returns nil without error.
	res, err = FlushDeferredReproject(ctx, nil, uuid.New(), time.Now().UTC())
	require.NoError(t, err)
	require.Nil(t, res)
}
