package subscriptions

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// EffectOptions is the caller's context for a transition's effects.
type EffectOptions struct {
	// RevokeReason labels ended access; empty derives it from the cancel type.
	RevokeReason models.AccessRevokeReason
	// EndedReason is the subscription_ended notice's reason.
	EndedReason SubscriptionEndReason
	// Notice is the base data of every customer notice.
	Notice models.NotificationData
}

// ApplyEffects carries out a transition's effects in the caller's transaction,
// on the row it holds locked. Call it after Transition and before persisting
// the row: a provider cancel stamps the deletion marker. Notices are queued
// idempotently in the caller's transaction.
func (s *SubscriptionLifecycleService) ApplyEffects(ctx context.Context, d *db.DB, sub *models.Subscription, effects []lifecycle.Effect, now time.Time, opts EffectOptions) ([]*models.NotificationEvent, error) {
	for _, effect := range effects {
		switch effect.(type) {
		case lifecycle.EndAccess, lifecycle.QueueProviderCancel:
			if err := s.CheckEnding(ctx, d, sub, now); err != nil {
				return nil, err
			}
		}
	}
	ents := s.newLifecycleEntitlementService(d)
	var out []*models.NotificationEvent
	var granted *lifecycle.GrantPeriod
	for _, effect := range effects {
		switch e := effect.(type) {
		case lifecycle.GrantPeriod:
			granted = &e
			// A paid period replaces every prior renewal allowance, including
			// benefits removed by a scheduled tier change. Purchased grants keep
			// their own independent expiry. A period no evidence dates is held
			// from now.
			start, from := periodStart(e), now
			if start != nil {
				from = *start
			}
			if err := ents.RevokeSourcesForSubscriptionAsOf(ctx, sub.CustomerID.String(), sub.ID, from, models.AccessRevokeSuperseded, models.AccessSourceGrace); err != nil {
				return nil, fmt.Errorf("end superseded renewal grace %s: %w", sub.ID, err)
			}
			liveItems, err := d.Gen(ctx).ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
				MerchantID:     sub.MerchantID,
				SubscriptionID: sub.ID,
			})
			if err != nil {
				return nil, fmt.Errorf("load live subscription items %s: %w", sub.ID, err)
			}
			if len(liveItems) > 0 {
				for _, item := range liveItems {
					if _, err := ents.PushAccess(ctx, itemAccessFrom(sub, item, start, &e.End)); err != nil {
						return nil, fmt.Errorf("grant period %s item %s: %w", sub.ID, item.ID, err)
					}
				}
			} else if _, err := ents.PushAccess(ctx, subscriptionAccessFrom(sub, start, &e.End)); err != nil {
				return nil, fmt.Errorf("grant period %s: %w", sub.ID, err)
			}
			if err := pushRenewalGrace(ctx, d, ents, sub, start, e.End); err != nil {
				return nil, err
			}

		case lifecycle.EndAccess:
			// Canceling recurrence cannot shorten access already purchased.
			sources := []models.AccessSourceType{models.AccessSourceGrace}
			if e.Revoke {
				sources = append(sources, models.AccessSourceSubscription)
			}
			if err := ents.RevokeSourcesForSubscriptionAsOf(ctx, sub.CustomerID.String(), sub.ID, now, revokeReason(sub, opts), sources...); err != nil {
				return nil, fmt.Errorf("end access %s: %w", sub.ID, err)
			}
		case lifecycle.QueueProviderCancel:
			if err := s.queueProviderCancel(ctx, d, sub, now); err != nil {
				return nil, err
			}
		case lifecycle.OpenDunning:
			if err := dunningAccess(ctx, d, ents, sub, now); err != nil {
				return nil, err
			}
		case lifecycle.ProbeProvider, lifecycle.ReopenAccess:
			if sub.CurrentPeriodEndsAt != nil {
				if err := pushRenewalGrace(ctx, d, ents, sub, sub.CurrentPeriodStartsAt, *sub.CurrentPeriodEndsAt); err != nil {
					return nil, err
				}
			}
		case lifecycle.CloseDunning:
			// Paid grants retain their own expiry when billing resumes.

		case lifecycle.Notify:
			n, err := s.queueNotice(ctx, d, sub, e.Kind, granted, opts, now)
			if err != nil {
				return nil, err
			}
			if n != nil {
				out = append(out, n)
			}
		}
	}
	return out, nil
}

