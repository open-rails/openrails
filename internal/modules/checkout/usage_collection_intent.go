package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments/charge"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// TypeInvoiceCollection is one off-session charge of a saved payment method
// for one usage invoice. The intent id is the provider identity (NMI order id,
// Stripe idempotency-key root), so every execution of one operation reuses
// one provider reference. After a possible submission the operation stays
// unknown until an exact receipt (NMI order search, Stripe idempotent replay,
// or operator resolution) or provider-confirmed non-execution; nothing here
// ever resends under a new identity.
const TypeInvoiceCollection = intents.TypeInvoiceCollection

// Evidence keys retained on the operation.
const (
	collectionEvidenceTransactionID = "transaction_id"
	collectionEvidenceRail          = "rail"
	collectionEvidenceDeclined      = "declined"
	collectionEvidenceFailureCode   = "failure_code"
	collectionEvidenceFailureMsg    = "failure_message"
	// The decline's advice, as decline.Evidence names it.
	collectionEvidenceAdvice        = "advice_code"
	collectionEvidenceNetworkAdvice = "network_advice_code"
	collectionEvidenceIssuerCode    = "network_decline_code"
	collectionEvidenceNotExecuted   = "not_executed"
	// collectionEvidenceFailureCodeNotExecuted says why a never-charged
	// operation ended: not_executed (provider-confirmed) or
	// instrument_changed (refused before submission).
	collectionEvidenceFailureCodeNotExecuted = "not_executed_code"
	collectionEvidenceSubmittedAt            = "submitted_at"
	// collectionEvidenceContradiction retains a provider object found under
	// this operation's identity that is NOT the frozen charge. Nothing settles
	// from it and non-execution can no longer be attested: an operator must
	// repair from the provider record.
	collectionEvidenceContradiction = "provider_contradiction"
)

// InvoiceCollectionHandler executes and reconciles invoice_collection
// intents: the scheduled card collection of a usage invoice or of a merchant
// invoice charged automatically.
type InvoiceCollectionHandler struct {
	DB       *db.DB
	Charger  *ScopedCharger
	Verifier *MerchantCollectionAdapterBuilder
	// Invoices settles a paid merchant invoice: its payment, number and
	// fulfilment.
	Invoices    *invoices.Service
	Config      intents.ModeView
	Clock       clockwork.Clock
	Policy      intents.BackoffPolicy
	Log         *slog.Logger
	Breaker     *psphealth.Breaker
	PSPDisarmed func(uuid.UUID) bool
}

func NewInvoiceCollectionHandler(database *db.DB, charger *ScopedCharger, verifier *MerchantCollectionAdapterBuilder, bills *invoices.Service, cfg intents.ModeView, clock clockwork.Clock) *InvoiceCollectionHandler {
	return &InvoiceCollectionHandler{DB: database, Charger: charger, Verifier: verifier, Invoices: bills, Config: cfg, Clock: timeutil.FirstClock(clock), Policy: intents.DefaultBackoff, Log: database.Log}
}

func (h *InvoiceCollectionHandler) Type() string { return TypeInvoiceCollection }
func (h *InvoiceCollectionHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}
func (h *InvoiceCollectionHandler) now() time.Time { return h.Clock.Now() }

// PrunePolicy keeps the frozen payload: a client retry key replays against
// the operation's identity (invoice, customer, payment method) after success.
func (h *InvoiceCollectionHandler) PrunePolicy() (keepPayload, keepEvidence bool) { return true, true }

// Terminal state is committed with the local invoice/ledger/outbox effects.
func (h *InvoiceCollectionHandler) CommitsTerminalOutcome() bool { return true }

// CheckRelevance: a submitted collection must reconcile and is never
// superseded. An unsubmitted staged collection self-cancels (superseded) if
// the invoice was already paid, voided, or otherwise has nothing left due.
func (h *InvoiceCollectionHandler) CheckRelevance(ctx context.Context, intent gen.BillingAction) (intents.Relevance, error) {
	if intent.SentAttempt != nil || intents.EvidenceString(intent, collectionEvidenceSubmittedAt) != "" {
		return intents.StillRelevant(), nil
	}
	p, err := intents.DecodeInvoiceCollectionPayload(intent)
	if err != nil || h.DB == nil {
		return intents.StillRelevant(), nil
	}
	inv, err := h.DB.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: intent.MerchantID, ID: p.InvoiceID})
	if err != nil {
		if db.IsNotFound(err) {
			return intents.SupersededBy("invoice no longer exists"), nil
		}
		return intents.Relevance{}, err
	}
	if inv.CollectionActionID != nil && *inv.CollectionActionID == intent.ID {
		return intents.StillRelevant(), nil
	}
	due := collectible(inv)
	if due <= 0 || due != p.Amount || (inv.Status != string(billing.InvoiceOpen) && inv.Status != string(billing.InvoiceUncollectible)) {
		return intents.SupersededBy("invoice status or collectible amount changed before collection"), nil
	}
	if intents.Origin(intent.Origin) == intents.OriginSystem && inv.Status != string(billing.InvoiceOpen) {
		return intents.SupersededBy("invoice is no longer open for scheduled collection"), nil
	}
	return intents.StillRelevant(), nil
}

