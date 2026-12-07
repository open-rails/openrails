package checkout

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// SubscriptionChangeOptions lists the prices the customer's subscription can
// change to now: the other products of its tier group, each with the change's
// preview. A target the change would refuse is left out, so a page never
// re-derives the tier rules; a subscription that cannot change at all answers
// why. Staff pass the subscription's customer as user, and every preview is
// then a staff change: one that waits for the next renewal.
func (s *Collector) SubscriptionChangeOptions(ctx context.Context, subscriptionID uuid.UUID, user *CustomerIdentity, staff bool) ([]billing.SubscriptionChangeOption, error) {
	if s == nil || s.deps == nil || s.deps.subscriptions == nil || s.deps.products == nil || s.deps.prices == nil {
		return nil, errors.New("subscription change services unavailable")
	}
	sub, err := s.deps.subscriptions.GetByID(ctx, subscriptionID)
	if customer, _ := billing.ParseCustomerID(user.ID); err != nil || customer.IsZero() || sub.CustomerID != customer.UUID() {
		return nil, &TierChangeError{Code: billing.CodeResourceNotFound, Param: "subscription", Message: "subscription not found"}
	}
	if err := validateTierChangeSubscriptionStatus(sub); err != nil {
		return nil, err
	}
	if err := s.refuseTierChangeInFlight(ctx, sub); err != nil {
		return nil, err
	}
	current, err := s.deps.products.GetByID(ctx, sub.ProductID)
	if err != nil {
		return nil, err
	}
	if current.TierGroup == nil || strings.TrimSpace(*current.TierGroup) == "" {
		return []billing.SubscriptionChangeOption{}, nil
	}
	live := false
	products, err := s.deps.products.List(ctx, catalog.ProductFilter{TierGroup: *current.TierGroup, Archived: &live}, billing.PageRequest{Limit: 100})
	if err != nil {
		return nil, err
	}
	others := make([]uuid.UUID, 0, len(products.Items))
	for _, product := range products.Items {
		if product.ID != current.ID {
			others = append(others, product.ID)
		}
	}
	prices, err := s.deps.prices.CurrentByProducts(ctx, others)
	if err != nil {
		return nil, err
	}
	type option struct {
		billing.SubscriptionChangeOption
		amount int64
	}
	var options []option
	for _, product := range products.Items {
		for _, price := range prices[product.ID] {
			if price.Metered != nil {
				continue
			}
			req := &SubscriptionChangeRequest{SubscriptionID: sub.ID, PriceID: price.PublicID.String(), Staff: staff}
			// A seat count the target can't take previews its fewest seats:
			// the change can still pick a count it allows.
			if bounds := price.Quantity; bounds != nil && sub.Quantity != nil && !bounds.Allows(*sub.Quantity) {
				fewest := bounds.Min
				req.Quantity = &fewest
			}
			preview, err := s.PreviewSubscriptionChange(ctx, req, user)
			if isChangeRefusal(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			buyer, err := subscriptions.BuyerPrice(price)
			if err != nil {
				return nil, err
			}
			options = append(options, option{billing.SubscriptionChangeOption{Product: *product.Summary(), Price: *buyer, Preview: *preview}, price.Amount})
		}
	}
	sort.SliceStable(options, func(i, j int) bool {
		if options[i].Product.TierRank != options[j].Product.TierRank {
			return options[i].Product.TierRank < options[j].Product.TierRank
		}
		return options[i].amount < options[j].amount
	})
	out := make([]billing.SubscriptionChangeOption, len(options))
	for i, o := range options {
		out[i] = o.SubscriptionChangeOption
	}
	return out, nil
}

// isChangeRefusal reports whether err refuses one change target rather than
// failing the request.
func isChangeRefusal(err error) bool {
	if err == nil {
		return false
	}
	var coded *TierChangeError
	var inFlight *TierChangeInFlightError
	var refusal *apperr.Error
	switch {
	case errors.As(err, &coded), errors.As(err, &inFlight):
		return true
	case errors.Is(err, ErrTierChangePending), errors.Is(err, ErrTierChangeSameProduct),
		errors.Is(err, ErrTierChangeDifferentGroup), errors.Is(err, subscriptions.ErrPriceCurrencyMismatch):
		return true
	case errors.As(err, &refusal):
		return refusal.Status < 500
	}
	return false
}
