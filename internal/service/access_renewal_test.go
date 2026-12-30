package service

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestIsActiveEngineRecurringPrice(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	amt := int64(24_950_000)
	cur := "USD"
	m1 := int32(1)
	h720 := int32(720)
	future := now.Add(time.Hour)
	past := now.Add(-time.Hour)

	base := gen.BillingPrice{
		Kind: "fixed", Amount: &amt, Currency: &cur, BillingIntervalMonths: &m1,
	}
	require.True(t, isActiveEngineRecurringPrice(base, now))

	hourly := base
	hourly.BillingIntervalMonths = nil
	hourly.BillingIntervalHours = &h720
	require.True(t, isActiveEngineRecurringPrice(hourly, now))

	oneOff := base
	oneOff.BillingIntervalMonths = nil
	require.False(t, isActiveEngineRecurringPrice(oneOff, now))

	providerOwned := base
	providerOwned.ProviderOwned = true
	require.False(t, isActiveEngineRecurringPrice(providerOwned, now))

	archived := base
	archived.Archived = true
	require.False(t, isActiveEngineRecurringPrice(archived, now))

	metered := base
	metered.Kind = "metered"
	require.False(t, isActiveEngineRecurringPrice(metered, now))

	notYetEffective := base
	notYetEffective.EffectiveFrom = &future
	require.False(t, isActiveEngineRecurringPrice(notYetEffective, now))

	expired := base
	expired.EffectiveUntil = &past
	require.False(t, isActiveEngineRecurringPrice(expired, now))
}

