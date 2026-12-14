package reconcile

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

// PeriodGrace is the debounce past PaidThrough before an evidence-less
// non-engine subscription is flagged unverified for a provider probe.
const PeriodGrace = subscriptionderive.PeriodGrace

// DefaultDunningWindow bounds how far past the period end a failed renewal is
// still recoverable (past_due) vs terminal when no subscription-specific window
// is supplied.
var DefaultDunningWindow = collection.DefaultPolicy.LongestWindow()

// ResumeCutoff is how many months an unpaid NMI schedule may lapse before
// resumed collection ends it instead of charging.
const ResumeCutoff = collection.ResumeCutoffMonths

// AlignmentSlack is the renewal alignment window for a period: up to 24h, but
// never more than half the period so a short cycle's previous charge cannot
// pass for the next renewal.
func AlignmentSlack(start, end *time.Time) time.Duration {
	return subscriptionderive.AlignmentSlack(start, end)
}

// EvidenceFloorFor reads the merchant's staleness floor from its destructive
// policy. ctx must be merchant-scoped.
func EvidenceFloorFor(ctx context.Context, database *db.DB, merchantID uuid.UUID) time.Time {
	return destructive.New(database).EvidenceFloor(ctx, merchantID)
}

// DunningWindowOf returns the merchant's dunning window for sub.
func DunningWindowOf(ctx context.Context, database *db.DB, sub *models.Subscription) (time.Duration, error) {
	return dunningWindowOf(ctx, database, sub)
}

func dunningWindowOf(ctx context.Context, database *db.DB, sub *models.Subscription) (time.Duration, error) {
	policy := collection.DefaultPolicy
	if sub.CollectionPolicy != models.CollectionPolicyProvider {
		var err error
		if policy, err = subscriptions.DunningPolicy(ctx, database); err != nil {
			return 0, err
		}
	}
	hours, err := cycleHours(ctx, database, sub)
	if err != nil {
		return 0, err
	}
	if len(policy.Tiers) == 0 {
		policy = collection.DefaultPolicy
	}
	if hours > 0 {
		if window, err := policy.Window(hours); err == nil {
			return window, nil
		}
	}
	return windowOf(policy, sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt), nil
}

// windowOf is a policy's dunning window for the cycle the period spans; an
// unknown cycle gets its longest.
func windowOf(policy collection.Policy, start, end *time.Time) time.Duration {
	if len(policy.Tiers) == 0 {
		policy = collection.DefaultPolicy
	}
	if start != nil && end != nil {
		if window, err := policy.Window(collection.CycleHoursBetween(*start, *end)); err == nil {
			return window
		}
	}
	return policy.LongestWindow()
}

// policyFor is the dunning policy a subscription's failures are judged by:
// the merchant's when OpenRails runs its dunning, else the built-in one.
func policyFor(collectionPolicy models.CollectionPolicy, merchantPolicy collection.Policy) collection.Policy {
	if collectionPolicy == models.CollectionPolicyProvider {
		return collection.DefaultPolicy
	}
	return merchantPolicy
}

// merchantDunningPolicy reads the merchant's dunning policy, falling back to
// collection.DefaultPolicy when unreadable.
func merchantDunningPolicy(ctx context.Context, database *db.DB) collection.Policy {
	if database == nil {
		return collection.DefaultPolicy
	}
	policy, err := subscriptions.DunningPolicy(ctx, database)
	if err != nil {
		return collection.DefaultPolicy
	}
	return policy
}
