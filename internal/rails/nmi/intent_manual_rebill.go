package nmi

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failpoint"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const rebillSubmittedAt = "submitted_at"

var errRebillSuperseded = errors.New("accepted rebill is no longer applicable")

type ManualRebillHandler struct {
	DB          *db.DB
	Config      *billing.Config
	Resolver    NMIClientResolver
	Clock       clockwork.Clock
	Policy      intents.BackoffPolicy
	DeferDelete subscriptions.ProviderCancelScheduler
}

func NewManualRebillHandler(d *db.DB, cfg *billing.Config, resolver NMIClientResolver, clock clockwork.Clock) *ManualRebillHandler {
	return &ManualRebillHandler{DB: d, Config: cfg, Resolver: resolver, Clock: timeutil.FirstClock(clock), Policy: intents.DefaultBackoff}
}
func (h *ManualRebillHandler) Type() string                         { return subscriptions.TypeManualRebill }
func (h *ManualRebillHandler) Backoff(attempts int32) time.Duration { return h.Policy.Delay(attempts) }
func (h *ManualRebillHandler) now() time.Time                       { return h.Clock.Now() }
func (h *ManualRebillHandler) PrunePolicy() (bool, bool)            { return true, true }
func (h *ManualRebillHandler) CommitsTerminalOutcome() bool         { return true }

// CheckRelevance verifies whether an unsubmitted manual_rebill is still
// applicable before execution or gating: a submitted action must reconcile
// rather than supersede, while an unsubmitted one supersedes cleanly if its
// invoice already settled/voided, its subscription left past_due or moved
// period, its relevance window or 72h next-rebill cutoff passed, or an active
// sibling subscription exists.
func (h *ManualRebillHandler) CheckRelevance(ctx context.Context, in gen.BillingAction) (intents.Relevance, error) {
	if in.SentAttempt != nil || intents.EvidenceString(in, rebillSubmittedAt) != "" || h.DB == nil {
		return intents.StillRelevant(), nil
	}
	p, err := subscriptions.DecodeManualRebillPayload(in)
	if err != nil {
		return intents.StillRelevant(), nil
	}
	now := h.now()
	if in.ExpiresAt != nil && !now.Before(*in.ExpiresAt) {
		return intents.SupersededBy("manual rebill relevance window expired"), nil
	}
	if collection.WithinNMIDunningCutoff(now, p.Renewal.PeriodEnd) {
		return intents.SupersededBy("within 72h of NMI next scheduled rebill"), nil
	}
	sub, err := subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, p.Renewal.SubscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return intents.SupersededBy("subscription no longer exists"), nil
		}
		return intents.Relevance{}, err
	}
	if sub.Status != models.StatusPastDue || sub.CancelAtPeriodEnd {
		return intents.SupersededBy(fmt.Sprintf("subscription is no longer past_due (status=%s, cancel_at_period_end=%t)", sub.Status, sub.CancelAtPeriodEnd)), nil
	}
	c, hasCase, err := subscriptions.CaseFor(ctx, h.DB, sub)
	if err != nil {
		return intents.Relevance{}, err
	}
	if collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, hasCase) == models.DunningStateAwaitingMethod && p.Initiator != charge.InitiatorCustomer {
		return intents.SupersededBy("subscription is awaiting a new payment method"), nil
	}
	if sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(p.Renewal.PeriodStart) {
		return intents.SupersededBy("subscription period already moved before rebill submission"), nil
	}
	var targetInvoiceID uuid.UUID
	if p.InvoiceID != nil && *p.InvoiceID != uuid.Nil {
		targetInvoiceID = *p.InvoiceID
	} else if in.InvoiceID != nil && *in.InvoiceID != uuid.Nil {
		targetInvoiceID = *in.InvoiceID
	}
	if targetInvoiceID != uuid.Nil {
		inv, err := h.DB.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: in.MerchantID, ID: targetInvoiceID})
		if err != nil && !db.IsNotFound(err) {
			return intents.Relevance{}, err
		}
		if err == nil && inv.Status != string(billing.InvoiceOpen) {
			return intents.SupersededBy("renewal invoice is already " + inv.Status), nil
		}
	}
	nextBillingAt, err := subscriptions.NMINextBillingAt(ctx, h.DB, sub, p.Renewal.PeriodStart, p.Renewal.PeriodEnd)
	if err != nil {
		return intents.Relevance{}, err
	}
	if !nextBillingAt.IsZero() && collection.WithinNMIDunningCutoff(now, nextBillingAt) {
		return intents.SupersededBy("within 72h of NMI next scheduled rebill"), nil
	}
	hasSibling, err := h.DB.Gen(ctx).HasActiveSiblingSubscription(ctx, gen.HasActiveSiblingSubscriptionParams{
		MerchantID:     in.MerchantID,
		CustomerID:     p.Renewal.CustomerID,
		SubscriptionID: p.Renewal.SubscriptionID,
	})
	if err != nil {
		return intents.Relevance{}, err
	}
	if hasSibling {
		return intents.SupersededBy("customer already holds another live active sibling subscription for this product or tier group"), nil
	}
	if strings.TrimSpace(sub.RailSubscriptionID) != "" {
		ps, psErr := h.DB.Gen(ctx).GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
			MerchantID:         in.MerchantID,
			PspID:              sub.PspID,
			Rail:               string(sub.Rail),
			RailSubscriptionID: sub.RailSubscriptionID,
		})
		if psErr != nil && !db.IsNotFound(psErr) {
			return intents.Relevance{}, psErr
		}
		if psErr == nil {
			switch ps.Status {
			case "absent", "canceled":
				return intents.SupersededBy("provider schedule is " + ps.Status), nil
			}
		}
	}
	if paid, err := intents.RebillPaymentAlreadyObserved(ctx, h.DB, in.MerchantID, p); err != nil {
		return intents.Relevance{}, err
	} else if paid {
		return intents.SupersededBy("renewal cycle payment already observed"), nil
	}
	return intents.StillRelevant(), nil
}

