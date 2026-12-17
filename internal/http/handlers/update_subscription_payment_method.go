package handlers

import (
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"

	httprequest "github.com/open-rails/openrails/internal/http/request"
	billingservice "github.com/open-rails/openrails/internal/service"
)

type UpdateSubscriptionPaymentMethodBody = billing.SetSubscriptionPaymentMethodParams

func SetSubscriptionPaymentMethod(r *httprequest.Request) {
	user := r.GetUser()
	updateSubscriptionPaymentMethod(r, user.ID, true)
}

func AdminUpdateSubscriptionPaymentMethod(r *httprequest.Request) {
	updateSubscriptionPaymentMethod(r, "", false)
}

func updateSubscriptionPaymentMethod(r *httprequest.Request, authenticatedUserID string, enforceOwnership bool) {
	subscriptionIDStr := r.Param("id")
	if subscriptionIDStr == "" {
		r.ErrorCode(billing.CodeInvalidParam, "subscription ID required")
		return
	}
	typedSubscriptionID, err := billing.ParseSubscriptionID(subscriptionIDStr)
	if err != nil || typedSubscriptionID.IsZero() {
		r.ErrorCode(billing.CodeInvalidParam, "Invalid subscription ID format")
		return
	}
	subscriptionID := typedSubscriptionID.UUID()

	var req UpdateSubscriptionPaymentMethodBody
	if !r.BindJSON(&req) {
		return
	}
	var methodID *uuid.UUID
	if req.PaymentMethodID != nil {
		if req.PaymentMethodID.IsZero() {
			r.ErrorCode(billing.CodeInvalidParam, "Invalid payment_method_id format")
			return
		}
		id := req.PaymentMethodID.UUID()
		methodID = &id
	}

	svc, ok := billingService(r)
	if !ok {
		return
	}

	ctx, cancel := r.Budget(15 * time.Second)
	defer cancel()

	if err := svc.UpdateSubscriptionPaymentMethod(ctx, billingservice.UpdateSubscriptionPaymentMethodInput{
		SubscriptionID:      subscriptionID,
		MethodID:            methodID,
		AuthenticatedUserID: authenticatedUserID,
		EnforceOwnership:    enforceOwnership,
	}); err != nil {
		writeRefusal(r, err, "Failed to update payment method")
		return
	}
	writeUpdatedSubscription(r, authenticatedUserID, enforceOwnership, subscriptionID)
}

// writeUpdatedSubscription answers the subscription after its payment method
// changed, as the caller's audience reads it.
func writeUpdatedSubscription(r *httprequest.Request, userID string, customer bool, id uuid.UUID) {
	if customer {
		writeMySubscription(r, userID, id, nil)
		return
	}
	writeMerchantSubscription(r, id)
}
