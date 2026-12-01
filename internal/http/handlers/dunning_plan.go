package handlers

import (
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// GetDunningPlan answers the merchant's resumed dunning backlog as its daily
// budget will take it.
func GetDunningPlan(r *httprequest.Request) {
	mid, ok := readScope(r)
	if !ok {
		return
	}
	plan, err := subscriptions.ResumedBacklogPlan(r.Request.Context(), r.State.DB, mid, r.Clock.Now().UTC())
	if err != nil {
		r.InternalError("dunning plan could not be read", err)
		return
	}
	r.SuccessJSON(plan)
}
