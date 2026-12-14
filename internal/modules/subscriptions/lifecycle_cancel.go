package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// DecisionProviderPaidThrough names a read's shortening of an ended book
// subscription's end date in the subscription's change log.
const DecisionProviderPaidThrough = "provider_paid_through"

// CancelMembership cancels a subscription and revokes associated roles
func (s *SubscriptionLifecycleService) CancelMembership(ctx context.Context, params *CancelMembershipParams) error {
	var procName string
	if params.Rail != nil {
		procName = string(*params.Rail)
	}
	procSub := normalize.FromPtr(params.RailSubscriptionID)
	subID := ""
	if params.SubscriptionID != nil {
		subID = params.SubscriptionID.String()
	}
	s.Log.DebugContext(ctx, "Starting membership cancellation flow", "subscription_id", subID, "rail", procName, "rail_subscription_id", procSub, "end_reason", params.EndReason, "revoke_access_immediately", params.RevokeAccess)

	var result *CancelMembershipTxResult
	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		result, err = s.CancelMembershipTx(ctx, db.NewWithPgxTx(s.Log, tx), params)
		return err
	})
	if err != nil {
		return err
	}

	s.Log.DebugContext(ctx, "Membership cancellation flow completed", "subscription_id", result.SubscriptionID, "user_id", result.UserID)

	return nil
}

