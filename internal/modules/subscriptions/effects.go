package subscriptions

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// EffectOptions is the caller's context for a transition's effects.
type EffectOptions struct {
	// RevokeReason labels ended access; empty derives it from the end reason.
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
	var out []*models.NotificationEvent
	var granted *lifecycle.GrantPeriod
	for _, effect := range effects {
		switch e := effect.(type) {
		case lifecycle.GrantPeriod:
			granted = &e
		case lifecycle.EndAccess:
			// Subscription access and grace are derived on read from the
			// subscription row and paid invoice lines (ended by subscriptionlog).
		case lifecycle.QueueProviderCancel:
			if err := s.queueProviderCancel(ctx, d, sub, now); err != nil {
				return nil, err
			}
		case lifecycle.ProbeProvider:
			if _, err := subscriptionlog.QueueVerification(ctx, d.Gen(ctx), sub.MerchantID, sub.ID, sub.PspID, now); err != nil {
				return nil, fmt.Errorf("queue verification %s: %w", sub.ID, err)
			}
		case lifecycle.CloseDunning:
			if due := sub.LoadedPeriodEnd(); !due.IsZero() {
				if err := d.Gen(ctx).CloseSubscriptionCase(ctx, gen.CloseSubscriptionCaseParams{
					MerchantID:     sub.MerchantID,
					SubscriptionID: sub.ID,
					DueAt:          due,
					Now:            now,
				}); err != nil {
					return nil, fmt.Errorf("close dunning case %s: %w", sub.ID, err)
				}
			}
		case lifecycle.OpenDunning, lifecycle.ReopenAccess:
			// Dunning and grace access are derived on read from subscription state.

		case lifecycle.Notify:
			var window *PeriodWindow
			if granted != nil {
				window = &PeriodWindow{Start: granted.Start, End: granted.End}
			}
			n, err := s.queueNotice(ctx, d, sub, models.NotificationEventType(e.Kind), window, NoticeOptions{EndedReason: opts.EndedReason, Notice: opts.Notice}, now)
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
	if rails.RemoteDeleteOnTerminalCancel(sub.Rail) {
		if sub.DeletionScheduledAt != nil {
			return nil
		}
		at := SystemDeferredDeleteAt(sub, now)
		sub.DeletionScheduledAt = &at
	}
	if err := d.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return s.providerCancel.WithTx(tx).ScheduleProviderCancel(ctx, sub, now)
	}); err != nil {
		return fmt.Errorf("queue provider cancel %s: %w", sub.ID, err)
	}
	return nil
}

// periodStart is a granted period's start, nil when no evidence dates it.
func periodStart(g lifecycle.GrantPeriod) *time.Time {
	if g.Start.IsZero() {
		return nil
	}
	at := g.Start
	return &at
}
