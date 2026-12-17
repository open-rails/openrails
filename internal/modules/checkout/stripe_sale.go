package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/open-rails/openrails/internal/rails"
)

// A Stripe one-time sale charges the saved card through the engine
// PaymentIntent. It shares the NMI sale's admission, submission fence,
// qualified receipt and completion; only provider execution and readback differ.

const (
	stripeSaleIntentKey  = "stripe_payment_intent_id"
	stripeSetupIntentKey = "stripe_setup_intent_id"
)

func (h *CardSaleIntentHandler) stripeSetup(in gen.BillingAction) (rails.CardSetupAdapter, rails.PSPTarget, error) {
	if h.Collector == nil || h.Collector.deps == nil || h.Collector.deps.railsRegistry == nil {
		return nil, rails.PSPTarget{}, errors.New("Stripe setup account resolver unavailable")
	}
	if in.PspID == nil || *in.PspID == uuid.Nil {
		return nil, rails.PSPTarget{}, errors.New("Stripe setup account unavailable")
	}
	setup, ok := rails.As[rails.CardSetupAdapter](h.Collector.deps.railsRegistry, models.RailStripe)
	if !ok {
		return nil, rails.PSPTarget{}, errors.New("Stripe setup account resolver unavailable")
	}
	return setup, rails.PSPTarget{
		MerchantID: billing.MerchantID(in.MerchantID),
		ID:         *in.PspID,
		Rail:       models.RailStripe,
	}, nil
}

func (h *CardSaleIntentHandler) stripeEngine(in gen.BillingAction) (rails.CardEngineAdapter, rails.PSPTarget, error) {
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

// submitStripeSale runs only for the unique submission-fence or resend-fence
// winner, using the operation's engine:<op> idempotency key inside Stripe's
// 24h retention window.
func (h *CardSaleIntentHandler) submitStripeSale(ctx context.Context, in gen.BillingAction) intents.Outcome {
	engine, target, err := h.stripeEngine(in)
	if err != nil {
		return intents.Ambiguous("submitted Stripe sale account unavailable: " + err.Error())
	}
	params, err := intents.StripeEngineParams(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	store := intents.NewStore(h.database())
	current, err := store.Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous("read Stripe sale submission fence: " + err.Error())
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
		return h.unresolvedStripeSale(ctx, current, "Stripe idempotency retention window elapsed; provider receipt or operator resolution required")
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforeProvider, Kind: in.IntentType, Operation: in.ID}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	var result rails.EnginePaymentResult
	if params.Instrument.Proxied() {
		p, perr := payments.DecodeNMISalePayload(in)
		if perr != nil {
			return intents.Ambiguous(perr.Error())
		}
		chargeVia, networkTokenID := "", ""
		if !p.NewCard && p.PaymentMethodID != uuid.Nil {
			if row, rerr := h.database().Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: in.MerchantID, ID: p.PaymentMethodID}); rerr == nil {
				chargeVia = row.ChargeVia
				networkTokenID = models.DerefStr(row.NetworkTokenID)
			}
		}
		providerCtx, cancel := breakerProviderContext(ctx)
		result, err = submitProxiedStripeEnginePayment(providerCtx, h.Collector.deps.custodians, h.Collector.deps.railsRegistry, h.Collector.deps.config, h.database(), h.Collector.deps.custodianTransports, target, params, p.Token, chargeVia, networkTokenID, p.Description, p.CustodianBinding)
		cancel()
	} else {
		providerCtx, cancel := breakerProviderContext(ctx)
		result, err = engine.CreateEnginePayment(providerCtx, target, params)
		cancel()
	}
	if errors.Is(err, charge.ErrNotDispatched) {
		if history.Resends != 0 {
			return intents.Ambiguous("Stripe sale still requires readback after an unsent replay")
		}
		if psphealth.IsImmediateOpenError(err) {
			recordBreakerFailure(ctx, h.Collector.Breaker(), h.database(), in.MerchantID, uuidOf(in.PspID), breakerProbe(ctx), true)
		}
		evidence := map[string]any{"request_refused": true, "not_dispatched": true}
		if err := store.RecordProgress(ctx, in.ID, evidence); err != nil {
			return intents.Ambiguous("cannot retain sale refusal: " + err.Error())
		}
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence("provider refused the sale request", evidence))
	}
	if err != nil || result.PaymentIntentID == "" {
		recordBreakerFailure(ctx, h.Collector.Breaker(), h.database(), in.MerchantID, uuidOf(in.PspID), breakerProbe(ctx), psphealth.IsImmediateOpenError(err))
		return intents.Ambiguous("Stripe sale outcome requires provider readback")
	}
	if err := store.RecordProgress(ctx, in.ID, map[string]any{stripeSaleIntentKey: result.PaymentIntentID}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.recoverStripeSale(ctx, in)
}

