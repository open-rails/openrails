package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/modules/discounts"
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
	customerDiscountMutationErrors = withCustomer(
		billing.CodeDiscountInvalid,
		billing.CodeDiscountExpired,
		billing.CodeDiscountExhausted,
		billing.CodeDiscountNotApplicable,
		billing.CodeInvalidParam,
		billing.CodeResourceConflict,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
	customerDiscountReadErrors = withCustomer(
		billing.CodeInvalidCursor,
		billing.CodeInvalidParam,
		billing.CodeInvalidQuery,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
	myDiscountClaimErrors = codes(
		billing.CodeDiscountInvalid,
		billing.CodeDiscountExpired,
		billing.CodeDiscountExhausted,
		billing.CodeDiscountNotApplicable,
		billing.CodeInvalidParam,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
)

// discountRoutes manages reusable merchant discounts, customer-facing promo
// codes, customer-attached discounts, and customer claim-on-click offers.
var discountRoutes = []Route{
	{Method: POST, Path: "/v1/discounts", Group: CatalogAdmin, Level: LevelUpdate, Auth: AuthMerchant, Name: "CreateDiscount",
		Doc:     "CreateDiscount creates a reusable percentage, fixed-amount, or free-shipping discount with immutable financial terms.",
		Request: billing.CreateDiscountParams{}, Responses: []Reply{{201, billing.Discount{}}},
		Errors: discountMutationErrors, Handler: h(handlers.CreateDiscount), Service: (*discounts.Service).CreateDiscount},
	{Method: GET, Path: "/v1/discounts", Group: CatalogAdmin, Level: LevelRead, Auth: AuthMerchant, Name: "ListDiscounts",
		Doc:   "ListDiscounts lists the merchant's discounts, newest first.",
		Query: billing.DiscountListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Discount]{}}},
		Errors: discountReadErrors, Handler: h(handlers.ListDiscounts), Service: (*discounts.Service).ListDiscounts},
	{Method: GET, Path: "/v1/discounts/{id}", Group: CatalogAdmin, Level: LevelRead, Auth: AuthMerchant, Name: "GetDiscount",
		Doc:       "GetDiscount reads one reusable discount.",
		Responses: []Reply{{200, billing.Discount{}}},
		Errors:    discountReadErrors, Handler: h(handlers.GetDiscount), Service: (*discounts.Service).GetDiscount},
	{Method: PATCH, Path: "/v1/discounts/{id}", Group: CatalogAdmin, Level: LevelUpdate, Auth: AuthMerchant, Name: "UpdateDiscount",
		Doc:     "UpdateDiscount updates a discount's mutable operational fields (name, caps, redeem_by) or archives it; financial terms are immutable.",
		Request: billing.UpdateDiscountParams{}, Responses: []Reply{{200, billing.Discount{}}},
		Errors: discountMutationErrors, Handler: h(handlers.UpdateDiscount), Service: (*discounts.Service).UpdateDiscount},
	{Method: POST, Path: "/v1/discount-codes", Group: CatalogAdmin, Level: LevelUpdate, Auth: AuthMerchant, Name: "CreateDiscountCode",
		Doc:     "CreateDiscountCode creates a customer-facing promo code pointing to an active discount.",
		Request: billing.CreateDiscountCodeParams{}, Responses: []Reply{{201, billing.DiscountCode{}}},
		Errors: discountMutationErrors, Handler: h(handlers.CreateDiscountCode), Service: (*discounts.Service).CreateDiscountCode},
	{Method: GET, Path: "/v1/discount-codes", Group: CatalogAdmin, Level: LevelRead, Auth: AuthMerchant, Name: "ListDiscountCodes",
		Doc:   "ListDiscountCodes lists the merchant's customer-facing promo codes, newest first.",
		Query: billing.DiscountCodeListParams{}, Responses: []Reply{{200, billing.ListPage[billing.DiscountCode]{}}},
		Errors: discountReadErrors, Handler: h(handlers.ListDiscountCodes), Service: (*discounts.Service).ListDiscountCodes},
	{Method: GET, Path: "/v1/discount-codes/{id}", Group: CatalogAdmin, Level: LevelRead, Auth: AuthMerchant, Name: "GetDiscountCode",
		Doc:       "GetDiscountCode reads one customer-facing promo code.",
		Responses: []Reply{{200, billing.DiscountCode{}}},
		Errors:    discountReadErrors, Handler: h(handlers.GetDiscountCode), Service: (*discounts.Service).GetDiscountCode},
	{Method: PATCH, Path: "/v1/discount-codes/{id}", Group: CatalogAdmin, Level: LevelUpdate, Auth: AuthMerchant, Name: "UpdateDiscountCode",
		Doc:     "UpdateDiscountCode updates a promo code's status, redemption caps, or expiration timestamp.",
		Request: billing.UpdateDiscountCodeParams{}, Responses: []Reply{{200, billing.DiscountCode{}}},
		Errors: discountMutationErrors, Handler: h(handlers.UpdateDiscountCode), Service: (*discounts.Service).UpdateDiscountCode},
	{Method: POST, Path: "/v1/customers/{customer_id}/discounts", Group: Admin, Level: LevelUpdate, Auth: AuthMerchant, Name: "CreateCustomerDiscount",
		Doc:     "CreateCustomerDiscount attaches an active discount (or claims an offer code) onto a customer for automatic application on their next eligible checkout.",
		Request: billing.CreateCustomerDiscountParams{}, Responses: []Reply{{200, billing.CustomerDiscount{}}, {201, billing.CustomerDiscount{}}},
		Errors: customerDiscountMutationErrors, Handler: h(handlers.CreateCustomerDiscount), Service: (*discounts.Service).AttachCustomerDiscount},
	{Method: GET, Path: "/v1/customers/{customer_id}/discounts", Group: Admin, Level: LevelRead, Auth: AuthMerchant, Name: "ListCustomerDiscounts",
		Doc:   "ListCustomerDiscounts lists a customer's attached discounts, newest first.",
		Query: billing.CustomerDiscountListParams{}, Responses: []Reply{{200, billing.ListPage[billing.CustomerDiscount]{}}},
		Errors: customerDiscountReadErrors, Handler: h(handlers.ListCustomerDiscounts), Service: (*discounts.Service).ListCustomerDiscounts},
	{Method: DELETE, Path: "/v1/customers/{customer_id}/discounts/{attachment_id}", Group: Admin, Level: LevelUpdate, Auth: AuthMerchant, Name: "RevokeCustomerDiscount",
		Doc:       "RevokeCustomerDiscount revokes an active customer-attached discount.",
		Responses: []Reply{{200, billing.DeleteResult{}}},
		Errors:    customerDiscountMutationErrors, Handler: h(handlers.RevokeCustomerDiscount), Service: (*discounts.Service).RevokeCustomerDiscount},
	{Method: POST, Path: "/v1/me/discounts/claim", Group: Customer, Auth: AuthCustomer, MappedAllowed: true,
		Doc:     "Claims a campaign offer code onto the signed-in customer's account for automatic application on their next eligible checkout.",
		Request: billing.ClaimDiscountParams{}, Responses: []Reply{{200, billing.CustomerDiscount{}}, {201, billing.CustomerDiscount{}}},
		Errors: myDiscountClaimErrors, Handler: h(handlers.ClaimMyDiscount)},
	{Method: GET, Path: "/v1/me/discounts", Group: Customer, Auth: AuthCustomer, MappedAllowed: true,
		Doc:   "Lists the signed-in customer's attached discounts, newest first.",
		Query: billing.CustomerDiscountListParams{}, Responses: []Reply{{200, billing.ListPage[billing.CustomerDiscount]{}}},
		Errors: discountReadErrors, Handler: h(handlers.ListMyDiscounts)},
}