func (h *ManualRebillHandler) railClient(ctx context.Context, in gen.BillingAction) (*nmiint.NMIClient, error) {
	client, ok, err := resolveIntentClient(ctx, h.Resolver, in)
	if err != nil {
		return nil, err
	}
	if !ok || client == nil {
		return nil, fmt.Errorf("nmi rail is not armed for provider %q", in.Rail)
	}
	merchantID, pspID := client.AccountIdentity()
	if in.PspID == nil || merchantID != in.MerchantID || pspID != *in.PspID {
		return nil, errors.New("rebill client is armed for another provider account")
	}
	return client, nil
}

func (h *ManualRebillHandler) Execute(ctx context.Context, in gen.BillingAction) intents.Outcome {
	ctx = intents.PinIntentAddress(ctx, in)
	p, err := subscriptions.DecodeManualRebillPayload(in)
	if err != nil {
		return intents.Parked(err.Error())
	}
	if outcome, done := h.completeFromEvidence(ctx, in, p); done {
		return outcome
	}
	if intents.EvidenceString(in, rebillSubmittedAt) != "" {
		return h.Verify(ctx, in)
	}
	if h.Config == nil {
		return intents.Parked("rebill execution mode is not configured")
	}
	if blocked, reason := intents.GateExecution(ctx, controls.View{DB: h.DB}, in.MerchantID, intents.ActingOrigin(in)); blocked {
		return intents.Parked(reason)
	}
	client, err := h.railClient(ctx, in)
	if err != nil {
		return intents.ParkedOn(err.Error(), err)
	}
	if client.ReadOnly {
		return intents.Parked("nmi client is read-only")
	}
	if outcome, done := h.obligationPaid(ctx, in, p); done {
		return outcome
	}
	if outcome, done := h.readBeforeWrite(ctx, in, p, client); done {
		return outcome
	}
	if _, err := h.validateAndFence(ctx, in, p, false); err != nil {
		if errors.Is(err, errRebillSuperseded) || errors.Is(err, payments.ErrInstrumentChanged) {
			return h.finalizeNotExecuted(ctx, in, p, err.Error())
		}
		return intents.Parked("validate accepted rebill: " + err.Error())
	}
	if err := h.prepareProvider(ctx, in, p, client); err != nil {
		reason := "prepare accepted rebill: " + err.Error()
		if errors.Is(err, nmiint.ErrCredentialsRejected) {
			return nmiAuthDenialOutcome(in, "prepare accepted rebill", err)
		}
		return intents.Parked(reason)
	}
	first, err := h.validateAndFence(ctx, in, p, true)
	if err != nil {
		if errors.Is(err, errRebillSuperseded) || errors.Is(err, payments.ErrInstrumentChanged) {
			return h.finalizeNotExecuted(ctx, in, p, err.Error())
		}
		return intents.Parked("record rebill submission fence: " + err.Error())
	}
	if !first {
		return h.Verify(ctx, in)
	}
	if err := hitFailpoint(ctx, in, failpoint.AfterFence); err != nil {
		return intents.Ambiguous(err.Error())
	}
	credential, err := StoredCredentialFor(p.Instrument.Cites(p.Initiator, charge.AgreementRecurring))
	if err != nil {
		return h.finalizeNotExecuted(ctx, in, p, err.Error())
	}
	if err := hitFailpoint(ctx, in, failpoint.BeforeProvider); err != nil {
		return intents.Ambiguous(err.Error())
	}
	if err := intents.NewStore(h.DB).RequireClaim(ctx, in.ID); err != nil {
		return intents.Ambiguous("nothing sent: " + err.Error())
	}
	response, err := client.AttemptManualRebill(ctx, nmiint.ManualRebillParams{
		VaultID: p.Instrument.RailCustomerRef, BillingID: p.Instrument.RailMethodRef,
		SubscriptionID: p.RailSubscriptionID, OrderID: p.OrderReference, PONumber: p.OrderReference,
		StoredCredential: credential,
	})
	if hitErr := hitFailpoint(ctx, in, failpoint.AfterProvider); hitErr != nil {
		return intents.Ambiguous(hitErr.Error())
	}
	if classifyNMIWriteError(err, nmiWriteCredentialsRejected) == nmiWriteCredentialsRejected {
		if clearErr := intents.NewStore(h.DB).TakeBackProgress(ctx, in, intents.RebillSubmittedAtKey, intents.SubmittedDBAtKey); clearErr != nil {
			return intents.Ambiguous("record rebill credential refusal: " + clearErr.Error())
		}
		return nmiAuthDenialOutcome(in, "NMI rebill", err)
	}
	if errors.Is(err, nmiint.ErrDuplicateTransaction) {
		// The matching recent charge on this card and amount may be NMI's own
		// schedule paying this period. Stay unknown: no new order is sent until
		// a provider read or an operator settles it.
		return intents.Ambiguous("NMI refused the recovery as a duplicate of a recent charge on this card and amount; verify whether that charge paid this period")
	}
	if err != nil {
		return intents.Ambiguous("rebill submission requires verification: " + err.Error())
	}
	if response == nil {
		return intents.Ambiguous("rebill response is absent")
	}
	if !response.Success {
		if !response.Declined || response.ResponseCode <= 0 || nmiint.UncertainResponseCode(response.ResponseCode) {
			return intents.Ambiguous("rebill response requires provider verification")
		}
		refusal := intents.RecurringDecline{ResponseCode: response.ResponseCode, Text: response.ResponseText, Reference: response.TransactionID, At: h.now()}
		refusal.Issuer = readNMIIssuerAnswer(ctx, h.DB.Log, client, response.TransactionID, p.Initiator == charge.InitiatorCustomer)
		if err := h.retainDecline(ctx, in, refusal); err != nil {
			return intents.Ambiguous("retain rebill refusal: " + err.Error())
		}
		current, err := intents.NewStore(h.DB).Get(ctx, in.ID)
		if err != nil {
			return intents.Ambiguous(err.Error())
		}
		return h.finalizeDecline(ctx, current, p)
	}
	if strings.TrimSpace(response.TransactionID) == "" {
		return intents.Ambiguous("rebill approval has no transaction reference")
	}
	if err := intents.NewStore(h.DB).RetainCollectionCandidate(ctx, in, intents.CollectionCandidate{TransactionID: response.TransactionID}); err != nil {
		return intents.Ambiguous("retain rebill candidate: " + err.Error())
	}
	return h.qualifyRebill(ctx, in, p, response.TransactionID)
}

