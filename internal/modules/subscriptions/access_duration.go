package subscriptions

import (
	"errors"
	"math"
	"time"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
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

// subscriptionAccessEnd preserves the accepted distinction: provider DEFAULT
// ends at its verified service boundary; an explicit duration remains hourly.
// A period whose start no source recorded runs to its end: a duration needs
// a start.
func subscriptionAccessEnd(sub *models.Subscription, start *time.Time) *time.Time {
	if sub.ProviderAccessDefaultSnapshot || start == nil {
		return sub.CurrentPeriodEndsAt
	}
	return accessEnd(*start, sub.AccessDurationHoursSnapshot)
}

// periodSpan is a period's length: its own when its start is recorded, else
// its price's cycle; zero when neither is known.
func periodSpan(sub *models.Subscription, start *time.Time, end time.Time) time.Duration {
	if start != nil {
		return end.Sub(*start)
	}
	if p := sub.Price; p != nil {
		if p.BillingIntervalMonths != nil && *p.BillingIntervalMonths > 0 {
			return end.Sub(calendarutil.AddMonths(end, -*p.BillingIntervalMonths))
		}
		if p.BillingIntervalHours != nil && *p.BillingIntervalHours > 0 {
			return time.Duration(*p.BillingIntervalHours) * time.Hour
		}
	}
	return 0
}

// subscriptionAccess grants the current accepted access window. A provider
// default uses its verified service boundary; explicit access remains hourly
// or indefinite independently of the billing cadence.
func subscriptionAccess(sub *models.Subscription, start time.Time) entitlements.PushAccessParams {
	return subscriptionAccessForPeriod(sub, start, sub.CurrentPeriodEndsAt)
}

// subscriptionAccessForPeriod binds a paid fact to that fact's own service
// boundary. A late historical bill must not acquire the end of a newer period
// already projected onto the mutable subscription row.
func subscriptionAccessForPeriod(sub *models.Subscription, start time.Time, periodEnd *time.Time) entitlements.PushAccessParams {
	end := accessEnd(start, sub.AccessDurationHoursSnapshot)
	if sub.ProviderAccessDefaultSnapshot {
		end = periodEnd
	}
	return entitlements.PushAccessParams{
		UserID: sub.CustomerID.String(), ProductID: sub.ProductID, NotBefore: &start,
		EndsAt: end, Indefinite: end == nil && !sub.ProviderAccessDefaultSnapshot,
		SourceType: models.AccessSourceSubscription, SourceID: sub.ID.String(), Quantity: sub.Quantity,
	}
}

// subscriptionAccessFrom is subscriptionAccessForPeriod for a period whose
// start may be unknown (nil): it is held from when it is granted, an explicit
// duration, which needs a start, running to the period's end.
func subscriptionAccessFrom(sub *models.Subscription, start, periodEnd *time.Time) entitlements.PushAccessParams {
	if start != nil {
		return subscriptionAccessForPeriod(sub, *start, periodEnd)
	}
	p := entitlements.PushAccessParams{UserID: sub.CustomerID.String(), ProductID: sub.ProductID, StartUnknown: true,
		SourceType: models.AccessSourceSubscription, SourceID: sub.ID.String(), Quantity: sub.Quantity}
	if sub.ProviderAccessDefaultSnapshot || sub.AccessDurationHoursSnapshot != nil {
		p.EndsAt = periodEnd
	} else {
		p.Indefinite = true
	}
	return p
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
	if sub.ProviderAccessDefaultSnapshot {
		return sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.Equal(end)
	}
	if sub.AccessDurationHoursSnapshot == nil {
		return false
	}
	if sub.CollectionPolicy != models.CollectionPolicyEngine && sub.Price != nil && sub.Price.BillingIntervalHours != nil {
		return *sub.AccessDurationHoursSnapshot == *sub.Price.BillingIntervalHours
	}
	return start != nil && end.Sub(*start) == time.Duration(*sub.AccessDurationHoursSnapshot)*time.Hour
}

func itemAccessEnd(sub *models.Subscription, item gen.BillingSubscriptionItem, start *time.Time) *time.Time {
	if item.ProviderAccessDefaultSnapshot || start == nil {
		return sub.CurrentPeriodEndsAt
	}
	if item.AccessDurationHoursSnapshot == nil && sub.CalendarAnchorAt != nil {
		return sub.CurrentPeriodEndsAt
	}
	return accessEnd(*start, models.DerefIntPtr(item.AccessDurationHoursSnapshot))
}

func itemAccessForPeriod(sub *models.Subscription, item gen.BillingSubscriptionItem, start time.Time, periodEnd *time.Time) entitlements.PushAccessParams {
	hours := models.DerefIntPtr(item.AccessDurationHoursSnapshot)
	end := accessEnd(start, hours)
	calendarBound := hours == nil && !item.ProviderAccessDefaultSnapshot && sub.CalendarAnchorAt != nil && periodEnd != nil
	if item.ProviderAccessDefaultSnapshot || calendarBound {
		end = periodEnd
	}
	return entitlements.PushAccessParams{
		UserID:     sub.CustomerID.String(),
		ProductID:  item.ProductID,
		NotBefore:  &start,
		EndsAt:     end,
		Indefinite: end == nil && !item.ProviderAccessDefaultSnapshot && !calendarBound,
		SourceType: models.AccessSourceSubscription,
		SourceID:   sub.ID.String(),
		Quantity:   models.DerefIntPtr(item.Quantity),
	}
}

func itemAccessFrom(sub *models.Subscription, item gen.BillingSubscriptionItem, start, periodEnd *time.Time) entitlements.PushAccessParams {
	if start != nil {
		return itemAccessForPeriod(sub, item, *start, periodEnd)
	}
	p := entitlements.PushAccessParams{
		UserID:       sub.CustomerID.String(),
		ProductID:    item.ProductID,
		StartUnknown: true,
		SourceType:   models.AccessSourceSubscription,
		SourceID:     sub.ID.String(),
		Quantity:     models.DerefIntPtr(item.Quantity),
	}
	if item.ProviderAccessDefaultSnapshot || item.AccessDurationHoursSnapshot != nil || sub.CalendarAnchorAt != nil {
		p.EndsAt = periodEnd
	} else {
		p.Indefinite = true
	}
	return p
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
	if item.ProviderAccessDefaultSnapshot {
		return sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.Equal(end)
	}
	if item.AccessDurationHoursSnapshot == nil {
		if sub.CalendarAnchorAt != nil {
			return sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.Equal(end)
		}
		return false
	}
	return start != nil && end.Sub(*start) == time.Duration(*item.AccessDurationHoursSnapshot)*time.Hour
}
