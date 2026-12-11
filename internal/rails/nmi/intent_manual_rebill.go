package nmi

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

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

// Only this handler can release an accepted charge, under its domain lock and
// retained-custody check. A stale lease or changed catalog is not nonexecution.
func (h *ManualRebillHandler) CheckRelevance(context.Context, gen.BillingAction) (intents.Relevance, error) {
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
	if _, err := h.validateAndFence(ctx, in, p, false); err != nil {
		if errors.Is(err, errRebillSuperseded) || errors.Is(err, payments.ErrInstrumentChanged) {
			return h.finalizeNotExecuted(ctx, in, p, err.Error())
		}
		return intents.Parked("validate accepted rebill: " + err.Error())
	}
	if err := h.prepareProvider(ctx, in, p, client); err != nil {
		return intents.Parked("prepare accepted rebill: " + err.Error())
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
		c, _, err := subscriptions.LockCase(ctx, d, sub)
		if err != nil {
			return err
		}
		if in.ExpiresAt != nil && !h.now().Before(*in.ExpiresAt) {
			return fmt.Errorf("%w: its relevance window passed", errRebillSuperseded)
		}
		if p.Initiator == charge.InitiatorMerchant && collection.WithinNMIDunningCutoff(h.now(), p.Renewal.PeriodEnd) {
			return fmt.Errorf("%w: within NMI next-rebill cutoff", errRebillSuperseded)
		}
		failures := c.Declines
		charged, err := subscriptions.PaymentMethodOf(ctx, d.Gen(ctx), sub)
		if err != nil {
			return err
		}
		if sub.CollectionPolicy != models.CollectionPolicyNMISchedule || sub.Status != models.StatusPastDue || (sub.IsAwaitingMethod() && p.Initiator != charge.InitiatorCustomer) || sub.CustomerID != p.Renewal.CustomerID || sub.PspID != p.Instrument.PSPID || string(sub.Rail) != p.Rail || sub.RailSubscriptionID != p.RailSubscriptionID || charged == nil || *charged != p.PaymentMethodID || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(p.Renewal.PeriodStart) || failures != p.FailureCount {
			return errRebillSuperseded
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

// obligationPaid reads the period's shared order before a later attempt is
// fenced: an earlier attempt's charge, found late, pays the period and
// nothing is sent.
func (h *ManualRebillHandler) obligationPaid(ctx context.Context, in gen.BillingAction, p subscriptions.ManualRebillPayload) (intents.Outcome, bool) {
	if p.Attempt == 0 {
		return intents.Outcome{}, false
	}
	receipt, found, err := h.readReceipt(ctx, in, p, "")
	if err != nil {
		return intents.Ambiguous("the period's order cannot be read before a new attempt: " + err.Error()), true
	}
	if !found {
		return intents.Outcome{}, false
	}
	return h.finalizeSuccess(ctx, in, p, receipt), true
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
