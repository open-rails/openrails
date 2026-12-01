package subscriptions

import (
	"math/big"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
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
	out := billing.Subscription{
		CollectionPolicy: string(sub.CollectionPolicy), Dunning: dunning, DeletionScheduledAt: sub.DeletionScheduledAt,
		ID: billing.SubscriptionID(sub.ID), CustomerID: billing.CustomerID(sub.CustomerID), ProductID: billing.ProductID(sub.ProductID), PriceID: priceID,
		Quantity: CloneQuantity(sub.Quantity),
		PSPID:    billing.PSPID(sub.PspID), Rail: billing.Rail(sub.Rail), RailSubscriptionID: normalize.OptionalString(sub.RailSubscriptionID), Status: billing.SubscriptionStatus(sub.Status),
		StartedAt: sub.StartedAt, EndedAt: sub.EndedAt, CurrentPeriodStartsAt: sub.CurrentPeriodStartsAt, CurrentPeriodEndsAt: sub.CurrentPeriodEndsAt,
		CanceledAt: sub.CanceledAt, CancelFeedback: sub.CancelFeedback, CreatedAt: sub.CreatedAt, UpdatedAt: sub.UpdatedAt,
		PaymentMethodID: (*billing.PaymentMethodID)(sub.PaymentMethodID),
		Resumable:       Resumable(sub, now), CancelScheduled: CancelScheduled(sub, now), CancelMode: string(CancelModeFor(sub, now)),
		CancelPortalURL: CancelPortalURL(sub, now),
		Price:           BuyerPrice(price), Product: sub.Product.Summary(), Card: subscriptionCardView(sub.PaymentMethod),
	}
	out.ScheduledChange = sub.ScheduledChange.View()
	out.State = StateOf(sub, now)
	terms := price
	if sub.Price != nil {
		terms = sub.Price
	}
	out.Terms = TermsOf(sub, terms)
	if sub.CancelType != nil {
		v := billing.CancelType(*sub.CancelType)
		out.CancelType = &v
	}
	if sub.UnverifiedReason != nil {
		v := billing.UnverifiedReason(*sub.UnverifiedReason)
		out.UnverifiedReason = &v
	}
	return out
}

// TermsOf is what sub bills each cycle: its provider's stated terms, else
// price's for its seats; nil when neither states them (no price, or one
// without a cycle). MonthlyAmount counts as billing.terms_mrr does.
func TermsOf(sub *models.Subscription, price *models.Price) *billing.SubscriptionTerms {
	seats := 1
	if sub.Quantity != nil && *sub.Quantity > 1 {
		seats = *sub.Quantity
	}
	var out billing.SubscriptionTerms
	var perSeat int64
	switch t := sub.ProviderTerms; {
	case t != nil:
		out = billing.SubscriptionTerms{Amount: t.Amount, Currency: catalog.Currency(t.Currency), IntervalMonths: positive(t.IntervalMonths), IntervalHours: positive(t.IntervalHours), Source: billing.SubscriptionTermsProvider}
		perSeat = rounded(big.NewRat(t.Amount, int64(seats)))
	case price != nil:
		out = billing.SubscriptionTerms{Amount: price.Amount * int64(seats), Currency: catalog.Currency(price.Currency), IntervalMonths: positive(price.ProviderBillingMonths()), IntervalHours: positive(price.ProviderBillingInterval()), Source: billing.SubscriptionTermsPrice}
		perSeat = price.Amount
	default:
		return nil
	}
	if out.IntervalMonths != nil {
		out.IntervalHours = nil
	}
	if out.IntervalMonths == nil && out.IntervalHours == nil {
		return nil
	}
	out.MonthlyAmount = monthly(perSeat, out.IntervalMonths, out.IntervalHours) * int64(seats)
	return &out
}

// monthly is amount per cycle over a month, as billing.price_mrr counts it:
// per calendar month (720, 2160, 4320 and 8760 hours are 1, 3, 6 and 12),
// a week 52/12 to a month, other hours 730.485 to a month.
func monthly(amount int64, months, hours *int) int64 {
	var m int
	if months != nil {
		m = *months
	} else {
		m = map[int]int{720: 1, 2160: 3, 4320: 6, 8760: 12}[*hours]
	}
	switch {
	case m > 0:
		return rounded(big.NewRat(amount, int64(m)))
	case *hours == 168:
		return rounded(new(big.Rat).Mul(big.NewRat(amount, 1), big.NewRat(52, 12)))
	default:
		return rounded(new(big.Rat).Mul(big.NewRat(amount, 1), big.NewRat(730485, int64(*hours)*1000)))
	}
}

// rounded is r to the nearest integer, a half away from zero (numeric round).
func rounded(r *big.Rat) int64 {
	num, den := new(big.Int).Set(r.Num()), r.Denom()
	neg := num.Sign() < 0
	num.Abs(num)
	q, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	if rem.Lsh(rem, 1).Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	if neg {
		q.Neg(q)
	}
	return q.Int64()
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