// queueProviderCancel queues, in d's transaction, the cancel of the provider
// schedule a terminal transition leaves billing. An NMI delete waits out the
// system cooling-off window; a replay finds it already queued.
func (s *SubscriptionLifecycleService) queueProviderCancel(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) error {
	if sub.RailSubscriptionID == "" {
		return nil
	}
	if s.providerCancel == nil {
		s.Log.WarnContext(ctx, "no provider-cancel scheduler wired: the provider cancel is NOT queued (wiring gap)", "subscription_id", sub.ID, "rail", sub.Rail)
		return nil
	}
	at, queues := ProviderStopDue(sub, now)
	if !queues {
		return nil
	}
	if rails.RemoteDeleteOnTerminalCancel(sub.Rail) {
		sub.DeletionScheduledAt = &at
	}
	if err := d.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return s.providerCancel.WithTx(tx).ScheduleProviderCancel(ctx, sub, now)
	}); err != nil {
		return fmt.Errorf("queue provider cancel %s: %w", sub.ID, err)
	}
	return nil
}

// ProviderStopDue is when the provider stop a terminal transition queues for
// sub at now is due: an NMI delete waits out the system cooling-off window;
// queues is false when an NMI delete is scheduled already.
func ProviderStopDue(sub *models.Subscription, now time.Time) (due time.Time, queues bool) {
	if !rails.RemoteDeleteOnTerminalCancel(sub.Rail) {
		return now, true
	}
	if sub.DeletionScheduledAt != nil {
		return time.Time{}, false
	}
	return SystemDeferredDeleteAt(sub, now), true
}

func revokeReason(sub *models.Subscription, opts EffectOptions) models.AccessRevokeReason {
	switch {
	case opts.RevokeReason != "":
		return opts.RevokeReason
	case sub.CancelType != nil && *sub.CancelType == models.CancelTypeChargeback:
		return models.AccessRevokeChargeback
	default:
		return models.AccessRevokeDunning
	}
}

