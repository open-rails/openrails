package subscriptions

import (
	"errors"
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/entitlements"
)

func validateAccessDuration(hours *int) error {
	if hours != nil && (*hours <= 0 || int64(*hours) > math.MaxInt64/int64(time.Hour)) {
		return errors.New("access duration must be positive whole hours within the supported duration range")
	}
	return nil
}

func validateAccessChoice(hours *int, providerDefault bool) error {
	if providerDefault && hours != nil {
		return errors.New("provider-default access contradicts an explicit hourly duration")
	}
	return validateAccessDuration(hours)
}

func accessEnd(start time.Time, hours *int) *time.Time {
	if hours == nil {
		return nil
	}
	end := start.Add(time.Duration(*hours) * time.Hour)
	return &end
}

func subscriptionAccessSpec(sub *models.Subscription) entitlements.AccessPeriodSpec {
	spec := entitlements.AccessPeriodSpec{
		ProviderAccessDefault: sub.ProviderAccessDefaultSnapshot,
		AccessDurationHours:   sub.AccessDurationHoursSnapshot,
		CalendarAnchored:      sub.CalendarAnchorAt != nil,
		IsPrimary:             true,
		CollectionPolicy:      sub.CollectionPolicy,
	}
	if sub.Price != nil {
		spec.BillingIntervalMonths = sub.Price.BillingIntervalMonths
		spec.BillingIntervalHours = sub.Price.BillingIntervalHours
	}
	return spec
}

func itemAccessSpec(sub *models.Subscription, item gen.BillingSubscriptionItem) entitlements.AccessPeriodSpec {
	if item.IsPrimary {
		spec := subscriptionAccessSpec(sub)
		spec.ProviderAccessDefault = item.ProviderAccessDefaultSnapshot
		spec.AccessDurationHours = models.DerefIntPtr(item.AccessDurationHoursSnapshot)
		return spec
	}
	return entitlements.AccessPeriodSpec{
		ProviderAccessDefault: item.ProviderAccessDefaultSnapshot,
		AccessDurationHours:   models.DerefIntPtr(item.AccessDurationHoursSnapshot),
		CalendarAnchored:      sub.CalendarAnchorAt != nil,
		IsPrimary:             false,
		CollectionPolicy:      sub.CollectionPolicy,
	}
}

func buildAccessParams(sub *models.Subscription, productID uuid.UUID, quantity *int, spec entitlements.AccessPeriodSpec, start, periodEnd *time.Time) entitlements.PushAccessParams {
	end := entitlements.AccessEnd(spec, start, periodEnd)
	p := entitlements.PushAccessParams{
		UserID:     sub.CustomerID.String(),
		ProductID:  productID,
		EndsAt:     end,
		Indefinite: end == nil && !spec.ProviderAccessDefault && spec.AccessDurationHours == nil && !spec.CalendarAnchored,
		SourceType: models.AccessSourceSubscription,
		SourceID:   sub.ID.String(),
		Quantity:   quantity,
	}
	if start != nil {
		s := *start
		p.NotBefore = &s
	} else {
		p.StartUnknown = true
	}
	return p
}

// subscriptionAccessEnd preserves the accepted distinction: provider DEFAULT
// and calendar-anchored plans end at their verified service boundary; an
// explicit duration remains hourly. A period whose start no source recorded
// runs to its end: a duration needs a start.
func subscriptionAccessEnd(sub *models.Subscription, start *time.Time) *time.Time {
	return entitlements.AccessEnd(subscriptionAccessSpec(sub), start, sub.CurrentPeriodEndsAt)
}

// periodSpan is a period's length: its own when its start is recorded, else
// its price's cycle; zero when neither is known.
func periodSpan(sub *models.Subscription, start *time.Time, end time.Time) time.Duration {
	spec := subscriptionAccessSpec(sub)
	spec.AccessDurationHours = nil
	return entitlements.PeriodSpan(spec, start, &end)
}

