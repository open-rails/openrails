package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/router"
)

var deploymentIncidentRoutes = []Route{
	{Method: GET, Path: "/v1/deployment/incidents", Group: MerchantConfig, Auth: AuthRoot, UnboundRoot: true, NoConn: true,
		Name: "ListDeploymentIncidents", Level: LevelRead, Permission: Pair{Root: billing.RootConfigRead},
		Doc:   "ListDeploymentIncidents pages the deployment's own incidents, open by default, most severe first and then oldest. It rejects scope=merchant and psp_id with invalid_param.",
		Query: billing.IncidentListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Incident]{}}}, Errors: codes("invalid_cursor", "invalid_param", "service_unavailable"),
		Handler: h(handlers.ListIncidents(nil))},
	{Method: GET, Path: "/v1/deployment/incidents/{id}", Group: MerchantConfig, Auth: AuthRoot, UnboundRoot: true, NoConn: true,
		Name: "GetDeploymentIncident", Level: LevelRead, Permission: Pair{Root: billing.RootConfigRead},
		Doc:       "GetDeploymentIncident returns a deployment incident with its evidence and available actions.",
		Responses: []Reply{{200, billing.Incident{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"),
		Handler: h(handlers.GetIncident(nil))},
	{Method: GET, Path: "/v1/deployment/incidents/{id}/items", Group: MerchantConfig, Auth: AuthRoot, UnboundRoot: true, NoConn: true,
		Name: "ListDeploymentIncidentItems", Level: LevelRead, Permission: Pair{Root: billing.RootConfigRead},
		Doc:   "ListDeploymentIncidentItems pages a deployment incident's open items in key order. IncludeCleared also includes cleared items.",
		Query: billing.IncidentItemListParams{}, Responses: []Reply{{200, billing.ListPage[billing.IncidentItem]{}}}, Errors: codes("invalid_cursor", "invalid_param", "resource_not_found", "service_unavailable"),
		Handler: h(handlers.ListIncidentItems(nil))},
	{Method: POST, Path: "/v1/deployment/incidents/{id}/acknowledge", Group: MerchantConfig, Auth: AuthRoot, UnboundRoot: true, NoConn: true,
		Name: "AcknowledgeDeploymentIncident", Level: LevelUpdate, Permission: Pair{Root: billing.RootConfigManage},
		Doc:       "AcknowledgeDeploymentIncident records that someone is handling an open deployment incident.",
		Responses: []Reply{{200, billing.Incident{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"),
		Handler: h(handlers.AcknowledgeIncident(nil))},
	{Method: POST, Path: "/v1/deployment/incidents/{id}/snooze", Group: MerchantConfig, Auth: AuthRoot, UnboundRoot: true, NoConn: true,
		Name: "SnoozeDeploymentIncident", Level: LevelUpdate, Permission: Pair{Root: billing.RootConfigManage},
		Doc:     "SnoozeDeploymentIncident hides an open deployment incident until Until (null wakes it), unless it grows graver or opens again.",
		Request: billing.SnoozeIncidentParams{}, Responses: []Reply{{200, billing.Incident{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"),
		Handler: h(handlers.SnoozeIncident(nil))},
	{Method: POST, Path: "/v1/deployment/incidents/{id}/dismiss", Group: MerchantConfig, Auth: AuthRoot, UnboundRoot: true, NoConn: true,
		Name: "DismissDeploymentIncident", Level: LevelUpdate, Permission: Pair{Root: billing.RootConfigManage},
		Doc:     "DismissDeploymentIncident accepts an open deployment incident, saying why. An item may be dismissed on its own.",
		Request: billing.DismissIncidentParams{}, Responses: []Reply{{200, billing.Incident{}}}, Errors: codes("incident_not_actionable", "invalid_param", "resource_conflict", "resource_not_found", "service_unavailable"),
		Handler: h(handlers.DismissIncident(nil))},
	{Method: POST, Path: "/v1/deployment/incidents/{id}/resolve", Group: MerchantConfig, Auth: AuthRoot, UnboundRoot: true, NoConn: true,
		Name: "ResolveDeploymentIncident", Level: LevelUpdate, Permission: Pair{Root: billing.RootConfigManage},
		Doc:     "ResolveDeploymentIncident records that a person handled the cause of a deployment incident or one of its items. Resetting a deployment breaker also requires root:admin-rate-limits:unlock and a different person from the one who opened it.",
		Request: billing.ResolveIncidentParams{}, Responses: []Reply{{200, billing.Incident{}}}, Errors: codes("authorization_unavailable", "incident_not_actionable", "invalid_param", "permission_required", "person_required", "resource_conflict", "resource_not_found", "service_unavailable"),
		Bind: func(e *Env) router.Handler { return h(handlers.ResolveIncident(nil, e.holdCan)) }},
	{Method: POST, Path: "/v1/deployment/incidents/{id}/notices/{job_id}/retry", Group: MerchantConfig, Auth: AuthRoot, UnboundRoot: true, NoConn: true,
		Name: "RetryDeploymentIncidentNotice", Level: LevelUpdate, Permission: Pair{Root: billing.RootConfigManage}, Person: true,
		Doc:       "RetryDeploymentIncidentNotice requeues the retained, failed River job for a current critical deployment incident notice after its route is repaired. It keeps the original notice identity and audience. Repeating a retry of an active or completed job has no effect.",
		Responses: []Reply{{204, nil}}, Errors: codes("invalid_param", "person_required", "resource_conflict", "resource_not_found", "service_unavailable"),
		Handler: h(handlers.RetryIncidentNotice(nil))},
}