// queueNotice queues one customer notice, idempotent per subscription, kind
// and period so a replayed transition never notifies twice.
func (s *SubscriptionLifecycleService) queueNotice(ctx context.Context, d *db.DB, sub *models.Subscription, kind lifecycle.NoticeKind, granted *lifecycle.GrantPeriod, opts EffectOptions, now time.Time) (*models.NotificationEvent, error) {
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
func inDunning(sub *models.Subscription, kind lifecycle.NoticeKind) bool {
	return (kind == lifecycle.NoticePaymentFailed || kind == lifecycle.NoticeUpdateMethod) &&
		(sub.Status == models.StatusPastDue || sub.Status == models.StatusAwaitingMethod)
}

// NoticeOf is the customer notice of kind a transition of sub queues.
func NoticeOf(sub *models.Subscription, kind lifecycle.NoticeKind, granted *lifecycle.GrantPeriod, opts EffectOptions, now time.Time) *models.NotificationEvent {
	data := opts.Notice
	data.SubscriptionID = billing.SubscriptionID(sub.ID)
	data.ProductID = billing.ProductID(sub.ProductID)
	if data.Rail == "" {
		data.Rail, data.RailSubscriptionID = billing.Rail(sub.Rail), sub.RailSubscriptionID
	}
	if (kind == lifecycle.NoticeEnded || kind == lifecycle.NoticeCanceled) && opts.EndedReason != "" {
		data.Reason = string(opts.EndedReason)
	}
	if kind == lifecycle.NoticeCanceled {
		data.AccessEnded = false
		if sub.CurrentPeriodEndsAt != nil {
			at := sub.CurrentPeriodEndsAt.UTC()
			data.EndedAt = &at
		}
	}
	if kind == lifecycle.NoticePaymentFailed && data.RetryStatus == "" {
		recovery := subscriptionFailureNotice(sub, collection.Case{}, &FailMembershipParams{}, false)
		data.RetryStatus, data.RecoveryAction, data.NextAttemptAt = recovery.RetryStatus, recovery.RecoveryAction, recovery.NextAttemptAt
	}
	if kind == lifecycle.NoticeUpdateMethod {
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
		data.PeriodStartsAt, data.PeriodEndsAt = periodStart(*granted), &end
		if kind == lifecycle.NoticeRenewed {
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
	return &models.NotificationEvent{ID: id, CustomerID: sub.CustomerID, EventType: models.NotificationEventType(kind), Data: data, CreatedAt: now, Ongoing: inDunning(sub, kind)}
}

// ApplyScheduledTier opens a scheduled period-end tier change on a provider
// renewal of an NMI schedule: the provider already bills the scheduled price,
// so the renewed period is the new tier's. Call after a RenewalPaid
// transition, before persisting the row. It returns the products it moved between.
func (s *SubscriptionLifecycleService) ApplyScheduledTier(ctx context.Context, d *db.DB, sub *models.Subscription) (from, to *models.Product, err error) {
	if sub.CollectionPolicy == models.CollectionPolicyEngine || !rails.IsNMI(sub.Rail) ||
		sub.CurrentPeriodStartsAt == nil || sub.CurrentPeriodEndsAt == nil {
		return nil, nil, nil
	}
	change := sub.Pending
	if !change.IsDue(*sub.CurrentPeriodStartsAt) || change.FromPriceID != sub.PriceID {
		return nil, nil, nil
	}
	price, err := catalog.NewPriceService(d).GetByID(ctx, change.PriceID)
	if err != nil {
		return nil, nil, fmt.Errorf("scheduled tier %s: price: %w", sub.ID, err)
	}
	product, err := catalog.NewProductService(d).GetByID(ctx, price.ProductID)
	if err != nil {
		return nil, nil, fmt.Errorf("scheduled tier %s: product: %w", sub.ID, err)
	}
	previous, err := catalog.NewProductService(d).GetByID(ctx, sub.ProductID)
	if err != nil {
		return nil, nil, fmt.Errorf("scheduled tier %s: previous product: %w", sub.ID, err)
	}
	if err := ApplyChange(ctx, d, sub, *sub.CurrentPeriodStartsAt); err != nil {
		return nil, nil, fmt.Errorf("scheduled tier %s: %w", sub.ID, err)
	}
	sub.PriceID, sub.ProductID = price.ID, product.ID
	sub.AccessDurationHoursSnapshot = price.AccessDurationHours
	sub.ProviderAccessDefaultSnapshot = price.ProviderAccessDefault
	sub.Price = price
	return previous, product, nil // The caller grants the newly paid period of the new product.
}

var ErrCancellationWriteDisabled = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "provider writes are disabled for this merchant")

// CheckEnding refuses ending sub at at under the merchant's readonly write
// posture, or on a record of its PSP that stops short of at (ErrRecordStale).
// Unrelated findings never hold an end.
func (s *SubscriptionLifecycleService) CheckEnding(ctx context.Context, d *db.DB, sub *models.Subscription, at time.Time) error {
	if sub.Rail == models.RailNMI || sub.Rail == models.RailStripe {
		if p := (controls.View{DB: d}).Posture(ctx, sub.MerchantID); p.ReadOnly() {
			return fmt.Errorf("%w: %s holds local cancellation", ErrCancellationWriteDisabled, p.Reason)
		}
	}
	return checkRecordKnown(ctx, d, sub, at)
}

// periodStart is a granted period's start, nil when no evidence dates it.
func periodStart(g lifecycle.GrantPeriod) *time.Time {
	if g.Start.IsZero() {
		return nil
	}
	at := g.Start
	return &at
}
