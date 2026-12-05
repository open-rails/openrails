package checkout

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
)

// A Stripe one-time sale charges the saved card through the engine
// PaymentIntent. It shares the NMI sale's admission, submission fence,
// qualified receipt and completion; only provider execution and readback differ.

const stripeSaleIntentKey = "stripe_payment_intent_id"

func (h *CardSaleIntentHandler) stripeEngine(in gen.BillingProviderIntent) (rails.CardEngineAdapter, rails.PSPTarget, error) {
	if h.Collector == nil || h.Collector.deps == nil || h.Collector.deps.railsRegistry == nil {
		return nil, rails.PSPTarget{}, errors.New("Stripe sale account resolver unavailable")
	}
	if in.PspID == nil || *in.PspID == uuid.Nil {
		return nil, rails.PSPTarget{}, errors.New("Stripe sale account unavailable")
	}
	engine, ok := rails.As[rails.CardEngineAdapter](h.Collector.deps.railsRegistry, models.RailStripe)
	if !ok {
		return nil, rails.PSPTarget{}, errors.New("Stripe sale account resolver unavailable")
	}
	return engine, rails.PSPTarget{
		MerchantID: billing.MerchantID(in.MerchantID),
		ID:         *in.PspID,
		Rail:       models.RailStripe,
	}, nil
}

// submitStripeSale runs only for the unique submission-fence winner.
func (h *CardSaleIntentHandler) submitStripeSale(ctx context.Context, in gen.BillingProviderIntent) intents.Outcome {
	engine, target, err := h.stripeEngine(in)
	if err != nil {
		return intents.Ambiguous("submitted Stripe sale account unavailable: " + err.Error())
	}
	params, err := intents.StripeEngineParams(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	result, err := engine.CreateEnginePayment(ctx, target, params)
	if errors.Is(err, charge.ErrNotDispatched) {
		evidence := map[string]any{"request_refused": true}
		if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, evidence); err != nil {
			return intents.Ambiguous("cannot retain sale refusal: " + err.Error())
		}
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence("provider refused the sale request", evidence))
	}
	if err != nil || result.PaymentIntentID == "" {
		return intents.Ambiguous("Stripe sale outcome requires provider readback")
	}
	if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, map[string]any{stripeSaleIntentKey: result.PaymentIntentID}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.recoverStripeSale(ctx, in)
}

// recoverStripeSale is the Execute-lease path after submission: it may cancel
// the SAME declined PaymentIntent (gated) before settling the refusal.
func (h *CardSaleIntentHandler) recoverStripeSale(ctx context.Context, in gen.BillingProviderIntent) intents.Outcome {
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
	result, found, err := engine.ReadEnginePayment(ctx, target, params, intents.EvidenceString(current, stripeSaleIntentKey))
	if err != nil || !found {
		return intents.Ambiguous("submitted Stripe sale requires exact readback; no resend")
	}
	if result.State == rails.EnginePaymentAuthenticationRequired && h.authenticationAbandoned(current) {
		if err := intents.NewStore(h.database()).RecordProgress(ctx, current.ID, map[string]any{"decline_code": "authentication_required"}); err != nil {
			return intents.Ambiguous(err.Error())
		}
		if _, err := engine.CancelAbandonedEnginePayment(ctx, target, params, result.PaymentIntentID); err != nil {
			return intents.Ambiguous(err.Error())
		}
		if current, err = intents.NewStore(h.database()).Get(ctx, current.ID); err != nil {
			return intents.Ambiguous(err.Error())
		}
	}
	if result.State == rails.EnginePaymentDeclined && result.FailureCode != "canceled" {
		// Cancellation erases the decline reason at Stripe; retain it first.
		if err := intents.NewStore(h.database()).RecordProgress(ctx, current.ID, map[string]any{"decline_code": result.FailureCode}); err != nil {
			return intents.Ambiguous(err.Error())
		}
		if _, err := engine.FinalizeEngineDecline(ctx, target, params, result.PaymentIntentID); err != nil {
			return intents.Ambiguous(err.Error())
		}
		if current, err = intents.NewStore(h.database()).Get(ctx, current.ID); err != nil {
			return intents.Ambiguous(err.Error())
		}
	}
	return h.verifyStripeSale(ctx, current)
}

