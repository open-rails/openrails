package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/router"
)

// opsRoutes is how a merchant watches its books: incidents, worker health,
// metrics, the dashboard and host events.
var opsRoutes = []Route{
	{Method: GET, Path: "/v1/app/events", Group: App, Auth: AuthApplication, Permission: needEvents, Name: "ListEvents", Query: billing.EventListParams{}, Responses: []Reply{{200, billing.EventPage{}}}, Errors: codes("invalid_cursor", "invalid_query", "invalid_param", "event_cursor_expired"), Handler: h(handlers.ListEvents),
		Doc: "ListEvents reads retained facts of the handle's merchant. Reading starts no worker and changes no " +
			"delivery state. Persist NextCursor after processing."},
	{Method: GET, Path: "/v1/merchant/destructive-holds", Group: MerchantConfig, Auth: AuthMerchant, Name: "ListDestructiveHolds", Level: LevelRead, Query: billing.DestructiveHoldListParams{}, Responses: []Reply{{200, billing.ListPage[billing.DestructiveHold]{}}}, Errors: codes("invalid_cursor", "service_unavailable"), Handler: h(handlers.ListDestructiveHolds),
		Doc: "ListDestructiveHolds lists the destructive-action breaker's trips and the erasure holds that originated at this merchant, " +
			"and the deployment's open trip wherever it opened: it refuses this merchant's destructive actions too. An open trip " +
			"says when it releases, a day after it tripped (EndsAt)."},
	{Method: POST, Path: "/v1/merchant/destructive-holds/{id}/clear", Group: MerchantConfig, Auth: AuthMerchant, Name: "ClearDestructiveHold", Level: LevelUpdate, Person: true, Request: billing.ClearDestructiveHoldParams{}, Responses: []Reply{{200, billing.DestructiveHold{}}}, Errors: codes("invalid_param", "permission_required", "resource_not_found", "resource_conflict", "service_unavailable"), Bind: incidentClear,
		Doc: "ClearDestructiveHold resets a breaker trip, or clears an erasure hold, after review, recording who and why; " +
			"a reset restarts the scope's windows. It needs a person other than the one whose action opened it: for the " +
			"merchant's trip one holding merchant:config:manage, for its contact-erasure hold merchant:customer:manage too, " +
			"for any root:admin-rate-limits:unlock, which alone resets a deployment trip, from any merchant while it is open. Over HTTP a self-acting human's own " +
			"credential; in process the handle ActingFor names them, once the host has authenticated them."},
	{Method: POST, Path: "/v1/merchant/erasure-holds/{id}/clear", Group: MerchantConfig, Auth: AuthMerchant, Name: "ClearErasureHold", Level: LevelUpdate, Person: true,
		Request: billing.ClearDestructiveHoldParams{}, Responses: []Reply{{200, billing.DestructiveHold{}}}, Errors: codes("invalid_param", "permission_required", "resource_not_found", "resource_conflict", "service_unavailable"), Bind: erasureClear,
		Doc: "ClearErasureHold clears the merchant's contact-erasure hold after review, recording who and why; " +
			"its waiting erasures then run. It needs a person other than the one whose erasure opened it, holding " +
			"merchant:config:manage and merchant:customer:manage: over HTTP a " +
			"self-acting human's own credential; in process the handle ActingFor names them."},

	{Method: GET, Path: "/v1/admin/access", Group: Access, Auth: AuthSignedIn, Name: "GetAdminAccess",
		Doc: "GetAdminAccess reports what the caller may use of each staff route group at the merchant and its " +
			"effective programmatic permissions. An engine's handle is the merchant's owner and holds every " +
			"group.",
		Responses: []Reply{{200, billing.AdminAccess{}}}, Bind: adminAccess},
	{Method: POST, Path: "/v1/metrics/query", Group: Metrics, Auth: AuthMerchant, Name: "QueryMetrics",
		Doc:     "QueryMetrics runs one metrics query.",
		Request: billing.QueryMetricsParams{}, Responses: []Reply{{200, billing.MetricsResult{}}}, Errors: codes("event_store_required", "metrics_query_invalid", "service_unavailable", "usage_events_expired"), Handler: h(handlers.MerchantMetricsQuery)},
	{Method: POST, Path: "/v1/metrics/batch", Group: Metrics, Auth: AuthMerchant, Name: "QueryMetricsBatch",
		Doc: "QueryMetricsBatch asks several metrics queries at once, a page's widgets: each is answered on its own " +
			"line (application/x-ndjson, each a MetricsBatchAnswer) as soon as it is computed, the first asked first " +
			"and identical ones once. A page's currency, or its range's with the most cash, is applied to each query " +
			"whose measures all take one and whose filters name none; its settlement is the first line. A query's " +
			"refusal is its own line.",
		Request: billing.QueryMetricsBatchParams{}, Responses: []Reply{{200, Stream{ContentType: "application/x-ndjson", Item: billing.MetricsBatchAnswer{}}}}, Errors: codes("invalid_param", "metrics_query_invalid", "service_unavailable"), Handler: h(handlers.MerchantMetricsBatch)},
	{Method: GET, Path: "/v1/metrics/schema", Group: Metrics, Auth: AuthMerchant, Name: "GetMetricsSchema",
		Doc:       "GetMetricsSchema lists every measure, dimension and grain a query may use.",
		Responses: []Reply{{200, billing.MetricsSchema{}}}, Handler: h(handlers.MerchantMetricsSchema)},
	{Method: GET, Path: "/v1/metrics/dispute-programs", Group: Metrics, Auth: AuthMerchant, Name: "ListDisputePrograms",
		Doc: "ListDisputePrograms is each card PSP's standing in the dispute monitoring programs for the month containing " +
			"params.At (now when unset): the counts, the ratio so far and projected over the month, the level reached and " +
			"the thresholds in force.",
		Query: billing.DisputeProgramListParams{}, Responses: []Reply{{200, billing.ListPage[billing.DisputeStanding]{}}}, Errors: codes("invalid_param", "service_unavailable"), Handler: h(handlers.ListDisputePrograms)},
	{Method: GET, Path: "/v1/metrics/revenue-report", Group: Metrics, Auth: AuthMerchant, Name: "GetRevenueReport",
		Doc: "GetRevenueReport is the figures of the accounting month params.Month names (YYYY-MM in the merchant's " +
			"accounting timezone), per currency and product: recognised revenue by account, deferred revenue, unspent " +
			"credit and usage owed as it opens and closes, and credits sold. A past month reads the same " +
			"every time; the console downloads it as CSV.",
		Query: billing.GetRevenueReportParams{}, Responses: []Reply{{200, billing.RevenueReport{}}}, Errors: codes("invalid_param", "service_unavailable"), Handler: h(handlers.MerchantRevenueReport)},
	{Method: GET, Path: "/v1/metrics/dashboard", Group: Metrics, Auth: AuthMerchant, Name: "GetDashboard",
		Doc:       "GetDashboard returns the merchant's widget layout.",
		Responses: []Reply{{200, billing.Dashboard{}}}, Errors: codes("service_unavailable"), Handler: h(handlers.GetMerchantDashboard)},
	{Method: PUT, Path: "/v1/merchant/dashboard", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "SetDashboard",
		Doc:     "SetDashboard replaces the merchant's widget layout.",
		Request: billing.SetDashboardParams{}, Responses: []Reply{{200, billing.Dashboard{}}}, Errors: codes("dashboard_invalid", "service_unavailable"), Handler: h(handlers.PutMerchantDashboard)},
	{Method: GET, Path: "/v1/merchant/incidents", Group: MerchantConfig, Auth: AuthMerchant, Name: "ListIncidents", Level: LevelRead,
		Doc: "ListIncidents pages the merchant's incidents, one per problem and subject: open ones unless params.State names " +
			"another, snoozed ones only with params.IncludeSnoozed; most severe first, then oldest. params.Type is one " +
			"incident type or a prefix ending in \".*\" (\"pull.*\" lists the proposals). params.Scope deployment lists the " +
			"deployment's own incidents instead, which needs the route's root: permission.",
		Query: billing.IncidentListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Incident]{}}}, Errors: codes("invalid_cursor", "invalid_param", "permission_required", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.ListIncidents(e.rootCan)) }},
	{Method: GET, Path: "/v1/merchant/incidents/{id}", Group: MerchantConfig, Auth: AuthMerchant, Name: "GetIncident", Level: LevelRead,
		Doc:       "GetIncident returns one incident with its evidence, who fixes it and its recommendation: the merchant's, or with the route's root: permission the deployment's.",
		Responses: []Reply{{200, billing.Incident{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.GetIncident(e.rootCan)) }},
	{Method: GET, Path: "/v1/merchant/incidents/{id}/items", Group: MerchantConfig, Auth: AuthMerchant, Name: "ListIncidentItems", Level: LevelRead,
		Doc:   "ListIncidentItems pages the records an incident is about, the open ones unless params.IncludeCleared, in key order.",
		Query: billing.IncidentItemListParams{}, Responses: []Reply{{200, billing.ListPage[billing.IncidentItem]{}}}, Errors: codes("invalid_cursor", "invalid_param", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.ListIncidentItems(e.rootCan)) }},
	{Method: POST, Path: "/v1/merchant/incidents/{id}/acknowledge", Group: MerchantConfig, Auth: AuthMerchant, Name: "AcknowledgeIncident", Level: LevelUpdate,
		Doc:       "AcknowledgeIncident records that someone is handling an open incident.",
		Responses: []Reply{{200, billing.Incident{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.AcknowledgeIncident(e.rootCan)) }},
	{Method: POST, Path: "/v1/merchant/incidents/{id}/snooze", Group: MerchantConfig, Auth: AuthMerchant, Name: "SnoozeIncident", Level: LevelUpdate,
		Doc:     "SnoozeIncident hides an open incident until params.Until (null wakes it), unless it grows graver or opens again.",
		Request: billing.SnoozeIncidentParams{}, Responses: []Reply{{200, billing.Incident{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.SnoozeIncident(e.rootCan)) }},
	{Method: POST, Path: "/v1/merchant/incidents/{id}/dismiss", Group: MerchantConfig, Auth: AuthMerchant, Name: "DismissIncident", Level: LevelUpdate,
		Doc: "DismissIncident accepts an open incident, saying why (params.Reason): it is told no more, and resolves when its items " +
			"clear. params.Item dismisses that one item instead, never raised again: the one way to discard a kept provider fact.",
		Request: billing.DismissIncidentParams{}, Responses: []Reply{{200, billing.Incident{}}}, Errors: codes("incident_is_proposal", "incident_not_actionable", "invalid_param", "permission_required", "resource_conflict", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.DismissIncident(e.rootCan)) }},
	{Method: POST, Path: "/v1/merchant/incidents/{id}/resolve", Group: MerchantConfig, Auth: AuthMerchant, Name: "ResolveIncident", Level: LevelUpdate,
		Doc: "ResolveIncident resolves an open or dismissed incident, or one of its items (params.Item): a person handled its cause. " +
			"params.Approve first runs its recommendation (or the item's); approving a refund, cancellation or product-access " +
			"recommendation also needs what that action's own route needs: merchant:customer:manage. An incident of kept provider " +
			"facts is never resolved whole: fixing its cause places them.",
		Request: billing.ResolveIncidentParams{}, Responses: []Reply{{200, billing.IncidentResolution{}}}, Errors: codes("idempotency_key_reused", "incident_action_failed", "incident_is_proposal", "incident_not_actionable", "invalid_param", "payment_not_found", "payment_not_refundable", "permission_required", "rebill_terms_committed", "refund_failed", "refund_rail_unavailable", "refund_unsupported", "resource_conflict", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.ResolveIncident(e.rootCan, e.staffCan)) }},
	{Method: POST, Path: "/v1/merchant/provider-intents/cancel", Group: MerchantConfig, Auth: AuthMerchant, Name: "CancelProviderIntents", Level: LevelUpdate, Person: true,
		Doc: "CancelProviderIntents cancels the merchant's queued provider operations that never ran: those IDs, " +
			"Type and OriginReason name together (at least one), pending or waiting to retry. One in flight, unknown or " +
			"past its submission is left and reported as skipped. Each canceled operation's reason names who and why; " +
			"DryRun reports what would be canceled and changes nothing. Only a person signed in, or the in-process host, " +
			"cancels.",
		Request: billing.CancelProviderIntentsParams{}, Responses: []Reply{{200, billing.ProviderIntentCancelResult{}}}, Errors: codes("invalid_param", "person_required", "service_unavailable"), Handler: h(handlers.CancelProviderIntents)},
}
