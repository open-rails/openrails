package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/router"
)

// pendingActionsRoutes are what OpenRails would do for the merchant were its
// controls open, and the provider operations waiting for them, which a
// person approves or denies.
var pendingActionsRoutes = []Route{
	{Method: GET, Path: "/v1/merchant/forecast", Group: MerchantConfig, Auth: AuthMerchant, Name: "GetForecast", Level: LevelRead, Permission: needPendingActionsRead,
		Doc: "GetForecast is everything OpenRails would do for the merchant at params.At (now when none) were its writes full, " +
			"its rebills released and its destructive actions armed, computed from its current data without writing anything: " +
			"the charges, ends, provider writes, messages and changes the billing pass would decide and the provider operations " +
			"already queued, each with what would still hold it and the controls that hold it now, and totals per category and currency.",
		Query: billing.ForecastParams{}, Responses: []Reply{{200, billing.Forecast{}}}, Errors: codes("invalid_query", "service_unavailable"), Handler: h(handlers.GetForecast)},
	{Method: GET, Path: "/v1/merchant/pending-actions", Group: MerchantConfig, Auth: AuthMerchant, Name: "ListPendingActions", Level: LevelRead, Permission: needPendingActionsRead,
		Doc: "ListPendingActions pages the merchant's provider operations that have not run, oldest first, each with the " +
			"merchant's controls that hold it (its blockers) and whether a person may approve or deny it; params filter them.",
		Query: billing.PendingActionListParams{}, Responses: []Reply{{200, billing.ListPage[billing.PendingAction]{}}}, Errors: codes("invalid_cursor", "invalid_param", "invalid_query", "service_unavailable"), Handler: h(handlers.ListPendingActions)},
	{Method: POST, Path: "/v1/merchant/pending-actions/approve", Group: MerchantConfig, Auth: AuthMerchant, Name: "ApprovePendingActions", Level: LevelUpdate, Permission: needPendingActions, Person: true,
		Doc: "ApprovePendingActions makes each waiting system operation the params name the approver's request, recorded with " +
			"its reason in the operations history: it runs under limited writes at once, is no longer held by held rebills, " +
			"and under readonly runs only once writes are above readonly; destructive arming still holds a destructive one. " +
			"A filtered approval names the number it approves (Expect); DryRun reports it and changes nothing. Only a person " +
			"signed in, or the in-process host, approves. Proposals it names are approved as ApproveProposals approves them, " +
			"needing what that route and each change's own route need.",
		Request: billing.PendingActionDecisionParams{}, Responses: []Reply{{200, billing.PendingActionDecision{}}}, Errors: codes("expected_count_mismatch", "finding_not_actionable", "invalid_param", "permission_required", "person_required", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.ApprovePendingActions(e.staffCan)) }},
	{Method: POST, Path: "/v1/merchant/pending-actions/deny", Group: MerchantConfig, Auth: AuthMerchant, Name: "DenyPendingActions", Level: LevelUpdate, Permission: needPendingActions, Person: true,
		Doc: "DenyPendingActions cancels each operation the params name that never reached its provider, recorded with its " +
			"reason in the operations history, as CancelProviderIntents does; one in flight, unknown, past its submission or " +
			"a collection is left and reported as skipped. A filtered denial names the number it denies (Expect); DryRun " +
			"reports it and changes nothing. Proposals it names are dismissed with the reason, as DismissProposals does. Only a person " +
			"signed in, or the in-process host, denies.",
		Request: billing.PendingActionDecisionParams{}, Responses: []Reply{{200, billing.PendingActionDecision{}}}, Errors: codes("expected_count_mismatch", "invalid_param", "permission_required", "person_required", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.DenyPendingActions(e.staffCan)) }},
}
