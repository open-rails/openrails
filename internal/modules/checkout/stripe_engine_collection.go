package checkout

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/open-rails/openrails/internal/rails"
)

func (h *SubscriptionCollectionHandler) stripeEngineAdapter(in gen.BillingAction) (rails.CardEngineAdapter, rails.PSPTarget, error) {
	if h.Resolver == nil || h.Resolver.Rails == nil {
		return nil, rails.PSPTarget{}, errors.New("Stripe engine resolver unavailable")
	}
	if in.PspID == nil || *in.PspID == uuid.Nil {
		return nil, rails.PSPTarget{}, errors.New("Stripe engine account unavailable")
	}
	engine, ok := rails.As[rails.CardEngineAdapter](h.Resolver.Rails, models.RailStripe)
	if !ok {
		return nil, rails.PSPTarget{}, errors.New("Stripe engine resolver unavailable")
	}
	return engine, rails.PSPTarget{
		MerchantID: billing.MerchantID(in.MerchantID),
		ID:         *in.PspID,
		Rail:       models.RailStripe,
	}, nil
}

func (h *SubscriptionCollectionHandler) executeStripeEngine(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload) intents.Outcome {
	engine, target, err := h.stripeEngineAdapter(in)
	if err != nil {
		return intents.Parked(err.Error())
	}
	params, err := intents.StripeEngineParams(in)
	if err != nil {
		return intents.Parked(err.Error())
	}
	ctx, releaseProbe, allowed := beginBreakerDispatch(ctx, h.Breaker, h.DB, in, p.RecoveryProbe)
	if !allowed {
		return h.completeNotExecuted(ctx, in, p, intents.NonexecutionPSPUnavailable, probeUnavailable)
	}
	defer releaseProbe()
	_, proof, first, err := h.validateAndFence(ctx, in, p, h.firstSubmission(in))
	if err != nil {
		if spent, ok := errors.AsType[*authorizationBudgetSpent](err); ok {
			return h.budgetDeferred(ctx, in, p, spent)
		}
		if errors.Is(err, errEngineObligationChanged) || errors.Is(err, payments.ErrInstrumentChanged) {
			return h.completeNotExecuted(ctx, in, p, "instrument_changed", err.Error())
		}
		return intents.Parked(err.Error())
	}
	if !first {
		return h.executeStripeEngineDecline(ctx, in)
	}
	if err := h.hit(ctx, in, failpoint.AfterFence); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.dispatchStripe(ctx, in, p, engine, target, params, proof)
}