// validateAndFence holds only the local subscription/method transaction. All
// provider traffic occurs outside it and uses the accepted references verbatim.
func (h *ManualRebillHandler) validateAndFence(ctx context.Context, in gen.BillingAction, p subscriptions.ManualRebillPayload, fence bool) (bool, error) {
	first := false
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, p.Renewal.SubscriptionID)
		if err != nil {
			return err
		}
		c, hasCase, err := subscriptions.LockCase(ctx, d, sub)
		if err != nil {
			return err
		}
		if in.ExpiresAt != nil && !h.now().Before(*in.ExpiresAt) {
			return fmt.Errorf("%w: its relevance window passed", errRebillSuperseded)
		}
		if collection.WithinNMIDunningCutoff(h.now(), p.Renewal.PeriodEnd) {
			return fmt.Errorf("%w: within NMI next-rebill cutoff", errRebillSuperseded)
		}
		failures := c.Declines
		charged, err := subscriptions.PaymentMethodOf(ctx, d.Gen(ctx), sub)
		if err != nil {
			return err
		}
		awaiting := collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, hasCase) == models.DunningStateAwaitingMethod
		if sub.CollectionPolicy != models.CollectionPolicyNMISchedule || sub.Status != models.StatusPastDue || (awaiting && p.Initiator != charge.InitiatorCustomer) || sub.CustomerID != p.Renewal.CustomerID || sub.PspID != p.Instrument.PSPID || string(sub.Rail) != p.Rail || sub.RailSubscriptionID != p.RailSubscriptionID || charged == nil || *charged != p.PaymentMethodID || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(p.Renewal.PeriodStart) || failures != p.FailureCount {
			return errRebillSuperseded
		}
		hasSibling, err := d.Gen(ctx).HasActiveSiblingSubscription(ctx, gen.HasActiveSiblingSubscriptionParams{
			MerchantID:     in.MerchantID,
			CustomerID:     sub.CustomerID,
			SubscriptionID: sub.ID,
		})
		if err != nil {
			return err
		}
		if hasSibling {
			return fmt.Errorf("%w: %w", errRebillSuperseded, intents.ErrDuplicateSiblingActive)
		}
		paid, err := intents.RebillPaymentAlreadyObserved(ctx, d, in.MerchantID, p)
		if err != nil {
			return err
		}
		if paid {
			return errRebillSuperseded
		}
		terms, err := subscriptions.PrepareRenewalTerms(ctx, d, sub, h.now())
		if err != nil {
			return err
		}
		terms.ProductName = p.Renewal.ProductName // display text cannot retarget an accepted charge
		if !reflect.DeepEqual(terms, p.Renewal) {
			return errRebillSuperseded
		}
		method, err := d.Gen(ctx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: in.MerchantID, ID: p.PaymentMethodID})
		if err != nil {
			return err
		}
		if err := p.Instrument.Matches(method); err != nil {
			return err
		}
		if method.CustomerID != p.Renewal.CustomerID {
			return errRebillSuperseded
		}
		if err := payments.RecheckMandate(ctx, d.Gen(ctx), in.MerchantID, p.Instrument.Mandate); err != nil {
			return errors.Join(payments.ErrInstrumentChanged, err)
		}
		if fence {
			first, err = intents.NewStore(d).RecordProgressIfAbsent(ctx, in.ID, rebillSubmittedAt, h.now().Format(time.RFC3339Nano))
			return err
		}
		return nil
	})
	return first, err
}

