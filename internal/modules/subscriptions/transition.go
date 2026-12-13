package subscriptions

import (
	"time"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/rails"
)

// OwnerOf maps a subscription's collection policy to the state machine's
// owner: who charges renewals and who retries declines.
func OwnerOf(sub *models.Subscription) lifecycle.Owner {
	switch {
	case sub.CollectionPolicy == models.CollectionPolicyEngine:
		return lifecycle.Engine
	case rails.IsNMI(sub.Rail):
		return lifecycle.NMISchedule
	default:
		return lifecycle.Provider
	}
}

// SnapshotOf is the part of the row the state machine decides on.
func SnapshotOf(sub *models.Subscription) lifecycle.Snapshot {
	s := lifecycle.Snapshot{
		Status:            lifecycle.Status(sub.Status),
		Owner:             OwnerOf(sub),
		CancelAtPeriodEnd: sub.CancelAtPeriodEnd,
	}
	if sub.DunningState != nil {
		s.DunningState = lifecycle.DunningState(*sub.DunningState)
	}
	if sub.CurrentPeriodEndsAt != nil {
		s.PaidThrough = sub.CurrentPeriodEndsAt.UTC()
	}
	if sub.EndedAt != nil {
		s.EndedAt = sub.EndedAt.UTC()
	} else if sub.Status == models.StatusEnded {
		s.EndedAt = s.PaidThrough // an older period-end cancel recorded no end
	}
	if sub.EndReason != nil {
		s.EndReason = endReasonOf(*sub.EndReason)
	}
	return s
}

// Transition applies one lifecycle event to a subscription the caller holds
// locked, writing the decided state onto the row (not yet persisted). The
// caller persists the row and carries out the returned effects in the same
// transaction. A replayed or stale fact returns no effects and leaves the row
// unchanged.
func Transition(sub *models.Subscription, ev lifecycle.Event, now time.Time) ([]lifecycle.Effect, error) {
	before := SnapshotOf(sub)
	next, effects, err := lifecycle.Apply(before, ev)
	if err != nil {
		return nil, err
	}
	if next != before {
		writeSnapshot(sub, before, next, ev, effects, now)
		sub.MarkLifecycleDecision(lifecycle.Name(ev))
	} else if len(effects) > 0 {
		sub.RecordHistoryDecision(lifecycle.Name(ev))
	}
	// The dunning case is on the due's renewal invoice: the repository stops
	// its schedule once the decision leaves dunning or moves the period.
	return effects, nil
}

func writeSnapshot(sub *models.Subscription, before, next lifecycle.Snapshot, ev lifecycle.Event, effects []lifecycle.Effect, now time.Time) {
	sub.Status = models.SubscriptionStatus(next.Status)
	if next.DunningState != "" {
		ds := models.DunningState(next.DunningState)
		sub.DunningState = &ds
	} else {
		sub.DunningState = nil
	}
	sub.CancelAtPeriodEnd = next.CancelAtPeriodEnd
	if !next.PaidThrough.Equal(before.PaidThrough) {
		end := next.PaidThrough
		sub.CurrentPeriodEndsAt = &end
		for _, e := range effects {
			if g, ok := e.(lifecycle.GrantPeriod); ok {
				sub.CurrentPeriodStartsAt = periodStart(g)
			}
		}
	}
	switch {
	case next.CancelAtPeriodEnd && !before.CancelAtPeriodEnd:
		reason := modelEndReason(next.EndReason)
		canceled := now.UTC()
		if at := cancelEventAt(ev); !at.IsZero() && at.Before(canceled) {
			canceled = at.UTC()
		}
		if sub.CanceledAt != nil && sub.CanceledAt.Before(canceled) {
			canceled = sub.CanceledAt.UTC()
		}
		sub.EndReason, sub.CanceledAt, sub.EndedAt = &reason, &canceled, nil
	case next.CancelAtPeriodEnd:
		reason := modelEndReason(next.EndReason)
		if at := cancelEventAt(ev); !at.IsZero() && (sub.CanceledAt == nil || at.Before(*sub.CanceledAt)) {
			canceled := at.UTC()
			sub.CanceledAt = &canceled
		}
		sub.EndReason, sub.EndedAt = &reason, nil
	case next.Status == lifecycle.Ended && before.Status != lifecycle.Ended:
		reason := modelEndReason(next.EndReason)
		ended := next.EndedAt
		sub.EndReason, sub.EndedAt = &reason, &ended
		if sub.CanceledAt == nil {
			canceled := now.UTC()
			if at := cancelEventAt(ev); !at.IsZero() && at.Before(canceled) {
				canceled = at.UTC()
			}
			if ended.Before(canceled) {
				canceled = ended
			}
			sub.CanceledAt = &canceled
		} else if sub.CanceledAt.After(ended) {
			sub.CanceledAt = &ended
		}
	case next.Status == lifecycle.Ended:
		reason, ended := modelEndReason(next.EndReason), next.EndedAt
		sub.EndReason, sub.EndedAt = &reason, &ended
		if sub.CanceledAt != nil && sub.CanceledAt.After(ended) {
			sub.CanceledAt = &ended
		}
	case before.Status == lifecycle.Ended || before.CancelAtPeriodEnd:
		// A pending provider stop is superseded: the schedule bills a live row.
		sub.EndReason, sub.EndedAt, sub.CanceledAt, sub.DeletionScheduledAt = nil, nil, nil, nil
	}
}

func cancelEventAt(ev lifecycle.Event) time.Time {
	switch e := ev.(type) {
	case lifecycle.ProviderCanceled:
		return e.At
	case lifecycle.Cancel:
		return e.At
	default:
		return time.Time{}
	}
}

func endReasonOf(r models.EndReason) lifecycle.EndReason {
	return lifecycle.EndReason(r)
}

// modelEndReason stores an end reason as itself: a provider-confirmed or
// abandoned end read back as a lapse would be revived by a later payment or
// a resume the machine refuses.
func modelEndReason(r lifecycle.EndReason) models.EndReason {
	return models.EndReason(r)
}
