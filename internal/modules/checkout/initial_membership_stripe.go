package checkout

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
)

func (h *InitialMembershipIntentHandler) stripeEngine(in gen.BillingProviderIntent) (rails.CardEngineAdapter, rails.PSPTarget, error) {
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

func (h *InitialMembershipIntentHandler) executeStripeInitial(ctx context.Context, in gen.BillingProviderIntent, p InitialMembershipPayload) intents.Outcome {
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
	result, err := engine.CreateEnginePayment(ctx, target, params)
	if errors.Is(err, charge.ErrNotDispatched) {
		return h.completeInitialNonexecution(ctx, in, proof)
	}
	if err != nil {
		return intents.Ambiguous("Stripe initial payment requires exact payment recovery")
	}
	if result.PaymentIntentID == "" {
		return intents.Ambiguous("Stripe initial payment has no retained identity")
	}
	if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, map[string]any{"stripe_payment_intent_id": result.PaymentIntentID}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.executeStripeInitialDecline(ctx, in)
}

func (h *InitialMembershipIntentHandler) verifyStripeInitial(ctx context.Context, in gen.BillingProviderIntent, p InitialMembershipPayload) intents.Outcome {
	engine, target, err := h.stripeEngine(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	params, err := intents.StripeEngineParams(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	result, found, err := engine.ReadEnginePayment(ctx, target, params, intents.EvidenceString(in, "stripe_payment_intent_id"))
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if !found {
		return intents.Ambiguous("Stripe initial payment is unresolved; no automatic resend")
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
func (h *InitialMembershipIntentHandler) executeStripeInitialDecline(ctx context.Context, in gen.BillingProviderIntent) intents.Outcome {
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
	if err != nil || !found {
		return intents.Ambiguous("submitted Stripe payment requires exact readback; no resend")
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

func (h *InitialMembershipIntentHandler) authenticationAbandoned(p InitialMembershipPayload) bool {
	return h.Collector.Clock().Now().After(p.Terms.AcceptedAt.Add(subscriptions.EngineAuthenticationWindow))
}
