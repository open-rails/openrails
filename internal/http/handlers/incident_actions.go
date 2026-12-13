package handlers

import (
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/incidentactions"
	billingservice "github.com/open-rails/openrails/internal/service"
)

// ActOnIncident handles POST /v1/incidents/{id}/actions/{action}: a
// person approves one of the open incident's actions, saying why. It needs
// the action's own permission pair (can), re-checks the facts it acts on
// before anything is sent (incident_facts_moved when they moved), and
// records on each item who approved it: the item clears once its work
// completes. A hold's release and discard act on the operations it holds.
func ActOnIncident(root RootCan, can PermCan, staff StaffCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		var req billing.IncidentActionParams
		if !r.BindJSON(&req) {
			return
		}
		reason := strings.TrimSpace(req.Reason)
		if reason == "" || len(reason) > 1024 {
			r.APIError(api.Coded(billing.CodeInvalidParam, "an action says why (at most 1024 bytes)").WithParam("reason"))
			return
		}
		row, mid, ok := loadIncident(r, root)
		if !ok {
			return
		}
		action := incidents.Action(r.Param("action"))
		t, _ := incidents.Lookup(row.Type)
		spec, known := incidents.Spec(action)
		switch {
		case !known || !t.Offers(action, row.Subject) || mid == uuid.Nil:
			r.ErrorCode(billing.CodeIncidentNotActionable, "a "+row.Type+" incident offers no action "+string(action))
			return
		case row.State != incidents.StateOpen:
			r.ErrorCode(billing.CodeResourceConflict, "the incident is "+row.State)
			return
		}
		if err := can(r, spec.Merchant, spec.Root); err != nil {
			refuseStaffCan(r, err)
			return
		}
		if route, limited := IncidentActionRoutes[action]; limited {
			if err := staff(r, route, incidentActionWeight(req)); err != nil {
				refuseStaffCan(r, err)
				return
			}
		}
		svc, ok := billingService(r)
		if !ok {
			return
		}
		actions := incidentactions.New(r.Log, incidentactions.Deps{
			DB:                           r.State.DB,
			Clock:                        r.State.Clock,
			Config:                       r.State.Config,
			DestructiveAdmissions:        r.State.DestructiveAdmissions,
			SubscriptionRepo:             r.State.SubscriptionRepo,
			PriceService:                 r.State.PriceService,
			PaymentService:               r.State.PaymentService,
			AdminSubscriptionService:     r.State.AdminSubscriptionService,
			EntitlementService:           r.State.EntitlementService,
			SubscriptionLifecycleService: r.State.SubscriptionLifecycleService,
			PullClients:                  r.State.PullClients,
			Refunds:                      svc,
			RefusalOf:                    billingservice.RefusalOf,
			Intents:                      r.State.IntentRunner,
			CheckEngineTakeoverReady:     r.State.Collector.CheckEngineTakeoverReady,
		})
		res, err := actions.ActOnIncident(r.Request.Context(), row, mid, action, req)
		if err != nil {
			writeRefusal(r, err, "incident action failed")
			return
		}
		r.SuccessJSON(res)
	}
}

// IncidentActionRoutes are the routes whose operation limit an action spends, as
// running their effect.
var IncidentActionRoutes = map[incidents.Action]string{
	incidents.ActionGrantAccess: "POST /v1/entitlement-grants",
}

// incidentActionWeight is how many operations an incident action spends
// against its route's rate limit: one per named item (clamped to
// billing.MaxBatchItems), or one when items is omitted.
func incidentActionWeight(req billing.IncidentActionParams) int64 {
	if len(req.Items) == 0 {
		return 1
	}
	return int64(min(len(req.Items), billing.MaxBatchItems))
}
