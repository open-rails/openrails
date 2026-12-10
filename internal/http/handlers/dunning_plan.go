package handlers

import (
	"github.com/open-rails/openrails/billing"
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
	plan, err := subscriptions.ResumedBacklogPlan(r.Request.Context(), r.State.DB, mid, r.Clock.Now())
	if err != nil {
		r.InternalError("dunning plan could not be read", err)
		return
	}
	if len(plan.Cases) > 0 {
		customerIDs := make([]billing.CustomerID, len(plan.Cases))
		for i, c := range plan.Cases {
			customerIDs[i] = c.CustomerID
		}
		contacts := customerContacts(r, customerIDs)
		for i := range plan.Cases {
			plan.Cases[i].CustomerContact = contacts[plan.Cases[i].CustomerID]
		}
	}
	r.SuccessJSON(plan)
}
