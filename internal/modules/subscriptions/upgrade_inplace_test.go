package subscriptions

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/stretchr/testify/require"
)

func TestInPlaceUpgradeTermsValidation(t *testing.T) {
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	oldEnd := now.Add(12 * time.Hour)
	newEnd := now.Add(24 * time.Hour)
	subID := uuid.New()
	oldPriceID := uuid.New()
	newPriceID := uuid.New()
	hours := 24

	base := InitialMembershipTerms{
		CollectionPolicy:       models.CollectionPolicyEngine,
		SubscriptionID:         subID,
		PaymentID:              uuid.New(),
		CustomerID:             uuid.New(),
		PSPID:                  uuid.New(),
		ProductID:              uuid.New(),
		PriceID:                newPriceID,
		PaymentMethodID:        uuid.New(),
		ProductName:            "Pro",
		Amount:                 15_000_000,
		RecurringAmount:        20_000_000,
		Currency:               "USD",
		AccessDurationHours:    &hours,
		RecurringIntervalHours: &hours,
		AcceptedAt:             now,
		PeriodStart:            now,
		PeriodEnd:              newEnd,
		Replaces: &ReplacedMembership{
			SubscriptionID: subID,
			PriceID:        oldPriceID,
			PeriodEnd:      oldEnd,
			Credit:         5_000_000,
		},
	}

	t.Run("valid fixed-day in-place upgrade", func(t *testing.T) {
		require.NoError(t, base.Validate())
		changed, ok := base.Changed()
		require.True(t, ok)
		require.Equal(t, subID, changed)
	})

	t.Run("rejects distinct successor SubscriptionID", func(t *testing.T) {
		bad := base
		bad.SubscriptionID = uuid.New()
		require.Error(t, bad.Validate())
	})

	t.Run("a successor upgrade recorded earlier still validates via ValidateRecorded", func(t *testing.T) {
		recorded := base
		recorded.SubscriptionID = uuid.New()
		require.True(t, recorded.Successor())
		require.NoError(t, recorded.ValidateRecorded())
		require.Equal(t, subID, recorded.Membership())
		free := recorded
		free.Amount, free.PaymentID = 0, uuid.Nil
		free.Replaces = &ReplacedMembership{SubscriptionID: subID, PriceID: oldPriceID, PeriodEnd: oldEnd, Credit: 20_000_000}
		require.Error(t, free.ValidateRecorded(), "a successor upgrade was always charged")
		require.False(t, base.Successor())
	})

	t.Run("ParseOperation classifies tagged operation kinds", func(t *testing.T) {
		op, err := base.ParseOperation()
		require.NoError(t, err)
		require.Equal(t, OperationUpgrade, op.Kind())
		require.IsType(t, UpgradeTerms{}, op)
		require.Equal(t, subID, base.Membership())

		enroll := base
		enroll.Replaces = nil
		op, err = enroll.ParseOperation()
		require.NoError(t, err)
		require.Equal(t, OperationEnrollment, op.Kind())
		require.IsType(t, EnrollmentTerms{}, op)

		qty := 3
		seatAdd := enroll
		seatAdd.Quantity = &qty
		seatAdd.Adds = &AddedSeats{FromQuantity: 1}
		op, err = seatAdd.ParseOperation()
		require.NoError(t, err)
		require.Equal(t, OperationSeatAdd, op.Kind())
		require.IsType(t, SeatAddTerms{}, op)

		// Combining two in-place change kinds is refused.
		both := base
		both.Adds = &AddedSeats{FromQuantity: 1}
		_, err = both.ParseOperation()
		require.Error(t, err)
	})

	t.Run("accepts zero-charge exact-price upgrade without payment", func(t *testing.T) {
		free := base
		free.Amount = 0
		free.PaymentID = uuid.Nil
		free.Replaces = &ReplacedMembership{
			SubscriptionID: subID,
			PriceID:        oldPriceID,
			PeriodEnd:      oldEnd,
			Credit:         20_000_000,
		}
		require.NoError(t, free.Validate())
	})

	t.Run("rejects zero-charge upgrade carrying a payment ID", func(t *testing.T) {
		bad := base
		bad.Amount = 0
		bad.Replaces = &ReplacedMembership{
			SubscriptionID: subID,
			PriceID:        oldPriceID,
			PeriodEnd:      oldEnd,
			Credit:         20_000_000,
		}
		require.Error(t, bad.Validate())
	})

	t.Run("rejects amount plus credit mismatch", func(t *testing.T) {
		bad := base
		bad.Amount = 14_000_000
		require.Error(t, bad.Validate())
	})

	t.Run("upgrade invoice source key is deterministic", func(t *testing.T) {
		require.Equal(t, base.PaymentID.String(), upgradeInvoiceSourceKey(base))
		free := base
		free.Amount = 0
		free.PaymentID = uuid.Nil
		key := upgradeInvoiceSourceKey(free)
		require.NotEmpty(t, key)
		require.Equal(t, key, upgradeInvoiceSourceKey(free))
		require.NotEqual(t, uuid.Nil.String(), key)
	})
}

func TestFreshPeriodUpgradeAccessPreservesExplicitDurationLongerThanCalendarMonth(t *testing.T) {
	jan31 := time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC)
	feb28 := time.Date(2027, 2, 28, 12, 0, 0, 0, time.UTC) // 28 days = 672h
	accessHours := 720                                     // 30 days > 28-day Feb billing period
	sub := &models.Subscription{
		ID:                          uuid.New(),
		CustomerID:                  uuid.New(),
		ProductID:                   uuid.New(),
		CollectionPolicy:            models.CollectionPolicyEngine,
		AccessDurationHoursSnapshot: &accessHours,
		CurrentPeriodStartsAt:       &jan31,
		CurrentPeriodEndsAt:         &feb28,
	}

	grant := subscriptionAccessForPeriod(sub, jan31, sub.CurrentPeriodEndsAt)
	require.NotNil(t, grant.EndsAt)
	wantEnd := jan31.Add(720 * time.Hour)
	require.True(t, grant.EndsAt.Equal(wantEnd), "fresh period access must not clamp explicit 720h duration to 28-day Feb period end; got %v want %v", grant.EndsAt, wantEnd)

	// Confirm paidPeriodAccess (used only by keep-boundary ChangeTierInPlaceTx) would have clamped.
	clamped := paidPeriodAccess(sub, jan31, feb28)
	require.NotNil(t, clamped.EndsAt)
	require.True(t, clamped.EndsAt.Equal(feb28))
}
