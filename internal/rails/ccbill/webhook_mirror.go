package ccbill

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// ccbillMirrorTransition applies one CCBill fact to a subscription the caller
// holds locked in d's transaction: the lifecycle machine decides, and the row
// and effects persist in the same transaction. An outcome OpenRails decides
// (refund, void, chargeback) queues the CCBill cancel with it; one CCBill
// reported (notice.providerStopped) needs none. It returns whether the row
// changed; its customer event facts are persisted in the same transaction.
func (s *CCBillWebhookService) ccbillMirrorTransition(ctx context.Context, d *db.DB, sub *models.Subscription, ev lifecycle.Event, notice ccbillNotice) (bool, error) {
	now := s.now()
	before := *sub
	effects, err := subscriptions.Transition(sub, ev, now)
	if err != nil {
		return false, err
	}
	changed := sub.Status != before.Status || sub.CancelAtPeriodEnd != before.CancelAtPeriodEnd || !sameTime(sub.EndedAt, before.EndedAt) || !sameTime(sub.CurrentPeriodEndsAt, before.CurrentPeriodEndsAt)
	if !changed && len(effects) == 0 {
		return false, nil
	}
	// Effects run through the shared executor; CCBill's notices keep
	// their handler context and are recorded in this transaction.
	var access []lifecycle.Effect
	var notes []*models.NotificationEvent
	for _, e := range effects {
		switch e := e.(type) {
		case lifecycle.Notify:
			if n := notice.build(sub, e.Kind); n != nil && !notice.suppressNotices {
				notes = append(notes, n)
			}
		case lifecycle.QueueProviderCancel:
			if !notice.providerStopped {
				access = append(access, e)
			}
		default:
			access = append(access, e)
		}
	}
	// CCBill's own notice is the evidence this end rests on.
	ctx = subscriptions.WithProviderRead(ctx, sub.PspID, now)
	if _, err := s.lifecycleIn(d).ApplyEffects(ctx, d, sub, access, now, subscriptions.EffectOptions{RevokeReason: notice.revoke}); err != nil {
		return false, err
	}
	if err := subscriptions.NewSubscriptionRepo(d).UpdateAt(ctx, sub, now); err != nil {
		return false, fmt.Errorf("persist ccbill %s for %s: %w", lifecycle.Name(ev), sub.ID, err)
	}
	if err := s.lifecycleIn(d).EnsureRenewalGrace(ctx, d, sub); err != nil {
		return false, fmt.Errorf("recompute access after ccbill %s for %s: %w", lifecycle.Name(ev), sub.ID, err)
	}
	if err := s.recordNotices(ctx, d, notes...); err != nil {
		return false, err
	}
	return true, nil
}

// ccbillNotice carries the handler's context for the machine's effects.
type ccbillNotice struct {
	suppressNotices bool
	// providerStopped: CCBill itself ended the schedule.
	providerStopped bool
	revoke          models.AccessRevokeReason
	ended           subscriptions.SubscriptionEndReason
	data            models.NotificationData
}

func (n ccbillNotice) build(sub *models.Subscription, kind lifecycle.NoticeKind) *models.NotificationEvent {
	var event models.NotificationEventType
	data := n.data
	data.SubscriptionID = billing.SubscriptionID(sub.ID)
	data.ProductID = billing.ProductID(sub.ProductID)
	switch kind {
	case lifecycle.NoticeEnded:
		event, data.Reason = models.NotificationSubscriptionEnded, string(n.ended)
	case lifecycle.NoticePaymentFailed:
		event = models.NotificationPaymentMethodFailed
		data.RetryStatus, data.RecoveryAction = billing.NotificationRetryUnknown, billing.NotificationRecoveryContactSupport
		if data.NextAttemptAt != nil {
			next := data.NextAttemptAt.UTC()
			data.NextAttemptAt = &next
			data.RetryStatus, data.RecoveryAction = billing.NotificationRetryScheduled, billing.NotificationRecoveryUpdatePaymentMethod
		}
	default:
		return nil
	}
	return &models.NotificationEvent{ID: uuidutil.NewV7(), CustomerID: sub.CustomerID, EventType: event, Data: data}
}