func (h *ManualRebillHandler) Verify(ctx context.Context, in gen.BillingAction) intents.Outcome {
	ctx = intents.PinIntentAddress(ctx, in)
	current, err := intents.NewStore(h.DB).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	p, err := subscriptions.DecodeManualRebillPayload(current)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if outcome, done := h.completeFromEvidence(ctx, current, p); done {
		return outcome
	}
	if intents.EvidenceString(current, rebillSubmittedAt) == "" {
		// Verification never charges: an unsubmitted rebill waits for an
		// executor claim, which bumps the fencing token.
		return intents.Retryable("unsubmitted rebill awaits gated execution")
	}
	reference := ""
	if candidate, found, err := intents.LoadCollectionCandidate(current); err != nil {
		return intents.Ambiguous(err.Error())
	} else if found {
		reference = candidate.TransactionID
	}
	return h.qualifyRebill(ctx, current, p, reference)
}

func (h *ManualRebillHandler) readReceipt(ctx context.Context, in gen.BillingAction, p subscriptions.ManualRebillPayload, reference string) (intents.CollectedReceipt, bool, error) {
	client, ok, err := resolveIntentClient(ctx, h.Resolver, in)
	if err != nil {
		return intents.CollectedReceipt{}, false, err
	}
	if !ok || client == nil {
		return intents.CollectedReceipt{}, false, fmt.Errorf("nmi rail is not armed for provider %q", in.Rail)
	}
	facts, found, err := client.ReadSaleEvidence(ctx, p.OrderReference, reference)
	if err != nil || !found {
		return intents.CollectedReceipt{}, found, err
	}
	receipt, err := intents.QualifyNMICollectionReceipt(in, facts)
	return receipt, true, err
}

