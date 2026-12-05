package subscriptions

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/stretchr/testify/require"
)

func testIntPtr(v int) *int { return &v }

func baseCalendarInitialTerms(start, end time.Time, months int) InitialMembershipTerms {
	anchor := start.UTC()
	hours := int(end.Sub(start) / time.Hour)
	return InitialMembershipTerms{
		CollectionPolicy:        models.CollectionPolicyEngine,
		SubscriptionID:          uuid.New(),
		PaymentID:               uuid.New(),
		CustomerID:              uuid.New(),
		PSPID:                   uuid.New(),
		ProductID:               uuid.New(),
		PriceID:                 uuid.New(),
		PaymentMethodID:         uuid.New(),
		ProductName:             "Pro",
		Amount:                  20_000_000,
		RecurringAmount:         20_000_000,
		Currency:                "USD",
		AcceptedAt:              start.UTC(),
		PeriodStart:             start.UTC(),
		PeriodEnd:               end.UTC(),
		RecurringIntervalMonths: testIntPtr(months),
		CalendarAnchor:          &anchor,
		CalendarAccessDefault:   true,
		AccessDurationHours:     &hours,
	}
}

func TestInitialMembershipTermsCalendarValidation(t *testing.T) {
	t.Run("initial checkout on Jan 31 clamps to Feb 28 and Feb 29", func(t *testing.T) {
		jan31 := time.Date(2026, 1, 31, 10, 0, 0, 0, time.UTC)
		feb28 := time.Date(2026, 2, 28, 10, 0, 0, 0, time.UTC)
		require.NoError(t, baseCalendarInitialTerms(jan31, feb28, 1).Validate())

		leapJan31 := time.Date(2028, 1, 31, 10, 0, 0, 0, time.UTC)
		leapFeb29 := time.Date(2028, 2, 29, 10, 0, 0, 0, time.UTC)
		require.NoError(t, baseCalendarInitialTerms(leapJan31, leapFeb29, 1).Validate())
	})

	t.Run("engine upgrade replacing existing membership validates for monthly and annual", func(t *testing.T) {
		jan31 := time.Date(2026, 1, 31, 10, 0, 0, 0, time.UTC)
		feb28 := time.Date(2026, 2, 28, 10, 0, 0, 0, time.UTC)
		terms := baseCalendarInitialTerms(jan31, feb28, 1)
		terms.Amount = 15_000_000
		terms.RecurringAmount = 20_000_000
		terms.Replaces = &ReplacedMembership{
			SubscriptionID: uuid.New(),
			PriceID:        uuid.New(),
			PeriodEnd:      time.Date(2026, 2, 15, 10, 0, 0, 0, time.UTC),
			Credit:         5_000_000,
		}
		require.NoError(t, terms.Validate())

		// Annual calendar upgrade on leap day
		leapFeb29 := time.Date(2028, 2, 29, 10, 0, 0, 0, time.UTC)
		nextFeb28 := time.Date(2029, 2, 28, 10, 0, 0, 0, time.UTC)
		annual := baseCalendarInitialTerms(leapFeb29, nextFeb28, 12)
		annual.Amount = 190_000_000
		annual.RecurringAmount = 200_000_000
		annual.Replaces = &ReplacedMembership{
			SubscriptionID: uuid.New(),
			PriceID:        uuid.New(),
			PeriodEnd:      time.Date(2028, 3, 15, 10, 0, 0, 0, time.UTC),
			Credit:         10_000_000,
		}
		require.NoError(t, annual.Validate())

		// Refuses mismatched period end on upgrade
		badEnd := terms
		badEnd.PeriodEnd = feb28.Add(24 * time.Hour)
		require.Error(t, badEnd.Validate())

		// Refuses missing calendar anchor on upgrade
		noAnchor := terms
		noAnchor.CalendarAnchor = nil
		require.Error(t, noAnchor.Validate())

		// Refuses combined hours and months
		both := terms
		both.RecurringIntervalHours = testIntPtr(720)
		require.Error(t, both.Validate())

		// Refuses Solana rail
		sol := terms
		sol.Rail = models.RailSolana
		require.Error(t, sol.Validate())
	})

	t.Run("mid-period seat increase is explicitly refused on calendar subscription", func(t *testing.T) {
		now := time.Date(2026, 2, 14, 10, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2026, 2, 28, 10, 0, 0, 0, time.UTC)
		terms := InitialMembershipTerms{
			CollectionPolicy:        models.CollectionPolicyEngine,
			SubscriptionID:          uuid.New(),
			PaymentID:               uuid.New(),
			CustomerID:              uuid.New(),
			PSPID:                   uuid.New(),
			ProductID:               uuid.New(),
			PriceID:                 uuid.New(),
			PaymentMethodID:         uuid.New(),
			ProductName:             "Team",
			Quantity:                testIntPtr(4),
			Amount:                  10_000_000,
			RecurringAmount:         40_000_000,
			Currency:                "USD",
			AcceptedAt:              now,
			PeriodStart:             now,
			PeriodEnd:               periodEnd,
			RecurringIntervalMonths: testIntPtr(1),
			CalendarAnchor:          &now,
			AccessDurationHours:     testIntPtr(28 * 24),
			Adds:                    &AddedSeats{FromQuantity: 2},
		}
		require.Error(t, terms.Validate())

		withoutAnchor := terms
		withoutAnchor.CalendarAnchor = nil
		require.Error(t, withoutAnchor.Validate())
	})
}

