package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
)

var (
	discountMutationErrors = codes(
		billing.CodeDiscountInvalid,
		billing.CodeDiscountCodeAlreadyExists,
		billing.CodeInvalidParam,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
	discountReadErrors = codes(
		billing.CodeInvalidCursor,
		billing.CodeInvalidParam,
		billing.CodeInvalidQuery,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
)

// discountRoutes manages reusable merchant discounts and customer-facing promo
// codes.
var discountRoutes = []Route{
	{Method: POST, Path: "/v1/discounts", Group: CatalogAdmin, Level: LevelUpdate, Auth: AuthMerchant, Name: "CreateDiscount",
		Doc:     "CreateDiscount creates a reusable percentage or fixed-amount discount with immutable financial terms.",
		Request: billing.CreateDiscountParams{}, Responses: []Reply{{201, billing.Discount{}}},
		Errors: discountMutationErrors, Handler: h(handlers.CreateDiscount)},
	{Method: GET, Path: "/v1/discounts", Group: CatalogAdmin, Level: LevelRead, Auth: AuthMerchant, Name: "ListDiscounts",
		Doc:   "ListDiscounts lists the merchant's discounts, newest first.",
		Query: billing.DiscountListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Discount]{}}},
		Errors: discountReadErrors, Handler: h(handlers.ListDiscounts)},
	{Method: GET, Path: "/v1/discounts/{id}", Group: CatalogAdmin, Level: LevelRead, Auth: AuthMerchant, Name: "GetDiscount",
		Doc:       "GetDiscount reads one reusable discount.",
		Responses: []Reply{{200, billing.Discount{}}},
		Errors:    discountReadErrors, Handler: h(handlers.GetDiscount)},
	{Method: PATCH, Path: "/v1/discounts/{id}", Group: CatalogAdmin, Level: LevelUpdate, Auth: AuthMerchant, Name: "UpdateDiscount",
		Doc:     "UpdateDiscount updates a discount's mutable operational fields (name, caps, redeem_by) or archives it; financial terms are immutable.",
		Request: billing.UpdateDiscountParams{}, Responses: []Reply{{200, billing.Discount{}}},
		Errors: discountMutationErrors, Handler: h(handlers.UpdateDiscount)},
	{Method: POST, Path: "/v1/discount-codes", Group: CatalogAdmin, Level: LevelUpdate, Auth: AuthMerchant, Name: "CreateDiscountCode",
		Doc:     "CreateDiscountCode creates a customer-facing promo code pointing to an active discount.",
		Request: billing.CreateDiscountCodeParams{}, Responses: []Reply{{201, billing.DiscountCode{}}},
		Errors: discountMutationErrors, Handler: h(handlers.CreateDiscountCode)},
	{Method: GET, Path: "/v1/discount-codes", Group: CatalogAdmin, Level: LevelRead, Auth: AuthMerchant, Name: "ListDiscountCodes",
		Doc:   "ListDiscountCodes lists the merchant's customer-facing promo codes, newest first.",
		Query: billing.DiscountCodeListParams{}, Responses: []Reply{{200, billing.ListPage[billing.DiscountCode]{}}},
		Errors: discountReadErrors, Handler: h(handlers.ListDiscountCodes)},
	{Method: GET, Path: "/v1/discount-codes/{id}", Group: CatalogAdmin, Level: LevelRead, Auth: AuthMerchant, Name: "GetDiscountCode",
		Doc:       "GetDiscountCode reads one customer-facing promo code.",
		Responses: []Reply{{200, billing.DiscountCode{}}},
		Errors:    discountReadErrors, Handler: h(handlers.GetDiscountCode)},
	{Method: PATCH, Path: "/v1/discount-codes/{id}", Group: CatalogAdmin, Level: LevelUpdate, Auth: AuthMerchant, Name: "UpdateDiscountCode",
		Doc:     "UpdateDiscountCode updates a promo code's status, redemption caps, or expiration timestamp.",
		Request: billing.UpdateDiscountCodeParams{}, Responses: []Reply{{200, billing.DiscountCode{}}},
		Errors: discountMutationErrors, Handler: h(handlers.UpdateDiscountCode)},
}