// CancelMembershipTx applies cancellation using the caller's transaction. The
// caller owns commit/rollback; the returned facts are already persisted and become visible only
// after a successful commit. Engine callers that already lock the subscription
// must lock its customer first.
func (s *SubscriptionLifecycleService) CancelMembershipTx(ctx context.Context, txDB *db.DB, params *CancelMembershipParams) (*CancelMembershipTxResult, error) {
	if txDB == nil {
		return nil, errors.New("transaction DB is required")
	}

	subRepo := NewSubscriptionRepo(txDB, s.Clock())

	var observed *models.Subscription
	var err error
	if params.SubscriptionID != nil {
		observed, err = subRepo.GetByID(ctx, *params.SubscriptionID)
	} else if params.RailSubscriptionID != nil && params.Rail != nil {
		observed, err = subRepo.GetByPSPSubscriptionID(ctx, string(*params.Rail), *params.RailSubscriptionID)
	} else {
		return nil, fmt.Errorf("either subscription_id or rail details must be provided")
	}
	if err != nil {
		s.Log.WarnContext(ctx, "Failed to locate subscription for cancellation", logx.Err(err))
		return nil, fmt.Errorf("subscription not found: %w", err)
	}

	if observed.CollectionPolicy == models.CollectionPolicyEngine {
		if _, err := txDB.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: observed.MerchantID, ID: observed.CustomerID}); err != nil {
			return nil, err
		}
	}
	var subscription *models.Subscription
	if params.SubscriptionID != nil {
		subscription, err = subRepo.GetByIDForUpdate(ctx, *params.SubscriptionID)
	} else {
		subscription, err = subRepo.GetByPSPSubscriptionIDForUpdate(ctx, string(*params.Rail), *params.RailSubscriptionID)
	}
	if err != nil {
		return nil, fmt.Errorf("subscription not found: %w", err)
	}
	if subscription.CustomerID != observed.CustomerID || subscription.CollectionPolicy != observed.CollectionPolicy {
		return nil, errors.New("cancel membership: accepted customer or collection ownership changed")
	}

	result := &CancelMembershipTxResult{
		SubscriptionID: subscription.ID,
		UserID:         subscription.CustomerID.String(),
		Notifications:  make([]*models.NotificationEvent, 0, 1),
	}
	// A late event must preserve the existing cancellation and its terminal reason.
	if subscription.Status == models.StatusEnded && NormalizeEndReason(subscription.EndReason) == string(models.EndReasonChargeback) {
		return result, nil
	}

	// Merchant cancellation admits a live engine obligation, unverified
	// included, under the same row lock as the mutation (CheckCancel's rule).
	// A later terminal state stays terminal.
	if subscription.CollectionPolicy == models.CollectionPolicyEngine && params.EndReason == models.EndReasonMerchant && (!subscription.Status.Live() || subscription.CancelAtPeriodEnd) && !(params.RevokeAccess && (subscription.Status == models.StatusEnded || subscription.CancelAtPeriodEnd)) {
		return nil, ErrSubscriptionNotActive
	}

	// A replayed engine user cancel cannot soften a later merchant or system
	// cancellation. The locked current row is the lifecycle authority.
	if subscription.CollectionPolicy == models.CollectionPolicyEngine && (subscription.Status == models.StatusEnded || subscription.CancelAtPeriodEnd) && params.EndReason == models.EndReasonUser {
		return result, nil
	}

	if params.RefuseOwnedRenewal && subscription.Rail == models.RailSolana && subscription.Status != models.StatusEnded && !subscription.CancelAtPeriodEnd {
		submitted, err := txDB.Gen(ctx).HasSubmittedSolanaPull(ctx, gen.HasSubmittedSolanaPullParams{MerchantID: subscription.MerchantID, SubscriptionID: subscription.ID})
		if err != nil {
			return nil, err
		}
		if submitted {
			return nil, ErrRenewalInProgress
		}
	}

	// An immediate revoke truncates the paid period to now; a period-end
	// cancel keeps paid access until the term ends and forfeits only renewal
	// grace. ApplyLocalCancellation owns the shared local-state core.
	now := s.now()
	endAt := now
	if params.RevokeAccess {
		if subscription.CollectionPolicy != models.CollectionPolicyEngine {
			if subscription.CurrentPeriodEndsAt == nil || subscription.CurrentPeriodEndsAt.After(now) {
				subscription.CurrentPeriodEndsAt = &now
			}
			if subscription.CurrentPeriodStartsAt != nil && !subscription.CurrentPeriodStartsAt.Before(now) {
				adjustedStart := now.Add(-time.Second)
				subscription.CurrentPeriodStartsAt = &adjustedStart
			}
		}
	} else if subscription.CurrentPeriodEndsAt != nil && subscription.CurrentPeriodEndsAt.After(now) {
		endAt = *subscription.CurrentPeriodEndsAt
	}

	immediate := params.RevokeAccess || params.EndReason == models.EndReasonChargeback
	revokeReason := models.AccessRevokeAdmin
	revokeSources := []models.AccessSourceType{models.AccessSourceGrace}
	if immediate {
		if params.EndReason == models.EndReasonChargeback {
			revokeReason = models.AccessRevokeChargeback
		}
		revokeSources = []models.AccessSourceType{models.AccessSourceSubscription, models.AccessSourceGrace}
	}

	previous := subscription.Lifecycle()
	if err := s.ApplyLocalCancellation(ctx, txDB, subscription, LocalCancellation{
		EndedAt:       endAt,
		EndReason:     params.EndReason,
		Reason:        params.Reason,
		RevokeReason:  revokeReason,
		RevokeAsOf:    now,
		RevokeSources: revokeSources,
		Requested:     params.Requested,
	}); err != nil {
		s.Log.ErrorContext(ctx, "Failed to apply local cancellation", logx.Err(err), "subscription_id", subscription.ID)
		return nil, err
	}
	// A late renewal charge after a revoke is refunded, not kept.
	if params.RevokeAccess && subscription.CollectionPolicy == models.CollectionPolicyEngine {
		collection, err := txDB.Gen(ctx).GetUnresolvedSubscriptionCollection(ctx, gen.GetUnresolvedSubscriptionCollectionParams{MerchantID: subscription.MerchantID, SubscriptionID: subscription.ID})
		if err != nil && !db.IsNotFound(err) {
			return nil, err
		}
		if err == nil {
			at, err := json.Marshal(now.UTC().Format(time.RFC3339Nano))
			if err != nil {
				return nil, err
			}
			if _, err := txDB.Gen(ctx).MarkSubscriptionCollectionCancelRevoked(ctx, gen.MarkSubscriptionCollectionCancelRevokedParams{MerchantID: subscription.MerchantID, ID: collection.ID, RevokedAt: at}); err != nil {
				return nil, err
			}
		}
	}
	if subscription.Lifecycle() == previous {
		return result, nil // the locked lifecycle already reflects this cancellation
	}
	s.Log.DebugContext(ctx, "Updated subscription record during cancellation", "subscription_id", subscription.ID, "user_id", subscription.CustomerID.String(), "status", subscription.Status, "ended_at", subscription.EndedAt, "period_end", subscription.CurrentPeriodEndsAt)

	reason := params.EndedReason
	if reason == "" {
		switch params.EndReason {
		case models.EndReasonUser:
			reason = SubscriptionEndReasonUserCancel
		case models.EndReasonDunningExhausted, models.EndReasonUnpaidCutoff:
			reason = SubscriptionEndReasonExpired
		case models.EndReasonChargeback:
			reason = SubscriptionEndReasonChargeback
		case models.EndReasonRefund:
			reason = SubscriptionEndReasonRefund
		case models.EndReasonMerchant:
			reason = SubscriptionEndReasonRail
		default:
			reason = SubscriptionEndReasonUnknown
		}
	}
	// The row version the decision wrote identifies this cancellation,
	// including retries after rollback and a later revoke of a period-end
	// cancellation.
	eventType := models.NotificationSubscriptionEnded
	data := models.NotificationData{Reason: string(reason), SubscriptionID: billing.SubscriptionID(subscription.ID), ProductID: billing.ProductID(subscription.ProductID)}
	if subscription.CancelAtPeriodEnd {
		eventType = models.NotificationSubscriptionCanceled
		data.AccessEnded = false
		if subscription.CurrentPeriodEndsAt != nil {
			at := subscription.CurrentPeriodEndsAt.UTC()
			data.EndedAt = &at
		}
	}
	notification := &models.NotificationEvent{
		ID:         uuidutil.ChildV7(subscription.ID, fmt.Sprintf("canceled:%d", subscription.RowVersion)),
		CustomerID: subscription.CustomerID,
		EventType:  eventType,
		Data:       data,
		CreatedAt:  now,
	}
	if err := CreateNotificationIfAbsent(ctx, txDB, notification); err != nil {
		return nil, fmt.Errorf("record membership ended notification: %w", err)
	}
	result.Notifications = append(result.Notifications, notification)

	return result, nil
}

