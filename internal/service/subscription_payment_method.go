package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// UpdateSubscriptionPaymentMethodInput holds the inputs for updating a
// subscription's payment method (customer or staff).
type UpdateSubscriptionPaymentMethodInput struct {
	SubscriptionID      uuid.UUID
	MethodID            *uuid.UUID
	AuthenticatedUserID string
	EnforceOwnership    bool
}

var errPaymentMethodPSPMismatch = apperr.New(
	http.StatusConflict,
	billing.CodePaymentMethodPSPMismatch,
	"This payment method belongs to a different provider account than the subscription. Add the card again on the subscription's provider.",
)

// UpdateSubscriptionPaymentMethod validates ownership, rail compatibility, and
// executes either an engine payment-method selection, a customer NMI recurring
// confirmation, or a durable NMI payment-source update intent.
func (s *Service) UpdateSubscriptionPaymentMethod(ctx context.Context, in UpdateSubscriptionPaymentMethodInput) error {
	subscription, err := s.rt.SubscriptionRepo.GetByID(ctx, in.SubscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Subscription not found")
		}
		return err
	}

	targetUserID := subscription.CustomerID.String()
	if in.EnforceOwnership && targetUserID != in.AuthenticatedUserID {
		return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Subscription not found")
	}

	origin, originReason := intents.OriginUser, "user payment-method swap"
	if !in.EnforceOwnership {
		origin, originReason = intents.OriginAdmin, "admin payment-method swap"
	}
	verify := s.rt.RecurringVerifier(subscription.MerchantID, origin)

	if subscription.CollectionPolicy == models.CollectionPolicyEngine {
		selectMethod := s.rt.SubscriptionLifecycleService.UpdateEnginePaymentMethod
		if !in.EnforceOwnership {
			selectMethod = s.rt.SubscriptionLifecycleService.UpdateEnginePaymentMethodForStaff
		}
		if err := selectMethod(ctx, subscription.ID, subscription.CustomerID, in.MethodID, verify); err != nil {
			if db.IsNotFound(err) {
				return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Not found")
			}
			return err
		}
		return nil
	}

	if !rails.IsNMI(subscription.Rail) {
		return apperr.Invalidf("Only NMI-backed subscriptions can have their payment method updated")
	}
	if subscription.Status != models.StatusActive && subscription.Status != models.StatusPastDue {
		return apperr.Invalidf("Cannot update payment method for canceled subscriptions")
	}

	if in.EnforceOwnership {
		accepted, err := intents.EnqueueNMIRecurringConfirmation(ctx, s.rt.DB, s.rt.Clock, subscription.ID, subscription.CustomerID, in.MethodID)
		if err != nil {
			if db.IsNotFound(err) {
				return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Not found")
			}
			return err
		}
		if accepted != nil {
			result := *accepted
			if accepted.Status == intents.StatusUnknownNeedsVerify {
				result, err = s.rt.IntentRunner().VerifyByID(ctx, accepted.ID)
			} else {
				result, err = s.rt.IntentRunner().ExecuteFirstByID(ctx, accepted.ID)
			}
			if err != nil {
				if db.IsNotFound(err) {
					return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Not found")
				}
				return err
			}
			switch result.Status {
			case intents.StatusSucceeded:
				return nil
			case intents.StatusFailedTerminal:
				var answer struct {
					ResponseCode int `json:"response_code"`
				}
				if json.Unmarshal(result.ResultEvidence, &answer) == nil && answer.ResponseCode >= 200 && answer.ResponseCode < 300 {
					return RailPaymentRefusalError("nmi", strconv.Itoa(answer.ResponseCode), "")
				}
				return apperr.New(http.StatusConflict, billing.CodeResourceConflict, "The subscription or card changed; this confirmation no longer applies")
			default:
				return apperr.New(http.StatusConflict, billing.CodeResourceConflict, "Card confirmation is still processing; no payment will be retried until it is confirmed")
			}
		}
	}

	move, err := s.rt.SubscriptionLifecycleService.PlanNMIScheduleMove(ctx, subscription.ID, in.MethodID)
	if err != nil {
		if db.IsNotFound(err) {
			return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Not found")
		}
		return err
	}
	if move == nil {
		return nil
	}
	paymentMethodID := move.Target

	paymentMethod, err := payments.NewPaymentMethodRepo(s.rt.DB).ValidatePaymentMethodOperation(ctx, paymentMethodID, targetUserID)
	if err != nil {
		if errors.Is(err, payments.ErrPaymentMethodNotFound) || errors.Is(err, payments.ErrPaymentMethodAccessDenied) {
			return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Payment method not found")
		}
		return err
	}

	if !rails.IsNMI(paymentMethod.Rail) {
		return apperr.Invalidf("Only NMI-backed payment methods can be used")
	}
	if !rails.SameRail(paymentMethod.Rail, subscription.Rail) {
		return apperr.Invalidf("Payment method belongs to a different payment provider")
	}
	if err := subscriptions.ValidatePaymentMethodProviderAccount(ctx, s.rt.DB.Gen(ctx), paymentMethod, subscription); errors.Is(err, subscriptions.ErrPaymentMethodProviderAccountMismatch) {
		return errPaymentMethodPSPMismatch
	} else if err != nil {
		return err
	}
	if err := subscriptions.ValidatePaymentMethodSourceCustody(paymentMethod); err != nil {
		return err
	}

	checker, hasChecker := rails.As[rails.WriteReadinessChecker](s.rt.Rails, subscription.Rail)
	if !hasChecker {
		if s.Log != nil {
			s.Log.ErrorContext(ctx, "NMI rail readiness checker not wired", "rail", subscription.Rail)
		}
		return api.Coded(billing.CodeInternalError, "Failed to resolve payment rail")
	}
	ok, err := checker.CheckArmed(ctx, rails.PSPTarget{MerchantID: billing.MerchantID(subscription.MerchantID), ID: subscription.PspID, Rail: subscription.Rail})
	if err != nil {
		if s.Log != nil {
			s.Log.ErrorContext(ctx, "failed to resolve NMI PSP for subscription", logx.Err(err), "subscription_id", subscription.ID)
		}
		return api.Coded(billing.CodeInternalError, "Failed to resolve payment rail")
	}
	if !ok {
		if s.Log != nil {
			s.Log.ErrorContext(ctx, "NMI client not found for subscription PSP", "rail", subscription.Rail, "psp", strings.ToLower(string(subscription.Rail)))
		}
		return apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "Payment rail not available")
	}

	if err := s.rt.SubscriptionLifecycleService.VerifyNMIScheduleMove(ctx, subscription, move, verify); err != nil {
		if db.IsNotFound(err) {
			return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Not found")
		}
		return err
	}

	out, err := s.rt.PaymentSourceUpdateIntents.ExecutePaymentSourceUpdate(ctx, subscription, paymentMethod, move.Swap, origin, originReason)
	if err != nil {
		switch {
		case errors.Is(err, subscriptions.ErrPaymentMethodProviderAccountMismatch):
			return errPaymentMethodPSPMismatch
		case errors.Is(err, payments.ErrPaymentMethodNotFound):
			return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Payment method not found")
		default:
			return err
		}
	}
	switch {
	case out.Done:
		if s.Log != nil {
			s.Log.InfoContext(ctx, "Subscription payment method updated successfully",
				"subscription_id", subscription.ID,
				"rail_subscription", subscription.RailSubscriptionID,
				"old_payment_method_id", move.Swap.Old,
				"new_payment_method_id", paymentMethodID,
				"follows_default", move.Swap.Follow,
				"user_id", targetUserID,
			)
		}
		return nil
	case out.Terminal && out.Code == intents.EvidenceCodePSPMismatch:
		if s.Log != nil {
			s.Log.InfoContext(ctx, "Payment-source update refused: provider-account mismatch at execution", "subscription_id", subscription.ID, "payment_method_id", paymentMethodID, "reason", out.Reason)
		}
		return errPaymentMethodPSPMismatch
	case out.Terminal && out.Code == string(subscriptions.ErrPaymentMethodNotPSPVaulted.Code):
		return subscriptions.ErrPaymentMethodNotPSPVaulted
	case out.Terminal:
		if s.Log != nil {
			s.Log.ErrorContext(ctx, "Failed to update subscription payment source with NMI",
				"subscription_id", subscription.ID,
				"rail_subscription", subscription.RailSubscriptionID,
				"new_vault_id", paymentMethod.RailCustomerRef,
				"payment_method_id", paymentMethod.ID,
				"reason", out.Reason,
			)
		}
		return apperr.New(http.StatusBadGateway, billing.CodePaymentMethodUpdateFailed, "")
	default:
		if s.Log != nil {
			s.Log.WarnContext(ctx, "Payment-source update unresolved inline; intent ledger will converge", "subscription_id", subscription.ID, "payment_method_id", paymentMethodID, "reason", out.Reason)
		}
		return apperr.New(http.StatusConflict, billing.CodeResourceConflict, intents.ErrPaymentSourceUpdateProcessing.Error())
	}
}
