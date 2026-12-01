package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/router"
)

// pendingActionsRoutes are the merchant's one inbox of decisions: what
// OpenRails would do were its controls open, the provider operations waiting
// for them, and the changes it proposes and will not make without a person.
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
	{Method: GET, Path: "/v1/merchant/pending-actions/proposals", Group: MerchantConfig, Auth: AuthMerchant, Name: "ListProposals", Level: LevelRead, Permission: needPendingActionsRead,
		Doc: "ListProposals pages the changes OpenRails will not make without a person: what a read of the merchant's " +
			"providers found. Open ones unless Status is set, most severe first, then oldest; params narrow them to a PSP, " +
			"a change kind or what raised them. Pull names the PSP import whose pull raised them.",
		Query: billing.ProposalListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Finding]{}}}, Errors: codes("invalid_cursor", "invalid_param", "invalid_query", "service_unavailable"), Handler: h(handlers.ListProposals)},
	{Method: POST, Path: "/v1/merchant/pending-actions/proposals/approve", Group: MerchantConfig, Auth: AuthMerchant, Name: "ApproveProposals", Level: LevelUpdate, Permission: needPendingActions, Person: true, IdempotencyKey: true,
		Doc: "ApproveProposals applies 1 to 100 proposals, each in its own transaction, under one approval run " +
			"that `openrails undo-run` reverses. Only a person signed in, or the in-process host, approves; " +
			"a change that refunds, revokes or cancels also needs merchant:customer:manage. idempotencyKey is " +
			"required: a retry with it answers the first call's results.",
		Request: billing.ApproveProposalsParams{}, Responses: []Reply{{200, billing.ProposalResults{}}}, Errors: codes("finding_not_actionable", "idempotency_key_in_use", "idempotency_key_required", "idempotency_key_reused", "invalid_param", "person_required", "service_unavailable"), Bind: func(e *Env) router.Handler { return h(handlers.ApproveProposals(e.staffCan)) }},
	{Method: POST, Path: "/v1/merchant/pending-actions/proposals/dismiss", Group: MerchantConfig, Auth: AuthMerchant, Name: "DismissProposals", Level: LevelUpdate, Permission: needPendingActions, Person: true,
		Doc: "DismissProposals closes 1 to 100 proposals without applying them; notes are required. Only a person " +
			"signed in, or the in-process host, dismisses.",
		Request: billing.DismissProposalsParams{}, Responses: []Reply{{200, billing.ProposalResults{}}}, Errors: codes("invalid_param", "person_required", "service_unavailable"), Handler: h(handlers.DismissProposals)},
}