// subscriptionAccess grants the current accepted access window. A provider
// default or calendar-anchored plan uses its verified service boundary;
// explicit access remains hourly independently of the billing cadence.
func subscriptionAccess(sub *models.Subscription, start time.Time) entitlements.PushAccessParams {
	return subscriptionAccessForPeriod(sub, start, sub.CurrentPeriodEndsAt)
}

// subscriptionAccessForPeriod binds a paid fact to that fact's own service
// boundary. A late historical bill must not acquire the end of a newer period
// already projected onto the mutable subscription row.
func subscriptionAccessForPeriod(sub *models.Subscription, start time.Time, periodEnd *time.Time) entitlements.PushAccessParams {
	return buildAccessParams(sub, sub.ProductID, sub.Quantity, subscriptionAccessSpec(sub), &start, periodEnd)
}

// subscriptionAccessFrom is subscriptionAccessForPeriod for a period whose
// start may be unknown (nil): it is held from when it is granted, an explicit
// duration, which needs a start, running to the period's end.
func subscriptionAccessFrom(sub *models.Subscription, start, periodEnd *time.Time) entitlements.PushAccessParams {
	return buildAccessParams(sub, sub.ProductID, sub.Quantity, subscriptionAccessSpec(sub), start, periodEnd)
}

// paidPeriodAccess is the access a change inside a paid period opens at start
// without paying for a new period: an explicit duration never runs past the
// period's end. Provider-default and indefinite access keep their meaning.
func paidPeriodAccess(sub *models.Subscription, start, periodEnd time.Time) entitlements.PushAccessParams {
	grant := subscriptionAccessForPeriod(sub, start, &periodEnd)
	if grant.EndsAt != nil && grant.EndsAt.After(periodEnd) {
		grant.EndsAt = &periodEnd
	}
	return grant
}

// Renewal grace applies to continuous membership access. A deliberately shorter
// access window is not extended through an unpaid gap, and a longer or indefinite
// purchase does not need a billing-boundary grace grant.
func accessMatchesBillingPeriod(sub *models.Subscription, start *time.Time, end time.Time) bool {
	return entitlements.MatchesBillingPeriod(subscriptionAccessSpec(sub), start, sub.CurrentPeriodEndsAt, end)
}

func itemAccessEnd(sub *models.Subscription, item gen.BillingSubscriptionItem, start *time.Time) *time.Time {
	return entitlements.AccessEnd(itemAccessSpec(sub, item), start, sub.CurrentPeriodEndsAt)
}

func itemAccessForPeriod(sub *models.Subscription, item gen.BillingSubscriptionItem, start time.Time, periodEnd *time.Time) entitlements.PushAccessParams {
	return buildAccessParams(sub, item.ProductID, models.DerefIntPtr(item.Quantity), itemAccessSpec(sub, item), &start, periodEnd)
}

func itemAccessFrom(sub *models.Subscription, item gen.BillingSubscriptionItem, start, periodEnd *time.Time) entitlements.PushAccessParams {
	return buildAccessParams(sub, item.ProductID, models.DerefIntPtr(item.Quantity), itemAccessSpec(sub, item), start, periodEnd)
}

func paidPeriodItemAccess(sub *models.Subscription, item gen.BillingSubscriptionItem, start, periodEnd time.Time) entitlements.PushAccessParams {
	grant := itemAccessForPeriod(sub, item, start, &periodEnd)
	if grant.EndsAt != nil && grant.EndsAt.After(periodEnd) {
		grant.EndsAt = &periodEnd
	}
	return grant
}

func itemAccessMatchesBillingPeriod(sub *models.Subscription, item gen.BillingSubscriptionItem, start *time.Time, end time.Time) bool {
	if item.IsPrimary {
		return accessMatchesBillingPeriod(sub, start, end)
	}
	return entitlements.MatchesBillingPeriod(itemAccessSpec(sub, item), start, sub.CurrentPeriodEndsAt, end)
}
