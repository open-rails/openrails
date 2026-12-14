package subscriptions

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// PeriodWindow is a paid period's start and end bounds; a zero Start is one no
// evidence dates.
type PeriodWindow struct {
	Start, End time.Time
}

// NoticeOptions is the caller's context for a customer notice.
type NoticeOptions struct {
	// EndedReason is the subscription_ended notice's reason.
	EndedReason SubscriptionEndReason
	// Notice is the base data of the customer notice.
	Notice models.NotificationData
}

// queueNotice queues one customer notice, idempotent per subscription, kind
// and period so a replayed transition never notifies twice.
func (s *SubscriptionLifecycleService) queueNotice(ctx context.Context, d *db.DB, sub *models.Subscription, kind models.NotificationEventType, granted *PeriodWindow, opts NoticeOptions, now time.Time) (*models.NotificationEvent, error) {
	n := NoticeOf(sub, kind, granted, opts, now)
	if err := CreateNotificationIfAbsent(ctx, d, n); err != nil {
		return nil, fmt.Errorf("queue %s notice for %s: %w", kind, sub.ID, err)
	}
	return n, nil
}

// PaymentIssueNoticeID is the one payment-issue notice of sub's dunning case
// for the renewal it is due: the case's first failed attempt tells the
// member whether and when it is retried, and its retries, and any later ask
// for a card in the same case, tell them nothing more. The end is its own
// notice.
func PaymentIssueNoticeID(sub *models.Subscription) uuid.UUID {
	key, at := "payment_issue", uuidutil.TimeOf(sub.ID)
	if sub.CurrentPeriodEndsAt != nil {
		key, at = key+":"+sub.CurrentPeriodEndsAt.UTC().Format(time.RFC3339Nano), *sub.CurrentPeriodEndsAt
	}
	return uuidutil.DerivedV7(at, sub.ID, key)
}

// inDunning reports a notice of kind about sub's dunning case: a payment
// issue while it is past_due or awaiting a card.
func inDunning(sub *models.Subscription, kind models.NotificationEventType) bool {
	return (kind == models.NotificationPaymentMethodFailed || kind == models.NotificationPaymentMethodUpdateRequired) &&
		sub.Status == models.StatusPastDue
}

// NoticeOf is the customer notice of kind a transition of sub queues.
func NoticeOf(sub *models.Subscription, kind models.NotificationEventType, granted *PeriodWindow, opts NoticeOptions, now time.Time) *models.NotificationEvent {
	data := opts.Notice
	data.SubscriptionID = billing.SubscriptionID(sub.ID)
	data.ProductID = billing.ProductID(sub.ProductID)
	if data.Rail == "" {
		data.Rail, data.RailSubscriptionID = billing.Rail(sub.Rail), sub.RailSubscriptionID
	}
	if (kind == models.NotificationSubscriptionEnded || kind == models.NotificationSubscriptionCanceled) && opts.EndedReason != "" {
		data.Reason = string(opts.EndedReason)
	}
	if kind == models.NotificationSubscriptionCanceled {
		data.AccessEnded = false
		if sub.CurrentPeriodEndsAt != nil {
			at := sub.CurrentPeriodEndsAt.UTC()
			data.EndedAt = &at
		}
	}
	if kind == models.NotificationPaymentMethodFailed && data.RetryStatus == "" {
		recovery := subscriptionFailureNotice(sub, collection.Case{}, &FailMembershipParams{}, false)
		data.RetryStatus, data.RecoveryAction, data.NextAttemptAt = recovery.RetryStatus, recovery.RecoveryAction, recovery.NextAttemptAt
	}
	if kind == models.NotificationPaymentMethodUpdateRequired {
		data.RetryStatus, data.RecoveryAction = billing.NotificationRetryPaymentMethodRequired, billing.NotificationRecoveryUpdatePaymentMethod
	}
	// The id's instant is the last the key names (the subscription's own
	// when it names none); a renewal's is its period start (renewalNoticeKey).
	key, at := string(kind), uuidutil.TimeOf(sub.ID)
	if sub.CurrentPeriodEndsAt != nil {
		key, at = key+":"+sub.CurrentPeriodEndsAt.UTC().Format(time.RFC3339Nano), *sub.CurrentPeriodEndsAt
	}
	if sub.EndedAt != nil {
		key, at = key+":"+sub.EndedAt.UTC().Format(time.RFC3339Nano), *sub.EndedAt
	}
	if granted != nil {
		start, end := granted.Start, granted.End
		data.PeriodStartsAt, data.PeriodEndsAt = periodWindowStart(*granted), &end
		if kind == models.NotificationSubscriptionRenewed {
			key, at = renewalNoticeKey(start, end), start
			if start.IsZero() {
				at = end
			}
		}
	}
	id := uuidutil.DerivedV7(at, sub.ID, key)
	if inDunning(sub, kind) {
		id = PaymentIssueNoticeID(sub)
	}
	return &models.NotificationEvent{ID: id, CustomerID: sub.CustomerID, EventType: kind, Data: data, CreatedAt: now, Ongoing: inDunning(sub, kind)}
}

// periodWindowStart is a granted period's start, nil when no evidence dates it.
func periodWindowStart(g PeriodWindow) *time.Time {
	if g.Start.IsZero() {
		return nil
	}
	at := g.Start
	return &at
}
