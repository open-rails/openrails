package checkout

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/stretchr/testify/require"
)

func intPtr(v int) *int { return &v }

func calendarEngineSub(start, end time.Time, priceID, productID uuid.UUID, qty *int) *models.Subscription {
	s, e := start.UTC(), end.UTC()
	return &models.Subscription{
		ID:                    uuid.New(),
		MerchantID:            uuid.New(),
		CustomerID:            uuid.New(),
		PspID:                 uuid.New(),
		PriceID:               priceID,
		ProductID:             productID,
		Status:                models.StatusActive,
		Rail:                  models.RailStripe,
		CollectionPolicy:      models.CollectionPolicyEngine,
		Quantity:              qty,
		StartedAt:             &s,
		CurrentPeriodStartsAt: &s,
		CurrentPeriodEndsAt:   &e,
	}
}

func TestEngineUpgradeQuoteCalendarMonthLengths(t *testing.T) {
	charged := uuid.New()
	targetProduct := &models.Product{ID: uuid.New(), DisplayName: "Pro"}
	currentPriceID := uuid.New()
	targetPriceID := uuid.New()

	cases := []struct {
		name               string
		periodStart        time.Time
		periodEnd          time.Time
		now                time.Time
		currentAmount      int64
		targetAmount       int64
		targetMonths       int
		targetAccessHours  *int
		wantCredit         int64
		wantChargeNow      int64
		wantPeriodEnd      time.Time
		wantAccessHours    int
		wantCalendarAccess bool
	}{
		{
			name:               "28-day non-leap February prorates on 28 days",
			periodStart:        time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC),
			periodEnd:          time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC),
			now:                time.Date(2025, 2, 8, 0, 0, 0, 0, time.UTC), // 7 of 28 elapsed -> 21/28 = 75%
			currentAmount:      28_000_000,                                  // $28.00
			targetAmount:       50_000_000,                                  // $50.00
			targetMonths:       1,
			wantCredit:         21_000_000, // exact 21/28 of $28 = $21.00 (a 30-day formula would wrongly give $21.47)
			wantChargeNow:      29_000_000,
			wantPeriodEnd:      time.Date(2025, 3, 8, 0, 0, 0, 0, time.UTC),
			wantAccessHours:    28 * 24,
			wantCalendarAccess: true,
		},
		{
			name:               "29-day leap February prorates on 29 days",
			periodStart:        time.Date(2028, 2, 1, 0, 0, 0, 0, time.UTC),
			periodEnd:          time.Date(2028, 3, 1, 0, 0, 0, 0, time.UTC),
			now:                time.Date(2028, 2, 15, 0, 0, 0, 0, time.UTC), // 14 of 29 elapsed -> 15/29
			currentAmount:      29_000_000,                                   // $29.00
			targetAmount:       50_000_000,                                   // $50.00
			targetMonths:       1,
			wantCredit:         15_000_000, // exact 15/29 of $29 = $15.00
			wantChargeNow:      35_000_000,
			wantPeriodEnd:      time.Date(2028, 3, 15, 0, 0, 0, 0, time.UTC),
			wantAccessHours:    29 * 24,
			wantCalendarAccess: true,
		},
		{
			name:               "30-day April prorates on 30 days",
			periodStart:        time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
			periodEnd:          time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
			now:                time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC), // 10 of 30 elapsed -> 20/30
			currentAmount:      30_000_000,                                   // $30.00
			targetAmount:       50_000_000,                                   // $50.00
			targetMonths:       1,
			wantCredit:         20_000_000,
			wantChargeNow:      30_000_000,
			wantPeriodEnd:      time.Date(2026, 5, 11, 0, 0, 0, 0, time.UTC),
			wantAccessHours:    30 * 24,
			wantCalendarAccess: true,
		},
		{
			name:               "31-day January prorates on 31 days",
			periodStart:        time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			periodEnd:          time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
			now:                time.Date(2026, 1, 11, 0, 0, 0, 0, time.UTC), // 10 of 31 elapsed -> 21/31
			currentAmount:      31_000_000,                                   // $31.00
			targetAmount:       50_000_000,                                   // $50.00
			targetMonths:       1,
			wantCredit:         21_000_000,
			wantChargeNow:      29_000_000,
			wantPeriodEnd:      time.Date(2026, 2, 11, 0, 0, 0, 0, time.UTC),
			wantAccessHours:    31 * 24,
			wantCalendarAccess: true,
		},
		{
			name:               "Jan 31 upgrade clamps new period end to Feb 28 in non-leap year",
			periodStart:        time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC),
			periodEnd:          time.Date(2026, 2, 15, 12, 0, 0, 0, time.UTC), // 31 days
			now:                time.Date(2026, 1, 31, 12, 0, 0, 0, time.UTC), // 16 elapsed, 15 remaining of 31
			currentAmount:      31_000_000,
			targetAmount:       40_000_000,
			targetMonths:       1,
			wantCredit:         15_000_000,
			wantChargeNow:      25_000_000,
			wantPeriodEnd:      time.Date(2026, 2, 28, 12, 0, 0, 0, time.UTC),
			wantAccessHours:    28 * 24,
			wantCalendarAccess: true,
		},
		{
			name:               "Jan 31 upgrade clamps new period end to Feb 29 in leap year with explicit access hours",
			periodStart:        time.Date(2028, 1, 15, 12, 0, 0, 0, time.UTC),
			periodEnd:          time.Date(2028, 2, 15, 12, 0, 0, 0, time.UTC),
			now:                time.Date(2028, 1, 31, 12, 0, 0, 0, time.UTC),
			currentAmount:      31_000_000,
			targetAmount:       40_000_000,
			targetMonths:       1,
			targetAccessHours:  intPtr(168),
			wantCredit:         15_000_000,
			wantChargeNow:      25_000_000,
			wantPeriodEnd:      time.Date(2028, 2, 29, 12, 0, 0, 0, time.UTC),
			wantAccessHours:    168,
			wantCalendarAccess: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			current := &models.Price{ID: currentPriceID, ProductID: uuid.New(), Amount: tc.currentAmount, Currency: "USD", BillingIntervalMonths: intPtr(1)}
			target := &models.Price{ID: targetPriceID, ProductID: targetProduct.ID, Amount: tc.targetAmount, Currency: "USD", BillingIntervalMonths: intPtr(tc.targetMonths), AccessDurationHours: tc.targetAccessHours}
			sub := calendarEngineSub(tc.periodStart, tc.periodEnd, current.ID, current.ProductID, nil)

			terms, err := engineUpgradeQuote(sub, &charged, current, target, targetProduct, nil, PeriodPaid{}, tc.now)
			require.NoError(t, err)
			require.Equal(t, sub.ID, terms.SubscriptionID, "in-place upgrade must preserve SubscriptionID")
			require.Equal(t, sub.ID, terms.Replaces.SubscriptionID)
			require.Equal(t, tc.wantCredit, terms.Replaces.Credit)
			require.Equal(t, tc.wantChargeNow, terms.Amount)
			require.Equal(t, tc.targetAmount, terms.RecurringAmount)
			require.True(t, terms.PeriodStart.Equal(tc.now))
			require.True(t, terms.PeriodEnd.Equal(tc.wantPeriodEnd), "got %v want %v", terms.PeriodEnd, tc.wantPeriodEnd)
			require.Nil(t, terms.RecurringIntervalHours)
			require.NotNil(t, terms.RecurringIntervalMonths)
			require.Equal(t, tc.targetMonths, *terms.RecurringIntervalMonths)
			require.NotNil(t, terms.CalendarAnchor)
			require.True(t, terms.CalendarAnchor.Equal(tc.now))
			require.Equal(t, tc.wantCalendarAccess, terms.CalendarAccessDefault)
			require.NotNil(t, terms.AccessDurationHours)
			require.Equal(t, tc.wantAccessHours, *terms.AccessDurationHours)
			require.NoError(t, terms.Validate())
		})
	}
}

