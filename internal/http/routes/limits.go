package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/middleware"
)

// limitErrors are the codes of a limit declaration.
var limitErrors = []billing.ErrorCode{billing.CodeLimitNotFound, billing.CodeAllowanceResetMismatch, "catalog_managed_by_file", "catalog_revision_conflict", "invalid_param", "resource_conflict", "revision_mismatch"}

// limitsRoutes is usage limits: the catalog's declarations, where a customer
// stands on each, exact consumptions of metered entitlements, a gate's usage
// sync, and staff refilling an entitlement. A customer holds a limit while
// granted its key: by every customer's or its trust tier's grant, or a
// product.
var limitsRoutes = []Route{
	{Method: GET, Path: "/v1/catalog/limits", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ListLimits", Level: LevelRead,
		Doc:   "ListLimits returns one page of the merchant's limits, by key.",
		Query: billing.PageRequest{}, Responses: []Reply{{200, billing.ListPage[billing.Limit]{}}}, Errors: codes("invalid_cursor"), Handler: h(handlers.ListLimits)},
	{Method: GET, Path: "/v1/catalog/limits/{key}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "GetLimit", Level: LevelRead,
		Doc:       "GetLimit reads one metered limit.",
		Responses: []Reply{{200, billing.Limit{}}}, Errors: codes(billing.CodeLimitNotFound), Handler: h(handlers.GetLimit)},
	{Method: PUT, Path: "/v1/catalog/limits/{key}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "SetLimit", Level: LevelUpdate,
		Doc: "SetLimit declares the limit under key whole, creating it or changing it. Metered entitlements on one " +
			"meter share a reset (allowance_reset_mismatch); one with balances keeps its meter, unit and reset, a " +
			"session's length aside (resource_conflict), and its balances settle under a new capacity at their next read or spend.",
		Request: billing.SetLimitParams{}, Responses: []Reply{{200, billing.Limit{}}}, Errors: codes(limitErrors...), Handler: h(handlers.SetLimit)},

	{Method: GET, Path: "/v1/app/limits", Group: App, Auth: AuthApplication, Permission: needUsageRead, Name: "ListCustomerLimits",
		Doc: "ListCustomerLimits is where params.CustomerID stands on each of its lines in its current window, " +
			"then a balance line per currency, in one page: on each named meter the metered entitlement that " +
			"applies (the largest the customer holds) and the largest rate limit of each reset, and each " +
			"rated-spend limit it holds.",
		Query: billing.CustomerLimitListParams{}, Responses: []Reply{{200, billing.ListPage[billing.CustomerLimit]{}}}, Errors: withCustomer(), Handler: h(handlers.ListCustomerLimits)},
	{Method: GET, Path: "/v1/me/limits", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.ListPage[billing.CustomerLimit]{}}}, Handler: h(handlers.ListMyLimits)},
	{Method: POST, Path: "/v1/app/consumptions", Group: App, Auth: AuthApplication, Permission: needUsage, Name: "Consume", IdempotencyKey: true,
		Doc: "Consume decides a strict admission (params.Strict): params.Usage takes its units of each meter " +
			"reading its event type from params.CustomerID's metered entitlement balances and rate limits exactly, " +
			"under the customer's lock, all or none. " +
			"It answers what it took and the customer's lines on those meters after it. A line the units do not fit " +
			"is refused limit_reached with its reset, and a customer holding no limit on them allowance_not_granted, " +
			"as the consumption's Refusal: nothing is taken. idempotencyKey (a Gate sends the request id) is " +
			"required: a retry with it for the customer answers the same consumption; with other units it is " +
			"idempotency_key_reused. A meter a metered price prices is refused meter_priced. Reverse the " +
			"consumption if the action fails.",
		Request: billing.AdmitParams{}, Responses: []Reply{{201, billing.Consumption{}}, {200, billing.Consumption{}}},
		Errors: withCustomer("idempotency_key_required", "idempotency_key_reused", "invalid_param", billing.CodeMeterPriced), Handler: h(handlers.Consume)},
	{Method: POST, Path: "/v1/app/consumptions/{id}/reverse", Group: App, Auth: AuthApplication, Permission: needUsage, Name: "ReverseConsumption",
		Doc: "ReverseConsumption reverses a consumption when the action it admitted failed: its units go back " +
			"to each balance whose window they were taken in still lasts. Reversing it again answers it reversed. " +
			"The reversal commits whatever happens next: its Limits are empty when the lines cannot be read.",
		Responses: []Reply{{200, billing.Consumption{}}}, Errors: codes("invalid_param", billing.CodeConsumptionNotFound), Handler: h(handlers.ReverseConsumption)},
	{Method: POST, Path: "/v1/app/usage/sync", EventStore: true, Group: App, Auth: AuthApplication, Permission: needUsage, Name: "SyncUsage",
		Doc: "SyncUsage syncs one gate's usage stream, the protocol under Gate (hosts call NewGate; batch reporters " +
			"call CreateUsageEvents). A sync carries usage events (billing.UsageEvent), its gate's usage holds (what it " +
			"has had open across a sync) and the customers whose views it asks for; it takes all of its events or none, " +
			"and answers the events it refused by index (an event sent again, by either path, counts once per customer and " +
			"is answered as its first copy was; a resend marked so finds those copies), each view (where the customer stands on " +
			"its limits, reserving nothing), the limit set of each invoker's attributes, the pricing a gate " +
			"costs requests with, and how many of the merchant's streams are live. The first sync under a new " +
			"StreamID creates the stream. Usage posts to the balance at the end of its pricing period, and before " +
			"any other movement of the customer's balance.",
		Request: billing.SyncUsageParams{}, Responses: []Reply{{200, billing.SyncUsageResult{}}},
		Errors: codes("currency_unsupported", "customer_not_found", "invalid_param", "resource_conflict", billing.CodeUsageStreamNotFound, billing.CodeServiceUnavailable, billing.CodeUsageNotPriced, billing.CodeUsageValueMissing, billing.CodeUsageExpired), Handler: h(handlers.SyncUsage)},
	{Method: POST, Path: "/v1/admin/customers/{customer_id}/limit-resets", Group: Admin, Auth: AuthMerchant, Name: "ResetCustomerLimit", Level: LevelUpdate, Limit: middleware.AdminOperationGrant,
		Doc:     "ResetCustomerLimit refills the customer's metered entitlement on the limit's meter now: to its capacity, or with rollover by one refill; a first-use, session or lifetime window restarts now. It answers the line of the entitlement that applies there. Live holds remain. A repeated SourceID returns the current standing without refilling again. params.Reason is why; the staff action audit records it with who asked.",
		Request: billing.ResetCustomerLimitParams{}, Responses: []Reply{{200, billing.CustomerLimit{}}}, Errors: withCustomer("idempotency_key_reused", "invalid_param", billing.CodeLimitNotFound, billing.CodeAllowanceNotGranted), Handler: h(handlers.ResetCustomerLimit)},
}