// dispatchStripe creates the PaymentIntent under the operation's idempotency
// key. Only the writer of a fresh submission or resend fence calls it.
func (h *SubscriptionCollectionHandler) dispatchStripe(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, engine rails.CardEngineAdapter, target rails.PSPTarget, params rails.EnginePaymentParams, proof intents.CollectionNonexecutionProof) intents.Outcome {
	if err := h.hit(ctx, in, failpoint.BeforeProvider); err != nil {
		return intents.Ambiguous(err.Error())
	}
	providerCtx, cancel := breakerProviderContext(ctx)
	existing, found, err := engine.ReadEngineRenewal(providerCtx, target, params)
	cancel()
	if existing.PaymentIntentID != "" {
		if retainErr := intents.NewStore(h.DB).RetainCollectionCandidate(ctx, in, intents.CollectionCandidate{TransactionID: existing.PaymentIntentID}); retainErr != nil {
			return intents.Ambiguous("retain existing Stripe renewal: " + retainErr.Error())
		}
	}
	if err != nil {
		if breakerProbe(ctx) != 0 {
			recordBreakerFailure(ctx, h.Breaker, h.DB, in.MerchantID, p.Instrument.PSPID, breakerProbe(ctx), psphealth.IsImmediateOpenError(err))
		}
		return h.unresolved(ctx, in, p, "Stripe renewal history cannot authorize a charge: "+err.Error())
	}
	if found {
		return h.executeStripeEngineDecline(ctx, in)
	}
	// Recheck after the provider read and any paused executor/failpoint. An
	// earlier arming decision does not extend the original key's retention.
	store := intents.NewStore(h.DB)
	current, err := store.Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous("read Stripe submission fence: " + err.Error())
	}
	history, err := intents.LoadSubmissionHistory(current)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if err := store.RequireClaim(ctx, in.ID); err != nil {
		return intents.Ambiguous("nothing sent: " + err.Error())
	}
	safe, err := store.StripeReplaySafe(ctx, current)
	if err != nil {
		return intents.Ambiguous("check Stripe idempotency retention window: " + err.Error())
	}
	if !safe {
		return h.unresolved(ctx, current, p, "Stripe idempotency retention window elapsed; provider receipt required")
	}
	if hitErr := h.hit(ctx, in, failpoint.BeforeProvider); hitErr != nil {
		return intents.Ambiguous(hitErr.Error())
	}
	var result rails.EnginePaymentResult
	if params.Instrument.Proxied() {
		chargeVia, networkTokenID := "", ""
		if p.PaymentMethodID != uuid.Nil {
			if row, rerr := h.DB.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: in.MerchantID, ID: p.PaymentMethodID}); rerr == nil {
				chargeVia = row.ChargeVia
				networkTokenID = models.DerefStr(row.NetworkTokenID)
			}
		}
		providerCtx, cancel := breakerProviderContext(ctx)
		result, err = submitProxiedStripeEnginePayment(providerCtx, h.Resolver.Custodians, h.Resolver.Rails, h.Config, h.DB, h.Resolver.CustodianTransports, target, params, "", chargeVia, networkTokenID, "", p.CustodianBinding)
		cancel()
	} else {
		providerCtx, cancel := breakerProviderContext(ctx)
		result, err = engine.CreateEnginePayment(providerCtx, target, params)
		cancel()
	}
	if hitErr := h.hit(ctx, in, failpoint.AfterProvider); hitErr != nil {
		return intents.Ambiguous(hitErr.Error())
	}
	if errors.Is(err, charge.ErrNotDispatched) {
		if history.Resends != 0 {
			return intents.Ambiguous("Stripe engine submission still requires readback after an unsent replay")
		}
		if psphealth.IsImmediateOpenError(err) {
			recordBreakerFailure(ctx, h.Breaker, h.DB, in.MerchantID, p.Instrument.PSPID, breakerProbe(ctx), true)
		}
		return h.completeNotExecuted(ctx, in, p, "not_dispatched", charge.ErrNotDispatched.Error(), proof)
	}
	if err != nil {
		recordBreakerFailure(ctx, h.Breaker, h.DB, in.MerchantID, p.Instrument.PSPID, breakerProbe(ctx), psphealth.IsImmediateOpenError(err))
		return intents.Ambiguous("Stripe engine submission requires receipt recovery")
	}
	if result.PaymentIntentID == "" {
		return intents.Ambiguous("Stripe engine response lacks accepted payment identity")
	}
	if err := intents.NewStore(h.DB).RetainCollectionCandidate(ctx, in, intents.CollectionCandidate{TransactionID: result.PaymentIntentID}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.executeStripeEngineDecline(ctx, in)
}

