package handlers

import (
	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mandates"
)

// withMandates sets each subscription's MandateID: the agreement it renews
// under. It answers a 500 on failure.
func withMandates(r *httprequest.Request, subs []billing.Subscription) bool {
	if len(subs) == 0 {
		return true
	}
	ctx := r.Request.Context()
	mid, err := merchant.Require(ctx)
	if err != nil {
		r.InternalError("merchant unresolved", err)
		return false
	}
	ids := make([]uuid.UUID, len(subs))
	for i, s := range subs {
		ids[i] = s.ID.UUID()
	}
	byID, err := mandates.ForSubscriptions(ctx, r.State.DB.Gen(ctx), mid.UUID(), ids)
	if err != nil {
		r.InternalError("failed to read subscription mandates", err)
		return false
	}
	for i := range subs {
		if m, ok := byID[subs[i].ID.UUID()]; ok {
			id := billing.MandateID(m)
			subs[i].MandateID = &id
		}
	}
	return true
}

// writeSubscriptions answers a page of subscriptions with their mandates.
func writeSubscriptions(r *httprequest.Request, page billing.ListPage[billing.Subscription]) {
	if withMandates(r, page.Items) {
		r.SuccessJSON(page)
	}
}

// writeSubscription answers one subscription with its mandate.
func writeSubscription(r *httprequest.Request, sub billing.Subscription) {
	one := []billing.Subscription{sub}
	if withMandates(r, one) {
		r.SuccessJSON(one[0])
	}
}
