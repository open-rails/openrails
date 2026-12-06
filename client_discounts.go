package openrails

import (
	"context"
	"iter"

	"github.com/open-rails/openrails/billing"
)

// Discounts manages reusable discounts and customer-facing promo codes.
type Discounts struct{ c *Client }

// Discounts is the handle's discount and promo code operations.
func (c *Client) Discounts() Discounts { return Discounts{c} }

// Create creates a reusable discount with immutable financial terms.
func (g Discounts) Create(ctx context.Context, params billing.CreateDiscountParams) (*billing.Discount, error) {
	return call[*billing.Discount](ctx, g.c, "POST /v1/discounts", nil, "", params)
}

// Get reads one reusable discount.
func (g Discounts) Get(ctx context.Context, id billing.DiscountID) (*billing.Discount, error) {
	return call[*billing.Discount](ctx, g.c, "GET /v1/discounts/{id}", []string{id.String()}, "", nil)
}

// List lists the merchant's discounts, newest first.
func (g Discounts) List(ctx context.Context, params billing.DiscountListParams) iter.Seq2[billing.Discount, error] {
	return paged[billing.DiscountListParams, billing.Discount](ctx, g.c, "GET /v1/discounts", &params, &params.Cursor)
}

// Update updates mutable operational fields on a discount or archives it.
func (g Discounts) Update(ctx context.Context, id billing.DiscountID, params billing.UpdateDiscountParams) (*billing.Discount, error) {
	return call[*billing.Discount](ctx, g.c, "PATCH /v1/discounts/{id}", []string{id.String()}, "", params)
}

// CreateCode creates a customer-facing promo code pointing to an active discount.
func (g Discounts) CreateCode(ctx context.Context, params billing.CreateDiscountCodeParams) (*billing.DiscountCode, error) {
	return call[*billing.DiscountCode](ctx, g.c, "POST /v1/discount-codes", nil, "", params)
}

// GetCode reads one customer-facing promo code.
func (g Discounts) GetCode(ctx context.Context, id billing.DiscountCodeID) (*billing.DiscountCode, error) {
	return call[*billing.DiscountCode](ctx, g.c, "GET /v1/discount-codes/{id}", []string{id.String()}, "", nil)
}

// ListCodes lists customer-facing promo codes, newest first.
func (g Discounts) ListCodes(ctx context.Context, params billing.DiscountCodeListParams) iter.Seq2[billing.DiscountCode, error] {
	return paged[billing.DiscountCodeListParams, billing.DiscountCode](ctx, g.c, "GET /v1/discount-codes", &params, &params.Cursor)
}

// UpdateCode updates a promo code's status, caps, or expiration timestamp.
func (g Discounts) UpdateCode(ctx context.Context, id billing.DiscountCodeID, params billing.UpdateDiscountCodeParams) (*billing.DiscountCode, error) {
	return call[*billing.DiscountCode](ctx, g.c, "PATCH /v1/discount-codes/{id}", []string{id.String()}, "", params)
}