func TestCalendarRenewalFromStoredAnchor(t *testing.T) {
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 12, 0, 0, 0, time.UTC) }
	sub := func(anchor *time.Time, start, end time.Time) *models.Subscription {
		return &models.Subscription{CalendarAnchorAt: anchor, CurrentPeriodStartsAt: &start, CurrentPeriodEndsAt: &end}
	}
	renew := func(t *testing.T, anchor, start time.Time, months int) RenewalTerms {
		terms := RenewalTerms{
			PSPID: uuid.New(), SubscriptionID: uuid.New(), CustomerID: uuid.New(),
			FromPriceID: uuid.New(), FromProductID: uuid.New(), PriceID: uuid.New(), ProductID: uuid.New(),
			Amount: 10_000_000, Currency: "USD", PeriodStart: start,
		}
		require.NoError(t, calendarRenewal(&terms, anchor, months, true))
		require.NoError(t, terms.Validate())
		return terms
	}

	t.Run("a Jan 31 anchor keeps the 31st after February", func(t *testing.T) {
		jan31 := day(2026, time.January, 31)
		anchor, err := calendarAnchor(sub(&jan31, day(2026, time.February, 28), day(2026, time.March, 31)), 1)
		require.NoError(t, err)
		terms := renew(t, anchor, day(2026, time.March, 31), 1)
		require.True(t, terms.PeriodEnd.Equal(day(2026, time.April, 30)))
		require.Equal(t, 30*24, *terms.AccessDurationHours)
	})

	t.Run("a new cadence counts from the renewal where it began", func(t *testing.T) {
		// Monthly from Jan 31, quarterly from Feb 28: May 28, not Apr 30.
		feb28 := day(2026, time.February, 28)
		terms := renew(t, feb28, feb28, 3)
		require.True(t, terms.PeriodEnd.Equal(day(2026, time.May, 28)))
		anchor, err := calendarAnchor(sub(terms.CalendarAnchor, terms.PeriodStart, terms.PeriodEnd), 3)
		require.NoError(t, err)
		require.True(t, anchor.Equal(feb28))
		require.True(t, renew(t, anchor, day(2026, time.August, 28), 3).PeriodEnd.Equal(day(2026, time.November, 28)))
	})

	t.Run("an annual cadence anchored on Feb 28 spans the leap day", func(t *testing.T) {
		feb28 := day(2027, time.February, 28)
		terms := renew(t, feb28, day(2028, time.February, 28), 12)
		require.True(t, terms.PeriodEnd.Equal(day(2029, time.February, 28)))
		require.Equal(t, 366*24, *terms.AccessDurationHours)
	})

	t.Run("no anchor or a current period off its calendar renews nothing", func(t *testing.T) {
		_, err := calendarAnchor(sub(nil, day(2026, time.January, 31), day(2026, time.February, 28)), 1)
		require.Error(t, err)
		jan31 := day(2026, time.January, 31)
		_, err = calendarAnchor(sub(&jan31, day(2026, time.February, 28), day(2026, time.March, 28)), 1)
		require.Error(t, err)
	})
}

