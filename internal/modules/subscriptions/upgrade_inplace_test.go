package subscriptions

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db/gen"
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

	t.Run("a successor upgrade recorded earlier still validates and completes on its membership", func(t *testing.T) {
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
		require.Equal(t, subID, base.Membership())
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

func TestValidateInitialMembershipHistoryWithInPlaceUpgrade(t *testing.T) {
	merchantID := uuid.New()
	customerID := uuid.New()
	subID := uuid.New()
	basicProductID := uuid.New()
	proProductID := uuid.New()
	paymentID := uuid.New()
	t0 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(12 * time.Hour)
	t0End := t0.Add(24 * time.Hour)
	t1End := t1.Add(24 * time.Hour)
	hours := 24

	terms := InitialMembershipTerms{
		SubscriptionID:      subID,
		PaymentID:           paymentID,
		CustomerID:          customerID,
		ProductID:           basicProductID,
		AccessDurationHours: &hours,
		PeriodStart:         t0,
		PeriodEnd:           t0End,
	}

	t.Run("allows replacement grant starting at revocation of initial grant", func(t *testing.T) {
		revoked := t1
		rows := []gen.BillingProductAccess{
			{
				MerchantID:    merchantID,
				CustomerID:    customerID,
				ProductID:     basicProductID,
				SourceType:    string(models.AccessSourceSubscription),
				SourceID:      subID.String(),
				StartsAt:      t0,
				GrantedEndsAt: &t0End,
				RevokedAt:     &revoked,
			},
			{
				MerchantID:    merchantID,
				CustomerID:    customerID,
				ProductID:     proProductID,
				SourceType:    string(models.AccessSourceSubscription),
				SourceID:      subID.String(),
				StartsAt:      t1,
				GrantedEndsAt: &t1End,
			},
		}
		require.NoError(t, ValidateInitialMembershipHistory(merchantID, terms, rows))
	})

	t.Run("allows same-timestamp replacement grant when initial grant was revoked at T0", func(t *testing.T) {
		revoked := t0
		superseded := string(models.AccessRevokeSuperseded)
		rows := []gen.BillingProductAccess{
			{
				MerchantID:    merchantID,
				CustomerID:    customerID,
				ProductID:     basicProductID,
				SourceType:    string(models.AccessSourceSubscription),
				SourceID:      subID.String(),
				StartsAt:      t0,
				GrantedEndsAt: &t0End,
				RevokedAt:     &revoked,
				RevokeReason:  &superseded,
			},
			{
				MerchantID:    merchantID,
				CustomerID:    customerID,
				ProductID:     proProductID,
				SourceType:    string(models.AccessSourceSubscription),
				SourceID:      subID.String(),
				StartsAt:      t0,
				GrantedEndsAt: &t0End,
			},
		}
		require.NoError(t, ValidateInitialMembershipHistory(merchantID, terms, rows))

		upgradeTerms := terms
		upgradeTerms.ProductID = proProductID
		require.NoError(t, ValidateUpgradeAccessHistory(merchantID, upgradeTerms, rows))

		// Unrevoked prior grant at the same timestamp must be rejected by both validators.
		unrevoked := []gen.BillingProductAccess{rows[0], rows[1]}
		unrevoked[0].RevokedAt = nil
		unrevoked[0].RevokeReason = nil
		require.Error(t, ValidateInitialMembershipHistory(merchantID, terms, unrevoked))
		require.Error(t, ValidateUpgradeAccessHistory(merchantID, upgradeTerms, unrevoked))
	})

	t.Run("rejects stray later grant when initial grant was never revoked", func(t *testing.T) {
		rows := []gen.BillingProductAccess{
			{
				MerchantID:    merchantID,
				CustomerID:    customerID,
				ProductID:     basicProductID,
				SourceType:    string(models.AccessSourceSubscription),
				SourceID:      subID.String(),
				StartsAt:      t0,
				GrantedEndsAt: &t0End,
			},
			{
				MerchantID:    merchantID,
				CustomerID:    customerID,
				ProductID:     proProductID,
				SourceType:    string(models.AccessSourceSubscription),
				SourceID:      subID.String(),
				StartsAt:      t1,
				GrantedEndsAt: &t1End,
			},
		}
		require.Error(t, ValidateInitialMembershipHistory(merchantID, terms, rows))
	})

	t.Run("rejects later grant starting before initial grant revocation", func(t *testing.T) {
		revoked := t1.Add(time.Hour)
		rows := []gen.BillingProductAccess{
			{
				MerchantID:    merchantID,
				CustomerID:    customerID,
				ProductID:     basicProductID,
				SourceType:    string(models.AccessSourceSubscription),
				SourceID:      subID.String(),
				StartsAt:      t0,
				GrantedEndsAt: &t0End,
				RevokedAt:     &revoked,
			},
			{
				MerchantID:    merchantID,
				CustomerID:    customerID,
				ProductID:     proProductID,
				SourceType:    string(models.AccessSourceSubscription),
				SourceID:      subID.String(),
				StartsAt:      t1,
				GrantedEndsAt: &t1End,
			},
		}
		require.Error(t, ValidateInitialMembershipHistory(merchantID, terms, rows))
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