func (h *InvoiceCollectionHandler) Execute(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	current, err := intents.NewStore(h.DB).Get(ctx, intent.ID)
	if err != nil {
		return intents.Ambiguous("load canonical collection progress: " + err.Error())
	}
	intent = current
	p, err := intents.DecodeInvoiceCollectionPayload(intent)
	if err != nil {
		return intents.Parked(err.Error())
	}
	if outcome, done := h.finalizeFromEvidence(ctx, intent, p); done {
		return outcome
	}
	submitted := intents.EvidenceString(intent, collectionEvidenceSubmittedAt) != ""
	if submitted {
		// Verify this action still owns the invoice before replaying or verifying.
		var owned bool
		err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := h.DB.NewWithPgxTx(tx).Gen(ctx)
			row, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: intent.MerchantID, ID: p.InvoiceID})
			if err != nil {
				return fmt.Errorf("lock order: %w", err)
			}
			owned = collectionLive(row, intent.ID)
			return nil
		})
		if err != nil {
			return intents.Parked("check invoice collection authority: " + err.Error())
		}
		if !owned {
			return intents.Parked("invoice is not owned by this engine collection")
		}
		// Resumed after a possible submission. Stripe engine PaymentIntents
		// run gated decline cancellation or armed resends; NMI-family rails may
		// only read.
		if p.Rail == string(models.RailStripe) {
			return h.executeStripeEngineDecline(ctx, intent, p)
		}
		return h.Verify(ctx, intent)
	}
	if p.Rail == string(models.RailStripe) {
		return h.executeStripeEngine(ctx, intent, p)
	}
	if outcome, done := h.recoverBeforeDispatch(ctx, intent, p); done {
		return outcome
	}
	if h.Charger == nil {
		return intents.Parked("invoice collection charger not wired")
	}
	prepared, err := h.Charger.Prepare(ctx, h.chargeRequest(intent, p))
	if errors.Is(err, payments.ErrInstrumentChanged) {
		// Nothing was sent and the frozen instrument is gone: release the
		// invoice so the next attempt freezes the method as it now is.
		return h.finalizeNotExecuted(ctx, intent, p, "instrument_changed", err.Error())
	}
	if err != nil {
		if errors.Is(err, rails.ErrCredentialsRejected) {
			recordBreakerFailure(ctx, h.Breaker, h.DB, intent.MerchantID, p.Instrument.PSPID, breakerProbe(ctx), true)
			return holdNMICollection(ctx, h.DB, intent, "NMI invoice collection refused credentials")
		}
		// Nothing reached the provider: park without consuming the attempt.
		return intents.Parked("collection not armed: " + err.Error())
	}
	// Atomically verify collectibility (including partial payments & credit
	// notes), bind usage.StartCollection, and record the write-ahead submission
	// fence in one transaction so a parked/failed Prepare never leaves a live
	// collection lock or wedged 'processing' invoice.
	ctx, releaseProbe, allowed := beginBreakerDispatch(ctx, h.Breaker, h.DB, intent, p.RecoveryProbe)
	if !allowed {
		return h.finalizeNotExecuted(ctx, intent, p, intents.NonexecutionPSPUnavailable, probeUnavailable)
	}
	defer releaseProbe()
	var owned, notCollectible, first bool
	var proof intents.CollectionNonexecutionProof
	err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := h.DB.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		row, ready, nc, err := lockAndCheckCollectibleInvoice(ctx, q, intent, p)
		if err != nil || !ready {
			notCollectible = nc
			return err
		}
		if err := bindCollectibleInvoice(ctx, txdb, row, intent, p, h.now()); err != nil {
			return err
		}
		owned = true
		proof, first, err = intents.NewStore(txdb).BeginCollectedPayment(ctx, intent, h.now())
		if err != nil || !first {
			return err
		}
		return checkAuthorizationBudget(ctx, q, intent, p.InvoiceID, p.PaymentMethodID, h.now())
	})
	if err != nil {
		if spent, ok := errors.AsType[*authorizationBudgetSpent](err); ok {
			return h.budgetDeferred(ctx, intent, p, spent)
		}
		return intents.Parked("fence invoice collection: " + err.Error())
	}
	if notCollectible {
		return h.finalizeNotExecuted(ctx, intent, p, "not_executed", "invoice status or collectible amount changed before submission")
	}
	if !owned {
		return intents.Parked("invoice is not owned by this engine collection")
	}
	if !first {
		return h.Verify(ctx, intent)
	}

	providerCtx, cancel := breakerProviderContext(ctx)
	res, err := prepared.Submit(providerCtx)
	cancel()
	if errors.Is(err, payments.ErrInstrumentChanged) {
		// Only this executor owns the freshly inserted fence, and the scoped
		// charger raises this refusal before entering its provider callback.
		// An existing marker never reaches this path or authorizes nonexecution.
		return h.finalizeNotExecuted(ctx, intent, p, "instrument_changed", err.Error(), proof)
	}
	if errors.Is(err, charge.ErrNotDispatched) && errors.Is(err, rails.ErrCredentialsRejected) {
		recordBreakerFailure(ctx, h.Breaker, h.DB, intent.MerchantID, p.Instrument.PSPID, breakerProbe(ctx), true)
		return holdNMICollection(ctx, h.DB, intent, "NMI invoice collection refused credentials", collectionEvidenceSubmittedAt, intents.SubmittedDBAtKey)
	}
	if errors.Is(err, charge.ErrNotDispatched) {
		// This fresh owner alone knows its call never entered a provider POST.
		// Resumed operations branch to Verify before reaching Submit above.
		return h.finalizeNotExecuted(ctx, intent, p, "not_dispatched", charge.ErrNotDispatched.Error(), proof)
	}
	return h.classify(ctx, intent, p, res, err)
}

func (h *InvoiceCollectionHandler) chargeRequest(intent gen.BillingAction, p intents.InvoiceCollectionPayload) ChargeRequest {
	invoiceID := p.InvoiceID
	return ChargeRequest{
		MerchantID:          intent.MerchantID,
		Customer:            billing.CustomerID(p.CustomerID),
		Invoker:             p.CustomerID.String(),
		InvoiceID:           &invoiceID,
		PaymentMethodID:     p.PaymentMethodID,
		AmountCents:         p.AmountMinor,
		Currency:            p.Currency,
		IdempotencyKey:      intent.ID.String(),
		Description:         p.Description,
		Instrument:          p.Instrument,
		CustodianBinding:    p.CustodianBinding,
		Initiator:           p.Initiator,
		ProviderCustomerRef: p.ProviderCustomerRef,
	}
}

// classify turns one submission answer into the operation outcome: a parsed
// refusal is terminal, a receipt settles, every error is a possible
// submission.
func (h *InvoiceCollectionHandler) classify(ctx context.Context, intent gen.BillingAction, p intents.InvoiceCollectionPayload, res ChargeResult, err error) intents.Outcome {
	if errors.Is(err, rails.ErrReceiptMismatch) {
		return contradicted(err)
	}
	if err != nil {
		recordBreakerFailure(ctx, h.Breaker, h.DB, intent.MerchantID, p.Instrument.PSPID, breakerProbe(ctx), psphealth.IsImmediateOpenError(err))
		return intents.Ambiguous("collection outcome unknown: " + err.Error())
	}
	rail := normalizeRail(res.Rail)
	if rail == "" {
		rail = p.Rail
	}
	if res.Declined {
		answer := decline.Evidence{Rail: rail, Code: derefStr(res.FailureCode), Text: derefStr(res.FailureMessage), Advice: res.Advice, NetworkAdvice: res.NetworkAdvice, IssuerCode: res.IssuerCode}
		if rail == string(models.RailNMI) && answer.IssuerCode == "" && h.Verifier != nil {
			// Direct Post names no issuer code: NMI's 200 can hide a try-again
			// or a never-retry. Renewals read it the same way.
			issuer := intents.ReadNMIIssuerAnswer(ctx, h.Log, intent, h.Verifier.Rails, res.TransactionID, p.Initiator == charge.InitiatorCustomer)
			answer.IssuerCode, answer.IssuerText, answer.CardBIN = issuer.IssuerCode, issuer.IssuerText, issuer.CardBIN
		}
		return h.finalizeRefusal(ctx, intent, p, answer, res.TransactionID)
	}
	if strings.TrimSpace(res.TransactionID) == "" {
		return intents.Ambiguous("successful collection response has no transaction receipt")
	}
	candidate := intents.CollectionCandidate{TransactionID: res.TransactionID}
	if err := intents.NewStore(h.DB).RetainCollectionCandidate(ctx, intent, candidate); err != nil {
		return intents.Ambiguous("retain provider candidate: " + err.Error())
	}
	return h.qualifyAndSettle(ctx, intent, candidate.TransactionID)
}

// Verify reconciles a submitted operation from retained evidence or a
// positive provider read. An empty search never authorizes another send.
func (h *InvoiceCollectionHandler) Verify(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	current, err := intents.NewStore(h.DB).Get(ctx, intent.ID)
	if err != nil {
		return intents.Ambiguous("load canonical collection progress: " + err.Error())
	}
	intent = current
	p, err := intents.DecodeInvoiceCollectionPayload(intent)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if outcome, done := h.finalizeFromEvidence(ctx, intent, p); done {
		return outcome
	}
	if intent.SentAttempt == nil && intents.EvidenceString(intent, collectionEvidenceSubmittedAt) == "" {
		// An older book can retain the accepted operation but predate its
		// submission marker. Positive same-invoice evidence still belongs to the
		// canonical writer; an empty read grants no nonexecution authority.
		if p.Rail == string(models.RailNMI) && h.Verifier != nil {
			receipt, found, err := h.Verifier.ReadCollectionReceipt(ctx, intent, "")
			if err != nil {
				return intents.Ambiguous("read accepted collection receipt: " + err.Error())
			}
			if found {
				return h.finalizeSettle(ctx, intent, receipt)
			}
		}
		return intents.Retryable("collection has no submission fence; resume execution")
	}
	if p.Rail == string(models.RailStripe) {
		reference, err := stripeEngineCandidateRef(intent)
		if err != nil {
			return intents.Ambiguous(err.Error())
		}
		return h.verifyStripeEngine(ctx, intent, p, reference)
	}
	return h.qualifyAndSettle(ctx, intent, "")
}

