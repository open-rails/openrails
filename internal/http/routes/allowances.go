package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/middleware"
)

// allowanceErrors are the codes of an allowance declaration.
var allowanceErrors = []billing.ErrorCode{billing.CodeAllowanceNotFound, billing.CodeAllowanceBalanceShared, billing.CodeCurrencyUnsupported, "catalog_managed_by_file", "catalog_revision_conflict", "invalid_param", "resource_conflict", "revision_mismatch"}

// allowancesRoutes is allowances, the metered entitlements: the catalog's
// declarations, where a customer stands on each, exact consumptions, a gate's
// usage sync, and staff refilling an allowance. Every customer gets an
// allowance's amount; its levels raise it by trust tier or a held boolean
// entitlement.
var allowancesRoutes = []Route{
	{Method: GET, Path: "/v1/catalog/allowances", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ListAllowances", Level: LevelRead,
		Doc:   "ListAllowances returns one page of the merchant's allowances, by key.",
		Query: billing.PageRequest{}, Responses: []Reply{{200, billing.ListPage[billing.Allowance]{}}}, Errors: codes("invalid_cursor"), Handler: h(handlers.ListAllowances)},
	{Method: GET, Path: "/v1/catalog/allowances/{key}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "GetAllowance", Level: LevelRead,
		Doc:       "GetAllowance reads one allowance.",
		Responses: []Reply{{200, billing.Allowance{}}}, Errors: codes(billing.CodeAllowanceNotFound), Handler: h(handlers.GetAllowance)},
	{Method: PUT, Path: "/v1/catalog/allowances/{key}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "SetAllowance", Level: LevelUpdate,
		Doc: "SetAllowance declares the allowance under key whole, creating it or changing it, its amounts in major units. Two " +
			"allowances that keep a balance never name one meter (allowance_balance_shared); one with balances keeps its meter and usage period, " +
			"a first-use window's length aside (resource_conflict), and its balances settle under a new amount at their next read or spend. " +
			"A credit allowance names a unit the merchant declares (currency_unsupported).",
		Request: billing.SetAllowanceParams{}, Responses: []Reply{{200, billing.Allowance{}}}, Errors: codes(allowanceErrors...), Handler: h(handlers.SetAllowance)},

	{Method: GET, Path: "/v1/app/allowances", Group: App, Auth: AuthApplication, Permission: needUsageRead, Name: "ListCustomerAllowances",
		Doc: "ListCustomerAllowances is where params.CustomerID stands on each of its lines in its current window, " +
			"then a balance line per currency, in one page: each allowance on a named meter or rated spend at the amount " +
			"its levels give the customer (the last level it qualifies for, else the base), one at 0 included: it refuses what it counts.",
		Query: billing.CustomerAllowanceListParams{}, Responses: []Reply{{200, billing.ListPage[billing.CustomerAllowance]{}}}, Errors: withCustomer(), Handler: h(handlers.ListCustomerAllowances)},
	{Method: GET, Path: "/v1/me/allowances", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.ListPage[billing.CustomerAllowance]{}}}, Handler: h(handlers.ListMyAllowances)},
	{Method: POST, Path: "/v1/app/consumptions", Group: App, Auth: AuthApplication, Permission: needUsage, Name: "Consume", IdempotencyKey: true,
		Doc: "Consume decides a strict admission (params.Strict): params.Usage takes its units of each meter " +
			"reading its event type from params.CustomerID's metered entitlement balances and rate allowances exactly, " +
			"under the customer's lock, all or none. " +
			"It answers what it took and the customer's lines on those meters after it. A line the units do not fit " +
			"is refused allowance_exhausted with its reset, and no allowance on them, or one whose amount is 0 for the customer, " +
			"allowance_not_granted, as the consumption's Refusal: nothing is taken. Counters of a day or less decide and take in " +
			"the admission store before the consumption commits; when it cannot answer the request is refused service_unavailable. idempotencyKey (a Gate sends the request id) is " +
			"required: a retry with it for the customer answers the same consumption; with other units it is " +
			"idempotency_key_reused. A meter a metered price prices is refused meter_priced. Reverse the " +
			"consumption if the action fails.",
		Request: billing.AdmitParams{}, Responses: []Reply{{201, billing.Consumption{}}, {200, billing.Consumption{}}},
		Errors: withCustomer("idempotency_key_required", "idempotency_key_reused", "invalid_param", billing.CodeMeterPriced, billing.CodeServiceUnavailable), Handler: h(handlers.Consume)},
	{Method: POST, Path: "/v1/app/consumptions/{id}/reverse", Group: App, Auth: AuthApplication, Permission: needUsage, Name: "ReverseConsumption",
		Doc: "ReverseConsumption reverses a consumption when the action it admitted failed: its units go back " +
			"to each balance whose window they were taken in still lasts, and, once it commits, to each fixed-window counter the take recorded while that window lasts. Reversing it again answers it reversed. " +
			"The reversal commits whatever happens next: its Allowances are empty when the lines cannot be read.",
		Responses: []Reply{{200, billing.Consumption{}}}, Errors: codes("invalid_param", billing.CodeConsumptionNotFound), Handler: h(handlers.ReverseConsumption)},
	{Method: POST, Path: "/v1/app/usage/sync", EventStore: true, Group: App, Auth: AuthApplication, Permission: needUsage, Name: "SyncUsage",
		Doc: "SyncUsage syncs one usage stream, the protocol under Gate (hosts call NewGate). A sync carries the " +
			"stream's usage, numbered within the stream, its gate's usage holds (what it has had open across a sync) and the " +
			"customers whose views it asks for; it settles all the new usage it carries, or none, and answers how far the " +
			"usage settled (a resend of settled usage is matched by stream and number and settles nothing again), each view (where the customer stands on " +
			"its allowances, reserving nothing), the allowance set of each invoker's attributes, the pricing a gate " +
			"costs requests with, and how many of the merchant's streams are live. The first sync under a new " +
			"StreamID creates the stream; a stream answers resends for 61 days after its last sync. Settled usage " +
			"posts to the balance daily, once its day ends in the merchant's accounting zone, and before any other " +
			"movement of the customer's balance.",
		Request: billing.SyncUsageParams{}, Responses: []Reply{{200, billing.SyncUsageResult{}}},
		Errors: codes("currency_unsupported", "invalid_param", "resource_conflict", billing.CodeUsageStreamNotFound, billing.CodeServiceUnavailable, billing.CodeUsageNotPriced, billing.CodeUsageOutOfOrder, billing.CodeUsageExpired), Handler: h(handlers.SyncUsage)},
	{Method: POST, Path: "/v1/admin/customers/{customer_id}/allowance-refills", Group: Admin, Auth: AuthMerchant, Name: "RefillCustomerAllowance", Level: LevelUpdate, Limit: middleware.AdminOperationGrant,
		Doc:     "RefillCustomerAllowance refills the customer's metered entitlement on the allowance's meter now: to its amount, or with rollover by one refill; a first-use window, or one that never resets, restarts now. It answers the line of the allowance that applies there. Live holds remain. A repeated SourceID returns the current standing without refilling again. params.Reason is why; the staff action audit records it with who asked.",
		Request: billing.RefillCustomerAllowanceParams{}, Responses: []Reply{{200, billing.CustomerAllowance{}}}, Errors: withCustomer("idempotency_key_reused", "invalid_param", billing.CodeAllowanceNotFound, billing.CodeAllowanceNotGranted), Handler: h(handlers.RefillCustomerAllowance)},
}
