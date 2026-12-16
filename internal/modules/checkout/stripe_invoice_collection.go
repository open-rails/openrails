package checkout

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/open-rails/openrails/internal/rails"
)

const (
	// stripeInvoiceEngineKey marks an invoice_collection operation fenced for
	// the Stripe Engine PaymentIntent path, distinguishing it from legacy
	// pre-upgrade Stripe Invoicing (in_...) operations during the 1-release drain.
	stripeInvoiceEngineKey = "stripe_engine"

	// invoiceCollectionAuthWindow bounds how long an off-session Stripe
	// invoice_collection waits on customer 3DS authentication before canceling
	// the abandoned PaymentIntent.
	invoiceCollectionAuthWindow = 24 * time.Hour
)

// isStripeEngineCollection reports whether a submitted Stripe invoice_collection
// belongs to the Engine PaymentIntent path (vs a legacy in_... Stripe Invoice).
func isStripeEngineCollection(in gen.BillingAction) bool {
	if intents.EvidenceBool(in, stripeInvoiceEngineKey) {
		return true
	}
	if strings.HasPrefix(intents.EvidenceString(in, "stripe_payment_intent_id"), "pi_") {
		return true
	}
	if candidate, found, err := intents.LoadCollectionCandidate(in); err == nil && found && strings.HasPrefix(candidate.TransactionID, "pi_") {
		return true
	}
	return false
}

func stripeEngineCandidateRef(in gen.BillingAction) (string, error) {
	if candidate, found, err := intents.LoadCollectionCandidate(in); err != nil {
		return "", err
	} else if found && strings.HasPrefix(candidate.TransactionID, "pi_") {
		return candidate.TransactionID, nil
	}
	if ref := intents.EvidenceString(in, "stripe_payment_intent_id"); strings.HasPrefix(ref, "pi_") {
		return ref, nil
	}
	return "", nil
}

func (h *InvoiceCollectionHandler) stripeEngineAdapter(in gen.BillingAction) (rails.CardEngineAdapter, rails.PSPTarget, error) {
	if h.Verifier == nil || h.Verifier.Rails == nil {
		return nil, rails.PSPTarget{}, errors.New("Stripe engine resolver unavailable")
	}
	if in.PspID == nil || *in.PspID == uuid.Nil {
		return nil, rails.PSPTarget{}, errors.New("Stripe engine account unavailable")
	}
	engine, ok := rails.As[rails.CardEngineAdapter](h.Verifier.Rails, models.RailStripe)
	if !ok {
		return nil, rails.PSPTarget{}, errors.New("Stripe engine resolver unavailable")
	}
	return engine, rails.PSPTarget{
		MerchantID: billing.MerchantID(in.MerchantID),
		ID:         *in.PspID,
		Rail:       models.RailStripe,
	}, nil
}

func (h *InvoiceCollectionHandler) hit(ctx context.Context, in gen.BillingAction, point failpoint.Point) error {
	return failpoint.Hit(ctx, failpoint.Site{Point: point, Kind: in.IntentType, Operation: in.ID})
}

func (h *InvoiceCollectionHandler) executeStripeEngine(ctx context.Context, in gen.BillingAction, p intents.InvoiceCollectionPayload) intents.Outcome {
	if blocked, reason := intents.GateExecution(ctx, h.Config, in.MerchantID, intents.ActingOrigin(in)); blocked {
		return intents.Parked(reason)
	}
	engine, target, err := h.stripeEngineAdapter(in)
	if err != nil {
		return intents.Parked(err.Error())
	}
	params, err := intents.StripeEngineParams(in)
	if err != nil {
		return intents.Parked(err.Error())
	}
	owned, notCollectible, proof, first, err := h.validateAndFenceStripeEngine(ctx, in, p, true, func(ctx context.Context, s *intents.Store) (intents.CollectionNonexecutionProof, bool, error) {
		return s.BeginCollectedPayment(ctx, in, h.now())
	})
	if err != nil {
		if errors.Is(err, payments.ErrInstrumentChanged) {
			return h.finalizeNotExecuted(ctx, in, p, "instrument_changed", err.Error())
		}
		return intents.Parked("fence invoice collection: " + err.Error())
	}
	if notCollectible {
		return h.finalizeNotExecuted(ctx, in, p, "not_executed", "invoice status or collectible amount changed before submission")
	}
	if !owned {
		return intents.Parked("invoice is not owned by this engine collection")
	}
	if !first {
		return h.executeStripeEngineDecline(ctx, in, p)
	}
	if err := h.hit(ctx, in, failpoint.AfterFence); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.dispatchStripeEngine(ctx, in, p, engine, target, params, proof)
}