// Resolve applies operator evidence: an exact provider object confirmed as
// this operation's settled charge, or provider-confirmed non-execution. It
// never re-sends.
func (h *InvoiceCollectionHandler) Resolve(ctx context.Context, intent gen.BillingAction, resolution intents.Resolution) (intents.Outcome, error) {
	p, err := intents.DecodeInvoiceCollectionPayload(intent)
	if err != nil {
		return intents.Outcome{}, err
	}
	if _, found, err := intents.LoadCollectedReceipt(intent); err != nil {
		return intents.Outcome{}, intents.RejectResolution("stored receipt is invalid; operation requires repair: %v", err)
	} else if found {
		return intents.Outcome{}, intents.RejectResolution("operation holds a qualified receipt; verifier must complete settlement")
	}
	if resolution.Step != "" {
		return intents.Outcome{}, fmt.Errorf("%w: an invoice collection has no steps", intents.ErrResolutionInvalid)
	}
	if receipt := intents.EvidenceString(intent, collectionEvidenceTransactionID); receipt != "" {
		return intents.Outcome{}, intents.RejectResolution("operation already holds receipt %s; its verifier completes settlement", receipt)
	}
	if _, found, err := intents.LoadCollectionNonexecution(intent); err != nil || found {
		return intents.Outcome{}, intents.RejectResolution("operation holds nonexecution custody; its verifier must complete it")
	}
	if _, found, err := intents.LoadStripeRecurringDecline(intent); err != nil || found {
		return intents.Outcome{}, intents.RejectResolution("operation holds Stripe refusal custody; its verifier must complete it")
	}
	if intents.EvidenceString(intent, collectionEvidenceFailureCode) != "" {
		return intents.Outcome{}, intents.RejectResolution("operation already holds a definitive provider answer; its verifier completes it")
	}
	if h.Verifier == nil {
		return intents.Outcome{}, errors.New("no collection verifier wired")
	}
	if resolution.NotExecuted {
		if contradiction := intents.EvidenceString(intent, collectionEvidenceContradiction); contradiction != "" {
			return intents.Outcome{}, intents.RejectResolution("provider evidence contradicts this operation (%s); non-execution cannot be attested, repair from the provider record", contradiction)
		}
		if p.Rail == string(models.RailStripe) {
			if ref, err := stripeEngineCandidateRef(intent); err != nil {
				return intents.Outcome{}, intents.RejectResolution("cannot read retained Stripe payment identity: %v", err)
			} else if ref != "" {
				return intents.Outcome{}, intents.RejectResolution("collection already has Stripe payment %s; wait for readback or resolve with its receipt", ref)
			}
			if safe, err := intents.NewStore(h.DB).StripeReplaySafe(ctx, intent); err != nil {
				return intents.Outcome{}, intents.RejectResolution("cannot check Stripe idempotency retention window: %v", err)
			} else if safe {
				return intents.Outcome{}, intents.RejectResolution("Stripe idempotency retention window has not elapsed; automatic resend resolves it")
			}
		}
		proof, err := intents.NewStore(h.DB).ConfirmCollectedPaymentNotExecuted(ctx, intent, h.Verifier)
		if err != nil {
			return intents.Outcome{}, intents.RejectResolution("%v", err)
		}
		return h.finalizeNotExecuted(ctx, intent, p, "", "", proof), nil
	}
	receipt, found, err := h.Verifier.ReadCollectionReceipt(ctx, intent, resolution.ProviderReference)
	if err != nil {
		return intents.Outcome{}, intents.RejectResolution("%v", err)
	}
	if !found {
		return intents.Outcome{}, intents.RejectResolution("provider object is not this operation's settled charge")
	}
	return h.finalizeSettle(ctx, intent, receipt), nil
}

// contradicted keeps an operation unknown when the provider holds an object
// under its identity that is not the frozen charge.
func contradicted(err error) intents.Outcome {
	return intents.AmbiguousWithEvidence("provider receipt contradicts the frozen operation: "+err.Error(), map[string]any{collectionEvidenceContradiction: err.Error()})
}

// ResolveUnsent releases a pending operation that never reached the provider:
// the write-ahead fence is absent, so nothing can have been charged. The
// attempt fails without a decline and the invoice becomes due again. An
// operation carrying the fence belongs to its verifier.
func (h *InvoiceCollectionHandler) ResolveUnsent(ctx context.Context, intent gen.BillingAction, resolution intents.Resolution) (intents.Outcome, error) {
	current, err := intents.NewStore(h.DB).Get(ctx, intent.ID)
	if err != nil {
		return intents.Outcome{}, err
	}
	intent = current
	p, err := intents.DecodeInvoiceCollectionPayload(intent)
	if err != nil {
		return intents.Outcome{}, err
	}
	if _, found, err := intents.LoadCollectedReceipt(intent); err != nil || found {
		return intents.Outcome{}, intents.RejectResolution("operation holds receipt custody; it cannot be declared unsubmitted")
	}
	if !resolution.NotExecuted || resolution.Step != "" {
		return intents.Outcome{}, fmt.Errorf("%w: a never-submitted collection accepts only --not-executed", intents.ErrResolutionInvalid)
	}
	if intents.EvidenceString(intent, collectionEvidenceSubmittedAt) != "" {
		return intents.Outcome{}, intents.RejectResolution("operation %s crossed its submission fence; only its verifier or an unknown-state resolution can close it", intent.ID)
	}
	return h.finalizeNotExecuted(ctx, intent, p, "not_executed", "collection was not submitted"), nil
}