func (h *SubscriptionCollectionHandler) verifyStripeEngine(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, reference string) intents.Outcome {
	engine, target, err := h.stripeEngineAdapter(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	params, err := intents.StripeEngineParams(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	result, found, err := engine.ReadEnginePayment(ctx, target, params, reference)
	if err != nil {
		return h.unresolved(ctx, in, p, "Stripe engine receipt did not qualify: "+err.Error())
	}
	if !found {
		if reference != "" {
			return h.unresolved(ctx, in, p, "known Stripe payment is no longer readable; no replacement payment may be created")
		}
		return h.lostSubmission(ctx, in, p)
	}
	if result.PaymentIntentID != "" && reference == "" {
		if err := intents.NewStore(h.DB).RetainCollectionCandidate(ctx, in, intents.CollectionCandidate{TransactionID: result.PaymentIntentID}); err != nil {
			return intents.Ambiguous(err.Error())
		}
	}
	switch result.State {
	case rails.EnginePaymentSucceeded:
		receipt, found, err := intents.ReadStripeEngineReceipt(ctx, in, h.Resolver.Rails, result.PaymentIntentID)
		if err != nil || !found {
			return intents.Ambiguous("Stripe captured payment did not qualify")
		}
		return h.completePaid(ctx, in, p, receipt)
	case rails.EnginePaymentAuthenticationRequired:
		deadline, err := p.AuthenticationDeadline()
		if err != nil {
			return intents.Ambiguous(err.Error())
		}
		if h.now().After(deadline) {
			return intents.Retryable("abandoned authentication requires gated cancellation of the existing payment")
		}
		if err := h.renewalAwaitsCustomer(ctx, in, p); err != nil {
			return intents.Ambiguous(err.Error())
		}
		return intents.AmbiguousWithEvidence("Stripe engine payment requires customer authentication of the existing payment", map[string]any{"authentication_required": true, "stripe_payment_intent_id": result.PaymentIntentID})
	case rails.EnginePaymentDeclined:
		if result.FailureCode != "canceled" {
			return intents.Retryable("Stripe decline requires gated cancellation of the existing payment")
		}
		if err := intents.NewStore(h.DB).RetainStripeRecurringDecline(ctx, in, h.Resolver.Rails, result.PaymentIntentID); err != nil {
			return intents.Ambiguous(err.Error())
		}
		return h.Verify(ctx, in)
	default:
		return intents.Ambiguous("Stripe engine payment is still processing")
	}
}

// Cancellation uses the original submission fence and the normal Execute lease.
// Recovery always reads the same payment before considering another cancel.
func (h *SubscriptionCollectionHandler) executeStripeEngineDecline(ctx context.Context, in gen.BillingAction) intents.Outcome {
	current, err := intents.NewStore(h.DB).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if h.Config == nil {
		return intents.Parked("Stripe execution mode unavailable")
	}
	if blocked, reason := intents.GateExecution(ctx, controls.View{DB: h.DB}, current.MerchantID, intents.ActingOrigin(current)); blocked {
		return intents.Parked(reason)
	}
	engine, target, err := h.stripeEngineAdapter(current)
	if err != nil {
		return intents.Parked(err.Error())
	}
	params, err := intents.StripeEngineParams(current)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	reference := ""
	if candidate, found, err := intents.LoadCollectionCandidate(current); err != nil {
		return intents.Ambiguous(err.Error())
	} else if found {
		reference = candidate.TransactionID
	}
	result, found, err := engine.ReadEnginePayment(ctx, target, params, reference)
	if err != nil {
		return h.Verify(ctx, current)
	}
	if !found {
		if reference != "" {
			return h.Verify(ctx, current)
		}
		return h.resendLostStripeSubmission(ctx, current, engine, target, params)
	}
	if result.State == rails.EnginePaymentDeclined && result.FailureCode != "canceled" {
		// Cancellation erases the decline and its advice at Stripe; retain
		// them first.
		progress := map[string]any{"decline_code": result.FailureCode}
		for key, value := range map[string]string{"advice_code": result.AdviceCode, "network_advice_code": result.NetworkAdviceCode, "network_decline_code": result.NetworkDeclineCode} {
			if value != "" {
				progress[key] = value
			}
		}
		if err := intents.NewStore(h.DB).RecordProgress(ctx, current.ID, progress); err != nil {
			return intents.Ambiguous(err.Error())
		}
		if _, err := engine.FinalizeEngineDecline(ctx, target, params, result.PaymentIntentID); err != nil {
			return intents.Ambiguous(err.Error())
		}
	}
	if result.State == rails.EnginePaymentAuthenticationRequired {
		p, err := subscriptions.DecodeSubscriptionCollectionPayload(current)
		if err != nil {
			return intents.Ambiguous(err.Error())
		}
		deadline, err := p.AuthenticationDeadline()
		if err != nil {
			return intents.Ambiguous(err.Error())
		}
		if h.now().After(deadline) {
			if _, err := engine.CancelAbandonedEnginePayment(ctx, target, params, result.PaymentIntentID); err != nil {
				return intents.Ambiguous(err.Error())
			}
		}
	}
	return h.Verify(ctx, current)
}

// resendLostStripeSubmission sends an armed resend with the original key only
// inside its retention window. Persistent PaymentIntent readback remains usable
// after that window; an empty read never permits an expired-key resend.
func (h *SubscriptionCollectionHandler) resendLostStripeSubmission(ctx context.Context, in gen.BillingAction, engine rails.CardEngineAdapter, target rails.PSPTarget, params rails.EnginePaymentParams) intents.Outcome {
	attempt := armedResend(in)
	if attempt == 0 {
		return h.Verify(ctx, in)
	}
	p, err := subscriptions.DecodeSubscriptionCollectionPayload(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	ctx, releaseProbe, allowed := beginBreakerDispatch(ctx, h.Breaker, h.DB, in, p.RecoveryProbe)
	if !allowed {
		return intents.Ambiguous("PSP recovery probe unavailable")
	}
	defer releaseProbe()
	_, proof, first, err := h.validateAndFence(ctx, in, p, h.resendSubmission(in, attempt))
	if err != nil {
		return h.closeChangedResend(ctx, in, p, attempt, err)
	}
	if !first {
		return h.Verify(ctx, in)
	}
	if err := h.hit(ctx, in, failpoint.AfterFence); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.dispatchStripe(ctx, in, p, engine, target, params, proof)
}