func (h *InvoiceCollectionHandler) validateAndFenceStripeEngine(
	ctx context.Context,
	in gen.BillingAction,
	p intents.InvoiceCollectionPayload,
	markEngine bool,
	fence submissionFence,
) (owned, notCollectible bool, proof intents.CollectionNonexecutionProof, first bool, err error) {
	err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := h.DB.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: p.CustomerID}); err != nil {
			return err
		}
		row, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: in.MerchantID, ID: p.InvoiceID})
		if err != nil {
			return fmt.Errorf("lock order: %w", err)
		}
		if row.ReopensPaymentID != nil {
			pending, err := q.ReopenedDebtPendingRefund(ctx, gen.ReopenedDebtPendingRefundParams{MerchantID: in.MerchantID, ChargebackID: *row.ReopensPaymentID})
			if err != nil || pending {
				return err
			}
		}
		if !collectionLive(row, in.ID) {
			due := collectible(row)
			if due <= 0 || due != p.Amount || (row.Status != string(billing.InvoiceOpen) && row.Status != string(billing.InvoiceUncollectible)) {
				notCollectible = true
				return nil
			}
			if row.PaymentStatus == string(billing.PaymentIntentProcessing) {
				return nil
			}
			if row.PaymentStatus == string(billing.PaymentIntentRequiresAction) && row.CollectionID != nil {
				waiting, werr := q.GetCollection(ctx, gen.GetCollectionParams{MerchantID: in.MerchantID, ID: *row.CollectionID})
				if werr != nil && !errors.Is(werr, pgx.ErrNoRows) {
					return werr
				}
				if werr == nil && waiting.Status == models.OperationRequiresAction {
					return nil
				}
			}
		}
		method, err := q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: in.MerchantID, ID: p.PaymentMethodID})
		if errors.Is(err, pgx.ErrNoRows) {
			return payments.ErrInstrumentChanged
		}
		if err != nil {
			return err
		}
		if method.CustomerID != p.CustomerID || !payments.Chargeable(method) || (!p.Instrument.Proxied() && normalizeRail(method.Rail) != p.Rail) {
			return payments.ErrInstrumentChanged
		}
		if err := p.Instrument.Matches(method); err != nil {
			return err
		}
		if err := payments.MayCharge(ctx, q, method, p.Instrument.PSPID); errors.Is(err, payments.ErrPSPCannotCharge) {
			return fmt.Errorf("%w: %w", payments.ErrInstrumentChanged, err)
		} else if err != nil {
			return err
		}
		if p.Initiator == charge.InitiatorMerchant && !(in.FailoverHop > 0 && p.Instrument.Proxied()) {
			if err := requireCollectionAgreement(ctx, q, payments.CustodyOf(txdb), method, false); err != nil {
				if errors.Is(err, payments.ErrAgreementRequired) {
					return fmt.Errorf("%w: %w", payments.ErrInstrumentChanged, err)
				}
				return err
			}
		}
		if err := payments.RecheckMandate(ctx, q, in.MerchantID, p.Instrument.Mandate); err != nil {
			return errors.Join(payments.ErrInstrumentChanged, err)
		}
		var reg *custodians.Registry
		var deploymentURL string
		if h.Verifier != nil {
			reg = h.Verifier.Custodians
			if cfg := h.Verifier.effectiveConfig(); cfg != nil {
				deploymentURL = cfg.HyperSwitch.APIBaseURL
			}
		}
		if err := payments.RecheckCustodianBinding(ctx, reg, q, payments.CustodyOf(txdb), method, p.Instrument.PSPID, deploymentURL, p.CustodianBinding); err != nil {
			return err
		}
		if !collectionLive(row, in.ID) {
			if err := usage.StartCollection(ctx, txdb, row, in.ID, p.Instrument.PSPID, p.PaymentMethodID, p.Amount, h.now()); err != nil {
				return err
			}
		}
		owned = true
		store := intents.NewStore(txdb)
		proof, first, err = fence(ctx, store)
		if err != nil || !first {
			return err
		}
		if markEngine {
			return store.RecordProgress(ctx, in.ID, map[string]any{stripeInvoiceEngineKey: true})
		}
		return nil
	})
	return owned, notCollectible, proof, first, err
}