// finalizeFromEvidence retries local effects for an answer the operation
// already holds (a receipt, a parsed refusal, confirmed non-execution).
func (h *InvoiceCollectionHandler) finalizeFromEvidence(ctx context.Context, intent gen.BillingAction, p intents.InvoiceCollectionPayload) (intents.Outcome, bool) {
	rail := intents.EvidenceString(intent, collectionEvidenceRail)
	if rail == "" {
		rail = p.Rail
	}
	nonexecution, hasNonexecution, err := intents.LoadCollectionNonexecution(intent)
	if err != nil {
		return intents.Ambiguous("stored nonexecution rejected: " + err.Error()), true
	}
	receipt, hasReceipt, err := intents.LoadCollectedReceipt(intent)
	if err != nil {
		return intents.Ambiguous("stored receipt rejected: " + err.Error()), true
	}
	if hasReceipt && hasNonexecution {
		return intents.Ambiguous("qualified payment contradicts qualified nonexecution"), true
	}
	if hasReceipt {
		return h.finalizeSettle(ctx, intent, receipt), true
	}
	if hasNonexecution {
		code, reason := nonexecution.Refusal()
		return h.finalizeNotExecuted(ctx, intent, p, code, reason), true
	}
	if refusal, found, err := intents.LoadStripeRecurringDecline(intent); err != nil {
		return intents.Ambiguous("stored Stripe refusal rejected: " + err.Error()), true
	} else if found {
		return h.finalizeRefusal(ctx, intent, p, refusal.Evidence(), refusal.PaymentIntentID), true
	}
	if candidate, found, err := intents.LoadCollectionCandidate(intent); err != nil {
		return intents.Ambiguous(err.Error()), true
	} else if found {
		if p.Rail == string(models.RailStripe) {
			return intents.Outcome{}, false
		}
		return h.qualifyAndSettle(ctx, intent, candidate.TransactionID), true
	}

	if intent.Status == intents.StatusFailedTerminal {
		code := intents.EvidenceString(intent, collectionEvidenceFailureCodeNotExecuted)
		if code == intents.NonexecutionPSPUnavailable || intents.EvidenceString(intent, collectionEvidenceNotExecuted) != "" {
			return h.finalizeNotExecuted(ctx, intent, p, code, intents.EvidenceString(intent, collectionEvidenceFailureMsg)), true
		}
	}
	if code := intents.EvidenceString(intent, collectionEvidenceFailureCode); code != "" {
		answer := decline.Evidence{Rail: rail, Code: code, Text: intents.EvidenceString(intent, collectionEvidenceFailureMsg), Advice: intents.EvidenceString(intent, collectionEvidenceAdvice),
			NetworkAdvice: intents.EvidenceString(intent, collectionEvidenceNetworkAdvice), IssuerCode: intents.EvidenceString(intent, collectionEvidenceIssuerCode)}
		return h.finalizeRefusal(ctx, intent, p, answer, ""), true
	}
	return intents.Outcome{}, false
}

// finalizeSettle records one confirmed charge exactly once: what is
// owed settled in the balance (deduped on the operation key), the
// payment, the usage invoice paid and its attempt ended, all or nothing. A
// local failure retains the receipt on the operation for the verifier and
// keeps the invoice's collection live.
func (h *InvoiceCollectionHandler) finalizeSettle(ctx context.Context, intent gen.BillingAction, receipt intents.CollectedReceipt) intents.Outcome {
	p, err := intents.DecodeInvoiceCollectionPayload(intent)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	retained, err := intents.NewStore(h.DB).RetainCollectedReceipt(ctx, intent, receipt)
	if err != nil {
		return intents.Ambiguous("retain qualified receipt before local settlement: " + err.Error())
	}
	transactionID, rail := retained.TransactionID(), p.Rail
	evidence := map[string]any{collectionEvidenceTransactionID: transactionID, collectionEvidenceRail: rail, "verified_existing": true}
	now := h.now()
	err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		complete := func() error {
			return intents.NewStore(h.DB.NewWithPgxTx(tx)).CompleteInvoiceCollection(ctx, intent, intents.Succeeded(evidence), now)
		}
		chargedAmount, err := moneyutil.RailMinorToNative(p.Currency, p.AmountMinor)
		if err != nil || chargedAmount < p.Amount {
			return fmt.Errorf("collection charge does not cover the frozen invoice amount")
		}
		// Take the customer's money lock before invoice and balance writes. Rounding
		// credits use the same spendable-grant path and lock order as deposits.
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: intent.MerchantID, ID: p.CustomerID}); err != nil {
			return err
		}
		settled, err := invoicePaymentRecorded(ctx, q, intent, p)
		if err != nil {
			return err
		}
		if settled {
			return complete()
		}
		if owned, err := collectionOwned(ctx, q, intent, p); err != nil {
			return err
		} else if !owned {
			return fmt.Errorf("invoice %s collection already ended without a payment; confirmed charge %s needs repair", p.InvoiceID, transactionID)
		}
		if strings.TrimSpace(transactionID) == "" {
			return errors.New("collection receipt names no provider transaction")
		}
		invoice, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: intent.MerchantID, ID: p.InvoiceID})
		if err != nil {
			return err
		}
		if invoice.Origin == string(billing.InvoiceOriginMerchant) {
			// Settled as any paid merchant invoice is: its payment, number
			// and fulfilment, the collection settled with it.
			if h.Invoices == nil {
				return errors.New("merchant invoice settlement is not wired")
			}
			if chargedAmount != p.Amount {
				return fmt.Errorf("merchant invoice %s was charged %d, not its total %d", p.InvoiceID, chargedAmount, p.Amount)
			}
			if err := recordCollectionAttempt(ctx, q, intent, p, rail, payments.Attempt{Approved: true, TransactionID: transactionID}, now); err != nil {
				return err
			}
			if _, err := h.Invoices.Paid(ctx, h.DB.NewWithPgxTx(tx), p.InvoiceID, invoices.Charge{PaymentID: p.PaymentID, OperationID: intent.ID,
				PSPID: p.Instrument.PSPID, Rail: rail, TransactionID: transactionID, Amount: p.Amount, Currency: moneyutil.NormalizeCurrency(p.Currency),
				PaymentMethodID: p.PaymentMethodID, PurchasedAt: now, TokenType: payments.DefaultTokenType(rail, p.Instrument.Custodian), Cites: p.Instrument.Mandate}); err != nil {
				return fmt.Errorf("settle merchant invoice %s; confirmed charge %s needs repair: %w", p.InvoiceID, transactionID, err)
			}
			return complete()
		}
		// An approved storing charge establishes the card's agreements only from
		// retained provider custody and in the settlement transaction.
		storing := p.Initiator == charge.InitiatorCustomer && p.Instrument.Mandate == nil
		if storing {
			method, err := q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: intent.MerchantID, ID: p.PaymentMethodID})
			if err != nil {
				return err
			}
			if err := p.Instrument.Matches(method); err != nil {
				return err
			}
		}
		currency := moneyutil.NormalizeCurrency(p.Currency)
		if err := q.InsertInvoicePayment(ctx, gen.InsertInvoicePaymentParams{
			ID: p.PaymentID, MerchantID: intent.MerchantID, CustomerID: p.CustomerID, InvoiceID: p.InvoiceID,
			Channel: string(models.ChannelRail), Rail: &rail, PspID: &p.Instrument.PSPID, TransactionID: transactionID,
			Amount: chargedAmount, Currency: currency, PaidAt: now, Now: now, TokenType: normalize.OptionalString(payments.DefaultTokenType(rail, p.Instrument.Custodian)),
			Settled: p.Amount,
		}); err != nil {
			return fmt.Errorf("record invoice payment: %w", err)
		}
		if err := payments.LogInserted(ctx, q, intent.MerchantID, p.PaymentID); err != nil {
			return err
		}
		// The card paid what the invoice had due when the collection began
		// (p.Amount, frozen by the collection's claim); what it charged beyond
		// is the payer's: refunded, but for the rail's rounding.
		if err := refundOverpaid(ctx, h.DB.NewWithPgxTx(tx), p.PaymentID, chargedAmount-p.Amount, h.Clock); err != nil {
			return fmt.Errorf("refund collection surplus: %w", err)
		}
		if err := recordCollectionAttempt(ctx, q, intent, p, rail, payments.Attempt{Approved: true, TransactionID: transactionID}, now); err != nil {
			return err
		}
		if p.Initiator == charge.InitiatorCustomer && receipt.NetworkTransactionID() != "" {
			if err := payments.RecordNetworkTransactionID(ctx, q, intent.MerchantID, p.PaymentMethodID, receipt.NetworkTransactionID(), now); err != nil {
				return err
			}
		}
		if storing {
			// Another storing charge on this card may have settled first; its
			// lineage stands and this payment still counts.
			storingTx := transactionID
			if ref := retained.StripeEnginePaymentIntentID(); ref != "" {
				storingTx = ref
			}
			if err := payments.RecordStoredMandate(ctx, q, payments.StoredMandate{MerchantID: intent.MerchantID, CustomerID: p.CustomerID, PaymentMethodID: p.PaymentMethodID, PSPID: p.Instrument.PSPID,
				Rail: rail, Lineage: charge.Mandate{InitialTransactionID: storingTx, NetworkTransactionID: retained.NetworkTransactionID()}, AcceptedAt: now}); err != nil {
				return err
			}
		}
		attempt := intent.ID
		if _, err := q.SetActionPaymentID(ctx, gen.SetActionPaymentIDParams{MerchantID: intent.MerchantID, ID: intent.ID, PaymentID: p.PaymentID, Now: &now}); err != nil {
			return err
		}
		paid, err := usage.Pay(ctx, h.DB.NewWithPgxTx(tx), intent.MerchantID, p.InvoiceID, p.Amount, &p.PaymentID, &attempt, now)
		if err != nil {
			// The invoice changed under its own live collection (only raw
			// surgery can do that). Fail closed: the receipt stays on the
			// operation for an operator to repair.
			return fmt.Errorf("invoice %s no longer accepts the frozen amount %d; confirmed charge %s needs repair: %w", p.InvoiceID, p.Amount, transactionID, err)
		}
		if p.Initiator == charge.InitiatorMerchant {
			if err := queueUsageReceipt(ctx, q, intent.MerchantID, paid, p.PaymentID, chargedAmount, currency, now); err != nil {
				return err
			}
		}
		if err := usage.EndCollection(ctx, h.DB.NewWithPgxTx(tx), intent.MerchantID, p.InvoiceID, intent.ID, nil, now); err != nil {
			return err
		}
		// A chargeback's reopened debt whose dispute was won while this
		// collection was in flight: the customer paid it twice.
		if err := ledger.ResolveWonReopened(ctx, h.DB.NewWithPgxTx(tx), intent.MerchantID, p.InvoiceID, h.Clock); err != nil {
			return err
		}
		return complete()
	})
	if err != nil {
		return intents.AmbiguousWithEvidence("collection charged, but local settlement failed: "+err.Error(), evidence)
	}
	recordBreakerSuccess(ctx, h.Breaker, intent.MerchantID, p.Instrument.PSPID, breakerProbe(ctx))
	return intents.Succeeded(evidence)
}