func TestEngineUpgradeQuoteCrossInterval(t *testing.T) {
	charged := uuid.New()
	targetProduct := &models.Product{ID: uuid.New(), DisplayName: "Pro"}

	t.Run("monthly to annual", func(t *testing.T) {
		start := time.Date(2028, 2, 1, 0, 0, 0, 0, time.UTC)
		end := time.Date(2028, 3, 1, 0, 0, 0, 0, time.UTC)
		now := time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC) // leap day; 1 of 29 days left
		current := &models.Price{ID: uuid.New(), ProductID: uuid.New(), Amount: 29_000_000, Currency: "USD", BillingIntervalMonths: intPtr(1)}
		target := &models.Price{ID: uuid.New(), ProductID: targetProduct.ID, Amount: 240_000_000, Currency: "USD", BillingIntervalMonths: intPtr(12)}
		sub := calendarEngineSub(start, end, current.ID, current.ProductID, nil)

		terms, err := engineUpgradeQuote(sub, &charged, current, target, targetProduct, nil, PeriodPaid{}, now)
		require.NoError(t, err)
		require.Equal(t, int64(1_000_000), terms.Replaces.Credit)
		require.Equal(t, int64(239_000_000), terms.Amount)
		require.Equal(t, 12, *terms.RecurringIntervalMonths)
		require.Nil(t, terms.RecurringIntervalHours)
		require.True(t, terms.PeriodEnd.Equal(time.Date(2029, 2, 28, 0, 0, 0, 0, time.UTC)))
		require.Equal(t, 365*24, *terms.AccessDurationHours)
		require.True(t, terms.CalendarAccessDefault)
		require.NoError(t, terms.Validate())
	})

	t.Run("annual to monthly refuses when unused credit exceeds monthly price", func(t *testing.T) {
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		current := &models.Price{ID: uuid.New(), ProductID: uuid.New(), Amount: 120_000_000, Currency: "USD", BillingIntervalMonths: intPtr(12)}
		target := &models.Price{ID: uuid.New(), ProductID: targetProduct.ID, Amount: 20_000_000, Currency: "USD", BillingIntervalMonths: intPtr(1)}
		sub := calendarEngineSub(start, end, current.ID, current.ProductID, nil)

		_, err := engineUpgradeQuote(sub, &charged, current, target, targetProduct, nil, PeriodPaid{}, now)
		require.ErrorIs(t, err, ErrTierChangeCreditExceedsPrice)
	})

	t.Run("annual to monthly succeeds late in year when credit fits", func(t *testing.T) {
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC) // 10 of 365 days left
		current := &models.Price{ID: uuid.New(), ProductID: uuid.New(), Amount: 365_000_000, Currency: "USD", BillingIntervalMonths: intPtr(12)}
		target := &models.Price{ID: uuid.New(), ProductID: targetProduct.ID, Amount: 50_000_000, Currency: "USD", BillingIntervalMonths: intPtr(1)}
		sub := calendarEngineSub(start, end, current.ID, current.ProductID, nil)

		terms, err := engineUpgradeQuote(sub, &charged, current, target, targetProduct, nil, PeriodPaid{}, now)
		require.NoError(t, err)
		require.Equal(t, int64(10_000_000), terms.Replaces.Credit)
		require.Equal(t, int64(40_000_000), terms.Amount)
		require.Equal(t, 1, *terms.RecurringIntervalMonths)
		require.True(t, terms.PeriodEnd.Equal(time.Date(2027, 1, 22, 0, 0, 0, 0, time.UTC)))
		require.NoError(t, terms.Validate())
	})

	t.Run("fixed-day to calendar-month", func(t *testing.T) {
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		end := start.Add(720 * time.Hour) // Jan 31
		now := time.Date(2026, 1, 16, 0, 0, 0, 0, time.UTC)
		current := &models.Price{ID: uuid.New(), ProductID: uuid.New(), Amount: 10_000_000, Currency: "USD", BillingIntervalHours: intPtr(720)}
		target := &models.Price{ID: uuid.New(), ProductID: targetProduct.ID, Amount: 20_000_000, Currency: "USD", BillingIntervalMonths: intPtr(1)}
		sub := calendarEngineSub(start, end, current.ID, current.ProductID, nil)

		terms, err := engineUpgradeQuote(sub, &charged, current, target, targetProduct, nil, PeriodPaid{}, now)
		require.NoError(t, err)
		require.Equal(t, int64(5_000_000), terms.Replaces.Credit)
		require.Equal(t, int64(15_000_000), terms.Amount)
		require.Nil(t, terms.RecurringIntervalHours)
		require.Equal(t, 1, *terms.RecurringIntervalMonths)
		require.NotNil(t, terms.CalendarAnchor)
		require.True(t, terms.CalendarAnchor.Equal(now))
		require.True(t, terms.PeriodEnd.Equal(time.Date(2026, 2, 16, 0, 0, 0, 0, time.UTC)))
		require.NoError(t, terms.Validate())
	})

	t.Run("calendar-month to fixed-day", func(t *testing.T) {
		start := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
		end := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
		now := time.Date(2025, 2, 15, 0, 0, 0, 0, time.UTC) // 14 of 28 days left
		current := &models.Price{ID: uuid.New(), ProductID: uuid.New(), Amount: 10_000_000, Currency: "USD", BillingIntervalMonths: intPtr(1)}
		target := &models.Price{ID: uuid.New(), ProductID: targetProduct.ID, Amount: 20_000_000, Currency: "USD", BillingIntervalHours: intPtr(720), AccessDurationHours: intPtr(720)}
		sub := calendarEngineSub(start, end, current.ID, current.ProductID, nil)

		terms, err := engineUpgradeQuote(sub, &charged, current, target, targetProduct, nil, PeriodPaid{}, now)
		require.NoError(t, err)
		require.Equal(t, sub.ID, terms.SubscriptionID)
		require.Equal(t, int64(5_000_000), terms.Replaces.Credit)
		require.Equal(t, int64(15_000_000), terms.Amount)
		require.Nil(t, terms.RecurringIntervalMonths)
		require.Nil(t, terms.CalendarAnchor)
		require.False(t, terms.CalendarAccessDefault)
		require.Equal(t, 720, *terms.RecurringIntervalHours)
		require.True(t, terms.PeriodEnd.Equal(now.Add(720*time.Hour)))
		require.NoError(t, terms.Validate())
	})

	t.Run("zero-charge exact-price upgrade succeeds in place without payment", func(t *testing.T) {
		start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
		end := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
		now := time.Date(2026, 4, 16, 0, 0, 0, 0, time.UTC) // 15 of 30 days left -> $15 credit
		current := &models.Price{ID: uuid.New(), ProductID: uuid.New(), Amount: 30_000_000, Currency: "USD", BillingIntervalMonths: intPtr(1)}
		target := &models.Price{ID: uuid.New(), ProductID: targetProduct.ID, Amount: 15_000_000, Currency: "USD", BillingIntervalMonths: intPtr(1)}
		sub := calendarEngineSub(start, end, current.ID, current.ProductID, nil)

		terms, err := engineUpgradeQuote(sub, &charged, current, target, targetProduct, nil, PeriodPaid{}, now)
		require.NoError(t, err)
		require.Equal(t, sub.ID, terms.SubscriptionID)
		require.Equal(t, sub.ID, terms.Replaces.SubscriptionID)
		require.Equal(t, int64(15_000_000), terms.Replaces.Credit)
		require.Equal(t, int64(0), terms.Amount)
		require.Equal(t, uuid.Nil, terms.PaymentID)
		require.Equal(t, int64(15_000_000), terms.RecurringAmount)
		require.True(t, terms.PeriodEnd.Equal(time.Date(2026, 5, 16, 0, 0, 0, 0, time.UTC)))
		require.NoError(t, terms.Validate())

		// Fixed-day exact-price upgrade at start of period ($20 credit == $20 target)
		fixedEnd := start.Add(720 * time.Hour)
		fixedCurrent := &models.Price{ID: uuid.New(), ProductID: uuid.New(), Amount: 20_000_000, Currency: "USD", BillingIntervalHours: intPtr(720), AccessDurationHours: intPtr(720)}
		fixedTarget := &models.Price{ID: uuid.New(), ProductID: targetProduct.ID, Amount: 20_000_000, Currency: "USD", BillingIntervalHours: intPtr(720), AccessDurationHours: intPtr(720)}
		fixedSub := calendarEngineSub(start, fixedEnd, fixedCurrent.ID, fixedCurrent.ProductID, nil)
		fixedTerms, err := engineUpgradeQuote(fixedSub, &charged, fixedCurrent, fixedTarget, targetProduct, nil, PeriodPaid{}, start)
		require.NoError(t, err)
		require.Equal(t, fixedSub.ID, fixedTerms.SubscriptionID)
		require.Equal(t, int64(0), fixedTerms.Amount)
		require.Equal(t, uuid.Nil, fixedTerms.PaymentID)
		require.Equal(t, int64(20_000_000), fixedTerms.Replaces.Credit)
		require.NoError(t, fixedTerms.Validate())
	})
}