func TestValidateRenewalDiscountAndNoticeData(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	grace := now.Add(14 * 24 * time.Hour)
	prod := gen.BillingProduct{ID: uuid.New(), Key: "pro", DisplayName: "Pro"}
	otherProdID := uuid.New()
	amt := int64(24_950_000)
	cur := "USD"
	m1 := int32(1)
	price := gen.BillingPrice{
		ID: uuid.New(), ProductID: prod.ID, Kind: "fixed",
		Amount: &amt, Currency: &cur, BillingIntervalMonths: &m1,
	}
	activeIDs := map[uuid.UUID]struct{}{price.ID: {}}

	t.Run("valid fixed forever discount computes grandfathered rate and notice data", func(t *testing.T) {
		off := int64(10_000_000)
		d := gen.BillingDiscount{
			ID: uuid.New(), Status: string(billing.DiscountStatusActive),
			Kind: string(billing.DiscountKindFixed), Amount: &off, Currency: &cur,
			Duration:            string(billing.DiscountDurationForever),
			AppliesToProductIds: []uuid.UUID{prod.ID},
		}
		discounted, err := validateRenewalDiscount(d, prod, &price, activeIDs, now, "items[0].discount_id")
		require.NoError(t, err)
		require.NotNil(t, discounted)
		require.Equal(t, int64(14_950_000), *discounted)

		data := buildAccessRenewalNoticeData(prod, "Pro", grace, &price, discounted, &d, &grace)
		require.Equal(t, billing.ProductID(prod.ID), data.ProductID)
		require.Equal(t, "Pro", data.ProductName)
		require.Equal(t, billing.DiscountID(d.ID), data.DiscountID)
		require.Equal(t, billing.DiscountDurationForever, data.DiscountDuration)
		require.NotNil(t, data.DiscountExpiresAt)
		require.True(t, data.DiscountExpiresAt.Equal(grace))
		require.NotNil(t, data.Amount)
		require.Equal(t, int64(14_950_000), *data.Amount)
		require.NotNil(t, data.OldAmount)
		require.Equal(t, int64(24_950_000), *data.OldAmount)
		require.Equal(t, billing.NotificationRecoveryResubscribe, data.RecoveryAction)
		require.NotNil(t, data.EndedAt)
		require.True(t, data.EndedAt.Equal(grace))
	})

	t.Run("archived and expired discounts are refused", func(t *testing.T) {
		off := int64(5_000_000)
		archived := gen.BillingDiscount{ID: uuid.New(), Status: string(billing.DiscountStatusArchived), Kind: string(billing.DiscountKindFixed), Amount: &off, Currency: &cur, Duration: string(billing.DiscountDurationForever)}
		_, err := validateRenewalDiscount(archived, prod, &price, activeIDs, now, "items[0].discount_id")
		var ae *apperr.Error
		require.True(t, errors.As(err, &ae))
		require.Equal(t, billing.CodeDiscountInvalid, ae.Code)

		past := now.Add(-time.Minute)
		expired := gen.BillingDiscount{ID: uuid.New(), Status: string(billing.DiscountStatusActive), Kind: string(billing.DiscountKindFixed), Amount: &off, Currency: &cur, Duration: string(billing.DiscountDurationForever), RedeemBy: &past}
		_, err = validateRenewalDiscount(expired, prod, &price, activeIDs, now, "items[0].discount_id")
		require.True(t, errors.As(err, &ae))
		require.Equal(t, billing.CodeDiscountExpired, ae.Code)
	})

	t.Run("a discount whose minimum the price does not meet is refused as at checkout", func(t *testing.T) {
		off, least := int64(5_000_000), amt+1
		d := gen.BillingDiscount{ID: uuid.New(), Status: string(billing.DiscountStatusActive), Kind: string(billing.DiscountKindFixed), Amount: &off, Currency: &cur,
			Duration: string(billing.DiscountDurationForever), MinSubtotal: &least, MinSubtotalCurrency: &cur}
		_, err := validateRenewalDiscount(d, prod, &price, activeIDs, now, "items[0].discount_id")
		var ae *apperr.Error
		require.True(t, errors.As(err, &ae))
		require.Equal(t, billing.CodeDiscountNotApplicable, ae.Code)
		require.Equal(t, "items[0].discount_id", ae.Param)
	})

	t.Run("scoped mismatch and 100 percent forever discount are refused even without resolved price", func(t *testing.T) {
		off := int64(5_000_000)
		wrongScope := gen.BillingDiscount{
			ID: uuid.New(), Status: string(billing.DiscountStatusActive),
			Kind: string(billing.DiscountKindFixed), Amount: &off, Currency: &cur,
			Duration:            string(billing.DiscountDurationForever),
			AppliesToProductIds: []uuid.UUID{otherProdID},
		}
		_, err := validateRenewalDiscount(wrongScope, prod, &price, activeIDs, now, "items[0].discount_id")
		var ae *apperr.Error
		require.True(t, errors.As(err, &ae))
		require.Equal(t, billing.CodeDiscountNotApplicable, ae.Code)

		// Also rejected when no single price auto-resolved.
		_, err = validateRenewalDiscount(wrongScope, prod, nil, activeIDs, now, "items[0].discount_id")
		require.True(t, errors.As(err, &ae))
		require.Equal(t, billing.CodeDiscountNotApplicable, ae.Code)

		bps := int32(10000)
		freeForever := gen.BillingDiscount{
			ID: uuid.New(), Status: string(billing.DiscountStatusActive),
			Kind: string(billing.DiscountKindPercent), PercentBps: &bps,
			Duration: string(billing.DiscountDurationForever),
		}
		_, err = validateRenewalDiscount(freeForever, prod, &price, activeIDs, now, "items[0].discount_id")
		require.True(t, errors.As(err, &ae))
		require.Equal(t, billing.CodeDiscountNotApplicable, ae.Code)

		// 100% forever percent discount is also rejected when resolvedPrice is nil.
		_, err = validateRenewalDiscount(freeForever, prod, nil, activeIDs, now, "items[0].discount_id")
		require.True(t, errors.As(err, &ae))
		require.Equal(t, billing.CodeDiscountNotApplicable, ae.Code)
	})

	t.Run("retagRenewalItemError preserves Idempotency-Key and maps discount param", func(t *testing.T) {
		reused := apperr.New(422, billing.CodeIdempotencyKeyReused, "reused").WithParam("Idempotency-Key")
		var ae *apperr.Error
		require.True(t, errors.As(retagRenewalItemError(reused, 2, "customer_id"), &ae))
		require.Equal(t, "Idempotency-Key", ae.Param)

		require.True(t, errors.As(retagRenewalItemError(entitlements.ErrIdempotencyKeyReused, 2, "customer_id"), &ae))
		require.Equal(t, billing.CodeIdempotencyKeyReused, ae.Code)
		require.Equal(t, "Idempotency-Key", ae.Param)

		require.True(t, errors.As(retagRenewalItemError(entitlements.ErrGrantedWindowRemoved, 0, "customer_id"), &ae))
		require.Equal(t, 409, ae.Status)
		require.Equal(t, billing.CodeResourceConflict, ae.Code)
		require.Equal(t, "Idempotency-Key", ae.Param)

		notFound := apperr.New(404, billing.CodeResourceNotFound, "not found").WithParam("discount")
		require.True(t, errors.As(retagRenewalItemError(notFound, 1, "discount_id"), &ae))
		require.Equal(t, "items[1].discount_id", ae.Param)
	})

	t.Run("hasOpenRenewalNoticeForDeadline matches only required notice at exact deadline", func(t *testing.T) {
		other := grace.Add(24 * time.Hour)
		open := []notificationinbox.AccessRenewal{
			{Ref: notice.AccessRenewal(prod.ID, notice.AccessRenewalReminder, grace, uuid.NewString())},
			{Ref: notice.AccessRenewal(prod.ID, notice.AccessRenewalRequired, other, uuid.NewString())},
		}
		require.False(t, hasOpenRenewalNoticeForDeadline(open, grace))
		require.True(t, hasOpenRenewalNoticeForDeadline(open, other))
	})

	t.Run("deterministic source_id fits column bound and fact ID is stable", func(t *testing.T) {
		cust := uuid.New()
		maxKey := strings.Repeat("k", maxRenewalIdempotencyKeyBytes)
		require.LessOrEqual(t, len(entitlements.RenewalSourceID(maxKey, cust)), 255)
		require.Equal(t, renewalNoticeFactID(grace, cust, prod.ID, "k1"), renewalNoticeFactID(grace, cust, prod.ID, "k1"))
		require.NotEqual(t, renewalNoticeFactID(grace, cust, prod.ID, "k1"), renewalNoticeFactID(grace, cust, prod.ID, "k2"))
	})
}
