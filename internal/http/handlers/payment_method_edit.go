package handlers

import (
	"net/http"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/rails"
	billingservice "github.com/open-rails/openrails/internal/service"
)

const editPaymentMethodTimeout = 25 * time.Second

// UpdatePaymentMethod (PATCH /me/payment-methods/{id}) edits a saved card in
// place: its expiry and billing details, pushed to its holder, and whether it
// is kept for one-click buys. The card number never changes.
func UpdatePaymentMethod(r *httprequest.Request) {
	user := r.GetUser()
	if user == nil {
		r.ErrorCode(billing.CodeAuthenticationRequired, "")
		return
	}
	var body billing.UpdatePaymentMethodParams
	if !r.BindJSON(&body) {
		return
	}
	methodID, err := billing.ParsePaymentMethodID(r.Param("id"))
	if err != nil || methodID.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid payment method id").WithParam("id"))
		return
	}
	if (body.ExpMonth == nil) != (body.ExpYear == nil) {
		r.APIError(api.Coded(billing.CodeInvalidParam, "exp_month and exp_year change together").WithParam("exp_month"))
		return
	}
	if body.ExpMonth != nil {
		month, year := *body.ExpMonth, *body.ExpYear
		now := r.Clock.Now()
		if month < 1 || month > 12 || year < 2000 || year > 2199 || year < now.Year() || year == now.Year() && month < int(now.Month()) {
			r.APIError(api.Coded(billing.CodeInvalidParam, "exp_month and exp_year must name a month not yet past").WithParam("exp_month"))
			return
		}
	}
	if refuseCardNumber(r, body) || !cardTransportAdmitted(r) {
		return
	}
	customer, _ := billing.ParseCustomerID(user.ID)
	svc, err := billingservice.New(r.Log, r.State)
	if err != nil {
		r.InternalError("billing service unavailable", err)
		return
	}
	ctx, cancel := r.Budget(editPaymentMethodTimeout)
	defer cancel()
	if err := svc.EditPaymentMethod(ctx, customer.UUID(), methodID.UUID(), body); err != nil {
		if rails.IsTransportAmbiguous(err) {
			r.APIError(api.Coded(billing.CodeProviderOutcomeUnknown, "The payment provider did not confirm whether the change was made. Refresh your payment methods before trying again."))
			return
		}
		writeRefusal(r, err, "Failed to change payment method")
		return
	}
	writeOwnedPaymentMethod(r, customer, methodID)
}

func writeOwnedPaymentMethod(r *httprequest.Request, customer billing.CustomerID, methodID billing.PaymentMethodID) {
	pm, ok := ownedPaymentMethod(r, methodID.UUID(), customer.String())
	if !ok {
		return
	}
	writePaymentMethod(r, http.StatusOK, customer, pm)
}
