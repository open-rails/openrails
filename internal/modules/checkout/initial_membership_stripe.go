package checkout

import (
	"context"
	"errors"
	"fmt"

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
	"github.com/open-rails/openrails/internal/rails"
)

func (h *InitialMembershipIntentHandler) stripeEngine(in gen.BillingAction) (rails.CardEngineAdapter, rails.PSPTarget, error) {
	reg := h.railRegistry()
	if reg == nil {
		return nil, rails.PSPTarget{}, errors.New("Stripe engine account resolver unavailable")
	}
	if in.PspID == nil || *in.PspID == uuid.Nil {
		return nil, rails.PSPTarget{}, errors.New("Stripe engine account unavailable")
	}
	engine, ok := rails.As[rails.CardEngineAdapter](reg, models.RailStripe)
	if !ok {
		return nil, rails.PSPTarget{}, errors.New("Stripe engine account resolver unavailable")
	}
	return engine, rails.PSPTarget{
		MerchantID: billing.MerchantID(in.MerchantID),
		ID:         *in.PspID,
		Rail:       models.RailStripe,
	}, nil
}

func (h *InitialMembershipIntentHandler) executeStripeInitial(ctx context.Context, in gen.BillingAction, p InitialMembershipPayload) intents.Outcome {
	if h.Collector.deps.config == nil {
		return intents.Parked("Stripe engine writes unavailable")
	}
	if posture := (controls.View{DB: h.database()}).Posture(ctx, in.MerchantID); posture.ReadOnly() {
		return intents.Parked("Stripe engine writes unavailable: " + posture.Reason)
	}
	engine, target, err := h.stripeEngine(in)
	if err != nil {
		return intents.Parked(err.Error())
	}
	params, err := intents.StripeEngineParams(in)
	if err != nil {
		return intents.Parked(err.Error())
	}
	proof, first, err := h.fenceInitialMembership(ctx, in, p)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if !first {
		return h.executeStripeInitialDecline(ctx, in)
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.AfterFence, Kind: in.IntentType, Operation: in.ID}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.dispatchStripeInitial(ctx, in, engine, target, params, proof)
}

// dispatchStripeInitial creates the PaymentIntent under the operation's
// engine:<op> idempotency key. Only the writer of a fresh submission or resend
// fence calls it, with a claim-bound nonexecution proof.
func (h *InitialMembershipIntentHandler) dispatchStripeInitial(ctx context.Context, in gen.BillingAction, engine rails.CardEngineAdapter, target rails.PSPTarget, params rails.EnginePaymentParams, proof intents.InitialMembershipNonexecutionProof) intents.Outcome {
	store := intents.NewStore(h.database())
	current, err := store.Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous("read Stripe initial submission fence: " + err.Error())
	}
	if _, err := intents.LoadSubmissionHistory(current); err != nil {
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
		return intents.Ambiguous("Stripe idempotency retention window elapsed; provider receipt or operator resolution required")
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforeProvider, Kind: in.IntentType, Operation: in.ID}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	var result rails.EnginePaymentResult
	if params.Instrument.Proxied() {
		p, perr := decodeInitialMembershipPayload(in)
		if perr != nil {
			return intents.Ambiguous(perr.Error())
		}
		chargeVia, networkTokenID := "", ""
		if p.Terms.PaymentMethodID != uuid.Nil {
			if row, rerr := h.database().Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: in.MerchantID, ID: p.Terms.PaymentMethodID}); rerr == nil {
				chargeVia = row.ChargeVia
				networkTokenID = models.DerefStr(row.NetworkTokenID)
			}
		}
		result, err = submitProxiedStripeEnginePayment(ctx, h.Collector.deps.custodians, h.railRegistry(), h.Collector.deps.config, h.database(), h.Collector.deps.custodianTransports, target, params, "", chargeVia, networkTokenID, "", p.CustodianBinding)
	} else {
		result, err = engine.CreateEnginePayment(ctx, target, params)
	}
	if errors.Is(err, charge.ErrNotDispatched) {
		return h.completeInitialNonexecution(ctx, in, proof)
	}
	if err != nil {
		return intents.Ambiguous("Stripe initial payment requires exact payment recovery")
	}
	if result.PaymentIntentID == "" {
		return intents.Ambiguous("Stripe initial payment has no retained identity")
	}
	if err := store.RecordProgress(ctx, in.ID, map[string]any{"stripe_payment_intent_id": result.PaymentIntentID}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.executeStripeInitialDecline(ctx, in)
}