// CancelMembershipTxResult contains commit-safe cancellation side effects.
type CancelMembershipTxResult struct {
	SubscriptionID uuid.UUID
	UserID         string
	Notifications  []*models.NotificationEvent
}

// LocalCancellation describes a side-effect-free terminal cancellation of a
// subscription: the local-state transition every cancel path shares.
type LocalCancellation struct {
	EndedAt       time.Time                 // subscriptions.ended_at
	EndReason     models.EndReason          // subscriptions.end_reason
	Reason        *string                   // a staff or system reason, on the cancel decision
	RevokeReason  models.AccessRevokeReason // entitlement revoke_reason (used only when RevokeSources non-empty)
	RevokeAsOf    time.Time                 // instant entitlements are revoked as-of (converge-not-replay)
	RevokeSources []models.AccessSourceType // entitlement sources to revoke; empty = revoke nothing
	Requested     bool                      // the customer or merchant asked: never held by provider recovery
}

// ApplyLocalCancellation is the one definition of a cancel's local state: the
// terminal status and cancel fields, a cleared retry schedule, the Solana
// cranker cascade, and revocation of RevokeSources as of RevokeAsOf. It sends
// no notifications, writes no event log and queues no provider intents; those
// belong to the caller. Every write runs on dbb, so the caller owns atomicity.
// The caller loads sub (and may first truncate its period for an immediate
// revoke).
func (s *SubscriptionLifecycleService) ApplyLocalCancellation(ctx context.Context, dbb *db.DB, sub *models.Subscription, c LocalCancellation) error {
	if dbb == nil || sub == nil {
		return fmt.Errorf("apply local cancellation: db handle and subscription are required")
	}
	now := s.now()
	endReason := c.EndReason
	if normalize.FromPtr(c.Reason) == CancelResumeCutoff {
		endReason = models.EndReasonUnpaidCutoff
	} else if c.RevokeReason == models.AccessRevokeRefund {
		endReason = models.EndReasonRefund
	}
	if !c.Requested {
		check := *sub
		check.EndReason = &endReason
		if err := s.CheckEnding(ctx, dbb, &check, now); err != nil {
			return err
		}
	}
	endedAt := c.EndedAt
	// canceled_at never exceeds ended_at (a CHECK constraint), and an immediate
	// revoke pins ended_at to the caller's slightly earlier now.
	canceledAt := now
	if endedAt.Before(canceledAt) {
		canceledAt = endedAt
	}
	wasCanceled := sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd
	if wasCanceled && sub.EndedAt != nil && sub.EndedAt.Before(endedAt) {
		endedAt = *sub.EndedAt
	}
	if sub.CollectionPolicy == models.CollectionPolicyEngine {
		revokeAccess := slices.Contains(c.RevokeSources, models.AccessSourceSubscription) || endReason == models.EndReasonChargeback
		if wasCanceled {
			if !revokeAccess {
				return nil // the first decided cancellation stands
			}
			if sub.Status == models.StatusEnded && (sub.EndedAt == nil || !sub.EndedAt.After(endedAt)) && (sub.EndReason != nil && *sub.EndReason == models.EndReasonChargeback || endReason != models.EndReasonChargeback) {
				return nil
			}
		}
		q := dbb.Gen(ctx)
		cancelReason := normalize.FromPtr(c.Reason)
		by := subscriptionlog.By(ctx, lifecycle.Name(lifecycle.Cancel{}))
		by.CancelReason = cancelReason
		if sub.Pending != nil {
			dropAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, now, subscriptionlog.FactScheduledChangeCanceled)
			if err != nil {
				return fmt.Errorf("apply local cancellation: order pending cancel %s: %w", sub.ID, err)
			}
			if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
				MerchantID:     sub.MerchantID,
				SubscriptionID: sub.ID,
				FactType:       subscriptionlog.FactScheduledChangeCanceled,
				EffectiveAt:    dropAt,
				ObservedAt:     now.UTC(),
				DedupeKey:      "cancel_drop_pending:" + uuidutil.NewV7().String(),
				Source:         subscriptionlog.NormalizeFactSource(by.Origin, "system"),
				Actor:          by.Actor,
				Executor:       by.Executor,
				OperationID:    by.OperationID,
				Payload:        map[string]any{"decision": "canceled"},
			}); err != nil {
				return fmt.Errorf("apply local cancellation: append pending cancel %s: %w", sub.ID, err)
			}
		}
		if err := q.ClearPendingSubscriptionItems(ctx, gen.ClearPendingSubscriptionItemsParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			UpdatedAt:      now,
		}); err != nil {
			return fmt.Errorf("apply local cancellation: clear pending items %s: %w", sub.ID, err)
		}
		factAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, now, subscriptionlog.FactCancelRequested)
		if err != nil {
			return fmt.Errorf("apply local cancellation: order cancel fact %s: %w", sub.ID, err)
		}
		er := string(endReason)
		periodEndCancel := sub.Status == models.StatusActive && !revokeAccess && sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.After(now)
		payload := map[string]any{
			"reason":        er,
			"immediate":     revokeAccess,
			"cancel_reason": cancelReason,
			"canceled_at":   canceledAt.UTC(),
		}
		if periodEndCancel {
			payload["cancel_at_period_end"] = true
		} else {
			payload["ended_at"] = endedAt.UTC()
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactCancelRequested,
			EffectiveAt:    factAt,
			ObservedAt:     now.UTC(),
			DedupeKey:      "cancel:" + uuidutil.NewV7().String(),
			Source:         subscriptionlog.NormalizeFactSource(by.Origin, "system"),
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			EndReason:      &er,
			Immediate:      &revokeAccess,
			Reason:         cancelReason,
			Payload:        payload,
		}); err != nil {
			return fmt.Errorf("apply local cancellation: append cancel fact %s: %w", sub.ID, err)
		}
		if _, err := ReprojectEngine(ctx, dbb, sub, maxTime(now, factAt), by); err != nil {
			return fmt.Errorf("apply local cancellation: reproject subscription %s: %w", sub.ID, err)
		}
		return nil
	}
	applied, err := Transition(sub, lifecycle.Cancel{Reason: endReasonOf(endReason), Immediate: !endedAt.After(now), At: now}, now)
	if err != nil {
		return fmt.Errorf("apply local cancellation %s: %w", sub.ID, err)
	}
	if wasCanceled && len(applied) == 0 {
		return nil // the first decided cancellation stands
	}
	if sub.CancelAtPeriodEnd {
		sub.EndedAt = nil
	} else {
		sub.EndedAt = &endedAt
	}
	if sub.EndReason == nil || *sub.EndReason != models.EndReasonChargeback {
		sub.EndReason = &endReason
	}
	if sub.Status == models.StatusEnded {
		sub.DunningState = nil
	}
	sub.SetCancelReason(normalize.FromPtr(c.Reason))
	if !wasCanceled {
		sub.CanceledAt = &canceledAt
	}

	if err := dropPendingChange(ctx, dbb, sub, now); err != nil {
		return fmt.Errorf("apply local cancellation: clear pending change %s: %w", sub.ID, err)
	}
	if err := dbb.Gen(ctx).ClearPendingSubscriptionItems(ctx, gen.ClearPendingSubscriptionItemsParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
		UpdatedAt:      now,
	}); err != nil {
		return fmt.Errorf("apply local cancellation: clear pending items %s: %w", sub.ID, err)
	}
	if err := NewSubscriptionRepo(dbb).UpdateAt(ctx, sub, now); err != nil {
		return fmt.Errorf("apply local cancellation: update subscription %s: %w", sub.ID, err)
	}

	return nil
}