// obligationPaid reads the target invoice/obligation order from NMI before any
// attempt is fenced: a prior stamped charge found on the PSP settles the period
// and nothing is sent.
func (h *ManualRebillHandler) obligationPaid(ctx context.Context, in gen.BillingAction, p subscriptions.ManualRebillPayload) (intents.Outcome, bool) {
	receipt, found, err := h.readReceipt(ctx, in, p, "")
	if err != nil {
		reason := "the period's order cannot be read before a new attempt: " + err.Error()
		if errors.Is(err, nmiint.ErrCredentialsRejected) {
			return nmiAuthDenialOutcome(in, "NMI rebill read", err), true
		}
		return intents.Ambiguous(reason), true
	}
	if !found {
		return intents.Outcome{}, false
	}
	return h.finalizeSuccess(ctx, in, p, receipt), true
}

// readBeforeWrite is the PSP-boundary fail-safe executed right before fencing
// and firing an off-schedule manual_rebill: it pulls the subscription's recent
// transactions from NMI, runs them through local settlement, and re-checks the
// target invoice status. If the invoice is no longer open/unpaid (settled by a
// prior stamped charge or NMI's own recurring schedule), it aborts cleanly
// without charging.
func (h *ManualRebillHandler) readBeforeWrite(ctx context.Context, in gen.BillingAction, p subscriptions.ManualRebillPayload, client *nmiint.NMIClient) (intents.Outcome, bool) {
	since := p.Renewal.PeriodStart.UTC().Add(-24 * time.Hour)
	rawTxns, err := client.ScheduleTransactions(ctx, []string{p.RailSubscriptionID}, since)
	if err != nil {
		reason := "read-before-write provider check failed: " + err.Error()
		if errors.Is(err, nmiint.ErrCredentialsRejected) {
			return nmiAuthDenialOutcome(in, "NMI rebill read", err), true
		}
		return intents.Parked(reason), true
	}
	var sub *models.Subscription
	if len(rawTxns) > 0 {
		sub, err = subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, p.Renewal.SubscriptionID)
		if err != nil {
			return intents.Parked("read-before-write load subscription: " + err.Error()), true
		}
	}
	var remoteTxns []reconcile.RemoteTransaction
	sawOwnApprovedOrder := false
	hasApprovedOther := false
	for _, raw := range rawTxns {
		if rawSub := strings.TrimSpace(raw.RecurringScheduleID()); rawSub != "" && rawSub != p.RailSubscriptionID {
			continue
		}
		if qerr := qualifyNMITransaction(raw); qerr != nil {
			// Fail closed on ambiguous/unqualified provider activity for this subscription.
			return intents.Parked("read-before-write observed unqualified NMI transaction for subscription: " + qerr.Error()), true
		}
		ord := strings.TrimSpace(raw.OrderID)
		txns := normalizeNMITransaction(raw)
		if ord != "" && ord == p.OrderReference {
			for _, rt := range txns {
				if rt.Success && (rt.Type == reconcile.TransactionTypeSale || rt.Type == reconcile.TransactionTypeSettlement) {
					sawOwnApprovedOrder = true
				}
			}
			continue
		}
		for i := range txns {
			if txns[i].SubscriptionID == "" {
				txns[i].SubscriptionID = p.RailSubscriptionID
			}
			if txns[i].Success && (txns[i].Type == reconcile.TransactionTypeSale || txns[i].Type == reconcile.TransactionTypeSettlement) {
				inWindow := txns[i].OccurredAt.IsZero() || !txns[i].OccurredAt.Before(since)
				afterPriorPeriodStart := sub == nil || sub.CurrentPeriodStartsAt == nil || txns[i].OccurredAt.IsZero() || txns[i].OccurredAt.After(sub.CurrentPeriodStartsAt.UTC())
				if inWindow && afterPriorPeriodStart {
					hasApprovedOther = true
				}
			}
		}
		remoteTxns = append(remoteTxns, txns...)
	}
	if sawOwnApprovedOrder {
		if outcome, done := h.obligationPaid(ctx, in, p); done {
			return outcome, true
		}
		return intents.Ambiguous("read-before-write observed an approved charge for this invoice order; requires verification"), true
	}
	if len(remoteTxns) > 0 {
		var unresolved *reconcile.UnresolvedReceiptError
		_, backfillErr := reconcile.BackfillSubscriptionPayments(ctx, h.DB, sub, remoteTxns, h.now(), reconcile.HistoryLookback)
		if backfillErr != nil {
			if !errors.As(backfillErr, &unresolved) || hasApprovedOther {
				return intents.Parked("read-before-write settlement incomplete: " + backfillErr.Error()), true
			}
		}
		if _, err := h.lifecycle(h.DB).ReprojectAndSync(ctx, h.DB, sub.ID, h.now(), subscriptions.ReprojectOptions{}); err != nil {
			return intents.Parked("read-before-write reproject subscription: " + err.Error()), true
		}
	}
	var targetInvoiceID uuid.UUID
	if p.InvoiceID != nil && *p.InvoiceID != uuid.Nil {
		targetInvoiceID = *p.InvoiceID
	} else if in.InvoiceID != nil && *in.InvoiceID != uuid.Nil {
		targetInvoiceID = *in.InvoiceID
	}
	if targetInvoiceID != uuid.Nil {
		inv, err := h.DB.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: in.MerchantID, ID: targetInvoiceID})
		if err != nil && !db.IsNotFound(err) {
			return intents.Parked("read-before-write recheck target invoice: " + err.Error()), true
		}
		if err == nil {
			if inv.Status != "open" {
				return h.finalizeNotExecuted(ctx, in, p, "target invoice is already "+inv.Status+" after provider read-before-write"), true
			}
			captured, cerr := h.DB.Gen(ctx).ObservedInvoiceCaptured(ctx, gen.ObservedInvoiceCapturedParams{MerchantID: in.MerchantID, InvoiceID: inv.ID})
			if cerr != nil {
				return intents.Parked("read-before-write recheck invoice payments: " + cerr.Error()), true
			}
			if captured >= inv.Total {
				return h.finalizeNotExecuted(ctx, in, p, "target invoice already has full captured payment after provider read-before-write"), true
			}
		}
	}
	if hasApprovedOther {
		// Fail closed: an approved NMI charge for this subscription was observed
		// in the rebill window. If it already advanced the subscription (when
		// there was no target invoice), close as not executed; otherwise park
		// and refuse to charge the card a second time.
		if targetInvoiceID == uuid.Nil {
			reloaded, rerr := subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, p.Renewal.SubscriptionID)
			if rerr != nil {
				return intents.Parked("read-before-write recheck subscription after approved NMI charge: " + rerr.Error()), true
			}
			if reloaded.Status != models.StatusPastDue || reloaded.CurrentPeriodEndsAt == nil || !reloaded.CurrentPeriodEndsAt.Equal(p.Renewal.PeriodStart) {
				return h.finalizeNotExecuted(ctx, in, p, "subscription already renewed after provider read-before-write"), true
			}
		}
		return intents.Parked("read-before-write observed an approved NMI charge for this subscription that did not settle the target invoice; refusing to double-charge"), true
	}
	return intents.Outcome{}, false
}

