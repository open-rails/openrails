package handlers

import (
	"time"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// customerContacts are the directory contacts of a staff list's customers
// (Service.CustomerContacts).
func customerContacts(r *httprequest.Request, customers []billing.CustomerID) map[billing.CustomerID]*billing.CustomerContact {
	svc, ok := billingService(r)
	if !ok {
		return nil
	}
	return svc.CustomerContacts(r.Request.Context(), customers)
}

// instant is t, nil when zero.
func instant(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

// GetAdminSubscriptions is one page of the merchant's subscriptions,
// newest first.
func GetAdminSubscriptions(r *httprequest.Request) {
	var params billing.SubscriptionListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.ListSubscriptions(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "failed to list subscriptions")
		return
	}
	r.SuccessJSON(out)
}

func GetAdminSubscription(r *httprequest.Request) {
	id, err := billing.ParseSubscriptionID(r.Param("id"))
	if err != nil {
		r.ErrorCode(billing.CodeInvalidParam, "invalid subscription ID")
		return
	}
	writeMerchantSubscription(r, id.UUID())
}