// verifyStripeSale never writes to the provider.
func (h *CardSaleIntentHandler) verifyStripeSale(ctx context.Context, in gen.BillingProviderIntent) intents.Outcome {
	engine, target, err := h.stripeEngine(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	params, err := intents.StripeEngineParams(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	result, found, err := engine.ReadEnginePayment(ctx, target, params, intents.EvidenceString(in, stripeSaleIntentKey))
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if !found {
		return intents.Ambiguous("Stripe sale is unresolved; no automatic resend")
	}
	store := intents.NewStore(h.database())
	progress := map[string]any{stripeSaleIntentKey: result.PaymentIntentID, "authentication_required": result.State == rails.EnginePaymentAuthenticationRequired}
	if err := store.RecordProgress(ctx, in.ID, progress); err != nil {
		return intents.Ambiguous(err.Error())
	}
	switch result.State {
	case rails.EnginePaymentAuthenticationRequired:
		if h.authenticationAbandoned(in) {
			return intents.Retryable("abandoned authentication requires gated cancellation of the same payment")
		}
		return intents.Ambiguous("Stripe sale requires customer authentication")
	case rails.EnginePaymentDeclined:
		if result.FailureCode != "canceled" {
			return intents.Retryable("Stripe decline requires gated cancellation of the same payment")
		}
		code := result.DeclineCode
		if retained := intents.EvidenceString(in, "decline_code"); retained != "" {
			code = retained
		}
		evidence := map[string]any{"declined": true, "decline_code": code}
		if err := store.RecordProgress(ctx, in.ID, evidence); err != nil {
			return intents.Ambiguous("cannot retain sale refusal: " + err.Error())
		}
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence("sale declined", evidence))
	case rails.EnginePaymentSucceeded:
		receipt, found, err := intents.ReadStripeEngineReceipt(ctx, in, h.Collector.deps.railsRegistry, result.PaymentIntentID)
		if err != nil || !found {
			return intents.Ambiguous("Stripe sale has no qualified captured receipt")
		}
		receipt, err = store.RetainCollectedReceipt(ctx, in, receipt)
		if err != nil {
			return intents.Ambiguous("cannot retain sale receipt: " + err.Error())
		}
		return h.complete(ctx, in, &receipt, intents.Succeeded(nil))
	default:
		return intents.Ambiguous("Stripe sale is still processing")
	}
}

func (h *CardSaleIntentHandler) resolveStripeSale(ctx context.Context, in gen.BillingProviderIntent, reference string) (intents.Outcome, error) {
	if _, _, err := h.stripeEngine(in); err != nil {
		return intents.Outcome{}, err
	}
	receipt, found, err := intents.ReadStripeEngineReceipt(ctx, in, h.Collector.deps.railsRegistry, reference)
	if err != nil || !found {
		return intents.Outcome{}, intents.RejectResolution("exact sale receipt is unavailable or contradicts accepted terms")
	}
	receipt, err = intents.NewStore(h.database()).RetainCollectedReceipt(ctx, in, receipt)
	if err != nil {
		return intents.Outcome{}, err
	}
	return h.complete(ctx, in, &receipt, intents.Succeeded(nil)), nil
}

// authenticationAbandoned: a buyer who started an issuer challenge and never
// finished it releases the purchase after the engine's authentication window.
func (h *CardSaleIntentHandler) authenticationAbandoned(in gen.BillingProviderIntent) bool {
	if h.Collector == nil {
		return false
	}
	p, err := payments.DecodeNMISalePayload(in)
	if err != nil {
		return false
	}
	// A closed invoice abandons its challenge at once.
	if intents.EvidenceString(in, invoiceClosedKey) == "true" {
		return true
	}
	return h.Collector.now().After(p.AcceptedAt.Add(subscriptions.EngineAuthenticationWindow))
}