func TestSeatIncreaseQuoteCalendarMonthRefused(t *testing.T) {
	charged := uuid.New()
	product := &models.Product{ID: uuid.New(), DisplayName: "Team"}
	start := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2025, 2, 8, 0, 0, 0, 0, time.UTC)
	price := &models.Price{
		ID:                    uuid.New(),
		ProductID:             product.ID,
		Amount:                28_000_000,
		Currency:              "USD",
		BillingIntervalMonths: intPtr(1),
		Quantity:              &catalog.Quantity{Min: 1, Max: 100},
	}
	sub := calendarEngineSub(start, end, price.ID, product.ID, intPtr(2))
	sub.AccessDurationHoursSnapshot = intPtr(28 * 24)

	_, err := seatIncreaseQuote(sub, &charged, price, product, intPtr(4), now)
	var typed *TierChangeError
	require.ErrorAs(t, err, &typed)
	require.Equal(t, billing.CodeSubscriptionChangeRefused, typed.Code)
}

func TestEngineScheduleAdmissibleCalendar(t *testing.T) {
	svc := &Collector{}
	start := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC)
	prodA, prodB := uuid.New(), uuid.New()

	monthlyA := &models.Price{ID: uuid.New(), ProductID: prodA, Amount: 20_000_000, Currency: "USD", BillingIntervalMonths: intPtr(1)}
	monthlyB := &models.Price{ID: uuid.New(), ProductID: prodB, Amount: 10_000_000, Currency: "USD", BillingIntervalMonths: intPtr(1)}
	annualB := &models.Price{ID: uuid.New(), ProductID: prodB, Amount: 100_000_000, Currency: "USD", BillingIntervalMonths: intPtr(12)}
	fixedB := &models.Price{ID: uuid.New(), ProductID: prodB, Amount: 10_000_000, Currency: "USD", BillingIntervalHours: intPtr(720)}
	fixedA := &models.Price{ID: uuid.New(), ProductID: prodA, Amount: 20_000_000, Currency: "USD", BillingIntervalHours: intPtr(720)}
	oneTimeB := &models.Price{ID: uuid.New(), ProductID: prodB, Amount: 10_000_000, Currency: "USD"}
	bothB := &models.Price{ID: uuid.New(), ProductID: prodB, Amount: 10_000_000, Currency: "USD", BillingIntervalHours: intPtr(720), BillingIntervalMonths: intPtr(1)}
	overflowB := &models.Price{ID: uuid.New(), ProductID: prodB, Amount: 10_000_000, Currency: "USD", BillingIntervalMonths: intPtr(1201)}
	zeroMonthsB := &models.Price{ID: uuid.New(), ProductID: prodB, Amount: 10_000_000, Currency: "USD", BillingIntervalMonths: intPtr(0)}

	t.Run("monthly to monthly downgrade is admissible", func(t *testing.T) {
		sub := calendarEngineSub(start, end, monthlyA.ID, prodA, nil)
		require.NoError(t, svc.engineScheduleAdmissible(&changeTarget{sub: sub, currentPrice: monthlyA, price: monthlyB, tier: true}))
	})
	t.Run("monthly to annual is admissible", func(t *testing.T) {
		sub := calendarEngineSub(start, end, monthlyA.ID, prodA, nil)
		require.NoError(t, svc.engineScheduleAdmissible(&changeTarget{sub: sub, currentPrice: monthlyA, price: annualB, tier: true}))
	})
	t.Run("monthly to fixed-day is admissible", func(t *testing.T) {
		sub := calendarEngineSub(start, end, monthlyA.ID, prodA, nil)
		require.NoError(t, svc.engineScheduleAdmissible(&changeTarget{sub: sub, currentPrice: monthlyA, price: fixedB, tier: true}))
	})
	t.Run("fixed-day to calendar monthly is admissible", func(t *testing.T) {
		sub := calendarEngineSub(start, end, fixedA.ID, prodA, nil)
		require.NoError(t, svc.engineScheduleAdmissible(&changeTarget{sub: sub, currentPrice: fixedA, price: monthlyB, tier: true}))
	})
	t.Run("calendar seat reduction is explicitly refused", func(t *testing.T) {
		sub := calendarEngineSub(start, end, monthlyA.ID, prodA, intPtr(5))
		c := &changeTarget{sub: sub, currentPrice: monthlyA, price: monthlyA, quantity: intPtr(2), tier: false}
		require.True(t, c.deferred())
		err := svc.engineScheduleAdmissible(c)
		var typed *TierChangeError
		require.ErrorAs(t, err, &typed)
		require.Equal(t, billing.CodeSubscriptionChangeRefused, typed.Code)
	})
	t.Run("invalid target cycles are refused", func(t *testing.T) {
		sub := calendarEngineSub(start, end, monthlyA.ID, prodA, nil)
		for _, bad := range []*models.Price{oneTimeB, bothB, overflowB, zeroMonthsB} {
			err := svc.engineScheduleAdmissible(&changeTarget{sub: sub, currentPrice: monthlyA, price: bad, tier: true})
			require.ErrorIs(t, err, ErrTierChangeCycleUnknown)
		}
	})
	t.Run("conflicting pending tier change is refused", func(t *testing.T) {
		sub := calendarEngineSub(start, end, monthlyA.ID, prodA, nil)
		sub.Pending = &models.ScheduledChange{FromPriceID: monthlyA.ID, PriceID: annualB.ID}
		err := svc.engineScheduleAdmissible(&changeTarget{sub: sub, currentPrice: monthlyA, price: monthlyB, tier: true})
		require.ErrorIs(t, err, errTierChangeScheduled)
	})
	t.Run("unknown period end is refused", func(t *testing.T) {
		sub := calendarEngineSub(start, end, monthlyA.ID, prodA, nil)
		sub.CurrentPeriodEndsAt = nil
		err := svc.engineScheduleAdmissible(&changeTarget{sub: sub, currentPrice: monthlyA, price: monthlyB, tier: true})
		require.ErrorIs(t, err, ErrTierChangePeriodUnknown)
	})
}
