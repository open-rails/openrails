package handlers

import (
	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// writeSubscriptions answers a page of subscriptions with their mandates.
func writeSubscriptions(r *httprequest.Request, page billing.ListPage[billing.Subscription]) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	if err := svc.SubscriptionMandates(r.Request.Context(), page.Items); err != nil {
		r.InternalError("failed to read subscription mandates", err)
		return
	}
	r.SuccessJSON(page)
}