// finalizeRefusal records a definitive provider refusal: attempt failed, the
// usage invoice dunned on its own billing cycle under the merchant's
// dunning_policy and the networks' advice, and open again (or uncollectible),
// with why. A local failure retains the refusal for the verifier.
func (h *InvoiceCollectionHandler) finalizeRefusal(ctx context.Context, intent gen.BillingAction, p intents.InvoiceCollectionPayload, answer decline.Evidence, transactionID string) intents.Outcome {
	if strings.TrimSpace(answer.Code) == "" {
		answer.Code = "declined"
	}
	rail, failureCode := answer.Rail, answer.Code
	evidence := map[string]any{collectionEvidenceDeclined: true, collectionEvidenceFailureCode: failureCode, collectionEvidenceRail: rail}
	if rail == string(models.RailStripe) && strings.HasPrefix(transactionID, "pi_") {
		evidence["stripe_payment_intent_id"] = transactionID
	}
	for key, value := range map[string]string{collectionEvidenceFailureMsg: answer.Text, collectionEvidenceAdvice: answer.Advice, collectionEvidenceNetworkAdvice: answer.NetworkAdvice, collectionEvidenceIssuerCode: answer.IssuerCode} {
		if value != "" {
			evidence[key] = value
		}
	}
	now := h.now()
	var action collection.Decision
	var invoice *gen.BillingInvoice
	classified := decline.ClassifyEvidence(answer)
	recordBreakerVerdict(ctx, h.Breaker, h.DB, intent.MerchantID, p.Instrument.PSPID, breakerProbe(ctx), classified)
	var nextHop *invoiceFailoverNext
	var nextActionID uuid.UUID
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := h.DB.NewWithPgxTx(tx)
		q := gen.New(tx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: intent.MerchantID, ID: p.CustomerID}); err != nil {
			return err
		}
		complete := func() error {
			return intents.NewStore(txdb).CompleteInvoiceCollection(ctx, intent, intents.TerminalWithEvidence("collection refused: "+failureCode, evidence), now)
		}
		if settled, err := invoicePaymentRecorded(ctx, q, intent, p); err != nil {
			return err
		} else if settled {
			return fmt.Errorf("payment %s already settled; refusal contradicts a recorded charge", p.PaymentID)
		}
		row, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: intent.MerchantID, ID: p.InvoiceID})
		if err != nil {
			return fmt.Errorf("lock order: %w", err)
		}
		if !collectionLive(row, intent.ID) {
			return complete()
		}
		invoice = &row
		retryAt, err := authorizationRetryAt(ctx, q, intent.MerchantID, p.InvoiceID, p.PaymentMethodID, uuid.Nil, now)
		if err != nil {
			return err
		}
		if cand, ferr := h.prepareInvoiceFailoverHop(ctx, txdb, intent, p, &classified, retryAt); ferr != nil {
			return ferr
		} else if cand != nil {
			nextHop = cand
			groupID := cand.groupID
			if err := recordCollectionAttempt(ctx, q, intent, p, rail, payments.Attempt{
				Answer:               answer,
				TransactionID:        transactionID,
				FailoverGroupID:      &groupID,
				OutcomeCertainty:     billing.AttemptCertaintyDefinitive,
				IntermediateFailover: true,
			}, now); err != nil {
				return err
			}
			if err := complete(); err != nil {
				return err
			}
			var eerr error
			nextActionID, eerr = h.enqueueInvoiceFailoverHop(ctx, txdb, intent, p, cand, now)
			return eerr
		}
		policy, merchantTZ, err := subscriptions.DunningPolicyAndTimezone(ctx, txdb)
		if err != nil {
			return err
		}
		// One engine with renewals: the transient ladder, network advice and
		// retries spaced from the decline, under the current policy.
		c, _ := collection.CaseOf(row)
		pmID := p.PaymentMethodID
		var pmPtr *uuid.UUID
		if pmID != uuid.Nil {
			pmPtr = &pmID
		}
		retryTZ, err := subscriptions.ResolveCustomerTimezone(ctx, q, intent.MerchantID, p.CustomerID, pmPtr, merchantTZ)
		if err != nil {
			return err
		}
		action, err = collection.Decline(policy, c, collection.Answer{Decline: classified, At: now, RetryAfter: classified.RetryAfter,
			Customer: p.Initiator == charge.InitiatorCustomer, AuthorizationRetryAt: retryAt, Timezone: retryTZ, JitterSeed: c.InvoiceID})
		if err != nil {
			return err
		}
		if err := recordCollectionAttempt(ctx, q, intent, p, rail, payments.Attempt{Answer: answer, TransactionID: transactionID, OutcomeCertainty: billing.AttemptCertaintyDefinitive}, now); err != nil {
			return err
		}
		failure := classified.Reason.Failure()
		if err := usage.DeclineCollection(ctx, txdb, intent.MerchantID, p.InvoiceID, intent.ID, failure, action.Terminal(), action.Case, now); err != nil {
			return err
		}
		if err := ledger.ResolveWonReopened(ctx, txdb, intent.MerchantID, p.InvoiceID, h.Clock); err != nil {
			return err
		}
		// The collection names its outcome: a replay records it once.
		if err := queueCollectionOutcome(ctx, txdb, uuidutil.ChildV7(intent.ID, "collection_outcome"), row, action, failureCode, now); err != nil {
			return err
		}
		return complete()
	})
	if errors.Is(err, collection.ErrUnknownCycle) {
		if ferr := collection.RecordUnknownCycle(ctx, h.DB.Gen(ctx), intent.MerchantID, p.InvoiceID.String(), "invoice", err); ferr != nil {
			h.Log.ErrorContext(ctx, "invoice collection: could not record the unknown-cycle finding", logx.Err(ferr), "invoice_id", p.InvoiceID)
		}
	}
	if err != nil {
		return intents.AmbiguousWithEvidence("collection refused, but local record failed: "+err.Error(), evidence)
	}
	if nextHop != nil && nextActionID != uuid.Nil {
		if len(nextHop.skipped) > 0 {
			recordFailoverSkippedEvidence(ctx, h.DB, nextActionID, nextHop.skipped)
		}
	} else if invoice != nil {
		logCollectionDecline(ctx, h.Log, p.InvoiceID, rail, &failureCode, classified, action)
	}
	return intents.TerminalWithEvidence("collection refused: "+failureCode, evidence)
}

