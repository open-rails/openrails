package subscriptions

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// ApplyCardLifecycle applies a card event and carries it to the subscriptions
// the card pays, in d's transaction. Notices are recorded there too; a remote
// account-inbox channel delivers its durable work after commit.
func (s *SubscriptionLifecycleService) ApplyCardLifecycle(ctx context.Context, d *db.DB, ev payments.CardEvent) (payments.CardLifecycle, []*models.NotificationEvent, error) {
	life, err := payments.ApplyCardLifecycle(ctx, d.Gen(ctx), ev)
	if err != nil {
		return life, nil, err
	}
	notices, err := s.FollowCardChange(ctx, d, life, ev.At)
	return life, notices, err
}

// FollowCardChange carries a card's change to the subscriptions it pays. A
// reissue wakes those waiting on the card. A brand change, closure or contact
// advice asks their members to act; renewals then wait for the customer
// (mandates hold or end), and a closed card never cancels a subscription.
func (s *SubscriptionLifecycleService) FollowCardChange(ctx context.Context, d *db.DB, life payments.CardLifecycle, now time.Time) ([]*models.NotificationEvent, error) {
	switch {
	case life.Change.NeedsCustomer():
		if reason := cardAdviceReasonForChange(life.Change); reason != "" {
			if err := appendNMICardAdviceFacts(ctx, d, life.Method.MerchantID, life.Method.ID, reason, true, now); err != nil {
				return nil, err
			}
		}
		return s.AskForCard(ctx, d, life.Method.MerchantID, life.Method.ID, now)
	case life.Reissued:
		if err := appendNMICardAdviceFacts(ctx, d, life.Method.MerchantID, life.Method.ID, "", false, now); err != nil {
			return nil, err
		}
		return nil, WakeForReplacedMethod(ctx, d, life.Method.MerchantID, life.Method.ID, now, s.providerCancel)
	}
	return nil, nil
}

func cardAdviceReasonForChange(change payments.CardChange) billing.DeclineReason {
	switch change {
	case payments.CardClosed:
		return billing.DeclineInvalidAccount
	case payments.CardContactCardholder:
		return billing.DeclineCallIssuer
	default:
		return ""
	}
}

func appendNMICardAdviceFacts(ctx context.Context, d *db.DB, merchantID, methodID uuid.UUID, reason billing.DeclineReason, skipCAPE bool, now time.Time) error {
	q := d.Gen(ctx)
	ids, err := q.ListLiveSubscriptionsOnMethod(ctx, gen.ListLiveSubscriptionsOnMethodParams{
		MerchantID:      merchantID,
		PaymentMethodID: methodID,
	})
	if err != nil {
		return err
	}
	repo := NewSubscriptionRepo(d)
	nowUTC := now.UTC()
	for _, id := range ids {
		sub, err := repo.GetByID(ctx, id)
		if err != nil {
			return fmt.Errorf("record card advice on %s: %w", id, err)
		}
		if sub.CollectionPolicy != models.CollectionPolicyNMISchedule {
			continue
		}
		if skipCAPE && sub.CancelAtPeriodEnd {
			continue
		}
		dedupeKey := fmt.Sprintf("card_advice_clear:%s:%s", methodID, nowUTC.Format(time.RFC3339Nano))
		if reason != "" {
			dedupeKey = fmt.Sprintf("card_advice:%s:%s:%s", methodID, reason, nowUTC.Format(time.RFC3339Nano))
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:      merchantID,
			SubscriptionID:  sub.ID,
			FactType:        subscriptionlog.FactCardAdviceObserved,
			EffectiveAt:     nowUTC,
			ObservedAt:      nowUTC,
			DedupeKey:       dedupeKey,
			Source:          "provider",
			PaymentMethodID: &methodID,
			Payload: map[string]any{
				"reason":            string(reason),
				"payment_method_id": methodID,
			},
		}); err != nil {
			return fmt.Errorf("append card advice fact on %s: %w", sub.ID, err)
		}
	}
	return nil
}

// AskForCard queues the update-your-card notice for each live subscription
// the card pays, once per paid period.
func (s *SubscriptionLifecycleService) AskForCard(ctx context.Context, d *db.DB, merchantID, methodID uuid.UUID, now time.Time) ([]*models.NotificationEvent, error) {
	return s.askForCard(ctx, d, merchantID, methodID, now, false)
}

// AskForDeclinedCard is AskForCard after a decline its holder had no new card
// for: only the subscriptions in dunning on the card are asked, within their
// case. One the card still pays is asked when its own renewal declines, so
// its customer hears once, in that case.
func (s *SubscriptionLifecycleService) AskForDeclinedCard(ctx context.Context, d *db.DB, merchantID, methodID uuid.UUID, now time.Time) ([]*models.NotificationEvent, error) {
	return s.askForCard(ctx, d, merchantID, methodID, now, true)
}

func (s *SubscriptionLifecycleService) askForCard(ctx context.Context, d *db.DB, merchantID, methodID uuid.UUID, now time.Time, dunningOnly bool) ([]*models.NotificationEvent, error) {
	ids, err := d.Gen(ctx).ListLiveSubscriptionsOnMethod(ctx, gen.ListLiveSubscriptionsOnMethodParams{MerchantID: merchantID, PaymentMethodID: methodID})
	if err != nil {
		return nil, err
	}
	repo := NewSubscriptionRepo(d)
	var out []*models.NotificationEvent
	for _, id := range ids {
		sub, err := repo.GetByID(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("ask for a card on %s: %w", id, err)
		}
		if sub.CancelAtPeriodEnd || (dunningOnly && !inDunningStatus(sub.Status)) {
			continue
		}
		n, err := s.queueNotice(ctx, d, sub, models.NotificationPaymentMethodUpdateRequired, nil, NoticeOptions{}, now)
		if err != nil {
			return nil, err
		}
		if n != nil {
			out = append(out, n)
		}
	}
	return out, nil
}

// CardExpiringNotice is how long before a renewal its member is asked for a
// card that expires before it: the account updater, which asks the card's
// holder ahead of that, has had its turn by then.
const CardExpiringNotice = 7 * 24 * time.Hour

// AskForExpiringCard queues the update-your-card notice of an active
// subscription whose card expires before its renewal, which no updater
// renewed by CardExpiringNotice before it: once per paid period, as every ask
// for a card.
func (s *SubscriptionLifecycleService) AskForExpiringCard(ctx context.Context, d *db.DB, id uuid.UUID, now time.Time) ([]*models.NotificationEvent, error) {
	sub, err := NewSubscriptionRepo(d).GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("ask for an expiring card on %s: %w", id, err)
	}
	if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd || sub.CurrentPeriodEndsAt == nil {
		return nil, nil
	}
	renewal := sub.CurrentPeriodEndsAt.UTC()
	notice := models.NotificationData{Reason: "card_expiring", PeriodEndsAt: &renewal}
	n, err := s.queueNotice(ctx, d, sub, models.NotificationPaymentMethodUpdateRequired, nil, NoticeOptions{Notice: notice}, now)
	if err != nil {
		return nil, err
	}
	if n == nil {
		return nil, nil
	}
	return []*models.NotificationEvent{n}, nil
}