func TestPriceMigrationMoveOfCalendarEngine(t *testing.T) {
	monthly10 := &models.Price{ID: uuid.New(), Amount: 10_000_000, Currency: "USD", BillingIntervalMonths: testIntPtr(1)}
	monthly15 := &models.Price{ID: uuid.New(), Amount: 15_000_000, Currency: "USD", BillingIntervalMonths: testIntPtr(1)}
	annual100 := &models.Price{ID: uuid.New(), Amount: 100_000_000, Currency: "USD", BillingIntervalMonths: testIntPtr(12)}
	fixed30d := &models.Price{ID: uuid.New(), Amount: 10_000_000, Currency: "USD", BillingIntervalHours: testIntPtr(720)}
	eurMonthly := &models.Price{ID: uuid.New(), Amount: 10_000_000, Currency: "EUR", BillingIntervalMonths: testIntPtr(1)}
	archivedMonthly := &models.Price{ID: uuid.New(), Amount: 15_000_000, Currency: "USD", BillingIntervalMonths: testIntPtr(1), Archived: true}

	allowed := []struct {
		name           string
		source, target *models.Price
		rail           models.Rail
	}{
		{"calendar monthly to calendar monthly on Stripe engine", monthly10, monthly15, models.RailStripe},
		{"calendar monthly to calendar monthly on NMI engine", monthly10, monthly15, models.RailNMI},
		{"calendar monthly to calendar annual", monthly10, annual100, models.RailStripe},
		{"calendar annual to calendar monthly", annual100, monthly10, models.RailStripe},
		{"calendar monthly to fixed-day", monthly10, fixed30d, models.RailStripe},
		{"fixed-day to calendar monthly", fixed30d, monthly10, models.RailNMI},
	}
	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			class, blocked := moveOf(tc.source, tc.target, tc.rail, models.CollectionPolicyEngine, false, "")
			require.Equal(t, moveRenewal, class)
			require.Empty(t, blocked)
		})
	}

	t.Run("blocked cases remain enforced", func(t *testing.T) {
		class, blocked := moveOf(monthly10, eurMonthly, models.RailStripe, models.CollectionPolicyEngine, false, "")
		require.Equal(t, moveBlocked, class)
		require.Equal(t, migrationBlockedCurrency, blocked)

		class, blocked = moveOf(monthly10, archivedMonthly, models.RailStripe, models.CollectionPolicyEngine, false, "")
		require.Equal(t, moveBlocked, class)
		require.Equal(t, migrationBlockedTargetArchived, blocked)

		class, blocked = moveOf(monthly10, monthly15, models.RailSolana, models.CollectionPolicyEngine, false, "")
		require.Equal(t, moveBlocked, class)
		require.Equal(t, migrationBlockedRailUserAction, blocked)

		class, blocked = moveOf(monthly10, monthly15, models.RailCCBill, models.CollectionPolicyProvider, true, "")
		require.Equal(t, moveBlocked, class)
		require.Equal(t, migrationBlockedRailUserAction, blocked)
	})

	t.Run("priceRises compares calendar and fixed cadences", func(t *testing.T) {
		require.True(t, priceRises(monthly10, monthly15))
		require.False(t, priceRises(monthly15, monthly10))
		require.False(t, priceRises(monthly10, annual100)) // $100/12mo < $10/1mo
		require.True(t, priceRises(annual100, monthly10))  // $10/1mo > $100/12mo
		require.True(t, priceRises(fixed30d, monthly10))   // 28d month can exceed 30d rate
	})
}
