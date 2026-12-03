package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/middleware"
)

// limitErrors are the codes of a limit declaration.
var limitErrors = []billing.ErrorCode{billing.CodeLimitNotFound, "catalog_revision_conflict", "invalid_param", "resource_conflict", "revision_mismatch"}

// limitsRoutes is usage limits: the catalog's declarations, where a customer
// stands on each in its current window, exact consumptions, a gate's usage
// sync, and staff adjusting a window. A customer holds a limit while granted
// its key: by every customer's or its trust tier's grant, or a product.
var limitsRoutes = []Route{
	{Method: GET, Path: "/v1/catalog/limits", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ListLimits", Level: LevelRead,
		Cache: billing.ReadMeters,
		Doc:   "ListLimits returns one page of the merchant's limits, by key.",
		Query: billing.PageRequest{}, Responses: []Reply{{200, billing.ListPage[billing.Limit]{}}}, Errors: codes("invalid_cursor"), Handler: h(handlers.ListLimits)},
	{Method: GET, Path: "/v1/catalog/limits/{key}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "GetLimit", Level: LevelRead,
		Args:      []any{""},
		Cache:     billing.ReadMeters,
		Doc:       "GetLimit reads one metered limit.",
		Responses: []Reply{{200, billing.Limit{}}}, Errors: codes(billing.CodeLimitNotFound), Handler: h(handlers.GetLimit)},
	{Method: PUT, Path: "/v1/catalog/limits/{key}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "SetLimit", Level: LevelUpdate,
		Args: []any{""},
		Doc: "SetLimit declares the limit under key whole, creating it or changing it. A limit that counted usage " +
			"keeps its measurement and window (billing.ErrConflict).",
		Request: billing.SetLimitParams{}, Responses: []Reply{{200, billing.Limit{}}}, Errors: codes(limitErrors...), Handler: h(handlers.SetLimit)},

	{Method: GET, Path: "/v1/app/limits", Group: App, Auth: AuthApplication, Permission: needUsageRead, Name: "ListCustomerLimits",
		Doc: "ListCustomerLimits is where params.CustomerID stands on each of its lines in its current window, " +
			"then a balance line per currency, in one page: on each named meter and reset the limit with the " +
			"largest capacity the customer holds, and each rated-spend limit it holds.",
		Query: billing.CustomerLimitListParams{}, Responses: []Reply{{200, billing.ListPage[billing.CustomerLimit]{}}}, Errors: withCustomer(), Handler: h(handlers.ListCustomerLimits)},
	{Method: GET, Path: "/v1/me/limits", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.ListPage[billing.CustomerLimit]{}}}, Handler: h(handlers.ListMyLimits)},
	{Method: POST, Path: "/v1/app/consumptions", Group: App, Auth: AuthApplication, Permission: needUsage, Name: "Consume", IdempotencyKey: true,
		Doc: "Consume takes params.Quantity units (1 when zero) of a named meter from params.CustomerID's limits " +
			"on it exactly, under the customer's lock: for an action rare enough to decide one at a time, such as a " +
			"vote. It answers the customer's lines on the meter after it. A line the units do not fit is refused " +
			"limit_reached with its reset, and a customer holding no limit on the meter allowance_not_granted, as " +
			"the consumption's Refusal: nothing is taken. idempotencyKey is required: a retry with it for the " +
			"customer answers the same consumption; with another meter or quantity it is idempotency_key_reused. " +
			"A meter a metered price prices is refused meter_priced: its usage goes through a Gate. Release the " +
			"consumption if the action fails.",
		Request: billing.ConsumeParams{}, Responses: []Reply{{201, billing.Consumption{}}, {200, billing.Consumption{}}},
		Errors: withCustomer("idempotency_key_required", "idempotency_key_reused", "invalid_param", billing.CodeMeterPriced), Handler: h(handlers.Consume)},
	{Method: POST, Path: "/v1/app/consumptions/{id}/release", Group: App, Auth: AuthApplication, Permission: needUsage, Name: "ReleaseConsumption",
		Args: []any{billing.ConsumptionID{}},
		Doc: "ReleaseConsumption gives a consumption's units back when the action it admitted failed: they count " +
			"no more. Releasing it again answers it released. The release commits whatever happens next: its Limits " +
			"are empty when the lines cannot be read.",
		Responses: []Reply{{200, billing.Consumption{}}}, Errors: codes("invalid_param", billing.CodeConsumptionNotFound), Handler: h(handlers.ReleaseConsumption)},
	{Method: POST, Path: "/v1/app/usage/sync", EventStore: true, Group: App, Auth: AuthApplication, Permission: needUsage, Name: "SyncUsage",
		Doc: "SyncUsage syncs one usage stream, the protocol under Gate (hosts call NewGate). A sync carries the " +
			"stream's usage, numbered within the stream, its gate's usage holds (what it has had open across a sync) and the " +
			"customers whose views it asks for; it settles all the usage it carries and answers how far the " +
			"usage settled (a resend is matched by stream and number), each view (where the customer stands on " +
			"its limits, reserving nothing), the limit set of each invoker's attributes, the pricing a gate " +
			"costs requests with, and how many of the merchant's streams are live. The first sync under a new " +
			"StreamID creates the stream; a stream answers resends for 61 days after its last sync. Settled usage " +
			"posts to the balance daily, once its day ends in the merchant's accounting zone, and before any other " +
			"movement of the customer's balance.",
		Request: billing.SyncUsageParams{}, Responses: []Reply{{200, billing.SyncUsageResult{}}},
		Errors: codes("currency_unsupported", "idempotency_key_reused", "invalid_param", "resource_conflict", billing.CodeUsageStreamNotFound, billing.CodeServiceUnavailable, billing.CodeUsageNotPriced, billing.CodeUsageOutOfOrder), Handler: h(handlers.SyncUsage)},
	{Method: POST, Path: "/v1/admin/customers/{customer_id}/limit-resets", Group: Admin, Auth: AuthMerchant, Name: "ResetCustomerLimit", Level: LevelUpdate, Limit: middleware.AdminOperationGrant,
		Args:    []any{billing.CustomerID{}},
		Doc:     "ResetCustomerLimit restarts the customer's current calendar week or month of a limit now: usage admitted from then counts in the new window. Live holds remain. A repeated SourceID returns the current standing without resetting again. params.Reason is why; the staff action audit records it with who asked.",
		Request: billing.ResetCustomerLimitParams{}, Responses: []Reply{{200, billing.CustomerLimit{}}}, Errors: withCustomer("idempotency_key_reused", "invalid_param", billing.CodeLimitNotFound), Handler: h(handlers.ResetCustomerLimit)},
}