// finalizeNotExecuted records a collection that provably never charged: the
// attempt fails without a decline and the invoice is due again immediately.
// code/reason default to provider-confirmed non-execution.
func (h *InvoiceCollectionHandler) finalizeNotExecuted(ctx context.Context, intent gen.BillingAction, p intents.InvoiceCollectionPayload, code, reason string, proof ...intents.CollectionNonexecutionProof) intents.Outcome {
	if code == "" {
		code, reason = "not_executed", "provider confirmed the collection was not executed"
	}
	if len(proof) != 0 {
		if len(proof) != 1 {
			return intents.Ambiguous("invalid nonexecution capability")
		}
		if err := intents.NewStore(h.DB).RetainCollectionNonexecution(ctx, intent, proof[0], code, reason); err != nil {
			return intents.Ambiguous("retain nonexecution proof: " + err.Error())
		}
	}
	if code == "not_dispatched" {
		recordBreakerFailure(ctx, h.Breaker, h.DB, intent.MerchantID, p.Instrument.PSPID, breakerProbe(ctx), false)
	}
	evidence := map[string]any{collectionEvidenceNotExecuted: true, collectionEvidenceDeclined: false,
		collectionEvidenceFailureCodeNotExecuted: code, collectionEvidenceFailureMsg: reason}
	now := h.now()
	var nextHop *invoiceFailoverNext
	var nextActionID uuid.UUID
	var observed *gen.BillingAction
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := h.DB.NewWithPgxTx(tx)
		q := gen.New(tx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: intent.MerchantID, ID: p.CustomerID}); err != nil {
			return err
		}
		complete := func() error {
			return intents.NewStore(txdb).CompleteInvoiceCollection(ctx, intent, intents.TerminalWithEvidence(reason, evidence), now)
		}
		row, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: intent.MerchantID, ID: p.InvoiceID})
		if err != nil {
			return err
		}
		if code == intents.NonexecutionPSPUnavailable {
			current, err := intents.NewStore(txdb).LockForFailover(ctx, intent.ID)
			if err != nil {
				return err
			}
			if (current.Status != intents.StatusPending && current.Status != intents.StatusInFlight) ||
				current.SentAttempt != nil || intents.EvidenceString(current, collectionEvidenceSubmittedAt) != "" {
				observed = &current
				return nil
			}
		}
		if settled, err := invoicePaymentRecorded(ctx, q, intent, p); err != nil {
			return err
		} else if settled {
			return fmt.Errorf("payment %s already settled; non-execution contradicts a recorded charge", p.PaymentID)
		}
		owned := collectionLive(row, intent.ID)
		if !owned {
			if code != intents.NonexecutionPSPUnavailable {
				return complete()
			}
			if row.PaymentStatus == string(billing.PaymentIntentProcessing) || row.PaymentStatus == string(billing.PaymentIntentRequiresAction) {
				return errNoPSPFailover
			}
			if collectible(row) != p.Amount || (row.Status != string(billing.InvoiceOpen) &&
				(row.Status != string(billing.InvoiceUncollectible) || p.Initiator != charge.InitiatorCustomer)) {
				return complete()
			}
		}
		var retryAt time.Time
		if code == "not_dispatched" || code == intents.NonexecutionPSPUnavailable {
			retryAt, err = authorizationRetryAt(ctx, q, intent.MerchantID, p.InvoiceID, p.PaymentMethodID, uuid.Nil, now)
			if err != nil {
				return err
			}
			cand, err := h.prepareInvoiceFailoverHop(ctx, txdb, intent, p, nil, retryAt)
			if err != nil {
				return err
			}
			if cand != nil && (code != intents.NonexecutionPSPUnavailable || !cand.cand.FailSafe) {
				nextHop = cand
				if err := complete(); err != nil {
					return err
				}
				nextActionID, err = h.enqueueInvoiceFailoverHop(ctx, txdb, intent, p, cand, now)
				return err
			}
		}
		if code == intents.NonexecutionPSPUnavailable {
			return errNoPSPFailover
		}
		if !retryAt.IsZero() && p.Initiator != charge.InitiatorCustomer && row.Status == string(billing.InvoiceOpen) {
			if err := deferInvoiceAuthorizationRetry(ctx, txdb, row, intent.ID, retryAt, now); err != nil {
				return err
			}
		} else if err := usage.EndCollection(ctx, txdb, intent.MerchantID, p.InvoiceID, intent.ID, &now, now); err != nil {
			return err
		}
		if err := ledger.ResolveWonReopened(ctx, txdb, intent.MerchantID, p.InvoiceID, h.Clock); err != nil {
			return err
		}
		return complete()
	})
	if errors.Is(err, errNoPSPFailover) {
		return intents.Parked(probeUnavailable)
	}
	if err != nil {
		// Only sealed custody can survive a failed local transaction. Never
		// promote an arbitrary or stale outcome map to replayable proof.
		return intents.Ambiguous("collection nonexecution could not commit: " + err.Error())
	}
	if observed != nil {
		if intents.OperationTerminal(observed.Status) {
			var stored map[string]any
			if len(observed.ResultEvidence) > 0 {
				if err := json.Unmarshal(observed.ResultEvidence, &stored); err != nil {
					return intents.Ambiguous("read terminal collection evidence: " + err.Error())
				}
			}
			if observed.Status == intents.StatusSucceeded {
				return intents.Succeeded(stored)
			}
			return intents.TerminalWithEvidence(derefStr(observed.LastFailureReason), stored)
		}
		if observed.SentAttempt != nil || intents.EvidenceString(*observed, collectionEvidenceSubmittedAt) != "" {
			return h.Verify(ctx, *observed)
		}
		return intents.Parked("invoice collection is already " + observed.Status)
	}
	if nextHop != nil && nextActionID != uuid.Nil {
		if len(nextHop.skipped) > 0 {
			recordFailoverSkippedEvidence(ctx, h.DB, nextActionID, nextHop.skipped)
		}
	}
	return intents.TerminalWithEvidence(reason, evidence)
}