// recoverStripeSale is the Execute-lease path after submission: it may resend
// an armed lost submission under the same engine:<op> key inside retention, or
// cancel a declined/abandoned PaymentIntent (gated) before settling.
func (h *CardSaleIntentHandler) recoverStripeSale(ctx context.Context, in gen.BillingAction) intents.Outcome {
	if p, err := payments.DecodeNMISalePayload(in); err == nil && p.ZeroVerify() {
		return h.recoverStripeZeroVerify(ctx, in)
	}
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
	reference := intents.EvidenceString(current, stripeSaleIntentKey)
	result, found, err := engine.ReadEnginePayment(ctx, target, params, reference)
	if err != nil {
		return h.verifyStripeSale(ctx, current)
	}
	if !found {
		if reference != "" {
			return h.verifyStripeSale(ctx, current)
		}
		return h.resendLostStripeSale(ctx, current)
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
		// Cancellation erases the decline reason and advice at Stripe; retain them first.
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
		if current, err = intents.NewStore(h.database()).Get(ctx, current.ID); err != nil {
			return intents.Ambiguous(err.Error())
		}
	}
	return h.verifyStripeSale(ctx, current)
}

// resendLostStripeSale sends an armed resend under the original engine:<op> key
// inside Stripe's retention window after a clean empty readback.
func (h *CardSaleIntentHandler) resendLostStripeSale(ctx context.Context, in gen.BillingAction) intents.Outcome {
	attempt := armedResend(in)
	if attempt == 0 {
		return h.verifyStripeSale(ctx, in)
	}
	if _, err := intents.LoadSubmissionHistory(in); err != nil {
		return h.verifyStripeSale(ctx, in)
	}
	if safe, err := intents.NewStore(h.database()).StripeReplaySafe(ctx, in); err != nil || !safe {
		return h.verifyStripeSale(ctx, in)
	}
	if intents.EvidenceString(in, invoiceClosedKey) == "true" {
		return h.verifyStripeSale(ctx, in)
	}
	p, err := payments.DecodeNMISalePayload(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if err := h.recheckSaleInstrument(ctx, in, p); err != nil {
		evidence := map[string]any{"request_refused": true}
		if rerr := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, evidence); rerr != nil {
			return intents.Ambiguous("cannot retain sale refusal: " + rerr.Error())
		}
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence("instrument changed before resend", evidence))
	}
	ctx, releaseProbe, allowed := beginBreakerDispatch(ctx, h.Collector.Breaker(), h.database(), in, p.RecoveryProbe)
	if !allowed {
		return intents.Ambiguous("PSP recovery probe unavailable")
	}
	defer releaseProbe()
	first, err := intents.NewStore(h.database()).BeginLostSaleResend(ctx, in, attempt, h.Collector.now())
	if err != nil {
		return intents.Ambiguous("fence Stripe sale resend: " + err.Error())
	}
	if !first {
		return h.verifyStripeSale(ctx, in)
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.AfterFence, Kind: in.IntentType, Operation: in.ID}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.submitStripeSale(ctx, in)
}