func (h *InitialMembershipIntentHandler) verifyStripeInitial(ctx context.Context, in gen.BillingAction, p InitialMembershipPayload) intents.Outcome {
	engine, target, err := h.stripeEngine(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	params, err := intents.StripeEngineParams(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	reference := intents.EvidenceString(in, "stripe_payment_intent_id")
	result, found, err := engine.ReadEnginePayment(ctx, target, params, reference)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if !found {
		if reference != "" {
			return intents.Ambiguous("known Stripe payment is no longer readable; no replacement payment may be created")
		}
		return h.lostStripeInitial(ctx, in)
	}
	if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, map[string]any{"stripe_payment_intent_id": result.PaymentIntentID}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	switch result.State {
	case rails.EnginePaymentAuthenticationRequired:
		if h.authenticationAbandoned(p) {
			return intents.Retryable("abandoned authentication requires gated cancellation of the existing payment")
		}
		return intents.AmbiguousWithEvidence("Stripe payment requires customer authentication", map[string]any{"authentication_required": true, "stripe_payment_intent_id": result.PaymentIntentID})
	case rails.EnginePaymentDeclined:
		if result.FailureCode != "canceled" {
			return intents.Retryable("Stripe decline requires gated cancellation of the existing payment")
		}
		if err := intents.NewStore(h.database()).RetainInitialStripeDecline(ctx, in, h.railRegistry(), result.PaymentIntentID); err != nil {
			return intents.Ambiguous(err.Error())
		}
		return h.Verify(ctx, in)
	case rails.EnginePaymentSucceeded:
		receipt, found, err := intents.ReadStripeEngineReceipt(ctx, in, h.railRegistry(), result.PaymentIntentID)
		if err != nil {
			return intents.Ambiguous(err.Error())
		}
		if !found {
			return intents.Ambiguous("Stripe payment has no qualified captured receipt")
		}
		if _, err := intents.NewStore(h.database()).RetainCollectedReceipt(ctx, in, receipt); err != nil {
			return intents.Ambiguous(err.Error())
		}
		return h.complete(ctx, in, intents.Succeeded(nil))
	default:
		return intents.Ambiguous("Stripe payment is still processing")
	}
}

// Cancellation uses the original submission fence and the normal Execute lease.
// Recovery always reads the same payment before considering another cancel.
func (h *InitialMembershipIntentHandler) executeStripeInitialDecline(ctx context.Context, in gen.BillingAction) intents.Outcome {
	current, err := intents.NewStore(h.database()).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if h.Collector.deps.config == nil {
		return intents.Parked("Stripe execution mode unavailable")
	}
	if blocked, reason := intents.GateExecution(ctx, h.Collector.deps.posture, current.MerchantID, intents.ActingOrigin(current)); blocked {
		return intents.Parked(reason)
	}
	engine, target, err := h.stripeEngine(current)
	if err != nil {
		return intents.Parked(err.Error())
	}
	params, err := intents.StripeEngineParams(current)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	reference := intents.EvidenceString(current, "stripe_payment_intent_id")
	result, found, err := engine.ReadEnginePayment(ctx, target, params, reference)
	if err != nil {
		return h.Verify(ctx, current)
	}
	if !found {
		if reference != "" {
			return h.Verify(ctx, current)
		}
		return h.resendLostStripeInitial(ctx, current, engine, target, params)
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
		if err := intents.NewStore(h.database()).RecordProgress(ctx, current.ID, progress); err != nil {
			return intents.Ambiguous(err.Error())
		}
		if _, err := engine.FinalizeEngineDecline(ctx, target, params, result.PaymentIntentID); err != nil {
			return intents.Ambiguous(err.Error())
		}
	}
	if result.State == rails.EnginePaymentAuthenticationRequired {
		p, err := subscriptions.DecodeInitialMembershipPayload(current)
		if err != nil {
			return intents.Ambiguous(err.Error())
		}
		if h.authenticationAbandoned(p) {
			if _, err := engine.CancelAbandonedEnginePayment(ctx, target, params, result.PaymentIntentID); err != nil {
				return intents.Ambiguous(err.Error())
			}
		}
	}
	return h.Verify(ctx, current)
}

func (h *InitialMembershipIntentHandler) lostStripeInitial(ctx context.Context, in gen.BillingAction) intents.Outcome {
	history, err := intents.LoadSubmissionHistory(in)
	if err != nil {
		return intents.Ambiguous("Stripe initial payment has no submission timestamp: " + err.Error())
	}
	now := h.Collector.now()
	if !history.Settled(now) {
		return intents.Ambiguous("Stripe has no PaymentIntent yet; waiting for visibility")
	}
	if history.Resends >= intents.MaxLostSubmissionResends {
		return intents.Ambiguous(fmt.Sprintf("Stripe has no PaymentIntent after %d resends", history.Resends))
	}
	store := intents.NewStore(h.database())
	safe, err := store.StripeReplaySafe(ctx, in)
	if err != nil {
		return intents.Ambiguous("check Stripe idempotency retention window: " + err.Error())
	}
	if !safe {
		return intents.Ambiguous("Stripe idempotency retention window elapsed; provider receipt or operator resolution required")
	}
	next := history.Resends + 1
	if history.Armed < next {
		if err := store.ArmLostSubmissionResend(ctx, in, next); err != nil {
			return intents.Ambiguous("arm Stripe initial resend: " + err.Error())
		}
	}
	return intents.Retryable("Stripe has no PaymentIntent for the submitted payment; resending with the same idempotency key")
}

// resendLostStripeInitial sends an armed resend under the original engine:<op>
// key inside Stripe's retention window after a clean empty readback.
func (h *InitialMembershipIntentHandler) resendLostStripeInitial(ctx context.Context, in gen.BillingAction, engine rails.CardEngineAdapter, target rails.PSPTarget, params rails.EnginePaymentParams) intents.Outcome {
	attempt := armedResend(in)
	if attempt == 0 {
		return h.Verify(ctx, in)
	}
	if _, err := intents.LoadSubmissionHistory(in); err != nil {
		return h.Verify(ctx, in)
	}
	if safe, err := intents.NewStore(h.database()).StripeReplaySafe(ctx, in); err != nil || !safe {
		return h.Verify(ctx, in)
	}
	p, err := decodeInitialMembershipPayload(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	proof, first, err := h.fenceInitialMembershipResend(ctx, in, p, attempt)
	if err != nil {
		if errors.Is(err, payments.ErrInstrumentChanged) {
			proof, first, ferr := intents.NewStore(h.database()).BeginLostInitialMembershipResend(ctx, in, attempt, h.Collector.now())
			if ferr != nil || !first {
				return h.Verify(ctx, in)
			}
			return h.completeInitialNonexecution(ctx, in, proof)
		}
		return intents.Ambiguous("fence Stripe initial resend: " + err.Error())
	}
	if !first {
		return h.Verify(ctx, in)
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.AfterFence, Kind: in.IntentType, Operation: in.ID}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.dispatchStripeInitial(ctx, in, engine, target, params, proof)
}

func (h *InitialMembershipIntentHandler) resolveStripeInitialNotExecuted(ctx context.Context, current gen.BillingAction) (intents.Outcome, error) {
	if _, _, err := h.stripeEngine(current); err != nil {
		return intents.Outcome{}, err
	}
	if err := intents.NewStore(h.database()).RetainInitialStripeUnconfirmed(ctx, current, h.railRegistry()); err != nil {
		return intents.Outcome{}, err
	}
	return h.Verify(ctx, current), nil
}

func (h *InitialMembershipIntentHandler) authenticationAbandoned(p InitialMembershipPayload) bool {
	return h.Collector.Clock().Now().After(p.Terms.AcceptedAt.Add(subscriptions.EngineAuthenticationWindow))
}
