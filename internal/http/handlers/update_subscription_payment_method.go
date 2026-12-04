package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"

	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
)

type UpdateSubscriptionPaymentMethodBody = billing.SetSubscriptionPaymentMethodParams

func SetSubscriptionPaymentMethod(r *httprequest.Request) {
	user := r.GetUser()
	if user == nil {
		r.ErrorCode(billing.CodeAuthenticationRequired, "Authentication required")
		return
	}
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
	// null clears the subscription's own card: it follows the default.
	var methodID *uuid.UUID
	if req.PaymentMethodID != nil {
		if req.PaymentMethodID.IsZero() {
			r.ErrorCode(billing.CodeInvalidParam, "Invalid payment_method_id format")
			return
		}
		id := req.PaymentMethodID.UUID()
		methodID = &id
	}

	ctx, cancel := r.Budget(15 * time.Second)
	defer cancel()

	subscription, err := r.State.SubscriptionRepo.GetByID(ctx, subscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			r.ErrorCode(billing.CodeResourceNotFound, "Subscription not found")
			return
		}
		r.Log.ErrorContext(ctx, "Failed to get subscription", logx.Err(err), "subscription_id", subscriptionID)
		r.ErrorCode(billing.CodeInternalError, "Failed to retrieve subscription")
		return
	}

	targetUserID := subscription.CustomerID.String()
	if enforceOwnership && targetUserID != authenticatedUserID {
		r.ErrorCode(billing.CodeResourceNotFound, "Subscription not found")
		return
	}
	origin, originReason := intents.OriginUser, "user payment-method swap"
	if !enforceOwnership {
		origin, originReason = intents.OriginAdmin, "admin payment-method swap"
	}
	verify := r.State.RecurringVerifier(subscription.MerchantID, origin)

	if subscription.CollectionPolicy == models.CollectionPolicyEngine {
		selectMethod := r.State.SubscriptionLifecycleService.UpdateEnginePaymentMethod
		if !enforceOwnership {
			selectMethod = r.State.SubscriptionLifecycleService.UpdateEnginePaymentMethodForStaff
		}
		if err := selectMethod(ctx, subscription.ID, subscription.CustomerID, methodID, verify); err != nil {
			writeMoveRefusal(r, err, "Failed to select payment method")
			return
		}
		writeUpdatedSubscription(r, authenticatedUserID, enforceOwnership, subscription.ID)
		return
	}
	if !rails.IsNMI(subscription.Rail) {
		r.ErrorCode(billing.CodeInvalidParam, "Only NMI-backed subscriptions can have their payment method updated")
		return
	}

	if subscription.Status != models.StatusActive && subscription.Status != models.StatusPastDue && subscription.Status != models.StatusAwaitingMethod {
		r.ErrorCode(billing.CodeInvalidParam, "Cannot update payment method for canceled subscriptions")
		return
	}

	if enforceOwnership {
		accepted, err := intents.EnqueueNMIRecurringConfirmation(ctx, r.State.DB, r.State.Clock, subscription.ID, subscription.CustomerID, methodID)
		if err != nil {
			writeMoveRefusal(r, err, "Failed to confirm payment method")
			return
		}
		if accepted != nil {
			var result = *accepted
			if accepted.Status == intents.StatusUnknownNeedsVerify {
				result, err = r.State.IntentRunner().VerifyByID(ctx, accepted.ID)
			} else {
				result, err = r.State.IntentRunner().ExecuteFirstByID(ctx, accepted.ID)
			}
			if err != nil {
				writeMoveRefusal(r, err, "Failed to confirm payment method")
				return
			}
			switch result.Status {
			case intents.StatusSucceeded:
				writeUpdatedSubscription(r, authenticatedUserID, true, subscription.ID)
			case intents.StatusFailedTerminal:
				var answer struct {
					ResponseCode int `json:"response_code"`
				}
				if json.Unmarshal(result.ResultEvidence, &answer) == nil && answer.ResponseCode >= 200 && answer.ResponseCode < 300 {
					r.APIError(paymentRefusalError(strconv.Itoa(answer.ResponseCode)))
				} else {
					r.ErrorCode(billing.CodeResourceConflict, "The subscription or card changed; this confirmation no longer applies")
				}
			default:
				r.ErrorCode(billing.CodeResourceConflict, "Card confirmation is still processing; no payment will be retried until it is confirmed")
			}
			return
		}
	}

	// The card the schedule moves to: the named one, or the default it then
	// follows. Onto the card it already bills, nothing reaches the provider.
	move, err := r.State.SubscriptionLifecycleService.PlanNMIScheduleMove(ctx, subscription.ID, methodID)
	if err != nil {
		writeMoveRefusal(r, err, "Failed to update payment method")
		return
	}
	if move == nil {
		writeUpdatedSubscription(r, authenticatedUserID, enforceOwnership, subscription.ID)
		return
	}
	paymentMethodID := move.Target

	paymentMethod, err := payments.NewPaymentMethodRepo(r.State.DB).ValidatePaymentMethodOperation(ctx, paymentMethodID, targetUserID)
	if err != nil {
		switch {
		case errors.Is(err, payments.ErrPaymentMethodNotFound):
			r.ErrorCode(billing.CodeResourceNotFound, "Payment method not found")
			return
		case errors.Is(err, payments.ErrPaymentMethodAccessDenied):
			r.ErrorCode(billing.CodeResourceNotFound, "Payment method not found")
			return
		default:
			r.Log.ErrorContext(ctx, "Failed to validate payment method ownership", logx.Err(err), "payment_method_id", paymentMethodID, "user_id", targetUserID)
			r.ErrorCode(billing.CodeInternalError, "Failed to validate payment method")
			return
		}
	}

	if !rails.IsNMI(paymentMethod.Rail) {
		r.ErrorCode(billing.CodeInvalidParam, "Only NMI-backed payment methods can be used")
		return
	}
	if !rails.SameRail(paymentMethod.Rail, subscription.Rail) {
		r.ErrorCode(billing.CodeInvalidParam, "Payment method belongs to a different payment provider")
		return
	}
	if err := subscriptions.ValidatePaymentMethodProviderAccount(ctx, r.State.DB.Gen(ctx), paymentMethod, subscription); errors.Is(err, subscriptions.ErrPaymentMethodProviderAccountMismatch) {
		writePaymentMethodPSPMismatch(r)
		return
	} else if err != nil {
		writeRefusal(r, err, "Failed to update payment method")
		return
	}
	if err := subscriptions.ValidatePaymentMethodSourceCustody(paymentMethod); err != nil {
		writeRefusal(r, err, "Failed to update payment method")
		return
	}

	// Pre-flight: resolve the rail read-only so misconfiguration surfaces as
	// 503 immediately (the intent handler re-resolves at execution time).
	checker, hasChecker := rails.As[rails.WriteReadinessChecker](r.State.Rails, subscription.Rail)
	if !hasChecker {
		r.Log.ErrorContext(ctx, "NMI rail readiness checker not wired", "rail", subscription.Rail)
		r.ErrorCode(billing.CodeInternalError, "Failed to resolve payment rail")
		return
	}
	ok, err := checker.CheckArmed(ctx, rails.PSPTarget{MerchantID: billing.MerchantID(subscription.MerchantID), ID: subscription.PspID, Rail: subscription.Rail})
	if err != nil {
		r.Log.ErrorContext(ctx, "failed to resolve NMI PSP for subscription", logx.Err(err), "subscription_id", subscription.ID)
		r.ErrorCode(billing.CodeInternalError, "Failed to resolve payment rail")
		return
	}
	if !ok {
		r.Log.ErrorContext(ctx, "NMI client not found for subscription PSP", "rail", subscription.Rail, "psp", strings.ToLower(string(subscription.Rail)))
		r.ErrorCode(billing.CodeServiceUnavailable, "Payment rail not available")
		return
	}

	// The schedule's recurring agreement moves to the card: a card without a
	// recurring lineage on this account is verified first, customer present.
	if err := r.State.SubscriptionLifecycleService.VerifyNMIScheduleMove(ctx, subscription, move, verify); err != nil {
		writeMoveRefusal(r, err, "Failed to update payment method")
		return
	}

	// The swap goes through the durable nmi_payment_source_update intent
	// (write-through), so a lost provider response never leaves local and NMI
	// billing different cards; the intent ledger converges them.
	out, err := r.State.PaymentSourceUpdateIntents.ExecutePaymentSourceUpdate(ctx, subscription, paymentMethod, move.Swap, origin, originReason)
	if err != nil {
		switch {
		case errors.Is(err, subscriptions.ErrPaymentMethodProviderAccountMismatch):
			// The durable seam re-read the target under its row lock and found
			// it attributed to another PSP: a refusal, not a fault.
			writePaymentMethodPSPMismatch(r)
		case errors.Is(err, payments.ErrPaymentMethodNotFound):
			r.ErrorCode(billing.CodeResourceNotFound, "Payment method not found")
		default:
			writeRefusal(r, err, "Failed to update payment method")
		}
		return
	}
	switch {
	case out.Done:
		r.Log.InfoContext(ctx, "Subscription payment method updated successfully", "subscription_id", subscription.ID, "rail_subscription", subscription.RailSubscriptionID, "old_payment_method_id", move.Swap.Old, "new_payment_method_id", paymentMethodID, "follows_default", move.Swap.Follow, "user_id", targetUserID)
		writeUpdatedSubscription(r, authenticatedUserID, enforceOwnership, subscription.ID)
	case out.Terminal && out.Code == intents.EvidenceCodePSPMismatch:
		r.Log.InfoContext(ctx, "Payment-source update refused: provider-account mismatch at execution", "subscription_id", subscription.ID, "payment_method_id", paymentMethodID, "reason", out.Reason)
		writePaymentMethodPSPMismatch(r)
	case out.Terminal && out.Code == string(subscriptions.ErrPaymentMethodNotPSPVaulted.Code):
		writeRefusal(r, subscriptions.ErrPaymentMethodNotPSPVaulted, "Failed to update payment method")
	case out.Terminal:
		r.Log.ErrorContext(ctx, "Failed to update subscription payment source with NMI", "subscription_id", subscription.ID, "rail_subscription", subscription.RailSubscriptionID, "new_vault_id", paymentMethod.RailCustomerRef, "payment_method_id", paymentMethod.ID, "reason", out.Reason)
		r.ErrorCode(billing.CodePaymentMethodUpdateFailed, "")
	default:
		// Ambiguous/parked: neither success nor decline — the durable intent
		// finishes out-of-band and a retried request maps onto the SAME intent.
		r.Log.WarnContext(ctx, "Payment-source update unresolved inline; intent ledger will converge", "subscription_id", subscription.ID, "payment_method_id", paymentMethodID, "reason", out.Reason)
		r.ErrorCode(billing.CodeResourceConflict, intents.ErrPaymentSourceUpdateProcessing.Error())
	}
}

// writeMoveRefusal answers a refused card move: a declined verification, or
// a typed refusal.
func writeMoveRefusal(r *httprequest.Request, err error, internalMessage string) {
	var refused *payments.PaymentMethodError
	if errors.As(err, &refused) {
		writePaymentMethodError(r, refused)
		return
	}
	if db.IsNotFound(err) {
		r.ErrorCode(billing.CodeResourceNotFound, "Not found")
		return
	}
	writeRefusal(r, err, internalMessage)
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

// writePaymentMethodPSPMismatch renders billing.CodePaymentMethodPSPMismatch:
// the named method was vaulted by another provider account than the
// subscription's; nothing reached the provider. Same answer at the HTTP
// pre-check and at the durable seam.
func writePaymentMethodPSPMismatch(r *httprequest.Request) {
	r.APIError(api.NewAPIError(http.StatusConflict, billing.ErrorTypeInvalidRequest, billing.CodePaymentMethodPSPMismatch,
		"This payment method belongs to a different provider account than the subscription. Add the card again on the subscription's provider."))
}