// dispatchStripeEngine creates the PaymentIntent under the operation's
// idempotency key. Only the writer of a fresh submission or resend fence calls it.
func (h *InvoiceCollectionHandler) dispatchStripeEngine(
	ctx context.Context,
	in gen.BillingAction,
	p intents.InvoiceCollectionPayload,
	engine rails.CardEngineAdapter,
	target rails.PSPTarget,
	params rails.EnginePaymentParams,
	proof intents.CollectionNonexecutionProof,
) intents.Outcome {
	store := intents.NewStore(h.DB)
	current, err := store.Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous("read Stripe submission fence: " + err.Error())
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
		return intents.Ambiguous("Stripe idempotency retention window elapsed; provider receipt required")
	}
	if err := h.hit(ctx, in, failpoint.BeforeProvider); err != nil {
		return intents.Ambiguous(err.Error())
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
		result, err = submitProxiedStripeEnginePayment(ctx, h.Verifier.Custodians, h.Verifier.Rails, h.Verifier.effectiveConfig(), h.DB, h.Verifier.CustodianTransports, target, params, "", chargeVia, networkTokenID, p.Description, p.CustodianBinding)
	} else {
		result, err = engine.CreateEnginePayment(ctx, target, params)
	}
	if hitErr := h.hit(ctx, in, failpoint.AfterProvider); hitErr != nil {
		return intents.Ambiguous(hitErr.Error())
	}
	if errors.Is(err, charge.ErrNotDispatched) {
		return h.finalizeNotExecuted(ctx, in, p, "not_dispatched", charge.ErrNotDispatched.Error(), proof)
	}
	if err != nil {
		recordBreakerFailure(ctx, h.Breaker, h.DB, in.MerchantID, p.Instrument.PSPID, consumeActionProbeToken(in.ID), psphealth.IsImmediateOpenError(err))
		return intents.Ambiguous("Stripe engine submission requires receipt recovery")
	}
	if result.PaymentIntentID == "" {
		return intents.Ambiguous("Stripe engine response lacks accepted payment identity")
	}
	if err := intents.NewStore(h.DB).RetainCollectionCandidate(ctx, in, intents.CollectionCandidate{TransactionID: result.PaymentIntentID}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.executeStripeEngineDecline(ctx, in, p)
}

