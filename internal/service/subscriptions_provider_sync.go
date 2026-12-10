package service

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// SubscriptionProviderSchedules attaches the derived read-time provider
// schedule view to each provider-backed subscription in subs in one batched
// query. Engine-only subscriptions without a mirrored provider schedule keep
// ProviderSchedule nil.
func (s *Service) SubscriptionProviderSchedules(ctx context.Context, subs []billing.Subscription) error {
	if len(subs) == 0 {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	ids := make([]uuid.UUID, len(subs))
	for i, sub := range subs {
		ids[i] = sub.ID.UUID()
	}
	rows, err := s.rt.DB.Gen(ctx).ListSubscriptionProviderSyncState(ctx, gen.ListSubscriptionProviderSyncStateParams{
		MerchantID: mid.UUID(),
		Ids:        ids,
	})
	if err != nil {
		return err
	}
	now := s.now()
	byID := make(map[uuid.UUID]*billing.SubscriptionProviderSchedule, len(rows))
	for _, row := range rows {
		byID[row.SubscriptionID] = deriveProviderScheduleSync(row, now)
	}
	for i := range subs {
		subs[i].ProviderSchedule = byID[subs[i].ID.UUID()]
	}
	return nil
}

// deriveProviderScheduleSync computes a subscription's read-time provider
// schedule view and sync standing from its mirrored provider_schedules row,
// queued psp_reads row, subscription timestamps, and PSP stale episode state.
func deriveProviderScheduleSync(row gen.ListSubscriptionProviderSyncStateRow, now time.Time) *billing.SubscriptionProviderSchedule {
	if row.CollectionPolicy == string(billing.CollectionPolicyEngine) && row.ScheduleObservedAt == nil {
		return nil
	}

	observedAt := latestInstant(row.ScheduleObservedAt, row.ProviderReadAt)

	var hasNonUnverifiedRead, hasUnverifiedRead bool
	for _, reason := range row.ReadReasons {
		if reason == "unverified" {
			hasUnverifiedRead = true
		} else if reason != "" {
			hasNonUnverifiedRead = true
		}
	}

	isEnded := row.SubscriptionStatus == string(billing.SubscriptionEnded)
	if isEnded && observedAt == nil && row.ScheduleStatus == nil && !hasNonUnverifiedRead && !hasUnverifiedRead {
		return nil
	}

	isLive := row.SubscriptionStatus == string(billing.SubscriptionActive) ||
		row.SubscriptionStatus == string(billing.SubscriptionPastDue)
	overdueUnverified := isLive &&
		row.CurrentPeriodEndsAt != nil &&
		row.CurrentPeriodEndsAt.Before(now) &&
		(observedAt == nil || observedAt.Before(*row.CurrentPeriodEndsAt))

	scheduleStatus := ""
	if row.ScheduleStatus != nil {
		scheduleStatus = *row.ScheduleStatus
	}
	statusMismatch := false
	switch {
	case isLive:
		statusMismatch = scheduleStatus == "canceled" || scheduleStatus == "absent" || scheduleStatus == "paused"
	case isEnded:
		statusMismatch = scheduleStatus == "active" || scheduleStatus == "past_due" || scheduleStatus == "paused"
	}

	var syncStatus billing.ProviderScheduleSyncStatus
	switch {
	case row.PspStale,
		hasNonUnverifiedRead,
		observedAt == nil,
		overdueUnverified:
		syncStatus = billing.ProviderScheduleSyncUnconfirmed
	case hasUnverifiedRead,
		statusMismatch,
		row.ProviderReadAt == nil && row.ScheduleObservedAt != nil:
		syncStatus = billing.ProviderScheduleSyncUnverified
	default:
		syncStatus = billing.ProviderScheduleSyncVerified
	}

	out := &billing.SubscriptionProviderSchedule{
		SyncStatus: syncStatus,
		ObservedAt: observedAt,
	}
	if row.ScheduleStatus != nil {
		out.Status = *row.ScheduleStatus
	}
	if row.ScheduleNextBillingAt != nil {
		t := row.ScheduleNextBillingAt.UTC()
		out.NextBillingAt = &t
	}
	return out
}

func latestInstant(a, b *time.Time) *time.Time {
	switch {
	case a == nil && b == nil:
		return nil
	case a == nil:
		t := b.UTC()
		return &t
	case b == nil:
		t := a.UTC()
		return &t
	case b.After(*a):
		t := b.UTC()
		return &t
	default:
		t := a.UTC()
		return &t
	}
}
