package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/middleware"
	"github.com/open-rails/openrails/internal/service"
)

// customersRoutes is the merchant's customers: the record with its contact,
// settings and money, and its settings write.
var customersRoutes = []Route{
	{Method: GET, Path: "/v1/customers", Group: Admin, Auth: AuthMerchant, Name: "ListCustomers", Level: LevelRead,
		Doc:   "ListCustomers lists the merchant's customers, newest first.",
		Query: billing.CustomerListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Customer]{}}},
		Errors: codes("invalid_cursor", "invalid_param", "service_unavailable"), Handler: h(handlers.ListCustomers), Service: (*service.Service).ListCustomers},
	{Method: GET, Path: "/v1/customers/expiring-cards", Group: Admin, Auth: AuthMerchant, Name: "ListExpiringCards", Level: LevelRead,
		Doc: "ListExpiringCards lists active and past-due non-canceling subscriptions whose saved card is already expired " +
			"or expires within 60 days, earliest expiry first, alongside merchant-wide summary totals.",
		Query: billing.ExpiringCardListParams{}, Responses: []Reply{{200, billing.ExpiringCardsResponse{}}},
		Errors: codes("invalid_cursor", "invalid_param", "invalid_query", "service_unavailable"), Handler: h(handlers.ListExpiringCards)},
	{Method: GET, Path: "/v1/customers/{customer_id}", Group: Admin, Auth: AuthMerchant, Name: "GetCustomer", Level: LevelRead,
		Doc: "GetCustomer reads one customer: its key, its contact, its settings, its default card, and per currency its " +
			"balance and payment summary.",
		Responses: []Reply{{200, billing.Customer{}}}, Errors: withCustomer("resource_not_found", "service_unavailable"), Handler: h(handlers.GetCustomer), Service: (*service.Service).GetCustomer},
	{Method: GET, Path: "/v1/customers/{customer_id}/changes", Group: Admin, Auth: AuthMerchant, Name: "ListCustomerChanges", Level: LevelRead,
		Doc: "ListCustomerChanges lists the changes of one customer's own credit and collection terms, limits and usage " +
			"suspension, newest first: who made each, why, and each field before and after.",
		Query: billing.PageRequest{}, Responses: []Reply{{200, billing.ListPage[billing.LogEntry]{}}},
		Errors: withCustomer("invalid_cursor", "invalid_param", "invalid_query", "service_unavailable"), Handler: h(handlers.ListCustomerChanges)},
	{Method: PATCH, Path: "/v1/customers/{customer_id}", Group: Admin, Auth: AuthMerchant, Name: "UpdateCustomer", Level: LevelUpdate, Limit: middleware.AdminOperationGrant,
		Doc: "UpdateCustomer changes one customer's key and settings, only the fields params names, and returns its ID, " +
			"key and saved settings; a customer not billed yet is created. A change of a credit limit, collection term, " +
			"limit or the usage suspension needs a reason, which its changes record with who made it. Its authority is the " +
			"route's permission; no recent sign-in is asked for.",
		Request: billing.UpdateCustomerParams{}, Responses: []Reply{{200, billing.CustomerSettingsResult{}}},
		Errors: withCustomer("currency_unsupported", "customer_key_taken", "invalid_param", billing.CodeResourceNotFound, "service_unavailable"), Handler: h(handlers.UpdateCustomer), Service: (*service.Service).UpdateCustomer},
	{Method: POST, Path: "/v1/customers", Group: Admin, Auth: AuthMerchant, Name: "CreateCustomer", Level: LevelUpdate,
		Doc:     "CreateCustomer makes one customer OpenRails has not billed yet and returns its customer record. Ensuring one again returns the existing customer.",
		Request: billing.CreateCustomerParams{}, Responses: []Reply{{201, billing.Customer{}}}, Errors: codes("invalid_param", "invalid_query", "service_unavailable"), Handler: h(handlers.CreateCustomer), Service: (*service.Service).CreateCustomer},
	{Method: POST, Path: "/v1/customers/batch", Group: Admin, Auth: AuthMerchant, Name: "EnsureCustomers", Level: LevelUpdate,
		Doc:     "EnsureCustomers makes the customers the body names that OpenRails has not billed yet, so they are listed and read like any other. Ensuring one again changes nothing.",
		Request: billing.EnsureCustomersParams{}, Responses: []Reply{{200, billing.EnsureCustomersResult{}}}, Errors: codes("invalid_param", "invalid_query"), Handler: h(handlers.EnsureCustomers), Service: (*service.Service).EnsureCustomers},
	{Method: DELETE, Path: "/v1/customers/{customer_id}", Group: Admin, Auth: AuthMerchant, Name: "DeleteCustomer", Level: LevelUpdate,
		Doc:     "DeleteCustomer is the customer's account deletion: each live subscription is canceled as an account deletion, access ending now, then its personal data is erased (its contact, its key, message log, notification facts, checkouts' attribution and what its usage carried). Its billing stays. An optional body supplies verified customer emails to match otherwise unmatched import records, even when the merchant has no customer row. Returns 202 while the erasure is held and 200 when the core scrub is complete.",
		Request: billing.DeleteCustomerParams{}, Responses: []Reply{{200, billing.CustomerErasureResult{}}, {202, billing.CustomerErasureResult{}}}, Errors: withCustomer("cancel_unsupported_on_rail", "invalid_param", "payment_in_progress", "resource_conflict", "resource_not_found", "service_unavailable", "subscription_not_active"), Handler: h(handlers.DeleteCustomer), Service: (*service.Service).DeleteCustomer},
	{Method: GET, Path: "/v1/shared-cards", Group: Admin, Auth: AuthMerchant, Name: "ListSharedCards", Level: LevelRead,
		Doc: "ListSharedCards lists the cards two or more customers hold, each with a live subscription, newest shared " +
			"subscription first: one card by its fingerprint, else by its brand, last four and expiry. It is a view of " +
			"accounts that may be one person's, not a finding: nothing is raised.",
		Query: billing.SharedCardListParams{}, Responses: []Reply{{200, billing.ListPage[billing.SharedCard]{}}},
		Errors: codes("invalid_cursor", "invalid_param", "invalid_query", "service_unavailable"), Handler: h(handlers.ListSharedCards)},
}
