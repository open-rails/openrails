package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/service"
)

// pendingActionsRoutes expose the merchant's durable staged/held action queue
// and per-action approve/discard controls.
var pendingActionsRoutes = []Route{
	{Method: GET, Path: "/v1/pending-actions", Group: MerchantConfig, Auth: AuthMerchant, Name: "ListPendingActions", Level: LevelRead, Permission: needPendingActionsRead,
		Doc: "ListPendingActions returns one cursor page of the merchant's concrete staged/held actions across billing.actions, " +
			"ordered by (next_attempt_at, id), along with current controls, per-item blockers and capabilities, and merchant-wide totals by category and currency.",
		Query: billing.PendingActionsParams{}, Responses: []Reply{{200, billing.PendingActions{}}}, Errors: codes("invalid_cursor", "invalid_query", "service_unavailable"), Handler: h(handlers.ListPendingActions), Service: (*service.Service).ListPendingActions},
	{Method: POST, Path: "/v1/pending-actions/approve", Group: MerchantConfig, Auth: AuthMerchant, Name: "ApprovePendingActions", Level: LevelUpdate, Permission: needPendingActions,
		Doc: "ApprovePendingActions records operator approval on named waiting system actions. Per-action approval NEVER bypasses readonly writes or a disarmed book; " +
			"under readonly it records pre-approval only. Under limited writes it wakes only the approved actions immediately (and with destructive_confirmed=true records a single-action destructive admission to clear disarmed for that action alone).",
		Request: billing.ApprovePendingActionsParams{}, Responses: []Reply{{200, billing.ApprovePendingActionsResult{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"), Handler: h(handlers.ApprovePendingActions), Service: (*service.Service).ApprovePendingActions},
	{Method: POST, Path: "/v1/pending-actions/discard", Group: MerchantConfig, Auth: AuthMerchant, Name: "DiscardPendingActions", Level: LevelUpdate, Permission: needPendingActions,
		Doc:     "DiscardPendingActions permanently discards named unsubmitted staged actions under any write posture including readonly.",
		Request: billing.DiscardPendingActionsParams{}, Responses: []Reply{{200, billing.DiscardPendingActionsResult{}}}, Errors: codes("invalid_param", "service_unavailable"), Handler: h(handlers.DiscardPendingActions), Service: (*service.Service).DiscardPendingActions},
}
