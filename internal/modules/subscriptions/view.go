package subscriptions

import (
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

// View projects a customer's own subscription onto the shared DTO, with the
// scheduled plan change and the access it grants. Derived flags are evaluated
// at the response's read time.
func (r *CustomerSubscriptionResponse) View() billing.Subscription {
	out := SubscriptionView(r.Subscription, r.Price, r.Dunning, r.EvaluationTime())
	if out.ScheduledChange != nil {
		out.ScheduledChange.Price = BuyerPrice(r.ScheduledPrice)
		out.ScheduledChange.Product = r.ScheduledProduct.Summary()
	}
	out.Access = r.Access
	return out
}

// SubscriptionView is the one projection of a subscription row onto the
// shared billing.Subscription: the merchant and self routes both serve it.
// dunning is the case DunningViews read, nil when none.
func SubscriptionView(sub *models.Subscription, price *models.Price, dunning *billing.SubscriptionDunning, now time.Time) billing.Subscription {
	var priceID *billing.PriceID
	if price != nil {
		id := price.PublicID
		priceID = &id
	}
	var started *time.Time
	if !sub.StartUnknown {
		at := sub.StartedAt
		started = &at
	}
	// What an import derived or did not know is shown as unknown.
	ended, periodStart := sub.EndedAt, sub.CurrentPeriodStartsAt
	if sub.EndUnknown {
		ended = nil
	}
	if sub.PeriodStartUnknown {
		periodStart = nil
	}
	out := billing.Subscription{
		CollectionPolicy: string(sub.CollectionPolicy), Dunning: dunning, DeletionScheduledAt: sub.DeletionScheduledAt,
		ID: billing.SubscriptionID(sub.ID), CustomerID: billing.CustomerID(sub.CustomerID), ProductID: billing.ProductID(sub.ProductID), PriceID: priceID,
		Quantity: CloneQuantity(sub.Quantity),
		PSPID:    billing.PSPID(sub.PspID), Rail: billing.Rail(sub.Rail), RailSubscriptionID: normalize.OptionalString(sub.RailSubscriptionID), Status: billing.SubscriptionStatus(sub.Status),
		StartedAt: started, EndedAt: ended, CurrentPeriodStartsAt: periodStart, CurrentPeriodEndsAt: sub.CurrentPeriodEndsAt,
		CanceledAt: sub.CanceledAt, CancelFeedback: sub.CancelFeedback, CreatedAt: sub.CreatedAt, UpdatedAt: sub.UpdatedAt,
		PaymentMethodID: (*billing.PaymentMethodID)(sub.PaymentMethodID),
		Resumable:       Resumable(sub, now), CancelScheduled: CancelScheduled(sub, now), CancelMode: string(CancelModeFor(sub, now)),
		CancelPortalURL: CancelPortalURL(sub, now),
		Price:           BuyerPrice(price), Product: sub.Product.Summary(), Card: subscriptionCardView(sub.PaymentMethod),
	}
	out.ScheduledChange = sub.ScheduledChange.View()
	if sub.CancelType != nil {
		v := string(*sub.CancelType)
		out.CancelType = &v
	}
	if sub.UnverifiedReason != nil {
		v := billing.UnverifiedReason(*sub.UnverifiedReason)
		out.UnverifiedReason = &v
	}
	return out
}

// BuyerPrice is p as its customer sees it, without provider identifiers;
// nil for none.
func BuyerPrice(p *models.Price) *billing.Price {
	if p == nil {
		return nil
	}
	v := p.View()
	if v.Provider != nil {
		v.Provider = &billing.PriceProvider{PSP: v.Provider.PSP, PSPID: v.Provider.PSPID, Rail: v.Provider.Rail, IDs: map[string]string{}, SyncStatus: billing.SyncStatusUnknown, Drift: []billing.DriftField{}}
	}
	v.SolanaPlan = nil
	return &v
}

// subscriptionCardView is the card on the subscription's payment method, from
// the usable linked payment_methods row alone: never a provider fetch.
// Removed and parked instruments remain in payment history, not renewal UI.
func subscriptionCardView(pm *models.PaymentMethod) *billing.CardDetails {
	if pm == nil || !pm.Chargeable() {
		return nil
	}
	return pm.Card.Details()
}
