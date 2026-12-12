package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/payments"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// RetrySubscriptionNow charges a provider-scheduled subscription's missed
// renewal now, in the customer's presence. An engine-owned one's renewal is
// an invoice the customer pays instead.
func (s *Service) RetrySubscriptionNow(ctx context.Context, customer billing.CustomerID, subscription billing.SubscriptionID, idempotencyKey string, request billing.RetrySubscriptionNowParams, principal billingauth.Payer) (*billing.SubscriptionRetryNowResult, error) {
	rt, err := s.runtime()
	if err != nil {
		return nil, err
	}
	var out *billing.SubscriptionRetryNowResult
	err = rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		var method *uuid.UUID
		if request.PaymentMethodID != nil {
			id := request.PaymentMethodID.UUID()
			method = &id
		}
		owned, err := rt.CustomerSubscriptionService.GetCustomerSubscriptionByID(ctx, customer.UUID().String(), subscription.UUID())
		if err != nil {
			return err
		}
		if owned.CollectionPolicy == models.CollectionPolicyEngine {
			// Its renewal is an invoice: the customer pays that.
			return fmt.Errorf("%w: an engine subscription's renewal is paid as its invoice (recovery.invoice_id)", intents.ErrRebillUnsupported)
		}
		accepted, replayed, err := intents.EnqueueCustomerManualRebill(ctx, rt.DB, rt.Clock, subscription.UUID(), customer.UUID(), idempotencyKey, method)
		if err != nil {
			return err
		}
		var result gen.BillingAction
		if accepted.Status == intents.StatusUnknownNeedsVerify {
			result, err = rt.IntentRunner().VerifyByID(ctx, accepted.ID)
		} else {
			result, err = rt.IntentRunner().ExecuteFirstByID(ctx, accepted.ID)
		}
		if err != nil {
			return err
		}
		if err := customerPaymentRefusal(result); err != nil {
			return err
		}
		sub, err := rt.CustomerSubscriptionService.GetCustomerSubscriptionByID(ctx, customer.UUID().String(), subscription.UUID())
		if err != nil {
			return err
		}
		status := "processing"
		if result.Status == intents.StatusSucceeded {
			status = "succeeded"
		}
		view, err := sub.View()
		if err != nil {
			return err
		}
		out = &billing.SubscriptionRetryNowResult{Subscription: view, Status: status, Replayed: replayed}
		return nil
	})
	return out, err
}