// recordNotices persists event facts with the domain change, never after commit.
func (s *CCBillWebhookService) recordNotices(ctx context.Context, d *db.DB, notes ...*models.NotificationEvent) error {
	for _, n := range notes {
		if n == nil {
			continue
		}
		n.ID = uuidutil.DerivedV7(uuidutil.TimeOf(n.Data.SubscriptionID.UUID()), db.PSPIDFromContext(ctx), s.Data.EventType+":"+s.stableDedupeEventKey()+":"+n.CustomerID.String()+":"+string(n.EventType)+":"+n.Data.SubscriptionID.String())
		n.CreatedAt = s.now()
		if err := subscriptions.CreateNotificationIfAbsent(ctx, d, n); err != nil {
			return fmt.Errorf("record CCBill notification: %w", err)
		}
	}
	return nil
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// ccbillReactivationUnapplied is the provider.unapplied subject of
// memberships CCBill reactivated that the lifecycle cannot resume (no paid
// period left, or a chargeback).
const ccbillReactivationUnapplied = "ccbill_reactivation"

func raiseCCBillIncident(ctx context.Context, d *db.DB, sub *models.Subscription, subject, action string, evidence map[string]any) error {
	evidence["subscription_id"] = billing.SubscriptionID(sub.ID).String()
	evidence["rail_subscription_id"] = sub.RailSubscriptionID
	evidence["local_status"] = string(sub.Status)
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, d.Gen(ctx), incidents.Incident{Merchant: sub.MerchantID, Type: incidents.ProviderUnapplied, Subject: subject,
		Action: action, Evidence: raw}, incidents.Item{Key: "subscription:" + sub.ID.String(), Body: raw})
	return err
}

// lifecycleIn is the lifecycle service bound to the caller's transaction, so a
// core writer runs under the row lock the handler already holds.
func (s *CCBillWebhookService) lifecycleIn(d *db.DB) *subscriptions.SubscriptionLifecycleService {
	lc := subscriptions.NewSubscriptionLifecycleService(d, nil, nil, nil, payments.NewPaymentService(d, s.Clock), s.Clock)
	if s.SubscriptionLifecycleService != nil {
		lc.SetConfig(s.SubscriptionLifecycleService.Config)
	}
	lc.SetProviderCancelScheduler(intents.NewProviderCancelScheduler(d, intents.OriginProvider, "CCBill reported a refund, void or chargeback; CCBill must stop rebilling"))
	return lc
}

// ccbillMirrorEvent locks the customer in canonical spend-lock order before
// locking the CCBill subscription, asks decide for the event (nil changes
// nothing) and applies it in one transaction.
func (s *CCBillWebhookService) ccbillMirrorEvent(ctx context.Context, railSubID string, decide func(*models.Subscription) lifecycle.Event, notice ccbillNotice) error {
	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := db.NewWithPgxTx(s.Log, tx)
		repo := subscriptions.NewSubscriptionRepo(d)
		peek, err := repo.GetByPSPSubscriptionID(ctx, string(models.RailCCBill), railSubID)
		if err != nil {
			if db.IsNotFound(err) {
				s.Log.WarnContext(ctx, "CCBill notice names a subscription OpenRails does not hold; answered without effect", "eventType", s.Data.EventType, "rail_subscription_id", railSubID)
				return nil
			}
			return fmt.Errorf("failed to get subscription: %w", err)
		}
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
			MerchantID: peek.MerchantID,
			ID:         peek.CustomerID,
		}); err != nil {
			return fmt.Errorf("failed to lock customer: %w", err)
		}
		sub, err := repo.GetByPSPSubscriptionIDForUpdate(ctx, string(models.RailCCBill), railSubID)
		if err != nil {
			if db.IsNotFound(err) {
				s.Log.WarnContext(ctx, "CCBill notice names a subscription OpenRails does not hold; answered without effect", "eventType", s.Data.EventType, "rail_subscription_id", railSubID)
				return nil
			}
			return fmt.Errorf("failed to get subscription: %w", err)
		}
		ev := decide(sub)
		if ev == nil {
			return nil
		}
		_, err = s.ccbillMirrorTransition(ctx, d, sub, ev, notice)
		return err
	})
	if err != nil {
		return err
	}
	return nil
}
