package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/service"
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
		Errors: codes("invalid_cursor", "invalid_param", "resource_not_found", "too_many_buckets", "usage_events_expired"), Handler: h(handlers.QueryMeter), Service: (*service.Service).QueryMeter},
	{Method: POST, Path: "/v1/usage/events", EventStore: true, Group: App, Auth: AuthApplication, Permission: needUsage, Name: "CreateUsageEvents", MaxBodyBytes: billing.MaxUsageEventBytes,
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
		Errors: codes("currency_unsupported", "resource_not_found", "invalid_param", billing.CodeServiceUnavailable, billing.CodeUsageExpired, billing.CodeUsageNotPriced, billing.CodeUsageValueMissing), Handler: h(handlers.CreateUsageEvents), Service: (*service.Service).CreateUsageEvents},
	{Method: POST, Path: "/v1/usage/raw", EventStore: true, NoConn: true, Group: App, Auth: AuthApplication, Permission: needUsage, Name: "IngestRawUsage", MaxBodyBytes: billing.MaxUsageEventBytes,
		Doc: "IngestRawUsage accepts a batch of 1 to billing.MaxUsageEvents decoupled raw usage telemetry events " +
			"(up to billing.MaxUsageEventBytes as JSON) and writes valid rows directly to ClickHouse raw_usage_events " +
			"with zero PostgreSQL transactions, queries, or locks at intake. Events require no active metered price or " +
			"currency ('ingest before pricing'), are immediately queryable via POST /v1/meters/{key}/query, and are " +
			"rated asynchronously into usage_events once a metered price or allowance applies to their event_type.",
		Request: billing.IngestRawUsageParams{}, Responses: []Reply{{200, billing.IngestRawUsageResult{}}},
		Errors: codes("currency_unsupported", "invalid_param", billing.CodeServiceUnavailable), Handler: h(handlers.IngestRawUsage), Service: (*service.Service).IngestRawUsage},
	{Method: GET, Path: "/v1/usage/rating-failures", Group: App, Auth: AuthApplication, Permission: needUsageRead, Name: "ListUsageRatingFailures",
		Doc: "ListUsageRatingFailures returns one page of dead-letter raw usage rating failures (for example unknown " +
			"customer_key, missing meter value_property, ambiguous currency, or closed billing period), newest-failed first.",
		Query: billing.UsageRatingFailureListParams{}, Responses: []Reply{{200, billing.ListPage[billing.UsageRatingFailure]{}}},
		Errors: codes("invalid_cursor", "invalid_param", "invalid_query"), Handler: h(handlers.ListUsageRatingFailures), Service: (*service.Service).ListUsageRatingFailures},
	{Method: PUT, Path: "/v1/usage/events/{id}", EventStore: true, Group: App, Auth: AuthApplication, Permission: needUsage, IdempotencyKey: true, Name: "AmendUsageEvent",
		Doc: "AmendUsageEvent replaces mutable fields (properties, timestamp, event_type, invoker, amount, admitted_at) " +
			"of an active usage event in an open billing period by appending a compensating reversal and a replacement " +
			"row in ClickHouse alongside an immutable correction record in PostgreSQL. CustomerID and Currency are " +
			"immutable. Closed (invoiced) periods return usage_period_closed; downward amendments below already-posted " +
			"ledger totals return usage_already_posted; voided events return usage_event_voided. Requires Idempotency-Key.",
		Request: billing.AmendUsageEventParams{}, Responses: []Reply{{200, billing.UsageEventCorrection{}}},
		Errors:  codes(billing.CodeCurrencyUnsupported, billing.CodeIdempotencyKeyRequired, billing.CodeIdempotencyKeyReused, billing.CodeInvalidParam, billing.CodeResourceNotFound, billing.CodeServiceUnavailable, billing.CodeUsageAlreadyPosted, billing.CodeUsageEventVoided, billing.CodeUsageExpired, billing.CodeUsageNotPriced, billing.CodeUsagePeriodClosed, billing.CodeUsageValueMissing),
		Handler: h(handlers.AmendUsageEvent), Service: (*service.Service).AmendUsageEvent},
	{Method: POST, Path: "/v1/usage/events/{id}/void", EventStore: true, Group: App, Auth: AuthApplication, Permission: needUsage, IdempotencyKey: true, Name: "VoidUsageEvent",
		Doc: "VoidUsageEvent cancels an active usage event in an open billing period by appending a signed compensating " +
			"reversal row in ClickHouse and an immutable audit record in PostgreSQL. Closed (invoiced) periods return " +
			"usage_period_closed; voiding below already-posted ledger totals returns usage_already_posted; already-voided " +
			"events return usage_event_voided. Requires Idempotency-Key.",
		Request: billing.VoidUsageEventParams{}, Responses: []Reply{{200, billing.UsageEventCorrection{}}},
		Errors:  codes(billing.CodeIdempotencyKeyRequired, billing.CodeIdempotencyKeyReused, billing.CodeInvalidParam, billing.CodeResourceNotFound, billing.CodeServiceUnavailable, billing.CodeUsageAlreadyPosted, billing.CodeUsageEventVoided, billing.CodeUsageExpired, billing.CodeUsagePeriodClosed),
		Handler: h(handlers.VoidUsageEvent), Service: (*service.Service).VoidUsageEvent},
	{Method: POST, Path: "/v1/usage/backfills", EventStore: true, Group: App, Auth: AuthApplication, Permission: needUsage, IdempotencyKey: true, Name: "CreateUsageBackfill", MaxBodyBytes: billing.MaxUsageEventBytes,
		Doc: "CreateUsageBackfill submits historical usage events or a closed-period re-rating window. Under the " +
			"default closed_period_mode=\"refuse\", open-period events are applied immediately and closed-period events " +
			"are rejected with usage_period_closed. " +
			"With closed_period_mode=\"preview\", open_event_count reports the events staged for automatic re-rating " +
			"and diffs reports expected-vs-billed changes for closed periods. A preview with work to apply returns " +
			"pending_confirmation and a diff_digest. Preview writes no events or rollups, queues no posting, and changes no invoices.",
		Request: billing.CreateUsageBackfillParams{}, Responses: []Reply{{201, billing.UsageBackfill{}}, {200, billing.UsageBackfill{}}},
		Errors:  codes(billing.CodeCurrencyUnsupported, billing.CodeIdempotencyKeyReused, billing.CodeInvalidParam, billing.CodeResourceNotFound, billing.CodeServiceUnavailable, billing.CodeUsageNotPriced, billing.CodeUsagePeriodClosed, billing.CodeUsageValueMissing),
		Handler: h(handlers.CreateUsageBackfill), Service: (*service.Service).CreateUsageBackfill},
	{Method: GET, Path: "/v1/usage/backfills/{id}", EventStore: true, Group: App, Auth: AuthApplication, Permission: needUsageRead, Name: "GetUsageBackfill",
		Doc:       "GetUsageBackfill returns the status, counts including staged open events, refusal details, and closed-period diffs of a usage backfill job.",
		Responses: []Reply{{200, billing.UsageBackfill{}}},
		Errors:    codes(billing.CodeResourceNotFound),
		Handler:   h(handlers.GetUsageBackfill), Service: (*service.Service).GetUsageBackfill},
	{Method: POST, Path: "/v1/usage/backfills/{id}/apply", EventStore: true, Group: App, Auth: AuthApplication, Permission: needUsage, IdempotencyKey: true, Name: "ApplyUsageBackfill",
		Doc: "ApplyUsageBackfill confirms a pending_confirmation backfill preview after verifying " +
			"expected_diff_digest. It stores and queues staged open-period events for automatic re-rating, applies eligible " +
			"closed-period diffs as credit notes or adjustment invoices, and marks the job completed. " +
			"Requires Idempotency-Key.",
		Request: billing.ApplyUsageBackfillParams{}, Responses: []Reply{{200, billing.UsageBackfill{}}},
		Errors:  codes(billing.CodeIdempotencyKeyRequired, billing.CodeInvalidParam, billing.CodeResourceConflict, billing.CodeResourceNotFound, billing.CodeServiceUnavailable),
		Handler: h(handlers.ApplyUsageBackfill), Service: (*service.Service).ApplyUsageBackfill},
	{Method: POST, Path: "/v1/usage/backfills/{id}/discard", EventStore: true, Group: App, Auth: AuthApplication, Permission: needUsage, Name: "DiscardUsageBackfill",
		Doc: "DiscardUsageBackfill discards a pending_confirmation backfill preview without storing events or rollups, " +
			"queueing posting, or changing invoices.",
		Request: billing.DiscardUsageBackfillParams{}, Responses: []Reply{{200, billing.UsageBackfill{}}},
		Errors:  codes(billing.CodeInvalidParam, billing.CodeResourceConflict, billing.CodeResourceNotFound),
		Handler: h(handlers.DiscardUsageBackfill), Service: (*service.Service).DiscardUsageBackfill},
	{Method: POST, Path: "/v1/usage-sessions", Group: App, Auth: AuthApplication, Permission: needUsage, Name: "StartUsageSession",
		Doc: "StartUsageSession starts charging a customer at a rate per hour, or answers the session " +
			"params.Reference already names. A changed term is billing.ErrIdempotencyKeyReused; a MinimumAmount " +
			"the customer's capacity does not cover is billing.ErrInsufficientCredits, with nothing written.",
		Request: billing.StartUsageSessionParams{}, Responses: []Reply{{201, billing.UsageSession{}}, {200, billing.UsageSession{}}},
		Errors: codes("currency_unsupported", "idempotency_key_reused", "insufficient_credits", "invalid_param"), Handler: h(handlers.StartRunningCharge), Service: (*service.Service).StartRunningCharge, ServiceTx: (*service.Service).StartRunningChargeTx},
	{Method: POST, Path: "/v1/usage-sessions/{reference}/stop", Group: App, Auth: AuthApplication, Permission: needUsage, Name: "StopUsageSession",
		Doc: "StopUsageSession stops the session reference names and posts the rest of it to the balance: " +
			"ChargedAmount is final. Stopping it again at the same instant answers it; at another it is " +
			"billing.ErrIdempotencyKeyReused.",
		Request: billing.StopUsageSessionParams{}, Responses: []Reply{{200, billing.UsageSession{}}},
		Errors: codes("idempotency_key_reused", "invalid_param", "resource_not_found"), Handler: h(handlers.StopRunningCharge), Service: (*service.Service).StopRunningCharge, ServiceTx: (*service.Service).StopRunningChargeTx},
	{Method: GET, Path: "/v1/usage-sessions/{reference}", Group: App, Auth: AuthApplication, Permission: needUsageRead, Name: "GetUsageSession",
		Doc:       "GetUsageSession reads the session reference names, with what it has charged as of now.",
		Responses: []Reply{{200, billing.UsageSession{}}}, Errors: codes("resource_not_found"), Handler: h(handlers.GetRunningCharge), Service: (*service.Service).GetRunningCharge},
	{Method: GET, Path: "/v1/usage-sessions", Group: App, Auth: AuthApplication, Permission: needUsageRead, Name: "ListUsageSessions",
		Doc: "ListUsageSessions is one page of the merchant's usage sessions, newest first: of params.CustomerID " +
			"and in params.Status when set. With params.Depleted it lists only the usage sessions of customers " +
			"whose capacity has run out, whether or not the watcher has looked yet: confirm with GetCreditBalance, then " +
			"stop what they pay for.",
		Query: billing.UsageSessionListParams{}, Responses: []Reply{{200, billing.ListPage[billing.UsageSession]{}}},
		Errors: codes("invalid_cursor", "invalid_query"), Handler: h(handlers.ListRunningCharges), Service: (*service.Service).ListRunningCharges},
}