// FinalizePeriodEndCancel transitions a subscription whose scheduled
// period-end cancellation has reached current_period_ends_at into status
// canceled with ended_at = current_period_ends_at and emits its deferred
// NoticeEnded notification and subscription.ended host event. Idempotent: a
// row already finalized, resumed, or still inside its paid period is a no-op.
func (s *SubscriptionLifecycleService) FinalizePeriodEndCancel(ctx context.Context, subscriptionID uuid.UUID) error {
	observed, err := NewSubscriptionRepo(s.DB, s.Clock()).GetByID(ctx, subscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("finalize period-end cancel: load subscription %s: %w", subscriptionID, err)
	}
	now := s.now()
	if !observed.CancelAtPeriodEnd || observed.Status != models.StatusActive ||
		observed.CurrentPeriodEndsAt == nil || observed.CurrentPeriodEndsAt.After(now) {
		return nil
	}
	return s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := s.DB.NewWithPgxTx(tx)
		if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: observed.MerchantID, ID: observed.CustomerID}); err != nil {
			return err
		}
		sub, err := NewSubscriptionRepo(txdb, s.Clock()).GetByIDForUpdate(ctx, subscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("finalize period-end cancel: lock subscription %s: %w", subscriptionID, err)
		}
		if sub.CollectionPolicy == models.CollectionPolicyEngine {
			if !sub.CancelAtPeriodEnd || sub.Status != models.StatusActive ||
				sub.CurrentPeriodEndsAt == nil || sub.CurrentPeriodEndsAt.After(now) {
				return nil
			}
			if _, err := ReprojectEngine(ctx, txdb, sub, now, subscriptionlog.By(ctx, lifecycle.Name(lifecycle.PeriodEnded{}))); err != nil {
				return fmt.Errorf("finalize period-end cancel: reproject subscription %s: %w", sub.ID, err)
			}
			if sub.Status != models.StatusEnded {
				return nil
			}
		} else {
			effects, err := Transition(sub, lifecycle.PeriodEnded{At: now}, now)
			if err != nil {
				return fmt.Errorf("finalize period-end cancel %s: %w", sub.ID, err)
			}
			if len(effects) == 0 {
				return nil
			}
			if err := NewSubscriptionRepo(txdb, s.Clock()).UpdateAt(ctx, sub, now); err != nil {
				return fmt.Errorf("finalize period-end cancel: update subscription %s: %w", sub.ID, err)
			}
		}
		reason := SubscriptionEndReasonUnknown
		if sub.EndReason != nil {
			switch *sub.EndReason {
			case models.EndReasonUser:
				reason = SubscriptionEndReasonUserCancel
			case models.EndReasonMerchant:
				reason = SubscriptionEndReasonAdmin
			case models.EndReasonDunningExhausted, models.EndReasonUnpaidCutoff:
				reason = SubscriptionEndReasonExpired
			case models.EndReasonChargeback:
				reason = SubscriptionEndReasonChargeback
			case models.EndReasonRefund:
				reason = SubscriptionEndReasonRefund
			}
		}
		// Skip queueing NoticeEnded if another grant for the same product still
		// retains customer access (otherwise qualifyMembershipAccessNotification
		// would downgrade it into a duplicate subscription_canceled email), or
		// if a subscription_ended notice was already emitted at/after ended_at.
		policy, err := entitlements.LoadDunningAccessPolicy(ctx, txdb)
		if err != nil {
			return fmt.Errorf("finalize period-end cancel: load dunning policy %s: %w", sub.ID, err)
		}
		access, err := txdb.Gen(ctx).SubscriptionNotificationAccess(ctx, gen.SubscriptionNotificationAccessParams{
			MerchantID:           sub.MerchantID,
			CustomerID:           sub.CustomerID,
			SubscriptionID:       sub.ID,
			AtTime:               now,
			SuspendDuringDunning: policy.SuspendDuringDunning,
			SuspendWhenHeld:      policy.SuspendWhenHeld,
		})
		if err != nil {
			return fmt.Errorf("finalize period-end cancel: check access %s: %w", sub.ID, err)
		}
		if !access.Retained && !access.ClosedAt.IsZero() {
			var already bool
			if sub.EndedAt != nil {
				already, err = txdb.Gen(ctx).SubscriptionEndedNotificationExistsSince(ctx, gen.SubscriptionEndedNotificationExistsSinceParams{
					MerchantID: sub.MerchantID,
					CustomerID: sub.CustomerID,
					ProductID:  billing.ProductID(sub.ProductID).String(),
					Since:      sub.EndedAt.UTC(),
				})
				if err != nil {
					return fmt.Errorf("finalize period-end cancel: check notice dedupe %s: %w", sub.ID, err)
				}
			}
			if !already {
				if _, err := s.queueNotice(ctx, txdb, sub, lifecycle.NoticeEnded, nil, EffectOptions{EndedReason: reason}, now); err != nil {
					return fmt.Errorf("finalize period-end cancel: queue notice %s: %w", sub.ID, err)
				}
			}
		}
		return nil
	})
}