// verifyStripeSale never writes to the provider.
func (h *CardSaleIntentHandler) verifyStripeSale(ctx context.Context, in gen.BillingAction) intents.Outcome {
	if p, err := payments.DecodeNMISalePayload(in); err == nil && p.ZeroVerify() {
		return h.verifyStripeZeroVerify(ctx, in)
	}
	engine, target, err := h.stripeEngine(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	params, err := intents.StripeEngineParams(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	reference := intents.EvidenceString(in, stripeSaleIntentKey)
	result, found, err := engine.ReadEnginePayment(ctx, target, params, reference)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if !found {
		if reference != "" {
			return h.unresolvedStripeSale(ctx, in, "known Stripe payment is no longer readable; no replacement payment may be created")
		}
		return h.lostStripeSale(ctx, in)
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
		for key, fallback := range map[string]string{"advice_code": result.AdviceCode, "network_advice_code": result.NetworkAdviceCode, "network_decline_code": result.NetworkDeclineCode} {
			val := intents.EvidenceString(in, key)
			if val == "" {
				val = fallback
			}
			if val != "" {
				evidence[key] = val
			}
		}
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

func (h *CardSaleIntentHandler) lostStripeSale(ctx context.Context, in gen.BillingAction) intents.Outcome {
	history, err := intents.LoadSubmissionHistory(in)
	if err != nil {
		return intents.Ambiguous("Stripe sale has no submission timestamp: " + err.Error())
	}
	now := h.Collector.now()
	if !history.Settled(now) {
		return intents.Ambiguous("Stripe has no PaymentIntent yet; waiting for visibility")
	}
	if history.Resends >= intents.MaxLostSubmissionResends {
		return h.unresolvedStripeSale(ctx, in, fmt.Sprintf("Stripe has no PaymentIntent after %d resends", history.Resends))
	}
	store := intents.NewStore(h.database())
	safe, err := store.StripeReplaySafe(ctx, in)
	if err != nil {
		return intents.Ambiguous("check Stripe idempotency retention window: " + err.Error())
	}
	if !safe {
		return h.unresolvedStripeSale(ctx, in, "Stripe idempotency retention window elapsed; provider receipt or operator resolution required")
	}
	next := history.Resends + 1
	if history.Armed < next {
		if err := store.ArmLostSubmissionResend(ctx, in, next); err != nil {
			return intents.Ambiguous("arm Stripe sale resend: " + err.Error())
		}
	}
	return intents.Retryable("Stripe has no PaymentIntent for the submitted sale; resending with the same idempotency key")
}

func (h *CardSaleIntentHandler) unresolvedStripeSale(ctx context.Context, in gen.BillingAction, reason string) intents.Outcome {
	p, err := payments.DecodeNMISalePayload(in)
	if err != nil {
		return intents.Ambiguous(reason)
	}
	kind, id := salePayable(p)
	evidence := map[string]any{"operation_id": in.ID.String(), "customer_id": p.UserID, "reason": reason, kind + "_id": id}
	raw, _ := json.Marshal(evidence)
	action := fmt.Sprintf("Stripe cannot confirm the card sale for %s %s (customer %s): %s. Check Stripe for PaymentIntents tagged openrails_engine_operation=%s, then run `openrails intents resolve --intent %s --receipt <payment intent id>` if it was charged, or `--not-executed` past Stripe's 24h idempotency window with an actor and reason to release the %s.", kind, id, p.UserID, reason, in.ID, in.ID, kind)
	wctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	if _, err := incidents.Raise(wctx, h.database().Gen(wctx), incidents.Incident{Merchant: in.MerchantID, Type: incidents.OperationUnsettled,
		Subject: SaleUnresolved, Action: action, Evidence: raw}, incidents.Item{Key: in.ID.String(), Body: raw}); err != nil {
		h.Log.ErrorContext(ctx, "stripe sale: could not record the unresolved-sale finding", logx.Err(err), "operation_id", in.ID)
	}
	return intents.Ambiguous(reason)
}

func (h *CardSaleIntentHandler) resolveStripeSale(ctx context.Context, in gen.BillingAction, reference string) (intents.Outcome, error) {
	if p, err := payments.DecodeNMISalePayload(in); err == nil && p.ZeroVerify() {
		if _, _, err := h.stripeSetup(in); err != nil {
			return intents.Outcome{}, err
		}
		receipt, found, err := intents.ReadStripeSetupReceipt(ctx, in, h.Collector.deps.railsRegistry, reference)
		if err != nil || !found {
			return intents.Outcome{}, intents.RejectResolution("exact setup receipt is unavailable or contradicts accepted terms")
		}
		receipt, err = intents.NewStore(h.database()).RetainCollectedReceipt(ctx, in, receipt)
		if err != nil {
			return intents.Outcome{}, err
		}
		return h.complete(ctx, in, &receipt, intents.Succeeded(nil)), nil
	}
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

func (h *CardSaleIntentHandler) resolveStripeSaleNotExecuted(ctx context.Context, in gen.BillingAction) (intents.Outcome, error) {
	if _, paid, err := intents.LoadCollectedReceipt(in); err != nil {
		return intents.Outcome{}, intents.RejectResolution("cannot read retained sale receipt: %v", err)
	} else if paid {
		return intents.Outcome{}, intents.RejectResolution("paid sale cannot be released")
	}
	if p, perr := payments.DecodeNMISalePayload(in); perr == nil && p.ZeroVerify() {
		if intents.EvidenceString(in, stripeSetupIntentKey) != "" {
			return intents.Outcome{}, intents.RejectResolution("setup already has a Stripe SetupIntent; wait for readback or resolve with its receipt")
		}
		if safe, err := intents.NewStore(h.database()).StripeReplaySafe(ctx, in); err != nil {
			return intents.Outcome{}, intents.RejectResolution("cannot check Stripe idempotency retention window: %v", err)
		} else if safe {
			return intents.Outcome{}, intents.RejectResolution("Stripe idempotency retention window has not elapsed; automatic resend resolves it")
		}
		setupAdapter, target, err := h.stripeSetup(in)
		if err != nil {
			return intents.Outcome{}, err
		}
		setupParams, _, err := intents.StripeSetupParams(in)
		if err != nil {
			return intents.Outcome{}, err
		}
		setup, found, err := setupAdapter.ReadCardSetup(ctx, target, setupParams, "")
		if err != nil {
			return intents.Outcome{}, intents.RejectResolution("Stripe setup lookup is unavailable: %v", err)
		}
		if found {
			return intents.Outcome{}, intents.RejectResolution("Stripe holds SetupIntent %s for this checkout; resolve with its receipt or wait for verification", setup.ID)
		}
		return h.releaseUnconfirmed(ctx, in, "operator attested release after Stripe idempotency window elapsed and Stripe shows no SetupIntent")
	}
	if intents.EvidenceString(in, stripeSaleIntentKey) != "" {
		return intents.Outcome{}, intents.RejectResolution("sale already has a Stripe payment; wait for readback or resolve with its receipt")
	}
	if safe, err := intents.NewStore(h.database()).StripeReplaySafe(ctx, in); err != nil {
		return intents.Outcome{}, intents.RejectResolution("cannot check Stripe idempotency retention window: %v", err)
	} else if safe {
		return intents.Outcome{}, intents.RejectResolution("Stripe idempotency retention window has not elapsed; automatic resend resolves it")
	}
	engine, target, err := h.stripeEngine(in)
	if err != nil {
		return intents.Outcome{}, err
	}
	params, err := intents.StripeEngineParams(in)
	if err != nil {
		return intents.Outcome{}, err
	}
	result, found, err := engine.ReadEnginePayment(ctx, target, params, "")
	if err != nil {
		return intents.Outcome{}, intents.RejectResolution("Stripe payment lookup is unavailable: %v", err)
	}
	if found {
		return intents.Outcome{}, intents.RejectResolution("Stripe holds PaymentIntent %s for this sale; resolve with its receipt or wait for verification", result.PaymentIntentID)
	}
	return h.releaseUnconfirmed(ctx, in, "operator attested release after Stripe idempotency window elapsed and Stripe shows no PaymentIntent")
}

// authenticationAbandoned: a buyer who started an issuer challenge and never
// finished it releases the purchase after the engine's authentication window.
func (h *CardSaleIntentHandler) authenticationAbandoned(in gen.BillingAction) bool {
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