func (s *Service) SubscriptionRecovery(ctx context.Context, customer billing.CustomerID, id uuid.UUID) (*billing.PaymentRecovery, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	sub, err := subscriptions.NewSubscriptionRepo(s.rt.DB).GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub.CustomerID != customer.UUID() {
		return nil, pgx.ErrNoRows
	}
	if sub.CollectionPolicy == models.CollectionPolicyEngine {
		return s.engineSubscriptionRecovery(ctx, sub)
	}
	out := &billing.PaymentRecovery{}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	_, err = s.rt.DB.Gen(ctx).GetUnresolvedManualRebill(ctx, gen.GetUnresolvedManualRebillParams{MerchantID: mid.UUID(), SubscriptionID: id})
	if err == nil {
		out.BlockedReason = "payment_in_progress"
		return out, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if sub.Status != models.StatusPastDue {
		out.BlockedReason = "subscription_not_retryable"
		return out, nil
	}
	if sub.CurrentPeriodEndsAt != nil {
		latest, err := s.rt.DB.Gen(ctx).GetLatestManualRebillForPeriod(ctx, gen.GetLatestManualRebillForPeriodParams{MerchantID: mid.UUID(), SubscriptionID: id, PeriodStart: *sub.CurrentPeriodEndsAt})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil && latest.Status == intents.StatusFailedTerminal {
			accepted, err := subscriptions.DecodeManualRebillPayload(latest)
			if err != nil {
				return nil, err
			}
			if accepted.Renewal.CustomerID != sub.CustomerID || !accepted.Renewal.PeriodStart.Equal(*sub.CurrentPeriodEndsAt) {
				return nil, errors.New("latest rebill refusal does not match this subscription period")
			}
			var refusal *CustomerPaymentRefusal
			err = customerPaymentRefusal(latest)
			if errors.As(err, &refusal) {
				// A valid historical account/refusal remains valid custody after a cutover,
				// but it is not a failure of the replacement provider binding.
				if accepted.Renewal.PSPID == sub.PspID && accepted.Rail == string(sub.Rail) && accepted.RailSubscriptionID == sub.RailSubscriptionID {
					out.LastFailureReason = billing.DeclineReason(decline.ReasonFor(accepted.Rail, refusal.Code))
				}
			} else if err != nil && !errors.Is(err, intents.ErrRebillNotRetryable) {
				return nil, err
			}
		}
	}
	charged, err := subscriptions.PaymentMethodOf(ctx, s.rt.DB.Gen(ctx), sub)
	if err != nil {
		return nil, err
	}
	if !rails.IsNMI(sub.Rail) || charged == nil {
		out.BlockedReason = "customer_payment_unsupported"
		return out, nil
	}
	method, err := s.rt.DB.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{ID: *charged, MerchantID: mid.UUID()})
	if err != nil {
		return nil, err
	}
	if sub.CollectionPolicy != models.CollectionPolicyNMISchedule || method.Custodian != models.CustodianNMI {
		out.BlockedReason = "customer_payment_unsupported"
		return out, nil
	}
	if _, err := payments.MandateForSubscription(ctx, s.rt.DB.Gen(ctx), mid.UUID(), sub.CustomerID, sub.ID, method.ID, sub.PspID); err != nil {
		if !errors.Is(err, payments.ErrMandateMissing) && !errors.Is(err, payments.ErrMandateNotActive) {
			return nil, err
		}
		kind := intents.TypeNMIRecurringConfirmation
		confirmations, err := s.rt.DB.Gen(ctx).ListActions(ctx, gen.ListActionsParams{MerchantID: mid.UUID(), SubscriptionID: &id, IntentType: &kind, PageLimit: 1})
		if err != nil {
			return nil, err
		}
		out.BlockedReason = "customer_payment_unsupported"
		if len(confirmations) > 0 {
			switch confirmations[0].Status {
			case intents.StatusPending, intents.StatusInFlight, intents.StatusUnknownNeedsVerify, intents.StatusFailedRetryable:
				out.BlockedReason = "payment_in_progress"
			}
		}
		return out, nil
	}
	price, err := catalog.NewPriceService(s.rt.DB).GetByID(ctx, sub.PriceID)
	if err != nil {
		return nil, err
	}
	var periodEnd time.Time
	switch {
	case sub.CurrentPeriodEndsAt == nil:
		out.BlockedReason = "customer_payment_unsupported"
		return out, nil
	case price.BillingIntervalMonths != nil && *price.BillingIntervalMonths > 0:
		anchor := sub.CurrentPeriodEndsAt.UTC()
		if sub.CalendarAnchorAt != nil && !sub.CalendarAnchorAt.IsZero() {
			anchor = sub.CalendarAnchorAt.UTC()
		}
		var cerr error
		periodEnd, cerr = calendarutil.NextBoundary(anchor, sub.CurrentPeriodEndsAt.UTC(), *price.BillingIntervalMonths)
		if cerr != nil {
			out.BlockedReason = "customer_payment_unsupported"
			return out, nil
		}
	default:
		cycle := price.RecurringCycleHours()
		if cycle == nil || *cycle <= 0 || *cycle%24 != 0 {
			out.BlockedReason = "customer_payment_unsupported"
			return out, nil
		}
		periodEnd = sub.CurrentPeriodEndsAt.UTC().Add(time.Duration(*cycle) * time.Hour)
	}
	policy, err := subscriptions.DunningPolicy(ctx, s.rt.DB)
	if err != nil {
		return nil, err
	}
	c, ok, err := subscriptions.CaseFor(ctx, s.rt.DB, sub)
	if err != nil {
		return nil, err
	}
	if !ok {
		due := sub.CurrentPeriodEndsAt.UTC()
		c = collection.Case{Due: due, PeriodStart: due, PeriodEnd: periodEnd, Renewal: true}
	}
	caseEnd, err := c.End(policy)
	if err != nil {
		return nil, err
	}
	if !caseEnd.After(s.now()) {
		out.BlockedReason = "subscription_not_retryable"
		return out, nil
	}
	if err := intents.AdmitCustomerRetry(ctx, s.rt.DB, sub, *charged); errors.Is(err, intents.ErrRetryNeedsNewMethod) {
		out.BlockedReason = "payment_method_update_required"
		return out, nil
	} else if err != nil {
		return nil, err
	}
	out.Retryable = true
	s.holdRecoveryForWritePosture(ctx, sub.MerchantID, out)
	return out, nil
}

// A recovery view must not offer a new customer payment while the executor
// holds user-origin writes. Preserve more specific existing recovery states.
func (s *Service) holdRecoveryForWritePosture(ctx context.Context, merchantID uuid.UUID, out *billing.PaymentRecovery) {
	if !out.Retryable {
		return
	}
	if blocked, _ := intents.GateExecution(ctx, s.rt.Posture(), merchantID, intents.OriginUser); blocked {
		out.Retryable = false
		out.BlockedReason = string(billing.CodeProviderWritesDisabled)
	}
}

// CustomerPaymentRefusal is a definitive accepted operation result, rendered
// through the standard card-error envelope. It is never inferred from current
// subscription/invoice state, so an old key keeps its original refusal.
type CustomerPaymentRefusal struct {
	Code string
}

func (r *CustomerPaymentRefusal) Error() string { return "customer payment was refused" }

func customerPaymentRefusal(row gen.BillingAction) error {
	if row.Status != intents.StatusFailedTerminal {
		return nil
	}
	var evidence struct {
		Declined     bool   `json:"declined"`
		FailureCode  string `json:"failure_code"`
		ResponseCode int    `json:"response_code"`
	}
	if err := json.Unmarshal(row.ResultEvidence, &evidence); err != nil {
		return err
	}
	switch row.IntentType {
	case subscriptions.TypeSubscriptionCollection:
		if err := intents.ValidateSubscriptionCollectionTerminal(row); err != nil {
			return err
		}
		if !evidence.Declined {
			return intents.ErrRebillNotRetryable
		}
		if row.Rail != "stripe" {
			evidence.FailureCode = strconv.Itoa(evidence.ResponseCode)
		}
	case subscriptions.TypeManualRebill:
		if err := intents.ValidateManualRebillTerminal(row); err != nil {
			return err
		}
		if !evidence.Declined {
			return intents.ErrRebillNotRetryable
		}
		evidence.FailureCode = strconv.Itoa(evidence.ResponseCode)

	default:
		return fmt.Errorf("unexpected customer payment operation %q", row.IntentType)
	}
	if evidence.FailureCode == "" {
		return errors.New("payment refusal has no code")
	}
	return &CustomerPaymentRefusal{Code: evidence.FailureCode}
}
