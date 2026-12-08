package subscriptions

import (
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

// View projects a customer's own subscription onto the shared DTO, with the
// scheduled plan change and the access it grants. Derived flags are evaluated
// at the response's read time.
func (r *CustomerSubscriptionResponse) View() (billing.Subscription, error) {
	out, err := SubscriptionView(r.Subscription, r.Price, r.Dunning, r.EvaluationTime())
	if err != nil {
		return out, err
	}
	if out.ScheduledChange != nil {
		if out.ScheduledChange.Price, err = BuyerPrice(r.ScheduledPrice); err != nil {
			return out, err
		}
		out.ScheduledChange.Product = r.ScheduledProduct.Summary()
	}
	out.Access = r.Access
	return out, nil
}

// SubscriptionView is the one projection of a subscription row onto the
// shared billing.Subscription: the merchant and self routes both serve it.
// dunning is the case DunningViews read, nil when none.
func SubscriptionView(sub *models.Subscription, price *models.Price, dunning *billing.SubscriptionDunning, now time.Time) (billing.Subscription, error) {
	var priceID *billing.PriceID
	if price != nil {
		id := price.PublicID
		priceID = &id
	}
	buyer, err := BuyerPrice(price)
	if err != nil {
		return billing.Subscription{}, err
	}
	syncStatus := billing.RecordSyncStatus(sub.SyncStatus)
	if syncStatus == "" {
		syncStatus = billing.SyncStatusVerified
	}
	out := billing.Subscription{
		CollectionPolicy: billing.CollectionPolicy(sub.CollectionPolicy), Dunning: dunning, DeletionScheduledAt: sub.DeletionScheduledAt,
		ID: billing.SubscriptionID(sub.ID), CustomerID: billing.CustomerID(sub.CustomerID), ProductID: billing.ProductID(sub.ProductID), PriceID: priceID,
		Quantity: CloneQuantity(sub.Quantity),
		PSPID:    billing.PSPID(sub.PspID), Rail: billing.Rail(sub.Rail), RailSubscriptionID: normalize.OptionalString(sub.RailSubscriptionID), Status: billing.SubscriptionStatus(sub.Status), SyncStatus: syncStatus,
		CancelAtPeriodEnd: sub.CancelAtPeriodEnd,
		StartedAt:         sub.StartedAt, EndedAt: sub.EndedAt, CurrentPeriodStartsAt: sub.CurrentPeriodStartsAt, CurrentPeriodEndsAt: sub.CurrentPeriodEndsAt,
		CanceledAt: sub.CanceledAt, CreatedAt: sub.CreatedAt, UpdatedAt: sub.UpdatedAt,
		PaymentMethodID: (*billing.PaymentMethodID)(sub.PaymentMethodID),
		Resumable:       Resumable(sub, now), CancelScheduled: CancelScheduled(sub, now), CancelMode: billing.CancelMode(CancelModeFor(sub, now)),
		CancelPortalURL: CancelPortalURL(sub, now),
		Price:           buyer, Product: sub.Product.Summary(), Card: subscriptionCardView(sub.PaymentMethod),
	}
	out.ScheduledChange = sub.ScheduledChange.View()
	terms := price
	if sub.Price != nil {
		terms = sub.Price
	}
	if out.Terms, err = TermsOf(sub, terms); err != nil {
		return out, err
	}
	if sub.SubStatus != nil {
		v := billing.SubscriptionSubStatus(*sub.SubStatus)
		out.SubStatus = &v
	}
	if sub.CancelType != nil {
		v := billing.CancelType(*sub.CancelType)
		out.CancelType = &v
	}
	if len(sub.Items) > 0 {
		out.Items = make([]billing.SubscriptionItem, 0, len(sub.Items))
		for i := range sub.Items {
			iv, err := SubscriptionItemView(&sub.Items[i])
			if err != nil {
				return out, err
			}
			out.Items = append(out.Items, iv)
		}
	}
	return out, nil
}

// SubscriptionItemView projects one recurring subscription item onto its wire DTO.
func SubscriptionItemView(item *models.SubscriptionItem) (billing.SubscriptionItem, error) {
	var priceID *billing.PriceID
	if item.Price != nil {
		id := item.Price.PublicID
		priceID = &id
	}
	buyer, err := BuyerPrice(item.Price)
	if err != nil {
		return billing.SubscriptionItem{}, err
	}
	out := billing.SubscriptionItem{
		ID:         billing.SubscriptionItemID(item.ID),
		Position:   item.Position,
		IsPrimary:  item.IsPrimary,
		ProductID:  billing.ProductID(item.ProductID),
		PriceID:    priceID,
		Quantity:   CloneQuantity(item.Quantity),
		RailItemID: item.RailItemID,
		Price:      buyer,
		Product:    item.Product.Summary(),
		CreatedAt:  item.CreatedAt,
		UpdatedAt:  item.UpdatedAt,
	}
	if item.PendingEffectiveAt != nil && item.PendingAt != nil {
		sc := &billing.ScheduledItemChange{
			Quantity:    CloneQuantity(item.PendingQuantity),
			Remove:      item.PendingRemove,
			EffectiveAt: *item.PendingEffectiveAt,
			CreatedAt:   *item.PendingAt,
		}
		if item.ScheduledPrice != nil {
			id := item.ScheduledPrice.PublicID
			sc.PriceID = &id
			if sc.Price, err = BuyerPrice(item.ScheduledPrice); err != nil {
				return billing.SubscriptionItem{}, err
			}
		}
		if item.ScheduledProduct != nil {
			sc.Product = item.ScheduledProduct.Summary()
		}
		out.ScheduledChange = sc
	}
	return out, nil
}

// TermsOf is what sub bills each cycle: its provider terms on its price, else
// price's for its seats; nil when neither states them (no price, or one
// without a cycle). MonthlyAmount counts as mrrhistory.TermsMRR does.
func TermsOf(sub *models.Subscription, price *models.Price) (*billing.SubscriptionTerms, error) {
	var money moneyutil.Wire
	seats := 1
	if sub.Quantity != nil && *sub.Quantity > 1 {
		seats = *sub.Quantity
	}
	var out billing.SubscriptionTerms
	var perSeat int64
	switch t := sub.ProviderTerms; {
	case t != nil && t.PriceID == sub.PriceID:
		out = billing.SubscriptionTerms{Amount: money.Amount(t.Amount, t.Currency), Currency: catalog.Currency(t.Currency), IntervalMonths: positive(&t.Months), IntervalHours: positive(&t.Hours), Source: billing.SubscriptionTermsProvider}
		perSeat = mrrhistory.PerSeat(t.Amount, int64(seats))
	case price != nil:
		out = billing.SubscriptionTerms{Amount: money.Amount(price.Amount*int64(seats), price.Currency), Currency: catalog.Currency(price.Currency), IntervalMonths: positive(price.ProviderBillingMonths()), IntervalHours: positive(price.ProviderBillingInterval()), Source: billing.SubscriptionTermsPrice}
		perSeat = price.Amount
	default:
		return nil, nil
	}
	if out.IntervalMonths != nil {
		out.IntervalHours = nil
	}
	if out.IntervalMonths == nil && out.IntervalHours == nil {
		return nil, nil
	}
	out.MonthlyAmount = money.Amount(monthly(perSeat, out.IntervalMonths, out.IntervalHours)*int64(seats), string(out.Currency))
	return &out, money.Err
}

// monthly is amount per cycle over a month (mrrhistory.Monthly).
func monthly(amount int64, months, hours *int) int64 {
	return mrrhistory.Monthly(amount, int32Ptr(months), int32Ptr(hours))
}

func int32Ptr(v *int) *int32 {
	if v == nil {
		return nil
	}
	n := int32(*v) // #nosec G115 -- cycles are bounded by their CHECKs
	return &n
}

// positive is v when it is above zero.
func positive(v *int) *int {
	if v == nil || *v <= 0 {
		return nil
	}
	n := *v
	return &n
}

// BuyerPrice is p as its customer sees it, without provider identifiers;
// nil for none.
func BuyerPrice(p *models.Price) (*billing.Price, error) {
	if p == nil {
		return nil, nil
	}
	v, err := p.View(currency.Registry{})
	if err != nil {
		return nil, err
	}
	if v.Provider != nil {
		v.Provider = &billing.PriceProvider{PSP: v.Provider.PSP, PSPID: v.Provider.PSPID, Rail: v.Provider.Rail, IDs: map[string]string{}, SyncStatus: billing.SyncStatusUnknown, Drift: []billing.DriftField{}}
	}
	v.SolanaPlan = nil
	return &v, nil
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