// executeStripeEngineDecline is the Execute-lease path after submission: it
// reads the PaymentIntent, cancels a declined or abandoned-3DS PaymentIntent
// under execution gates, or resends an armed lost submission under the original
// idempotency key inside retention.
func (h *InvoiceCollectionHandler) executeStripeEngineDecline(ctx context.Context, in gen.BillingAction, p intents.InvoiceCollectionPayload) intents.Outcome {
	current, err := intents.NewStore(h.DB).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if blocked, reason := intents.GateExecution(ctx, h.Config, current.MerchantID, intents.ActingOrigin(current)); blocked {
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
	reference, err := stripeEngineCandidateRef(current)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	result, found, err := engine.ReadEnginePayment(ctx, target, params, reference)
	if err != nil {
		return h.Verify(ctx, current)
	}
	if !found {
		if reference != "" {
			return h.Verify(ctx, current)
		}
		return h.resendLostStripeEngine(ctx, current, p, engine, target, params)
	}
	if result.State == rails.EnginePaymentDeclined && result.FailureCode != "canceled" {
		// Cancellation erases the decline and its advice at Stripe; retain them first.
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
	if result.State == rails.EnginePaymentAuthenticationRequired && h.stripeAuthAbandoned(current, p) {
		if _, err := engine.CancelAbandonedEnginePayment(ctx, target, params, result.PaymentIntentID); err != nil {
			return intents.Ambiguous(err.Error())
		}
	}
	return h.Verify(ctx, current)
}

func (h *InvoiceCollectionHandler) resendLostStripeEngine(
	ctx context.Context,
	in gen.BillingAction,
	p intents.InvoiceCollectionPayload,
	engine rails.CardEngineAdapter,
	target rails.PSPTarget,
	params rails.EnginePaymentParams,
) intents.Outcome {
	attempt := armedResend(in)
	if attempt == 0 {
		return h.Verify(ctx, in)
	}
	owned, notCollectible, proof, first, err := h.validateAndFenceStripeEngine(ctx, in, p, false, func(ctx context.Context, s *intents.Store) (intents.CollectionNonexecutionProof, bool, error) {
		return s.BeginLostSubmissionResend(ctx, in, attempt, h.now())
	})
	if err != nil {
		if errors.Is(err, payments.ErrInstrumentChanged) {
			return intents.Ambiguous("instrument changed before resend; provider receipt or operator resolution required")
		}
		return intents.Ambiguous("fence Stripe collection resend: " + err.Error())
	}
	if notCollectible || !owned || !first {
		return h.Verify(ctx, in)
	}
	if err := h.hit(ctx, in, failpoint.AfterFence); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.dispatchStripeEngine(ctx, in, p, engine, target, params, proof)
}

func (h *InvoiceCollectionHandler) verifyStripeEngine(ctx context.Context, in gen.BillingAction, p intents.InvoiceCollectionPayload, reference string) intents.Outcome {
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
		return intents.Ambiguous("Stripe engine receipt did not qualify: " + err.Error())
	}
	if !found {
		if reference != "" {
			return intents.Ambiguous("known Stripe payment is no longer readable; no replacement payment may be created")
		}
		return h.lostStripeEngineSubmission(ctx, in, p)
	}
	if result.PaymentIntentID != "" && reference == "" {
		if err := intents.NewStore(h.DB).RetainCollectionCandidate(ctx, in, intents.CollectionCandidate{TransactionID: result.PaymentIntentID}); err != nil {
			return intents.Ambiguous(err.Error())
		}
	}
	switch result.State {
	case rails.EnginePaymentSucceeded:
		receipt, found, err := intents.ReadStripeEngineReceipt(ctx, in, h.Verifier.Rails, result.PaymentIntentID)
		if err != nil || !found {
			return intents.Ambiguous("Stripe captured payment did not qualify")
		}
		return h.finalizeSettle(ctx, in, receipt)
	case rails.EnginePaymentAuthenticationRequired:
		if h.stripeAuthAbandoned(in, p) {
			return intents.Retryable("abandoned authentication requires gated cancellation of the existing payment")
		}
		if err := h.invoiceAwaitsCustomer(ctx, in, p); err != nil {
			return intents.Ambiguous(err.Error())
		}
		return intents.AmbiguousWithEvidence("Stripe engine payment requires customer authentication of the existing payment", map[string]any{"authentication_required": true, "stripe_payment_intent_id": result.PaymentIntentID})
	case rails.EnginePaymentDeclined:
		if result.FailureCode != "canceled" {
			return intents.Retryable("Stripe decline requires gated cancellation of the existing payment")
		}
		if err := intents.NewStore(h.DB).RetainStripeRecurringDecline(ctx, in, h.Verifier.Rails, result.PaymentIntentID); err != nil {
			return intents.Ambiguous(err.Error())
		}
		return h.Verify(ctx, in)
	default:
		return intents.Ambiguous("Stripe engine payment is still processing")
	}
}

func (h *InvoiceCollectionHandler) lostStripeEngineSubmission(ctx context.Context, in gen.BillingAction, _ intents.InvoiceCollectionPayload) intents.Outcome {
	history, err := intents.LoadSubmissionHistory(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	now := h.now()
	if !history.Settled(now) {
		return intents.Ambiguous("the provider has no transaction yet; waiting for receipt visibility")
	}
	if history.Resends >= intents.MaxLostSubmissionResends {
		return intents.Ambiguous(fmt.Sprintf("the provider has no transaction after %d resends", history.Resends))
	}
	store := intents.NewStore(h.DB)
	safe, err := store.StripeReplaySafe(ctx, in)
	if err != nil {
		return intents.Ambiguous("check Stripe idempotency retention window: " + err.Error())
	}
	if !safe {
		return intents.Ambiguous("Stripe idempotency retention window elapsed; provider receipt required")
	}
	next := history.Resends + 1
	if history.Armed < next {
		if err := store.ArmLostSubmissionResend(ctx, in, next); err != nil {
			return intents.Ambiguous("arm resend: " + err.Error())
		}
	}
	return intents.Retryable("the provider has no transaction for the submitted charge; resending under the same idempotency key")
}

func (h *InvoiceCollectionHandler) stripeAuthAbandoned(in gen.BillingAction, p intents.InvoiceCollectionPayload) bool {
	if intents.EvidenceString(in, invoiceClosedKey) == "true" {
		return true
	}
	window := invoiceCollectionAuthWindow
	if p.Initiator == charge.InitiatorCustomer {
		window = subscriptions.EngineAuthenticationWindow
	}
	start := in.CreatedAt
	if history, err := intents.LoadSubmissionHistory(in); err == nil && !history.First.IsZero() {
		start = history.First
	}
	return h.now().After(start.Add(window))
}

func (h *InvoiceCollectionHandler) invoiceAwaitsCustomer(ctx context.Context, in gen.BillingAction, p intents.InvoiceCollectionPayload) error {
	return h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		changed, err := invoices.RenewalAwaitsCustomer(ctx, d.Gen(ctx), in.MerchantID, p.InvoiceID, in.ID, h.now())
		if err != nil || !changed || p.Initiator == charge.InitiatorCustomer {
			return err
		}
		return subscriptions.QueuePaymentAuthenticationRequired(ctx, d, subscriptions.AuthenticationRequest{
			AttemptID:  in.ID,
			InvoiceID:  p.InvoiceID,
			CustomerID: p.CustomerID,
			Items:      p.Description,
			Amount:     p.Amount,
			Currency:   p.Currency,
			At:         h.now(),
		})
	})
}
