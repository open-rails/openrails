package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/router"
	"github.com/open-rails/openrails/internal/service"
)

// opsRoutes is how a merchant watches its books: incidents, worker health,
// metrics, the dashboard and host events.
var opsRoutes = []Route{
	{Method: GET, Path: "/v1/events", Group: App, Auth: AuthApplication, Permission: needEvents, Name: "ListEvents", Query: billing.EventListParams{}, Responses: []Reply{{200, billing.EventPage{}}}, Errors: codes("invalid_cursor", "invalid_query", "invalid_param", "event_cursor_expired"), Handler: h(handlers.ListEvents),
		Doc: "ListEvents reads retained facts of the handle's merchant. Reading starts no worker and changes no " +
			"delivery state. Persist NextCursor after processing.", Service: (*service.Service).ListEvents},
	{Method: GET, Path: "/v1/access", Group: Access, Auth: AuthSignedIn, Name: "GetAdminAccess",
		Doc: "GetAdminAccess reports what the caller may use of each staff route group at the merchant and its " +
			"effective programmatic permissions. An engine's handle is the merchant's owner and holds every " +
			"group.",
		Responses: []Reply{{200, billing.AdminAccess{}}}, Bind: adminAccess},
	{Method: POST, Path: "/v1/metrics/query", Group: Metrics, Auth: AuthMerchant, Name: "QueryMetrics",
		Doc:     "QueryMetrics runs one metrics query. Renewal forecasts look ahead at most 12 accounting months and have a five-second budget. Operator-group (ops) measures require root:metrics:read.",
		Request: billing.QueryMetricsParams{}, Responses: []Reply{{200, billing.MetricsResult{}}}, Errors: codes("authorization_unavailable", "event_store_required", "metrics_query_invalid", "permission_required", "service_unavailable", "usage_events_expired"),
		Bind: func(e *Env) router.Handler { return h(handlers.MerchantMetricsQuery(e.rootMetricsCan)) }},
	{Method: POST, Path: "/v1/metrics/batch", Group: Metrics, Auth: AuthMerchant, Name: "QueryMetricsBatch",
		Doc: "QueryMetricsBatch asks several metrics queries at once, a page's widgets: each is answered on its own " +
			"line (application/x-ndjson, each a MetricsBatchAnswer) as soon as it is computed, the first asked first " +
			"and identical ones once. A page's currency, or its range's with the most cash, is applied to each query " +
			"whose measures all take one and whose filters name none. Its settlement is the first line and names any " +
			"unavailable product selections it cleared. Product-scoped queries are refused if every selected product " +
			"is unavailable. Renewal forecasts share a five-second budget across the batch. A query's refusal is its own " +
			"line. Operator-group (ops) measures require root:metrics:read.",
		Request: billing.QueryMetricsBatchParams{}, Responses: []Reply{{200, Stream{ContentType: "application/x-ndjson", Item: billing.MetricsBatchAnswer{}}}}, Errors: codes("authorization_unavailable", "invalid_param", "metrics_query_invalid", "permission_required", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.MerchantMetricsBatch(e.rootMetricsCan)) }},
	{Method: GET, Path: "/v1/metrics/schema", Group: Metrics, Auth: AuthMerchant, Name: "GetMetricsSchema",
		Doc:       "GetMetricsSchema lists every measure, dimension and grain a query may use; operator-group (ops) measures are included only for callers holding root:metrics:read.",
		Responses: []Reply{{200, billing.MetricsSchema{}}}, Errors: codes("authorization_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.MerchantMetricsSchema(e.rootMetricsCan)) }},
	{Method: GET, Path: "/v1/deployment/payment-health", Group: Metrics, Auth: AuthRoot, Permission: Pair{Root: billing.RootMetricsRead}, NoConn: true, Name: "GetDeploymentPaymentHealth",
		Doc:   "GetDeploymentPaymentHealth returns a cross-merchant deployment rollup of payment rail health, client portal failures, checkout funnel by surface, and top degraded merchants over the trailing window. Requires root:metrics:read.",
		Query: billing.DeploymentPaymentHealthParams{}, Responses: []Reply{{200, billing.DeploymentPaymentHealth{}}}, Errors: codes("invalid_param", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.GetDeploymentPaymentHealth(e.opsPaymentHealth)) }},
	{Method: GET, Path: "/v1/dispute-programs", Group: Metrics, Auth: AuthMerchant, Name: "ListDisputePrograms",
		Doc: "ListDisputePrograms is each card PSP's standing in the dispute monitoring programs for the month containing " +
			"params.At (now when unset): the counts, the ratio so far and projected over the month, the level reached and " +
			"the thresholds in force.",
		Query: billing.DisputeProgramListParams{}, Responses: []Reply{{200, billing.ListPage[billing.DisputeStanding]{}}}, Errors: codes("invalid_param", "service_unavailable"), Handler: h(handlers.ListDisputePrograms)},
	{Method: GET, Path: "/v1/revenue-report", Group: Metrics, Auth: AuthMerchant, Name: "GetRevenueReport",
		Doc: "GetRevenueReport is the figures of the accounting month params.Month names (YYYY-MM in the merchant's " +
			"accounting timezone), per currency and product: recognised revenue by account, deferred revenue, unspent " +
			"credit and usage owed as it opens and closes, and credits sold. A past month reads the same " +
			"every time; the console downloads it as CSV.",
		Query: billing.GetRevenueReportParams{}, Responses: []Reply{{200, billing.RevenueReport{}}}, Errors: codes("invalid_param", "service_unavailable"), Handler: h(handlers.MerchantRevenueReport)},
	{Method: GET, Path: "/v1/dashboard", Group: Metrics, Auth: AuthMerchant, Name: "GetDashboard",
		Doc:       "GetDashboard returns the merchant's widget layout.",
		Responses: []Reply{{200, ops.Dashboard{}}}, Errors: codes("service_unavailable"), Handler: h(handlers.GetMerchantDashboard)},
	{Method: PUT, Path: "/v1/dashboard", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "SetDashboard",
		Doc:     "SetDashboard replaces the merchant's widget layout. Widgets referencing operator-group (ops) measures require root:metrics:read.",
		Request: ops.SetDashboardParams{}, Responses: []Reply{{200, ops.Dashboard{}}}, Errors: codes("authorization_unavailable", "dashboard_invalid", "permission_required", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.PutMerchantDashboard(e.rootMetricsCan)) }},
	{Method: GET, Path: "/v1/incidents", Group: MerchantConfig, Auth: AuthMerchant, Name: "ListIncidents", Level: LevelRead,
		Doc: "ListIncidents pages the merchant's incidents, one per problem and subject: open ones unless params.Status names " +
			"another, snoozed ones only with params.IncludeSnoozed; most severe first, then oldest. params.Type is one " +
			"incident type or a prefix ending in \".*\" (\"pull.*\" lists what PSP reads found); params.NeedsPerson keeps the " +
			"open ones that need a person, params.Acknowledged those a person did or did not acknowledge. params.Scope deployment " +
			"lists the deployment's own incidents instead, which needs the route's root: permission.",
		Query: billing.IncidentListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Incident]{}}}, Errors: codes("invalid_cursor", "invalid_param", "permission_required", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.ListIncidents(e.rootCan)) }},
	{Method: GET, Path: "/v1/incidents/{id}", Group: MerchantConfig, Auth: AuthMerchant, Name: "GetIncident", Level: LevelRead,
		Doc:       "GetIncident returns one incident with its evidence, who fixes it and the actions it offers: the merchant's, or with the route's root: permission the deployment's.",
		Responses: []Reply{{200, billing.Incident{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.GetIncident(e.rootCan)) }},
	{Method: GET, Path: "/v1/incidents/{id}/items", Group: MerchantConfig, Auth: AuthMerchant, Name: "ListIncidentItems", Level: LevelRead,
		Doc:   "ListIncidentItems pages the records an incident is about, the open ones unless params.IncludeCleared, in key order.",
		Query: billing.IncidentItemListParams{}, Responses: []Reply{{200, billing.ListPage[billing.IncidentItem]{}}}, Errors: codes("invalid_cursor", "invalid_param", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.ListIncidentItems(e.rootCan)) }},
	{Method: POST, Path: "/v1/incidents/{id}/acknowledge", Group: MerchantConfig, Auth: AuthMerchant, Name: "AcknowledgeIncident", Level: LevelUpdate,
		Doc:       "AcknowledgeIncident records that someone is handling an open incident.",
		Responses: []Reply{{200, billing.Incident{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.AcknowledgeIncident(e.rootCan)) }},
	{Method: POST, Path: "/v1/incidents/{id}/snooze", Group: MerchantConfig, Auth: AuthMerchant, Name: "SnoozeIncident", Level: LevelUpdate,
		Doc:     "SnoozeIncident hides an open incident until params.Until (null wakes it), unless it grows graver or opens again.",
		Request: billing.SnoozeIncidentParams{}, Responses: []Reply{{200, billing.Incident{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.SnoozeIncident(e.rootCan)) }},
	{Method: POST, Path: "/v1/incidents/{id}/dismiss", Group: MerchantConfig, Auth: AuthMerchant, Name: "DismissIncident", Level: LevelUpdate,
		Doc: "DismissIncident accepts an open incident, saying why (params.Reason): it is told no more, and resolves when its items " +
			"clear. params.Item dismisses that one item instead, never raised again: the one way to discard a kept provider fact.",
		Request: billing.DismissIncidentParams{}, Responses: []Reply{{200, billing.Incident{}}}, Errors: codes("incident_not_actionable", "invalid_param", "permission_required", "resource_conflict", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.DismissIncident(e.rootCan)) }},
	{Method: POST, Path: "/v1/incidents/{id}/resolve", Group: MerchantConfig, Auth: AuthMerchant, Name: "ResolveIncident", Level: LevelUpdate,
		Doc: "ResolveIncident resolves an open or dismissed incident, or one of its items (params.Item): a person handled its cause. " +
			"An incident of kept provider facts is never resolved whole: fixing its cause places them. A hold whose cause clears it is " +
			"not resolved here; resolving a breaker trip or an erasure hold (params.Reason required) releases what it held, restarts " +
			"its windows or budget, and needs a person other than the one whose action opened it: for the merchant's trip one holding " +
			"merchant:config:manage, for its erasure hold merchant:customer:manage too, for any root:admin-rate-limits:unlock, " +
			"which alone resolves the deployment's trip. Over HTTP a self-acting human's own credential; in process the handle " +
			"ActingFor names them.",
		Request: billing.ResolveIncidentParams{}, Responses: []Reply{{200, billing.Incident{}}}, Errors: codes("authorization_unavailable", "incident_not_actionable", "invalid_param", "permission_required", "resource_conflict", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.ResolveIncident(e.rootCan, e.holdCan)) }},
	{Method: POST, Path: "/v1/incidents/{id}/actions/{action}", Group: MerchantConfig, Auth: AuthMerchant, Name: "ActOnIncident", Level: LevelUpdate, Person: true,
		Doc: "ActOnIncident approves one of the open incident's actions (its actions list them), saying why (params.Reason): refund_charge, " +
			"cancel_and_refund, cancel_provider_schedule, revoke_access and grant_access act on the items params.Items names (none: its one " +
			"open item) and need merchant:customer:manage. On stalled engine renewals, charge_from_now passes over elapsed periods unbilled " +
			"and schedules a renewal from now; end_subscription cancels as the merchant, ends access now and counts against the destructive breaker. " +
			"Both need merchant:customer:manage, skip stale items and accept params.Expect with no params.Items to act on every open item " +
			"(expected_count_mismatch acts on none and returns metadata.count). " +
			"On an unresolved NMI card sale (operation.unsettled, subject sale) confirm_sale books the one sale its item names from " +
			"params.TransactionID, which NMI must show as that sale's approval, and release_sale releases it when NMI's order search shows " +
			"no sale; both run the operator resolution of `openrails intents resolve`, recording the person and params.Reason, and need " +
			"merchant:customer:manage. " +
			"cancel_operation acts on the operations its items name, release_held and " +
			"discard_held on the operations a hold holds (those params.Operations names, else every one it holds, which must number " +
			"params.Expect: expected_count_mismatch, acting on none, when they do not), and need " +
			"merchant:pending-actions:manage. Each re-checks the facts it acts on first, re-reading the PSP for a refund or a " +
			"schedule's stop, and refuses with incident_facts_moved, sending nothing, when they moved. Its provider work runs " +
			"through provider_intents, admitted as the person's destructive action; each item records who approved it and clears " +
			"once its work completes. A refund or cancel whose every operation failed may be approved again, sending operations of " +
			"its own; while any may still run, approving it again answers them. Only a person signed in, or the in-process host, approves.",
		Request: billing.IncidentActionParams{}, Responses: []Reply{{200, billing.IncidentActionResult{}}},
		Errors: codes("authorization_unavailable", "expected_count_mismatch", "idempotency_key_reused", "incident_action_failed", "incident_facts_moved", "incident_not_actionable", "invalid_param", "payment_not_refundable", "permission_required", "person_required", "rate_limit_exceeded", "rebill_terms_committed", "refund_failed", "refund_rail_unavailable", "refund_unsupported", "resource_conflict", "resource_not_found", "service_unavailable"),
		Bind:   func(e *Env) router.Handler { return h(handlers.ActOnIncident(e.rootCan, e.permCan, e.staffCan)) }},
	{Method: POST, Path: "/v1/incidents/{id}/notices/{job_id}/retry", Group: MerchantConfig, Auth: AuthMerchant,
		Name: "RetryIncidentNotice", Level: LevelUpdate, Person: true,
		Doc:       "RetryIncidentNotice requeues the retained, failed River job for a current critical incident notice after its route is repaired. It keeps the original notice identity and audience. Repeating a retry of an active or completed job has no effect.",
		Responses: []Reply{{204, nil}}, Errors: codes("authorization_unavailable", "invalid_param", "person_required", "resource_conflict", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.RetryIncidentNotice(e.rootCan)) }},
	{Method: POST, Path: "/v1/provider-operations/cancel", Group: MerchantConfig, Auth: AuthMerchant, Name: "CancelProviderOperations", Level: LevelUpdate, Person: true,
		Doc: "CancelProviderOperations cancels the merchant's queued provider operations that never ran: those IDs, " +
			"Type and OriginReason name together (at least one), pending or waiting to retry. One in flight, unknown or " +
			"past its submission is left and reported as skipped. Each canceled operation's reason names who and why; " +
			"DryRun reports what would be canceled and changes nothing. Only a person signed in, or the in-process host, " +
			"cancels.",
		Request: billing.CancelProviderOperationsParams{}, Responses: []Reply{{200, billing.ProviderOperationCancelResult{}}}, Errors: codes("invalid_param", "person_required", "service_unavailable"), Handler: h(handlers.CancelProviderIntents)},
}
