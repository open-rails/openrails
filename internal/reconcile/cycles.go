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
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// boundarySlack is how far apart two providers' day boundaries may fall and
// still name the same instant.
// BoundarySlack is the tolerance around subscription start/end boundaries when
// matching provider transactions.
const BoundarySlack = 24 * time.Hour

const boundarySlack = BoundarySlack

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
	end := calendarutil.AddMonths(start, months)
	switch {
	case sub.CurrentPeriodEndsAt != nil:
		end = sub.CurrentPeriodEndsAt.UTC()
	case sub.EndedAt != nil:
		end = sub.EndedAt.UTC()
	}
	return collection.CycleHoursBetween(calendarutil.AddMonths(end, -months), end), nil
}

// historyFloor is where a read of a schedule's whole record starts: the
// earliest date NMI's Query API documentation names (its sample query's
// start_date=20060913), which states no earlier bound.
// HistoryFloor is the earliest timestamp bounded history scans read back to.
var HistoryFloor = time.Date(2006, time.September, 13, 0, 0, 0, 0, time.UTC)

var historyFloor = HistoryFloor

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// addCycle is the boundary n cycles from anchor: a calendar cadence keeps the
// anchor's day, clamped in shorter months.
func addCycle(anchor time.Time, n, hours, months int) time.Time {
	if months > 0 {
		return calendarutil.AddMonths(anchor, n*months)
	}
	return anchor.Add(time.Duration(n*hours) * time.Hour)
}

// billingCycle is a price's billing cycle: hours, or calendar months.
type billingCycle struct{ hours, months int }

func (c billingCycle) known() bool { return c.hours > 0 || c.months > 0 }

func (c billingCycle) add(t time.Time, n int) time.Time {
	return addCycle(t, n, c.hours, c.months)
}
