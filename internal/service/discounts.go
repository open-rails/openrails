package service

import (
	"context"
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

var errDiscountsUnwired = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "discounts unavailable")

func discountCall[T any](s *Service, ctx context.Context, op func(context.Context, *discounts.Service) (T, error)) (T, error) {
	var zero T
	if s.rt.Discounts == nil {
		return zero, errDiscountsUnwired
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return zero, err
	}
	defer release()
	return op(ctx, s.rt.Discounts)
}

// CreateDiscount creates a reusable merchant discount.
func (s *Service) CreateDiscount(ctx context.Context, p billing.CreateDiscountParams) (*billing.Discount, error) {
	return discountCall(s, ctx, func(ctx context.Context, svc *discounts.Service) (*billing.Discount, error) {
		return svc.CreateDiscount(ctx, p)
	})
}

// GetDiscount reads one discount by ID.
func (s *Service) GetDiscount(ctx context.Context, id billing.DiscountID) (*billing.Discount, error) {
	return discountCall(s, ctx, func(ctx context.Context, svc *discounts.Service) (*billing.Discount, error) {
		return svc.GetDiscount(ctx, id)
	})
}

// ListDiscounts lists the merchant's discounts newest first.
func (s *Service) ListDiscounts(ctx context.Context, p billing.DiscountListParams) (billing.ListPage[billing.Discount], error) {
	return discountCall(s, ctx, func(ctx context.Context, svc *discounts.Service) (billing.ListPage[billing.Discount], error) {
		return svc.ListDiscounts(ctx, p)
	})
}

// UpdateDiscount updates mutable fields on a discount or archives it.
func (s *Service) UpdateDiscount(ctx context.Context, id billing.DiscountID, p billing.UpdateDiscountParams) (*billing.Discount, error) {
	return discountCall(s, ctx, func(ctx context.Context, svc *discounts.Service) (*billing.Discount, error) {
		return svc.UpdateDiscount(ctx, id, p)
	})
}

// CreateDiscountCode creates a customer-facing promo code for an active discount.
func (s *Service) CreateDiscountCode(ctx context.Context, p billing.CreateDiscountCodeParams) (*billing.DiscountCode, error) {
	return discountCall(s, ctx, func(ctx context.Context, svc *discounts.Service) (*billing.DiscountCode, error) {
		return svc.CreateDiscountCode(ctx, p)
	})
}

// GetDiscountCode reads one promo code by ID.
func (s *Service) GetDiscountCode(ctx context.Context, id billing.DiscountCodeID) (*billing.DiscountCode, error) {
	return discountCall(s, ctx, func(ctx context.Context, svc *discounts.Service) (*billing.DiscountCode, error) {
		return svc.GetDiscountCode(ctx, id)
	})
}

// ListDiscountCodes lists promo codes newest first.
func (s *Service) ListDiscountCodes(ctx context.Context, p billing.DiscountCodeListParams) (billing.ListPage[billing.DiscountCode], error) {
	return discountCall(s, ctx, func(ctx context.Context, svc *discounts.Service) (billing.ListPage[billing.DiscountCode], error) {
		return svc.ListDiscountCodes(ctx, p)
	})
}

// UpdateDiscountCode updates mutable fields on a promo code.
func (s *Service) UpdateDiscountCode(ctx context.Context, id billing.DiscountCodeID, p billing.UpdateDiscountCodeParams) (*billing.DiscountCode, error) {
	return discountCall(s, ctx, func(ctx context.Context, svc *discounts.Service) (*billing.DiscountCode, error) {
		return svc.UpdateDiscountCode(ctx, id, p)
	})
}