// hitFailpoint runs the named failpoint for an operation.
func hitFailpoint(ctx context.Context, in gen.BillingAction, point failpoint.Point) error {
	site := failpoint.Site{Point: point, Kind: in.IntentType, Operation: in.ID}
	if in.SubscriptionID != nil {
		site.Subscription = *in.SubscriptionID
	}
	return failpoint.Hit(ctx, site)
}

func (h *ManualRebillHandler) qualifyRebill(ctx context.Context, in gen.BillingAction, p subscriptions.ManualRebillPayload, reference string) intents.Outcome {
	receipt, found, err := h.readReceipt(ctx, in, p, reference)
	if err != nil {
		return intents.Ambiguous("rebill receipt did not qualify: " + err.Error())
	}
	if !found {
		return intents.Ambiguous("submitted rebill has no exact receipt; no automatic resend")
	}
	return h.finalizeSuccess(ctx, in, p, receipt)
}

func (h *ManualRebillHandler) completeFromEvidence(ctx context.Context, in gen.BillingAction, p subscriptions.ManualRebillPayload) (intents.Outcome, bool) {
	receipt, found, err := intents.LoadCollectedReceipt(in)
	if err != nil {
		return intents.Ambiguous("retained rebill receipt is invalid: " + err.Error()), true
	}
	if found {
		return h.finalizeSuccess(ctx, in, p, receipt), true
	}
	if _, found, err := intents.LoadRecurringDecline(in); err != nil {
		return intents.Ambiguous(err.Error()), true
	} else if found {
		return h.finalizeDecline(ctx, in, p), true
	}
	return intents.Outcome{}, false
}
