package reconcile

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// boundarySlack is how far apart two providers' day boundaries may fall and
// still name the same instant.
const boundarySlack = 24 * time.Hour

// cycleOf is the subscription's billing cycle and whether it is calendar
// months.
func cycleOf(ctx context.Context, database *db.DB, sub *models.Subscription) (hours, months int, err error) {
	price, err := database.Gen(ctx).GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	if price.BillingIntervalMonths != nil && *price.BillingIntervalMonths > 0 {
		return 0, int(*price.BillingIntervalMonths), nil
	}
	if price.BillingIntervalHours != nil {
		return int(*price.BillingIntervalHours), 0, nil
	}
	return 0, 0, nil
}

// cycleHours is the subscription's cycle in hours; a calendar cycle counts
// the hours of the one ending at its period's end.
func cycleHours(ctx context.Context, database *db.DB, sub *models.Subscription) (int, error) {
	hours, months, err := cycleOf(ctx, database, sub)
	if err != nil || months <= 0 {
		return hours, err
	}
	var start time.Time
	if sub.StartedAt != nil {
		start = *sub.StartedAt
	}
	end := start.UTC().AddDate(0, months, 0)
	switch {
	case sub.CurrentPeriodEndsAt != nil:
		end = sub.CurrentPeriodEndsAt.UTC()
	case sub.EndedAt != nil:
		end = sub.EndedAt.UTC()
	}
	return collection.CycleHoursBetween(end.AddDate(0, -months, 0), end), nil
}

// historyFloor is where a read of a schedule's whole record starts: the
// earliest date NMI's Query API documentation names (its sample query's
// start_date=20060913), which states no earlier bound.
var historyFloor = time.Date(2006, time.September, 13, 0, 0, 0, 0, time.UTC)

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func cycleSpan(hours, months int) time.Duration {
	if months > 0 {
		return time.Duration(months) * 31 * 24 * time.Hour
	}
	return time.Duration(hours) * time.Hour
}

// addCycle is the boundary n cycles from anchor: a calendar cadence keeps the
// anchor's day, clamped in shorter months.
func addCycle(anchor time.Time, n, hours, months int) time.Time {
	if months > 0 {
		return calendarutil.AddMonths(anchor, n*months)
	}
	return anchor.Add(time.Duration(n*hours) * time.Hour)
}

// ErrNothingPaid refuses a paid-through at or before the subscription's
// known start: there is no paid period to place.
var ErrNothingPaid = errors.New("the provider's record covers nothing since the subscription started")

// CorrectPaidThrough moves sub's paid-through to paid, its provider's
// record, its period starting at paidFrom, the charge that paid it (nil:
// unknown, never derived from a cycle; never before a known start); access
// beyond it ends.
func CorrectPaidThrough(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, paidFrom *time.Time, paid, now time.Time) (*models.Subscription, error) {
	if sub.StartedAt != nil && !paid.After(*sub.StartedAt) {
		return nil, ErrNothingPaid
	}
	var start *time.Time
	if paidFrom != nil && paidFrom.Before(paid) {
		at := paidFrom.UTC()
		if sub.StartedAt != nil && at.Before(*sub.StartedAt) {
			at = sub.StartedAt.UTC()
		}
		start = &at
	}
	return lc.CorrectPaidThrough(ctx, d, sub.ID, start, paid.UTC(), now)
}
