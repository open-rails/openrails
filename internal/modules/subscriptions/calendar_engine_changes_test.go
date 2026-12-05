package subscriptions

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/stretchr/testify/require"
)

func testIntPtr(v int) *int       { return &v }
func testInt32Ptr(v int32) *int32 { return &v }
func testStrPtr(v string) *string { return &v }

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

func TestCalendarRenewalAnchorRecoveryAndTerms(t *testing.T) {
	t.Run("unchanged monthly preserves Jan 31 anchor across Feb, Mar, Apr", func(t *testing.T) {
		jan31 := time.Date(2026, 1, 31, 12, 0, 0, 0, time.UTC)
		feb28 := time.Date(2026, 2, 28, 12, 0, 0, 0, time.UTC)
		mar31 := time.Date(2026, 3, 31, 12, 0, 0, 0, time.UTC)
		apr30 := time.Date(2026, 4, 30, 12, 0, 0, 0, time.UTC)

		// Renewal 1 (at Feb 28): only checkout line exists (no explicit period_starts_at)
		checkoutRows := []gen.ListSubscriptionPaidPeriodsRow{
			{Origin: "checkout", BillingIntervalMonths: testInt32Ptr(1)},
		}
		anchor, err := calendarAnchorFromPeriods(jan31, jan31, feb28, 1, checkoutRows)
		require.NoError(t, err)
		require.True(t, anchor.Equal(jan31))

		terms1 := RenewalTerms{
			PSPID: uuid.New(), SubscriptionID: uuid.New(), CustomerID: uuid.New(),
			FromPriceID: uuid.New(), FromProductID: uuid.New(), PriceID: uuid.New(), ProductID: uuid.New(),
			Amount: 10_000_000, Currency: "USD", PeriodStart: feb28,
		}
		require.NoError(t, calendarRenewalFromAnchor(&terms1, anchor, 1, true))
		require.True(t, terms1.PeriodEnd.Equal(mar31))
		require.Equal(t, 31*24, *terms1.AccessDurationHours)
		require.NoError(t, terms1.Validate())

		// Renewal 2 (at Mar 31): renewal 1 [Feb 28, Mar 31) + checkout (1 mo)
		rows2 := []gen.ListSubscriptionPaidPeriodsRow{
			{Origin: "subscription", SubscriptionBillKind: testStrPtr("renewal"), PeriodStartsAt: &feb28, PeriodEndsAt: &mar31, BillingIntervalMonths: testInt32Ptr(1)},
			{Origin: "checkout", BillingIntervalMonths: testInt32Ptr(1)},
		}
		anchor2, err := calendarAnchorFromPeriods(jan31, feb28, mar31, 1, rows2)
		require.NoError(t, err)
		require.True(t, anchor2.Equal(jan31))

		terms2 := terms1
		terms2.PeriodStart = mar31
		require.NoError(t, calendarRenewalFromAnchor(&terms2, anchor2, 1, true))
		require.True(t, terms2.PeriodEnd.Equal(apr30))
		require.Equal(t, 30*24, *terms2.AccessDurationHours)
		require.NoError(t, terms2.Validate())
	})

	t.Run("fixed-day to calendar-month re-anchors at migration boundary and clamps Jan 31", func(t *testing.T) {
		jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		jan31 := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
		feb28 := time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC)
		mar31 := time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC)
		apr30 := time.Date(2026, 4, 30, 0, 0, 0, 0, time.UTC)

		// Move at Jan 31 from fixed 30d -> 1 mo anchors at Jan 31
		moveTerms := RenewalTerms{
			PSPID: uuid.New(), SubscriptionID: uuid.New(), CustomerID: uuid.New(),
			FromPriceID: uuid.New(), FromProductID: uuid.New(), PriceID: uuid.New(), ProductID: uuid.New(),
			Amount: 10_000_000, Currency: "USD", PeriodStart: jan31,
		}
		require.NoError(t, calendarRenewalFromAnchor(&moveTerms, moveTerms.PeriodStart, 1, true))
		require.True(t, moveTerms.PeriodEnd.Equal(feb28))
		require.Equal(t, 28*24, *moveTerms.AccessDurationHours)
		require.NoError(t, moveTerms.Validate())

		// Next renewal at Feb 28 recovers Jan 31 (NOT Jan 1), advancing to Mar 31
		rows := []gen.ListSubscriptionPaidPeriodsRow{
			{Origin: "subscription", SubscriptionBillKind: testStrPtr("renewal"), PeriodStartsAt: &jan31, PeriodEndsAt: &feb28, BillingIntervalMonths: testInt32Ptr(1)},
			{Origin: "checkout", BillingIntervalMonths: nil},
		}
		anchor, err := calendarAnchorFromPeriods(jan1, jan31, feb28, 1, rows)
		require.NoError(t, err)
		require.True(t, anchor.Equal(jan31))

		nextTerms := moveTerms
		nextTerms.PeriodStart = feb28
		require.NoError(t, calendarRenewalFromAnchor(&nextTerms, anchor, 1, true))
		require.True(t, nextTerms.PeriodEnd.Equal(mar31))
		require.Equal(t, 31*24, *nextTerms.AccessDurationHours)
		require.NoError(t, nextTerms.Validate())

		// Subsequent renewal at Mar 31 still recovers Jan 31, advancing to Apr 30
		rows2 := []gen.ListSubscriptionPaidPeriodsRow{
			{Origin: "subscription", SubscriptionBillKind: testStrPtr("renewal"), PeriodStartsAt: &feb28, PeriodEndsAt: &mar31, BillingIntervalMonths: testInt32Ptr(1)},
			{Origin: "subscription", SubscriptionBillKind: testStrPtr("renewal"), PeriodStartsAt: &jan31, PeriodEndsAt: &feb28, BillingIntervalMonths: testInt32Ptr(1)},
			{Origin: "checkout", BillingIntervalMonths: nil},
		}
		anchor2, err := calendarAnchorFromPeriods(jan1, feb28, mar31, 1, rows2)
		require.NoError(t, err)
		require.True(t, anchor2.Equal(jan31))

		terms3 := moveTerms
		terms3.PeriodStart = mar31
		require.NoError(t, calendarRenewalFromAnchor(&terms3, anchor2, 1, true))
		require.True(t, terms3.PeriodEnd.Equal(apr30))
		require.NoError(t, terms3.Validate())
	})

	t.Run("fixed 28-day to calendar-month does not falsely inherit Jan 31 checkout start", func(t *testing.T) {
		jan31 := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
		feb28 := time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC)
		mar28 := time.Date(2026, 3, 28, 0, 0, 0, 0, time.UTC)
		apr28 := time.Date(2026, 4, 28, 0, 0, 0, 0, time.UTC)

		rows := []gen.ListSubscriptionPaidPeriodsRow{
			{Origin: "subscription", SubscriptionBillKind: testStrPtr("renewal"), PeriodStartsAt: &feb28, PeriodEndsAt: &mar28, BillingIntervalMonths: testInt32Ptr(1)},
			{Origin: "checkout", BillingIntervalMonths: nil},
		}
		anchor, err := calendarAnchorFromPeriods(jan31, feb28, mar28, 1, rows)
		require.NoError(t, err)
		require.True(t, anchor.Equal(feb28))

		terms := RenewalTerms{
			PSPID: uuid.New(), SubscriptionID: uuid.New(), CustomerID: uuid.New(),
			FromPriceID: uuid.New(), FromProductID: uuid.New(), PriceID: uuid.New(), ProductID: uuid.New(),
			Amount: 10_000_000, Currency: "USD", PeriodStart: mar28,
		}
		require.NoError(t, calendarRenewalFromAnchor(&terms, anchor, 1, true))
		require.True(t, terms.PeriodEnd.Equal(apr28))
		require.NoError(t, terms.Validate())
	})

	t.Run("monthly to annual re-anchors at switch boundary and preserves across leap year", func(t *testing.T) {
		jan31 := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
		feb28_2026 := time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC)
		feb28_2027 := time.Date(2027, 2, 28, 0, 0, 0, 0, time.UTC)
		feb28_2028 := time.Date(2028, 2, 28, 0, 0, 0, 0, time.UTC)
		feb28_2029 := time.Date(2029, 2, 28, 0, 0, 0, 0, time.UTC)

		rows := []gen.ListSubscriptionPaidPeriodsRow{
			{Origin: "subscription", SubscriptionBillKind: testStrPtr("renewal"), PeriodStartsAt: &feb28_2026, PeriodEndsAt: &feb28_2027, BillingIntervalMonths: testInt32Ptr(12)},
			{Origin: "checkout", BillingIntervalMonths: testInt32Ptr(1)},
		}
		anchor, err := calendarAnchorFromPeriods(jan31, feb28_2026, feb28_2027, 12, rows)
		require.NoError(t, err)
		require.True(t, anchor.Equal(feb28_2026))

		terms := RenewalTerms{
			PSPID: uuid.New(), SubscriptionID: uuid.New(), CustomerID: uuid.New(),
			FromPriceID: uuid.New(), FromProductID: uuid.New(), PriceID: uuid.New(), ProductID: uuid.New(),
			Amount: 100_000_000, Currency: "USD", PeriodStart: feb28_2027,
		}
		require.NoError(t, calendarRenewalFromAnchor(&terms, anchor, 12, true))
		require.True(t, terms.PeriodEnd.Equal(feb28_2028))
		require.Equal(t, 365*24, *terms.AccessDurationHours)
		require.NoError(t, terms.Validate())

		// Across leap day (Feb 28 2028 -> Feb 28 2029 is 366 days!)
		rows2 := []gen.ListSubscriptionPaidPeriodsRow{
			{Origin: "subscription", SubscriptionBillKind: testStrPtr("renewal"), PeriodStartsAt: &feb28_2027, PeriodEndsAt: &feb28_2028, BillingIntervalMonths: testInt32Ptr(12)},
			{Origin: "subscription", SubscriptionBillKind: testStrPtr("renewal"), PeriodStartsAt: &feb28_2026, PeriodEndsAt: &feb28_2027, BillingIntervalMonths: testInt32Ptr(12)},
			{Origin: "checkout", BillingIntervalMonths: testInt32Ptr(1)},
		}
		anchor2, err := calendarAnchorFromPeriods(jan31, feb28_2027, feb28_2028, 12, rows2)
		require.NoError(t, err)
		require.True(t, anchor2.Equal(feb28_2026))

		terms2 := terms
		terms2.PeriodStart = feb28_2028
		require.NoError(t, calendarRenewalFromAnchor(&terms2, anchor2, 12, true))
		require.True(t, terms2.PeriodEnd.Equal(feb28_2029))
		require.Equal(t, 366*24, *terms2.AccessDurationHours)
		require.NoError(t, terms2.Validate())
	})

	t.Run("calendar -> fixed -> calendar round-trip recovers second calendar run anchor", func(t *testing.T) {
		jan31 := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
		feb28 := time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC)
		mar30 := feb28.Add(720 * time.Hour)
		apr30 := time.Date(2026, 4, 30, 0, 0, 0, 0, time.UTC)
		may30 := time.Date(2026, 5, 30, 0, 0, 0, 0, time.UTC)

		rows := []gen.ListSubscriptionPaidPeriodsRow{
			{Origin: "subscription", SubscriptionBillKind: testStrPtr("renewal"), PeriodStartsAt: &mar30, PeriodEndsAt: &apr30, BillingIntervalMonths: testInt32Ptr(1)},
			{Origin: "subscription", SubscriptionBillKind: testStrPtr("renewal"), PeriodStartsAt: &feb28, PeriodEndsAt: &mar30, BillingIntervalMonths: nil},
			{Origin: "checkout", BillingIntervalMonths: testInt32Ptr(1)},
		}
		anchor, err := calendarAnchorFromPeriods(jan31, mar30, apr30, 1, rows)
		require.NoError(t, err)
		require.True(t, anchor.Equal(mar30))

		terms := RenewalTerms{
			PSPID: uuid.New(), SubscriptionID: uuid.New(), CustomerID: uuid.New(),
			FromPriceID: uuid.New(), FromProductID: uuid.New(), PriceID: uuid.New(), ProductID: uuid.New(),
			Amount: 10_000_000, Currency: "USD", PeriodStart: apr30,
		}
		require.NoError(t, calendarRenewalFromAnchor(&terms, anchor, 1, true))
		require.True(t, terms.PeriodEnd.Equal(may30))
		require.NoError(t, terms.Validate())
	})

	t.Run("off-calendar current period fails closed", func(t *testing.T) {
		jan31 := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
		feb25 := time.Date(2026, 2, 25, 0, 0, 0, 0, time.UTC)
		_, err := calendarAnchorFromPeriods(jan31, jan31, feb25, 1, nil)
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
