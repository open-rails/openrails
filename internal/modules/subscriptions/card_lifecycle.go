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
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
)

// ApplyCardLifecycle applies a card event and carries it to the subscriptions
// the card pays, in d's transaction. Notices are recorded there too; a remote
// account-inbox channel delivers its durable work after commit.
func (s *SubscriptionLifecycleService) ApplyCardLifecycle(ctx context.Context, d *db.DB, ev paymentmethods.CardEvent) (paymentmethods.CardLifecycle, []*models.NotificationEvent, error) {
	life, err := paymentmethods.ApplyCardLifecycle(ctx, d.Gen(ctx), ev)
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
func (s *SubscriptionLifecycleService) FollowCardChange(ctx context.Context, d *db.DB, life paymentmethods.CardLifecycle, now time.Time) ([]*models.NotificationEvent, error) {
	switch {
	case life.Change.NeedsCustomer():
		return s.AskForCard(ctx, d, life.Method.MerchantID, life.Method.ID, now)
	case life.Reissued:
		return nil, WakeForReplacedMethod(ctx, d, life.Method.MerchantID, life.Method.ID, now, s.providerCancel)
	}
	return nil, nil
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
		if dunningOnly && !inDunningStatus(sub.Status) {
			continue
		}
		queued, err := s.ApplyEffects(ctx, d, sub, []lifecycle.Effect{lifecycle.Notify{Kind: lifecycle.NoticeUpdateMethod}}, now, EffectOptions{})
		if err != nil {
			return nil, err
		}
		out = append(out, queued...)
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
	if sub.Status != models.StatusActive || sub.CurrentPeriodEndsAt == nil {
		return nil, nil
	}
	renewal := sub.CurrentPeriodEndsAt.UTC()
	notice := billing.NotificationData{Reason: "card_expiring", PeriodEndsAt: &renewal}
	return s.ApplyEffects(ctx, d, sub, []lifecycle.Effect{lifecycle.Notify{Kind: lifecycle.NoticeUpdateMethod}}, now, EffectOptions{Notice: notice})
}
