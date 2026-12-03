package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/router"
)

// opsRoutes is how a merchant watches its books: findings, worker health,
// metrics, the dashboard and host events.
var opsRoutes = []Route{
	{Method: GET, Path: "/v1/app/events", Group: App, Auth: AuthApplication, Permission: needEvents, Name: "ListEvents", Query: billing.EventListParams{}, Responses: []Reply{{200, billing.EventPage{}}}, Errors: codes("invalid_cursor", "invalid_query", "invalid_param", "event_cursor_expired"), Handler: h(handlers.ListEvents),
		Doc: "ListEvents reads retained facts of the handle's merchant. Reading starts no worker and changes no " +
			"delivery state. Persist NextCursor after processing."},
	{Method: GET, Path: "/v1/merchant/destructive-holds", Group: MerchantConfig, Auth: AuthMerchant, Name: "ListDestructiveHolds", Level: LevelRead, Query: billing.DestructiveHoldListParams{}, Responses: []Reply{{200, billing.ListPage[billing.DestructiveHold]{}}}, Errors: codes("invalid_cursor", "service_unavailable"), Handler: h(handlers.ListDestructiveHolds),
		Doc: "ListDestructiveHolds lists the destructive-action breaker's trips and the erasure holds that originated at this merchant, " +
			"and the deployment's open trip wherever it opened: it refuses this merchant's destructive actions too. An open trip " +
			"says when it releases, a day after it tripped (EndsAt)."},
	{Method: POST, Path: "/v1/merchant/destructive-holds/{id}/clear", Group: MerchantConfig, Auth: AuthMerchant, Name: "ClearDestructiveHold", Level: LevelUpdate, Request: billing.ClearDestructiveHoldParams{}, Responses: []Reply{{200, billing.DestructiveHold{}}}, Errors: codes("invalid_param", "permission_required", "resource_not_found", "resource_conflict", "service_unavailable"), Bind: incidentClear,
		Args: []any{billing.DestructiveHoldID{}},
		Doc: "ClearDestructiveHold resets a breaker trip, or clears an erasure hold, after review, recording who and why; " +
			"a reset restarts the scope's windows. It needs a person other than the one whose action opened it: for the " +
			"merchant's trip one holding merchant:config:manage, for its contact-erasure hold merchant:customer:manage too, " +
			"for any root:admin-rate-limits:unlock, which alone resets a deployment trip, from any merchant while it is open. Over HTTP a self-acting human's own " +
			"credential; in process the handle ActingFor names them, once the host has authenticated them."},
	{Method: POST, Path: "/v1/merchant/erasure-holds/{id}/clear", Group: MerchantConfig, Auth: AuthMerchant, Name: "ClearErasureHold", Level: LevelUpdate, Person: true,
		Request: billing.ClearDestructiveHoldParams{}, Responses: []Reply{{200, billing.DestructiveHold{}}}, Errors: codes("invalid_param", "permission_required", "resource_not_found", "resource_conflict", "service_unavailable"), Bind: erasureClear,
		Args: []any{billing.DestructiveHoldID{}},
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
		Request: billing.QueryMetricsParams{}, Responses: []Reply{{200, billing.MetricsResult{}}}, Errors: codes("event_store_required", "metrics_query_invalid", "service_unavailable"), Handler: h(handlers.MerchantMetricsQuery)},
	{Method: POST, Path: "/v1/metrics/batch", Group: Metrics, Auth: AuthMerchant, Name: "QueryMetricsBatch", Client: HandWritten,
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
	{Method: GET, Path: "/v1/merchant/findings", Group: MerchantConfig, Auth: AuthMerchant, Name: "ListFindings", Level: LevelRead,
		Doc: "ListFindings pages the findings queue, one finding per cause: open findings unless params.Status names " +
			"another, issues unless params.Class or params.Type names others, snoozed ones only with " +
			"params.IncludeSnoozed; most severe first, then oldest. params.Type is one finding type or a prefix ending " +
			"in \".*\" (\"pull.*\" lists the proposals).",
		Query: billing.FindingListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Finding]{}}}, Errors: codes("invalid_cursor", "invalid_param", "service_unavailable"), Handler: h(handlers.AdminListFindings)},
	{Method: GET, Path: "/v1/merchant/findings/summary", Group: MerchantConfig, Auth: AuthMerchant, Name: "GetFindingSummary", Level: LevelRead,
		Doc:       "GetFindingSummary counts what the bell shows: open issues that need a person, neither acknowledged nor snoozed.",
		Responses: []Reply{{200, billing.FindingSummary{}}}, Errors: codes("service_unavailable"), Handler: h(handlers.AdminFindingSummary)},
	{Method: POST, Path: "/v1/merchant/findings/acknowledge", Group: MerchantConfig, Auth: AuthMerchant, Name: "AcknowledgeFindings", Level: LevelUpdate,
		Doc: "AcknowledgeFindings acknowledges the current episode of 1 to 100 open findings, every record of each: " +
			"they leave the bell and alert no more until one opens again.",
		Request: billing.AcknowledgeFindingsParams{}, Responses: []Reply{{200, billing.FindingResults{}}}, Errors: codes("invalid_param", "invalid_query", "service_unavailable"), Handler: h(handlers.AdminAcknowledgeFindings)},
	{Method: POST, Path: "/v1/merchant/findings/snooze", Group: MerchantConfig, Auth: AuthMerchant, Name: "SnoozeFindings", Level: LevelUpdate,
		Doc: "SnoozeFindings hides the current episode of 1 to 100 open findings from the bell and the queue until " +
			"params.Until (null wakes them), unless one grows graver or opens again; an alert not yet sent waits " +
			"for the end.",
		Request: billing.SnoozeFindingsParams{}, Responses: []Reply{{200, billing.FindingResults{}}}, Errors: codes("invalid_param", "invalid_query", "service_unavailable"), Handler: h(handlers.AdminSnoozeFindings)},
	{Method: GET, Path: "/v1/merchant/findings/{id}", Group: MerchantConfig, Auth: AuthMerchant, Name: "GetFinding", Level: LevelRead,
		Args:      []any{billing.FindingID{}},
		Doc:       "GetFinding returns one finding with its evidence and recommendation.",
		Responses: []Reply{{200, billing.Finding{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"), Handler: h(handlers.AdminGetFinding)},
	{Method: GET, Path: "/v1/merchant/findings/{id}/subjects", Group: MerchantConfig, Auth: AuthMerchant, Name: "ListFindingSubjects", Level: LevelRead,
		Args:  []any{billing.FindingID{}},
		Doc:   "ListFindingSubjects pages the records a finding's cause affects, the open ones unless params.IncludeCleared, in key order.",
		Query: billing.FindingSubjectListParams{}, Responses: []Reply{{200, billing.ListPage[billing.FindingSubject]{}}}, Errors: codes("invalid_cursor", "invalid_param", "resource_not_found", "service_unavailable"), Handler: h(handlers.AdminListFindingSubjects)},
	{Method: POST, Path: "/v1/merchant/provider-intents/cancel", Group: MerchantConfig, Auth: AuthMerchant, Name: "CancelProviderIntents", Level: LevelUpdate, Person: true,
		Doc: "CancelProviderIntents cancels the merchant's queued provider operations that never ran: those IDs, " +
			"Type and OriginReason name together (at least one), pending or waiting to retry. One in flight, unknown or " +
			"past its submission is left and reported as skipped. Each canceled operation's reason names who and why; " +
			"DryRun reports what would be canceled and changes nothing. Only a person signed in, or the in-process host, " +
			"cancels.",
		Request: billing.CancelProviderIntentsParams{}, Responses: []Reply{{200, billing.ProviderIntentCancelResult{}}}, Errors: codes("invalid_param", "person_required", "service_unavailable"), Handler: h(handlers.CancelProviderIntents)},
	{Method: POST, Path: "/v1/merchant/findings/{id}/resolve", Group: MerchantConfig, Auth: AuthMerchant, Name: "ResolveFinding", Level: LevelUpdate,
		Args: []any{billing.FindingID{}},
		Doc: "ResolveFinding approves the recommendation of one open finding, or of one of its records " +
			"(params.SubjectKey), or resolves the finding's episode: a person handled its cause. Approving a " +
			"refund, cancellation or product-access recommendation also needs what that action's own route " +
			"needs: merchant:customer:manage. A finding of kept provider facts (an orphan cause) is never " +
			"resolved whole: fixing its cause places them, and one is discarded only by dismissing its record " +
			"with notes saying why.",
		Request: billing.ResolveFindingParams{}, Responses: []Reply{{200, billing.FindingResolution{}}}, Errors: codes("finding_action_failed", "finding_not_actionable", "finding_requires_merchant_config", "idempotency_key_reused", "invalid_param", "payment_not_found", "payment_not_refundable", "rebill_terms_committed", "refund_failed", "refund_rail_unavailable", "refund_unsupported", "resource_conflict", "resource_not_found", "service_unavailable"), Bind: func(e *Env) router.Handler { return h(handlers.AdminResolveFinding(e.staffCan)) }},
}
