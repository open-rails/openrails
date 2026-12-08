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
	syncStatus := lifecycle.SyncStatus(sub.SyncStatus)
	if syncStatus == "" {
		syncStatus = lifecycle.SyncVerified
	}
	s := lifecycle.Snapshot{
		Status:            lifecycle.Status(sub.Status),
		SyncStatus:        syncStatus,
		Owner:             OwnerOf(sub),
		CancelAtPeriodEnd: sub.CancelAtPeriodEnd,
	}
	if sub.SubStatus != nil {
		s.SubStatus = lifecycle.SubStatus(*sub.SubStatus)
	}
	if sub.CurrentPeriodEndsAt != nil {
		s.PaidThrough = sub.CurrentPeriodEndsAt.UTC()
	}
	if sub.EndedAt != nil {
		s.EndedAt = sub.EndedAt.UTC()
	} else if sub.Status == models.StatusEnded {
		s.EndedAt = s.PaidThrough // an older period-end cancel recorded no end
	}
	if sub.CancelType != nil {
		s.CancelKind = cancelKindOf(*sub.CancelType)
	}
	s.ProviderEnded = sub.ProviderEndedAt != nil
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
		writeSnapshot(sub, before, next, effects, now)
		sub.MarkLifecycleDecision(lifecycle.Name(ev))
	}
	// The dunning case is on the due's renewal invoice: the repository stops
	// its schedule once the decision leaves dunning or moves the period.
	return effects, nil
}

func writeSnapshot(sub *models.Subscription, before, next lifecycle.Snapshot, effects []lifecycle.Effect, now time.Time) {
	sub.Status = models.SubscriptionStatus(next.Status)
	if next.SubStatus != "" {
		ss := models.SubscriptionSubStatus(next.SubStatus)
		sub.SubStatus = &ss
	} else {
		sub.SubStatus = nil
	}
	if next.SyncStatus != "" {
		sub.SyncStatus = models.SyncStatus(next.SyncStatus)
	} else {
		sub.SyncStatus = models.SyncStatusVerified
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
		kind := modelCancelType(next.CancelKind)
		canceled := now
		sub.CancelType, sub.CanceledAt, sub.EndedAt = &kind, &canceled, nil
	case next.CancelAtPeriodEnd:
		kind := modelCancelType(next.CancelKind)
		sub.CancelType, sub.EndedAt = &kind, nil
	case next.Status == lifecycle.Ended && before.Status != lifecycle.Ended:
		kind := modelCancelType(next.CancelKind)
		ended := next.EndedAt
		sub.CancelType, sub.EndedAt = &kind, &ended
		if sub.CanceledAt == nil {
			canceled := now
			if ended.Before(canceled) {
				canceled = ended
			}
			sub.CanceledAt = &canceled
		} else if sub.CanceledAt.After(ended) {
			sub.CanceledAt = &ended
		}
	case next.Status == lifecycle.Ended:
		kind, ended := modelCancelType(next.CancelKind), next.EndedAt
		sub.CancelType, sub.EndedAt = &kind, &ended
		if sub.CanceledAt != nil && sub.CanceledAt.After(ended) {
			sub.CanceledAt = &ended
		}
	case before.Status == lifecycle.Ended || before.CancelAtPeriodEnd:
		// A pending provider stop is superseded: the schedule bills a live row.
		sub.CancelType, sub.EndedAt, sub.CanceledAt, sub.DeletionScheduledAt, sub.ProviderEndedAt = nil, nil, nil, nil, nil
	}
}

func cancelKindOf(t models.CancelType) lifecycle.CancelKind {
	switch t {
	case models.CancelTypeUser:
		return lifecycle.CancelUser
	case models.CancelTypeMerchant:
		return lifecycle.CancelMerchant
	case models.CancelTypeChargeback:
		return lifecycle.CancelChargeback
	case models.CancelTypeExpired:
		return lifecycle.CancelExpired
	case models.CancelTypeProvider:
		return lifecycle.CancelProvider
	case models.CancelTypeAbandoned:
		return lifecycle.CancelAbandoned
	case models.CancelTypeUnknown:
		return lifecycle.CancelUnknown
	default:
		return lifecycle.CancelKind(t)
	}
}

// modelCancelType stores a cancel kind as itself: a provider-confirmed or
// abandoned end read back as a lapse (expired) would be revived by a later
// payment or a resume the machine refuses.
func modelCancelType(k lifecycle.CancelKind) models.CancelType {
	return models.CancelType(k)
}
