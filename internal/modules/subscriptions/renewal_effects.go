package subscriptions

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

type renewalEffects struct {
	PeriodStart, PeriodEnd time.Time
	// Amount is what the renewal charged in Currency; zero charged nothing.
	Amount                       int64
	Currency                     catalog.Currency
	Downgrade, PreserveLifecycle bool
	// Reinstate reactivates a decided cancellation on an explicit override.
	Reinstate    bool
	KeepCanceled bool
	// SeatsChanged ends access of the old seats where the new period starts.
	SeatsChanged bool
	// ResizedProductIDs names non-primary item products whose seat count or
	// product changed on this renewal so prior subscription windows end at
	// PeriodStart before the new period's grant opens.
	ResizedProductIDs []uuid.UUID
	ProductName       string
	FromProductID     uuid.UUID
	FromProductName   string
}

// applyRenewalEffects owns the local projection for both observed provider
// renewals and qualified accepted charges. Its explicit period and source-bound
// grants are idempotent, so a webhook-first payment row can be completed here.
func (s *SubscriptionLifecycleService) applyRenewalEffects(ctx context.Context, d *db.DB, sub *models.Subscription, effects renewalEffects) (*models.NotificationEvent, error) {
	if !effects.PreserveLifecycle {
		// The payment fact decides through the state machine.
		var event lifecycle.Event = lifecycle.RenewalPaid{PeriodStart: effects.PeriodStart, PeriodEnd: effects.PeriodEnd, KeepCanceled: effects.KeepCanceled}
		if effects.Reinstate && sub.Status == models.StatusCanceled {
			event = lifecycle.Reinstate{PeriodStart: effects.PeriodStart, PeriodEnd: effects.PeriodEnd}
		}
		applied, err := Transition(sub, event, s.now())
		if err != nil {
			return nil, fmt.Errorf("renew subscription %s: %w", sub.ID, err)
		}
		if len(applied) > 0 {
			// The paid window is the charge's own period, never moved backwards.
			sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt = &effects.PeriodStart, &effects.PeriodEnd
		}
	}
	if err := NewSubscriptionRepo(d).UpdateAt(ctx, sub, s.now()); err != nil {
		return nil, fmt.Errorf("update renewed subscription: %w", err)
	}
	entitlementsService := s.newLifecycleEntitlementService(d)
	if !effects.PreserveLifecycle {
		sources := []models.AccessSourceType{models.AccessSourceGrace}
		if effects.SeatsChanged {
			sources = append(sources, models.AccessSourceSubscription)
		}
		if err := entitlementsService.RevokeSourcesForSubscriptionAsOf(ctx, sub.CustomerID.String(), sub.ID, effects.PeriodStart, models.AccessRevokeSuperseded, sources...); err != nil {
			return nil, err
		}
		if !effects.SeatsChanged && len(effects.ResizedProductIDs) > 0 {
			subSource := models.AccessSourceSubscription
			subIDStr := sub.ID.String()
			for _, pid := range effects.ResizedProductIDs {
				asOf := effects.PeriodStart
				if err := entitlementsService.RevokeAccess(ctx, entitlements.RevokeAccessParams{
					UserID:     sub.CustomerID.String(),
					ProductID:  pid,
					SourceType: &subSource,
					SourceID:   &subIDStr,
					Reason:     models.AccessRevokeSuperseded,
					AsOf:       &asOf,
				}); err != nil {
					return nil, err
				}
			}
		}
	}
	liveItems, err := d.Gen(ctx).ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return nil, fmt.Errorf("load live subscription items for renewal access %s: %w", sub.ID, err)
	}
	if len(liveItems) > 0 {
		for _, item := range liveItems {
			access := itemAccessForPeriod(sub, item, effects.PeriodStart, &effects.PeriodEnd)
			if _, err := entitlementsService.PushAccess(ctx, access); err != nil {
				return nil, fmt.Errorf("grant renewal access %s item %s: %w", sub.ID, item.ID, err)
			}
		}
	} else {
		access := subscriptionAccessForPeriod(sub, effects.PeriodStart, &effects.PeriodEnd)
		if _, err := entitlementsService.PushAccess(ctx, access); err != nil {
			return nil, fmt.Errorf("grant renewal access %s: %w", sub.ID, err)
		}
	}
	if !effects.PreserveLifecycle && effects.PeriodEnd.After(s.now()) {
		if err := pushRenewalGrace(ctx, d, entitlementsService, sub, &effects.PeriodStart, effects.PeriodEnd); err != nil {
			return nil, err
		}
	}
	data := models.NotificationData{SubscriptionID: billing.SubscriptionID(sub.ID), PeriodStartsAt: &effects.PeriodStart, PeriodEndsAt: &effects.PeriodEnd}
	if effects.Amount > 0 {
		data.Amount, data.Currency = &effects.Amount, effects.Currency
	}
	if effects.Downgrade {
		data.DowngradeApplied, data.NewProduct = true, effects.ProductName
		data.FromProductID, data.FromProductName = billing.ProductID(effects.FromProductID), effects.FromProductName
		data.ToProductID, data.ToProductName = billing.ProductID(sub.ProductID), effects.ProductName
		data.EffectiveAt = &effects.PeriodStart
	}
	key := renewalNoticeKey(effects.PeriodStart, effects.PeriodEnd)
	notification := &models.NotificationEvent{ID: uuidutil.DerivedV7(effects.PeriodStart, sub.ID, key), CustomerID: sub.CustomerID, EventType: models.NotificationSubscriptionRenewed, Data: data}
	if err := CreateNotificationIfAbsent(ctx, d, notification); err != nil {
		return nil, fmt.Errorf("queue renewed notification: %w", err)
	}
	return notification, nil
}

// renewalNoticeKey names a period's renewed notice; its id's instant is the
// period start, so both writers of the notice derive one id.
func renewalNoticeKey(start, end time.Time) string {
	return "renewed:" + start.UTC().Format(time.RFC3339Nano) + ":" + end.UTC().Format(time.RFC3339Nano)
}
