// Package collection is the collection engine core: schedule retries for money
// owed, classify outcomes and go terminal deliberately. Subscription dunning and
// usage invoice collection consume it; their terminal policy stays with them.
package collection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
)

// Default retry schedule, as offsets from the initial failure:
//
//	cycle < 4 days        -> no retries (the first failure is terminal)
//	4 days <= cycle < 28  -> +1d, +2d                  (3 failures total)
//	cycle >= 28 days      -> +2d, +4d, +6d, +9d        (5 failures total)
//	unknown (<= 0)        -> ErrUnknownCycle: nothing is scheduled or charged
//
// The staleness window (last offset + slack) fits inside one cycle, so a
// subscription never still duns the old period when the next charge is due.
const (
	// MinRetryCycleHours is the shortest billing cycle with any retries; below
	// it the first failure is terminal.
	MinRetryCycleHours = 4 * 24
	// MonthlyCycleHours is where the monthly tier starts.
	MonthlyCycleHours = 28 * 24
	// maxWindowSlack is the most slack added past the last retry offset: 24h
	// tolerates a late worker run. Short cycles get half their cycle instead
	// (windowSlack), so the window always ends inside the cycle.
	maxWindowSlack = 24 * time.Hour
)

// ErrUnknownCycle is a collection asked to schedule without a billing cycle.
// Consumers fail closed: nothing is charged, retried or terminated on a
// guessed cadence, and an operator finding (FindingUnknownCycle) is raised.
var ErrUnknownCycle = errors.New("billing cycle is unknown")

// UnknownCycleError carries the offending cycle; it matches ErrUnknownCycle.
type UnknownCycleError struct{ CycleHours int }

func (e *UnknownCycleError) Error() string {
	return fmt.Sprintf("%s (cycle %dh)", ErrUnknownCycle, e.CycleHours)
}

func (e *UnknownCycleError) Is(target error) bool { return target == ErrUnknownCycle }

// UnknownCycle is the config.invalid subject of collections that refused to
// run for want of a cycle.
const UnknownCycle = "cadence"

// RecordUnknownCycle raises subject (a subscription or usage invoice id) on
// the merchant's config.invalid incident of unknown cycles: collection
// refused it because its cycle is unknown.
func RecordUnknownCycle(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, subject, consumer string, cause error) error {
	evidence, _ := json.Marshal(map[string]any{"subject": subject, "consumer": consumer, "error": cause.Error()})
	action := fmt.Sprintf("%s %s has no billing cycle, so collection refuses to charge, retry or end it (%v). Give its price a recurring cadence or resolve it by hand", consumer, subject, cause)
	_, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: merchantID, Type: incidents.ConfigInvalid, Subject: UnknownCycle,
		Action: action, Evidence: evidence}, incidents.Item{Key: subject, Body: evidence})
	return err
}

var (
	// offsetsWeekly: 2 retries, one day apart.
	offsetsWeekly = []time.Duration{24 * time.Hour, 48 * time.Hour}
	// offsetsMonthly: the first failure is day 1; retries on days 3, 5, 7
	// and 10.
	offsetsMonthly = []time.Duration{
		2 * 24 * time.Hour,
		4 * 24 * time.Hour,
		6 * 24 * time.Hour,
		9 * 24 * time.Hour,
	}
)

// RetryOffsets returns the default retry schedule for a billing cycle in hours.
// Empty means no retries. Callers must not mutate the returned slice.
func RetryOffsets(cycleHours int) ([]time.Duration, error) {
	return DefaultPolicy.RetryOffsets(cycleHours)
}

func windowSlack(cycle time.Duration) time.Duration {
	return min(maxWindowSlack, cycle/2)
}

// BillingCycleHoursOf returns the price's billing cycle in hours, or 0 when
// unknown (one-time prices), which the schedule refuses with ErrUnknownCycle.
func BillingCycleHoursOf(price *models.Price) int {
	if price == nil {
		return 0
	}
	cycleHours := price.RecurringCycleHours()
	if cycleHours == nil {
		return 0
	}
	return *cycleHours
}

// CycleHoursBetween returns a billing period's length in hours: a usage invoice's
// cycle is its statement period. A degenerate or unset period returns 0
// (ErrUnknownCycle).
func CycleHoursBetween(from, to time.Time) int {
	if from.IsZero() || to.IsZero() || !to.After(from) {
		return 0
	}
	return int(to.Sub(from) / time.Hour)
}

// TransientLadder is the short retry ladder for explicit try-again answers:
// minutes after the attempt, bounded, and not counted as dunning failures.
// After it, the answer counts as an ordinary decline on the cycle schedule.
var TransientLadder = []time.Duration{5 * time.Minute, 30 * time.Minute}

// SmartTransientLadder is the default exponential backoff ladder for transient
// issuer/processor outages under DunningRetryStrategySmart: 1h, 4h, 12h.
var SmartTransientLadder = []time.Duration{1 * time.Hour, 4 * time.Hour, 12 * time.Hour}