type invoiceFailoverNext struct {
	groupID uuid.UUID
	cand    mitFailoverCandidate
	method  gen.BillingPaymentMethod
	binding custodians.FrozenBinding
	skipped []failoverSkippedPSP
}

func (h *InvoiceCollectionHandler) prepareInvoiceFailoverHop(
	ctx context.Context,
	d *db.DB,
	current gen.BillingAction,
	p intents.InvoiceCollectionPayload,
	verdict *decline.Result, retryAt time.Time,
) (*invoiceFailoverNext, error) {
	if !retryAt.IsZero() {
		return nil, nil
	}
	if !p.Instrument.Proxied() || h.Verifier == nil {
		return nil, nil
	}
	fc := loadPaymentFailoverConfig(ctx, d)
	if fc == nil || !fc.Enabled || int(current.FailoverHop) >= fc.MaxHops {
		return nil, nil
	}
	if p.Initiator == charge.InitiatorMerchant && !fc.AllowMIT {
		return nil, nil
	}
	if verdict != nil && !decline.ShouldCascade(*verdict, merchantconfig.FailoverPolicyOf(fc)) {
		return nil, nil
	}
	configuration := merchants.Of(h.DB)
	if configuration == nil {
		return nil, nil
	}
	q := d.Gen(ctx)
	method, err := q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{
		MerchantID: current.MerchantID,
		ID:         p.PaymentMethodID,
	})
	if err != nil || method.PspID != nil || !payments.Chargeable(method) {
		return nil, nil
	}
	tried, err := triedPSPsInGroup(ctx, d, current.FailoverGroupID, p.Instrument.PSPID)
	if err != nil {
		return nil, err
	}
	ri := RoutingInput{Mode: models.PurchaseOneOff, Price: &models.Price{Currency: p.Currency}}
	var cands []mitFailoverCandidate
	var skipped []failoverSkippedPSP
	if p.Initiator == charge.InitiatorCustomer {
		cands, skipped, err = resolveCITInvoiceFailoverCandidates(ctx, d, configuration, h.Breaker, h.PSPDisarmed, fc, method, ri, tried)
	} else {
		cands, skipped, err = resolveMITFailoverCandidates(ctx, d, configuration, h.Breaker, h.PSPDisarmed, fc, method, p.Instrument.Mandate, charge.AgreementUnscheduled, ri, tried)
	}
	if err != nil || len(cands) == 0 {
		return nil, err
	}
	deploymentURL := ""
	if cfg := h.Verifier.effectiveConfig(); cfg != nil {
		deploymentURL = cfg.HyperSwitch.APIBaseURL
	}
	for _, cand := range cands {
		binding, bindErr := engineCollectionBinding(ctx, h.Verifier.Custodians, q, configuration, method, cand.PSPID, deploymentURL)
		if bindErr != nil {
			continue
		}
		groupID := current.ID
		if current.FailoverGroupID != nil && *current.FailoverGroupID != uuid.Nil {
			groupID = *current.FailoverGroupID
		}
		return &invoiceFailoverNext{
			groupID: groupID,
			cand:    cand,
			method:  method,
			binding: binding,
			skipped: skipped,
		}, nil
	}
	return nil, nil
}

func (h *InvoiceCollectionHandler) enqueueInvoiceFailoverHop(
	ctx context.Context,
	d *db.DB,
	prev gen.BillingAction,
	p intents.InvoiceCollectionPayload,
	next *invoiceFailoverNext,
	now time.Time,
) (uuid.UUID, error) {
	store := intents.NewStore(d)
	lockedPrev, err := store.LockForFailover(ctx, prev.ID)
	if err != nil {
		return uuid.Nil, err
	}
	if _, err := intents.CheckFailoverFence(lockedPrev); err != nil {
		return uuid.Nil, err
	}
	rootKey, ok := intents.BaseFailoverIdempotencyKey(lockedPrev.IdempotencyKey, lockedPrev.FailoverHop)
	if !ok {
		return uuid.Nil, errors.New("invoice failover prior key invalid")
	}
	nextHop := lockedPrev.FailoverHop + 1
	nextKey := intents.FailoverHopIdempotencyKey(rootKey, nextHop)

	inst := payments.FreezeInstrument(next.method, next.cand.PSPID)
	inst.Mandate = next.cand.Mandate
	if next.cand.NetworkTransactionID != "" {
		inst.NetworkTransactionID = next.cand.NetworkTransactionID
	}
	nextPayload := p
	nextPayload.RecoveryProbe = next.cand.FailSafe
	nextPayload.PaymentID = uuidutil.NewV7()
	nextPayload.Rail = next.cand.Rail
	nextPayload.Instrument = inst
	nextPayload.CustodianBinding = next.binding
	nextPayload.ProviderCustomerRef = ""

	groupID := next.groupID
	prevID := lockedPrev.ID
	actor := ""
	if lockedPrev.Actor != nil {
		actor = *lockedPrev.Actor
	}
	enqueued, err := store.Enqueue(ctx, intents.EnqueueParams{
		MerchantID:           lockedPrev.MerchantID,
		Provider:             next.cand.Rail,
		IntentType:           TypeInvoiceCollection,
		CustomerID:           &p.CustomerID,
		InvoiceID:            &p.InvoiceID,
		PaymentMethodID:      &p.PaymentMethodID,
		Amount:               &p.Amount,
		Currency:             p.Currency,
		PspID:                next.cand.PSPID,
		Payload:              nextPayload,
		IdempotencyKey:       nextKey,
		NextAttemptAt:        now,
		Origin:               intents.Origin(lockedPrev.Origin),
		Actor:                actor,
		OriginReason:         "invoice collection failover",
		Inline:               p.Initiator == charge.InitiatorCustomer,
		FailoverGroupID:      &groupID,
		FailoverHop:          nextHop,
		FailoverFromActionID: &prevID,
	})
	if err != nil {
		return uuid.Nil, err
	}
	if lockedPrev.CollectionBoundAt == nil {
		return enqueued.ID, nil
	}
	q := d.Gen(ctx)
	bound, err := q.BindActionCollection(ctx, gen.BindActionCollectionParams{
		MerchantID: lockedPrev.MerchantID,
		ID:         enqueued.ID,
		CustomerID: p.CustomerID,
		InvoiceID:  &p.InvoiceID,
		Amount:     p.Amount,
		Currency:   p.Currency,
		Now:        now,
	})
	if err != nil || bound != 1 {
		return uuid.Nil, errors.Join(err, fmt.Errorf("bind failover invoice collection %s", p.InvoiceID))
	}
	n, err := q.AdvanceInvoiceActionCollection(ctx, gen.AdvanceInvoiceActionCollectionParams{
		MerchantID:      lockedPrev.MerchantID,
		ID:              p.InvoiceID,
		OperationID:     enqueued.ID,
		PspID:           next.cand.PSPID,
		PrevOperationID: prevID,
		Now:             now,
	})
	if err != nil || n != 1 {
		return uuid.Nil, errors.Join(err, fmt.Errorf("advance failover invoice collection %s", p.InvoiceID))
	}
	return enqueued.ID, nil
}

