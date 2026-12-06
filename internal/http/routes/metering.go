package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
)

// meteringRoutes is spend as it happens: a customer's usage report and
// series, its own and staff's, the charges that run at a rate until they are
// stopped, and the provider operations a host settles against its own
// upstream costs. Usage itself arrives as events: in batches here, and in
// the usage syncs gates decide against (limits.go).
var meteringRoutes = []Route{
	{Method: GET, Path: "/v1/me/usage", EventStore: true, Group: Customer, Auth: AuthCustomer,
		Query: billing.GetUsageParams{}, Responses: []Reply{{200, billing.Usage{}}}, Errors: codes("currency_unsupported", "invalid_cursor"), Handler: h(handlers.GetMyUsage)},
	{Method: GET, Path: "/v1/me/usage/series", EventStore: true, Group: Customer, Auth: AuthCustomer,
		Query: billing.GetUsageSeriesParams{}, Responses: []Reply{{200, billing.UsageSeries{}}}, Errors: codes("currency_unsupported", "too_many_buckets"), Handler: h(handlers.GetMyUsageSeries)},
	{Method: GET, Path: "/v1/customers/{customer_id}/usage", EventStore: true, Group: Admin, Auth: AuthMerchant, Name: "GetUsage", Level: LevelRead,
		Doc: "GetUsage reads a page of a customer's usage report in params.Currency: its groups over the days of " +
			"params.Timezone (the merchant's accounting zone when empty) overlapping [From, To), as the customer reads it. " +
			"The path names the customer by its id or by the merchant's key for it: a UUID is an id, anything else a key.",
		Query: billing.GetUsageParams{}, Responses: []Reply{{200, billing.Usage{}}}, Errors: withCustomer("currency_unsupported", "resource_not_found", "invalid_cursor"), Handler: h(handlers.GetUsage)},
	{Method: GET, Path: "/v1/customers/{customer_id}/usage/series", EventStore: true, Group: Admin, Auth: AuthMerchant, Name: "GetUsageSeries", Level: LevelRead,
		Doc: "GetUsageSeries reads a customer's usage over time in params.Currency, as the customer reads it: one " +
			"bucket per params.Interval on params.Timezone's calendar overlapping [From, To). More than " +
			"billing.MaxUsageBuckets buckets is refused (billing.CodeTooManyBuckets). The path names the customer " +
			"by its id or by the merchant's key for it, as GetUsage's does.",
		Query: billing.GetUsageSeriesParams{}, Responses: []Reply{{200, billing.UsageSeries{}}}, Errors: withCustomer("currency_unsupported", "resource_not_found", "too_many_buckets"), Handler: h(handlers.GetUsageSeries)},
	{Method: POST, Path: "/v1/meters/{key}/query", EventStore: true, Group: CatalogAdmin, Auth: AuthMerchant, Name: "QueryMeter", Level: LevelRead, Permission: needUsageRead,
		Doc: "QueryMeter aggregates a meter's deduplicated raw usage events over [From, To), grouped by any subset " +
			"of the meter's declared dimensions (plus optional customer_id), filtered by declared dimensions or " +
			"customer, and optionally bucketed by Interval on Timezone's calendar. Reads reach back as far as the " +
			"deployment keeps raw usage events (billing.CodeUsageEventsExpired); more than billing.MaxUsageBuckets " +
			"buckets is refused (billing.CodeTooManyBuckets).",
		Request: billing.QueryMeterParams{}, Responses: []Reply{{200, billing.MeterQueryResult{}}},
		Errors: codes("invalid_cursor", "invalid_param", "resource_not_found", "too_many_buckets", "usage_events_expired"), Handler: h(handlers.QueryMeter)},
	{Method: POST, Path: "/v1/usage/events", EventStore: true, Group: App, Auth: AuthApplication, Permission: needUsage, Name: "CreateUsageEvents",
		Doc: "CreateUsageEvents takes a batch of 1 to billing.MaxUsageEvents usage events, at most " +
			"billing.MaxUsageEventBytes as JSON, all of them or none. An event is (source, id), one event of one " +
			"customer: one sent again, by this route or a gate, counts once per customer while the store keeps raw " +
			"events, and is answered as its first copy was; the same id sent for two customers is a sender error and " +
			"may count for both. An event with no id is given one, so its retry counts again. It answers the refused " +
			"events by index, each kept with its code (an event that does not decode is refused alone); every other " +
			"event is stored. One whose first copy is not found and that is dated longer ago than the store keeps raw " +
			"events, less a day, is refused usage_expired: an earlier copy may have been stored and dropped since. " +
			"While the event store is out of reach nothing is stored (service_unavailable).",
		Request: billing.CreateUsageEventsParams{}, Responses: []Reply{{200, billing.CreateUsageEventsResult{}}},
		Errors: codes("currency_unsupported", "resource_not_found", "invalid_param", billing.CodeServiceUnavailable, billing.CodeUsageExpired, billing.CodeUsageNotPriced, billing.CodeUsageValueMissing), Handler: h(handlers.CreateUsageEvents)},
	{Method: POST, Path: "/v1/running-charges", Group: App, Auth: AuthApplication, Permission: needUsage, Name: "StartRunningCharge",
		Doc: "StartRunningCharge starts charging a customer at a rate per hour, or answers the charge " +
			"params.Reference already names. A changed term is billing.ErrIdempotencyKeyReused; a MinimumAmount " +
			"the customer's capacity does not cover is billing.ErrInsufficientCredits, with nothing written.",
		Request: billing.StartRunningChargeParams{}, Responses: []Reply{{201, billing.RunningCharge{}}, {200, billing.RunningCharge{}}},
		Errors: codes("currency_unsupported", "idempotency_key_reused", "insufficient_credits", "invalid_param"), Handler: h(handlers.StartRunningCharge)},
	{Method: POST, Path: "/v1/running-charges/{reference}/stop", Group: App, Auth: AuthApplication, Permission: needUsage, Name: "StopRunningCharge",
		Doc: "StopRunningCharge stops the charge reference names and posts the rest of it to the balance: " +
			"ChargedAmount is final. Stopping it again at the same instant answers it; at another it is " +
			"billing.ErrIdempotencyKeyReused.",
		Request: billing.StopRunningChargeParams{}, Responses: []Reply{{200, billing.RunningCharge{}}},
		Errors: codes("idempotency_key_reused", "invalid_param", "resource_not_found"), Handler: h(handlers.StopRunningCharge)},
	{Method: GET, Path: "/v1/running-charges/{reference}", Group: App, Auth: AuthApplication, Permission: needUsageRead, Name: "GetRunningCharge",
		Doc:       "GetRunningCharge reads the charge reference names, with what it has charged as of now.",
		Responses: []Reply{{200, billing.RunningCharge{}}}, Errors: codes("resource_not_found"), Handler: h(handlers.GetRunningCharge)},
	{Method: GET, Path: "/v1/running-charges", Group: App, Auth: AuthApplication, Permission: needUsageRead, Name: "ListRunningCharges",
		Doc: "ListRunningCharges is one page of the merchant's running charges, newest first: of params.CustomerID " +
			"and in params.State when set. With params.Depleted it lists only the running charges of customers " +
			"whose capacity has run out, whether or not the watcher has looked yet: confirm with GetBalance, then " +
			"stop what they pay for.",
		Query: billing.RunningChargeListParams{}, Responses: []Reply{{200, billing.ListPage[billing.RunningCharge]{}}},
		Errors: codes("invalid_cursor", "invalid_query"), Handler: h(handlers.ListRunningCharges)},
}