// logCollectionDecline names the bucket and its consequence on every
// refusal. Nothing here cancels anything.
func logCollectionDecline(ctx context.Context, logger *slog.Logger, invoiceID uuid.UUID, rail string, failureCode *string, classified decline.Result, action collection.Decision) {
	decline.AlertUnmapped(ctx, logger, classified)
	entry := logger.With("invoice_id", invoiceID, "rail", rail, "failure_code", derefStr(failureCode), "decline_outcome", classified.Action.String(), "decline_coverage", string(classified.Coverage))
	switch action.Outcome {
	case collection.AwaitMethod:
		entry.WarnContext(ctx, "invoice collection: the customer's card needs fixing; charging stops, the invoice stays open")
	case collection.NonRecoverable:
		entry.ErrorContext(ctx, "invoice collection: non-recoverable decline; the invoice is uncollectible")
	case collection.Exhausted:
		entry.ErrorContext(ctx, "invoice collection: the retry schedule is exhausted; the invoice is uncollectible")
	default:
		entry.WarnContext(ctx, "invoice collection: retryable decline; it retries on the invoice's own cycle", "next_attempt_at", action.Case.NextAttemptAt)
	}
}

// queueCollectionOutcome records the customer's notice, id, in the same
// domain transaction; no external message is sent here.
func queueCollectionOutcome(ctx context.Context, database *db.DB, id uuid.UUID, invoice gen.BillingInvoice, action collection.Decision, failureCode string, now time.Time) error {
	amountDue := collectible(invoice)
	data := models.NotificationData{
		InvoiceID: billing.InvoiceID(invoice.ID), Currency: catalog.Currency(invoice.Currency), AmountDue: &amountDue,
		FailureCode: failureCode, DeclineOutcome: action.Action.String(),
		RetryStatus: billing.NotificationRetryUnknown, RecoveryAction: billing.NotificationRecoveryContactSupport,
	}
	eventType := models.NotificationPaymentMethodFailed
	switch {
	case action.Outcome == collection.AwaitMethod:
		eventType = models.NotificationPaymentMethodUpdateRequired
		data.RetryStatus, data.RecoveryAction = billing.NotificationRetryPaymentMethodRequired, billing.NotificationRecoveryUpdatePaymentMethod
	case action.Terminal():
		eventType = models.NotificationInvoiceCollectionStopped
		data.RetryStatus, data.RecoveryAction = billing.NotificationRetryStopped, billing.NotificationRecoveryUpdatePaymentMethod
		reason := "non_recoverable"
		if action.Outcome == collection.Exhausted {
			reason = "schedule_exhausted"
		}
		data.Reason = reason
	case action.Case.NextAttemptAt != nil:
		next := action.Case.NextAttemptAt.UTC()
		data.NextAttemptAt = &next
		data.RetryStatus, data.RecoveryAction = billing.NotificationRetryScheduled, billing.NotificationRecoveryUpdatePaymentMethod
	}
	notification := &models.NotificationEvent{ID: id, CustomerID: invoice.CustomerID, EventType: eventType, Data: data, CreatedAt: now}
	return subscriptions.CreateNotificationIfAbsent(ctx, database, notification)
}

func (h *InvoiceCollectionHandler) qualifyAndSettle(ctx context.Context, in gen.BillingAction, reference string) intents.Outcome {
	if h.Verifier == nil {
		return intents.Ambiguous("no collection receipt reader wired")
	}
	receipt, found, err := h.Verifier.ReadCollectionReceipt(ctx, in, reference)
	if errors.Is(err, rails.ErrReceiptMismatch) {
		return contradicted(err)
	}
	if err != nil {
		return intents.Ambiguous("qualify provider receipt: " + err.Error())
	}
	if !found {
		return intents.Ambiguous("no exact provider receipt; no automatic resend")
	}
	return h.finalizeSettle(ctx, in, receipt)
}

// recordCollectionAttempt records the collection charge's answer as a
// payment attempt on the invoice, in the transaction that settles or fails it.
func recordCollectionAttempt(ctx context.Context, q *gen.Queries, in gen.BillingAction, p intents.InvoiceCollectionPayload, rail string, a payments.Attempt, at time.Time) error {
	if rail == "" {
		rail = in.Rail
	}
	a.MerchantID, a.CustomerID, a.PSPID, a.Rail, a.Kind, a.At, a.Step = in.MerchantID, p.CustomerID, p.Instrument.PSPID, rail, payments.AttemptKindCollection, at, "charge"
	a.Amount, a.Currency, a.PaymentMethodID, a.ActionID, a.InvoiceID = p.Amount, p.Currency, &p.PaymentMethodID, &in.ID, &p.InvoiceID
	a.TokenType = payments.DefaultTokenType(rail, p.Instrument.Custodian)
	a.Sent = p.Instrument.Mandate
	if a.FailoverGroupID == nil {
		a.FailoverGroupID = in.FailoverGroupID
	}
	a.AttemptIndex = int(in.FailoverHop)
	return payments.RecordAttempt(ctx, q, a)
}

// invoicePaymentRecorded reports whether the collection's payment is written:
// the charge settled the invoice.
func invoicePaymentRecorded(ctx context.Context, q *gen.Queries, in gen.BillingAction, p intents.InvoiceCollectionPayload) (bool, error) {
	_, err := q.GetInvoicePayment(ctx, gen.GetInvoicePaymentParams{MerchantID: in.MerchantID, CustomerID: p.CustomerID, InvoiceID: p.InvoiceID, ID: p.PaymentID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// collectionOwned locks the invoice and reports whether this collection is
// still its live attempt; one that ended released it.
func collectionOwned(ctx context.Context, q *gen.Queries, in gen.BillingAction, p intents.InvoiceCollectionPayload) (bool, error) {
	row, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: in.MerchantID, ID: p.InvoiceID})
	if err != nil {
		return false, fmt.Errorf("lock order: %w", err)
	}
	return collectionLive(row, in.ID), nil
}

// collectionLive reports whether operation is the invoice's live collection.
func collectionLive(invoice gen.BillingInvoice, operation uuid.UUID) bool {
	return invoice.CollectionOwner == string(billing.InvoiceCollectionEngine) &&
		(invoice.Origin == string(billing.InvoiceOriginUsage) || invoice.Origin == string(billing.InvoiceOriginMerchant)) &&
		(invoice.PaymentStatus == string(billing.PaymentIntentProcessing) || invoice.PaymentStatus == string(billing.PaymentIntentRequiresAction)) &&
		invoice.CollectionActionID != nil && *invoice.CollectionActionID == operation
}

func derefInt32(v *int32) int32 {
	if v == nil {
		return 0
	}
	return *v
}

// queueUsageReceipt queues the receipt of a usage invoice charged under the
// customer's collection agreement, once per payment.
func queueUsageReceipt(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, invoice gen.BillingInvoice, payment uuid.UUID, amount int64, currency string, now time.Time) error {
	data := models.NotificationData{InvoiceID: billing.InvoiceID(invoice.ID), PaymentID: billing.PaymentID(payment), Amount: &amount, Currency: catalog.Currency(currency)}
	if invoice.Number != nil {
		data.InvoiceNumber = *invoice.Number
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	_, err = billingfact.Record(ctx, q, billingfact.Fact{
		ID:         uuidutil.DerivedV7(uuidutil.TimeOf(payment), uuidutil.DeterministicNamespace, uuidutil.Name(string(models.NotificationUsageCharged), merchantID.String(), payment.String())),
		MerchantID: merchantID, CustomerID: invoice.CustomerID, EventType: string(models.NotificationUsageCharged), Data: raw, CreatedAt: now,
	})
	return err
}
