package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

var errEngineObligationChanged = errors.New("accepted engine obligation changed before submission")
var errUnsentRenewalRetryExpired = errors.New("the accepted renewal retry expired before submission")

// SubscriptionCollectionHandler uses the collected-payment custody protocol
// and shared renewal writer for qualified engine card obligations.
type SubscriptionCollectionHandler struct {
	DB          *db.DB
	Resolver    *MerchantCollectionAdapterBuilder
	Config      *billing.Config
	Clock       clockwork.Clock
	Log         *slog.Logger
	Breaker     *psphealth.Breaker
	PSPDisarmed func(uuid.UUID) bool
}

func NewSubscriptionCollectionHandler(d *db.DB, resolver *MerchantCollectionAdapterBuilder, cfg *billing.Config, clock clockwork.Clock) *SubscriptionCollectionHandler {
	return &SubscriptionCollectionHandler{DB: d, Resolver: resolver, Config: cfg, Clock: timeutil.FirstClock(clock), Log: d.Log}
}
func (*SubscriptionCollectionHandler) Type() string { return subscriptions.TypeSubscriptionCollection }
func (*SubscriptionCollectionHandler) Backoff(n int32) time.Duration {
	return intents.DefaultBackoff.Delay(n)
}
func (*SubscriptionCollectionHandler) PrunePolicy() (bool, bool)    { return true, true }
func (*SubscriptionCollectionHandler) CommitsTerminalOutcome() bool { return true }
func (h *SubscriptionCollectionHandler) CheckRelevance(ctx context.Context, in gen.BillingAction) (intents.Relevance, error) {
	// Any submitted or receipt-bearing operation must reconcile rather than supersede.
	if in.SentAttempt != nil || intents.EvidenceString(in, "submitted_at") != "" {
		return intents.StillRelevant(), nil
	}
	p, err := subscriptions.DecodeSubscriptionCollectionPayload(in)
	if err != nil {
		return intents.StillRelevant(), nil
	}
	if h.DB == nil {
		return intents.StillRelevant(), nil
	}
	sub, err := subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, p.Renewal.SubscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return intents.SupersededBy("subscription no longer exists"), nil
		}
		return intents.Relevance{}, err
	}
	if sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd || sub.CanceledAt != nil || sub.DeletionScheduledAt != nil {
		return intents.SupersededBy("subscription was canceled before renewal submission"), nil
	}
	if sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(p.PreviousPeriodEnd) {
		return intents.SupersededBy("subscription period already moved before renewal submission"), nil
	}
	if invID := resolveRenewalInvoiceID(ctx, h.DB.Gen(ctx), in, p); invID != uuid.Nil {
		inv, err := h.DB.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: in.MerchantID, ID: invID})
		if err == nil && inv.Status != string(billing.InvoiceOpen) {
			return intents.SupersededBy("renewal invoice is already " + inv.Status), nil
		}
	}
	hasSibling, err := h.DB.Gen(ctx).HasActiveSiblingSubscription(ctx, gen.HasActiveSiblingSubscriptionParams{
		MerchantID:     in.MerchantID,
		CustomerID:     sub.CustomerID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return intents.Relevance{}, err
	}
	if hasSibling {
		return intents.SupersededBy("customer already holds another live active sibling subscription for this product or tier group"), nil
	}
	return intents.StillRelevant(), nil
}
func (h *SubscriptionCollectionHandler) now() time.Time { return h.Clock.Now() }

func (h *SubscriptionCollectionHandler) Execute(ctx context.Context, in gen.BillingAction) intents.Outcome {
	current, err := intents.NewStore(h.DB).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	in = current
	p, err := subscriptions.DecodeSubscriptionCollectionPayload(in)
	if err != nil {
		return intents.Parked(err.Error())
	}
	if outcome, done := h.completeEvidence(ctx, in, p); done {
		return outcome
	}
	if intents.EvidenceString(in, "submitted_at") != "" {
		if in.Rail == "stripe" {
			return h.executeStripeEngineDecline(ctx, in)
		}
		return h.Verify(ctx, in)
	}
	if out, held := h.submissionHeld(ctx, in); held {
		return out
	}
	if outcome, done := h.obligationOutcome(ctx, in, p); done {
		return outcome
	}
	method, _, _, err := h.validateAndFence(ctx, in, p, nil)
	if err != nil {
		if errors.Is(err, errEngineObligationChanged) || errors.Is(err, payments.ErrInstrumentChanged) {
			return h.completeInvalidEngineRenewal(ctx, in, p, err)
		}
		return intents.Parked(err.Error())
	}
	if in.Rail == "stripe" {
		return h.executeStripeEngine(ctx, in, p)
	}
	charger, err := prepareEngineNMICharge(ctx, h.Resolver, method, p.Instrument.PSPID, p.CustodianBinding)
	if err != nil {
		if errors.Is(err, rails.ErrVaultMissing) {
			evidence, _ := json.Marshal(map[string]any{"operation_id": in.ID, "subscription_id": p.Renewal.SubscriptionID, "payment_method_id": p.PaymentMethodID, "psp_id": p.Instrument.PSPID})
			action := fmt.Sprintf("NMI answers the saved card %s of subscription %s missing under this PSP's current key, so its renewal cannot be charged and keeps retrying; check the PSP credentials, then ask the customer to add a new card. This closes when the renewal completes", p.PaymentMethodID, p.Renewal.SubscriptionID)
			if _, err := incidents.Raise(ctx, h.DB.Gen(ctx), incidents.Incident{Merchant: in.MerchantID, Type: incidents.CardMissing, PSP: &p.Instrument.PSPID,
				Subject: RenewalVaultMissing, Action: action, Evidence: evidence}, incidents.Item{Key: in.ID.String(), Body: evidence}); err != nil {
				h.Log.ErrorContext(ctx, "engine collection: could not record the missing-renewal-vault finding", logx.Err(err), "operation_id", in.ID)
			}
		}
		reason := "arm accepted recurring charge: " + err.Error()
		if errors.Is(err, rails.ErrCredentialsRejected) {
			return intents.Blocked(holds.PSPCredentialsRefused(in.MerchantID, p.Instrument.PSPID, reason))
		}
		return intents.ParkedOn(reason, err)
	}
	_, proof, first, err := h.validateAndFence(ctx, in, p, h.firstSubmission(in))
	if err != nil {
		if errors.Is(err, errEngineObligationChanged) || errors.Is(err, payments.ErrInstrumentChanged) {
			return h.completeInvalidEngineRenewal(ctx, in, p, err)
		}
		return intents.Parked("fence engine submission: " + err.Error())
	}
	if !first {
		return h.Verify(ctx, in)
	}
	if err := h.hit(ctx, in, failpoint.AfterFence); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.dispatchNMI(ctx, in, p, charger, proof)
}

// obligationOutcome reads the obligation's shared order before every new attempt,
// including the first one in this database. A restored or stale copy may not
// know about a provider charge yet. Recover qualified payment/refusal facts and
// hold visible unresolved work. Reads cannot serialize independent senders. A
// read that fails (paced out, unanswered) sent nothing: it is retried, never a
// submitted charge.
func (h *SubscriptionCollectionHandler) railRegistry() *rails.Registry {
	if h == nil || h.Resolver == nil {
		return nil
	}
	return h.Resolver.Rails
}

func (h *SubscriptionCollectionHandler) obligationOutcome(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload) (intents.Outcome, bool) {
	if in.Rail == "stripe" {
		return intents.Outcome{}, false
	}
	receipt, found, err := intents.ReadNMICollectionReceipt(ctx, in, h.railRegistry(), "")
	if err != nil {
		reason := "the obligation's order cannot be read before a new attempt: " + err.Error()
		if errors.Is(err, rails.ErrCredentialsRejected) {
			return intents.Blocked(holds.PSPCredentialsRefused(in.MerchantID, p.Instrument.PSPID, reason)), true
		}
		return intents.Retryable(reason), true
	}
	if found {
		return h.completePaid(ctx, in, p, receipt), true
	}
	attempts, err := intents.ReadNMIOrderAttempts(ctx, in, h.railRegistry())
	if err != nil {
		reason := "the obligation's attempts cannot be qualified before submission: " + err.Error()
		if errors.Is(err, rails.ErrCredentialsRejected) {
			return intents.Blocked(holds.PSPCredentialsRefused(in.MerchantID, p.Instrument.PSPID, reason)), true
		}
		return intents.Retryable(reason), true
	}
	if attempts.Declined {
		refusal := intents.RecurringDecline{ResponseCode: attempts.DeclineCode, Reference: attempts.DeclineTransactionID, Issuer: attempts.DeclineIssuer, At: attempts.DeclineAt}
		if err := intents.NewStore(h.DB).RetainRecurringDecline(ctx, in, refusal); err != nil {
			return h.unresolved(ctx, in, p, "retain the existing attempt's decline: "+err.Error()), true
		}
		return h.completeDeclined(ctx, in, p, refusal), true
	}
	if attempts.Transactions != 0 {
		return h.unresolved(ctx, in, p, "the obligation's order contains a transaction without a definitive outcome"), true
	}
	return intents.Outcome{}, false
}

// hit runs the named failpoint for this operation.
func (h *SubscriptionCollectionHandler) hit(ctx context.Context, in gen.BillingAction, point failpoint.Point) error {
	site := failpoint.Site{Point: point, Kind: in.IntentType, Operation: in.ID}
	if in.SubscriptionID != nil {
		site.Subscription = *in.SubscriptionID
	}
	return failpoint.Hit(ctx, site)
}

// submissionHeld is the park of a collection its gates hold before any
// submission; held is false when it may submit.
func (h *SubscriptionCollectionHandler) submissionHeld(ctx context.Context, in gen.BillingAction) (intents.Outcome, bool) {
	if h.Config == nil {
		return intents.Parked("engine execution mode is not configured"), true
	}
	if blocked, reason := intents.GateExecution(ctx, controls.View{DB: h.DB}, in.MerchantID, intents.ActingOrigin(in)); blocked {
		return intents.Parked(reason), true
	}
	if h.Resolver == nil {
		return intents.Parked("engine collection resolver is unavailable"), true
	}
	return intents.Outcome{}, false
}

// dispatchNMI sends the accepted charge under its order reference. Only the
// writer of the original submission fence calls it.
func (h *SubscriptionCollectionHandler) dispatchNMI(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, charger rails.RecurringCharger, proof intents.CollectionNonexecutionProof) intents.Outcome {
	chargeContext := p.Instrument.Cites(p.Initiator, charge.AgreementRecurring)
	execute := charger.ChargeRecurringMIT
	if p.Initiator == charge.InitiatorCustomer {
		execute = charger.ChargeInitialRecurring
	}
	if err := h.hit(ctx, in, failpoint.BeforeProvider); err != nil {
		return intents.Ambiguous(err.Error())
	}
	if err := intents.NewStore(h.DB).RequireClaim(ctx, in.ID); err != nil {
		return h.completeNotExecuted(ctx, in, p, "not_dispatched", "execution claim unavailable before provider call: "+err.Error(), proof)
	}
	result, refusal, err := execute(ctx, charge.Request{
		Instrument:  charge.Instrument{PaymentMethodID: p.PaymentMethodID, Rail: "nmi", CustomerRef: p.Instrument.RailCustomerRef, MethodRef: p.Instrument.RailMethodRef},
		AmountMinor: p.AmountMinor, Currency: p.Renewal.Currency, OrderRef: p.OrderReference, Description: subscriptions.SubscriptionCollectionDescription(in.ID), Context: chargeContext,
	})
	if hitErr := h.hit(ctx, in, failpoint.AfterProvider); hitErr != nil {
		return intents.Ambiguous(hitErr.Error())
	}
	if errors.Is(err, rails.ErrCredentialsRejected) && errors.Is(err, charge.ErrNotDispatched) {
		recordBreakerFailure(ctx, h.Breaker, h.DB, in.MerchantID, p.Instrument.PSPID, consumeActionProbeToken(in.ID), true)
		return holdNMICollection(ctx, h.DB, in, "NMI renewal refused credentials", "submitted_at", intents.SubmittedDBAtKey)
	}
	if errors.Is(err, charge.ErrNotDispatched) {
		return h.completeNotExecuted(ctx, in, p, "not_dispatched", charge.ErrNotDispatched.Error(), proof)
	}
	if errors.Is(err, rails.ErrDuplicateTransaction) {
		if err := intents.NewStore(h.DB).RecordDuplicateRefusal(ctx, in, h.now()); err != nil {
			return intents.Ambiguous("record duplicate refusal: " + err.Error())
		}
		return intents.Ambiguous("NMI refused the renewal as a duplicate of a recent charge; verifying whether that charge paid this period")
	}
	var rejected *rails.CardRefusal
	if errors.Is(err, rails.ErrSaleRefused) && errors.As(err, &rejected) {
		declined := intents.RecurringDecline{ResponseCode: rejected.ResponseCode, Text: rejected.ResponseText, Reference: rejected.TransactionID, At: h.now()}
		if err := intents.NewStore(h.DB).RetainRecurringDecline(ctx, in, declined); err != nil {
			return intents.Ambiguous("retain engine refusal: " + err.Error())
		}
		return h.Verify(ctx, in)
	}
	if err != nil {
		recordBreakerFailure(ctx, h.Breaker, h.DB, in.MerchantID, p.Instrument.PSPID, consumeActionProbeToken(in.ID), psphealth.IsImmediateOpenError(err))
		reason := "engine submission requires exact receipt recovery: " + err.Error()
		var response *rails.UnverifiedNMISaleResponse
		if errors.As(err, &response) {
			return intents.AmbiguousWithEvidence(reason, map[string]any{nmiSubmissionResponseCode: response.Code})
		}
		if errors.As(err, &rejected) && (rejected.ResponseCode == 400 || rejected.ResponseCode == 420) {
			return intents.AmbiguousWithEvidence(reason, map[string]any{nmiSubmissionResponseCode: rejected.ResponseCode})
		}
		return intents.Ambiguous(reason)
	}
	if refusal != nil {
		reference := result.TransactionID
		if reference == "" {
			reference = refusal.TransactionID
		}
		// Direct Post names no issuer code: NMI's 200 can hide one after which
		// the card is never charged again.
		declined := intents.RecurringDecline{ResponseCode: refusal.ResponseCode, Text: refusal.ResponseText, Reference: reference, At: h.now(), Issuer: intents.ReadNMIIssuerAnswer(ctx, h.Log, in, h.railRegistry(), reference, p.Initiator == charge.InitiatorCustomer)}
		if err := intents.NewStore(h.DB).RetainRecurringDecline(ctx, in, declined); err != nil {
			return intents.Ambiguous("retain engine refusal: " + err.Error())
		}
		return h.Verify(ctx, in)
	}
	if result.Declined || result.TransactionID == "" {
		return intents.Ambiguous("engine response has no typed refusal or payment reference")
	}
	if err := intents.NewStore(h.DB).RetainCollectionCandidate(ctx, in, intents.CollectionCandidate{TransactionID: result.TransactionID}); err != nil {
		return intents.Ambiguous("retain engine candidate: " + err.Error())
	}
	return h.Verify(ctx, in)
}

// submissionFence takes a write-once submission fence inside the validation
// transaction: the original submission or one armed resend.
type submissionFence func(context.Context, *intents.Store) (intents.CollectionNonexecutionProof, bool, error)

func (h *SubscriptionCollectionHandler) firstSubmission(in gen.BillingAction) submissionFence {
	return func(ctx context.Context, s *intents.Store) (intents.CollectionNonexecutionProof, bool, error) {
		return s.BeginCollectedPayment(ctx, in, h.now())
	}
}

func (h *SubscriptionCollectionHandler) resendSubmission(in gen.BillingAction, attempt int) submissionFence {
	return func(ctx context.Context, s *intents.Store) (intents.CollectionNonexecutionProof, bool, error) {
		return s.BeginLostSubmissionResend(ctx, in, attempt, h.now())
	}
}

// Local lock order matches admission/deletion: customer, subscription, method,
// then operation. No provider request runs while these locks are held.
func (h *SubscriptionCollectionHandler) validateAndFence(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, fence submissionFence) (gen.BillingPaymentMethod, intents.CollectionNonexecutionProof, bool, error) {
	var method gen.BillingPaymentMethod
	if h.now().Before(p.AcceptedAt) {
		return method, intents.CollectionNonexecutionProof{}, false, errors.New("engine admission time has not arrived")
	}
	var proof intents.CollectionNonexecutionProof
	var first bool
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: p.Renewal.CustomerID}); err != nil {
			return err
		}
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, p.Renewal.SubscriptionID)
		if err != nil {
			return err
		}
		c, _, err := subscriptions.LockCase(ctx, d, sub)
		if err != nil {
			return err
		}
		failures := c.Declines
		charged, err := subscriptions.PaymentMethodOf(ctx, q, sub)
		if err != nil {
			return err
		}
		crossRailFailover := in.FailoverGroupID != nil && p.Instrument.Proxied()
		if sub.CollectionPolicy != models.CollectionPolicyEngine || (!crossRailFailover && string(sub.Rail) != in.Rail) || sub.RailSubscriptionID != "" || sub.CustomerID != p.Renewal.CustomerID || sub.PspID != p.Renewal.PSPID || charged == nil || *charged != p.PaymentMethodID || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(p.PreviousPeriodEnd) || sub.PriceID != p.Renewal.FromPriceID || sub.ProductID != p.Renewal.FromProductID || (sub.Status != models.StatusActive && sub.Status != models.StatusPastDue) || sub.CancelAtPeriodEnd || sub.CanceledAt != nil || sub.DeletionScheduledAt != nil || failures != p.FailureCount {
			return errEngineObligationChanged
		}
		hasSibling, err := q.HasActiveSiblingSubscription(ctx, gen.HasActiveSiblingSubscriptionParams{
			MerchantID:     in.MerchantID,
			CustomerID:     sub.CustomerID,
			SubscriptionID: sub.ID,
		})
		if err != nil {
			return err
		}
		if hasSibling {
			return fmt.Errorf("%w: %w", errEngineObligationChanged, intents.ErrDuplicateSiblingActive)
		}
		admissionEnd, err := subscriptions.EngineRenewalAdmissionEnd(sub.Status, p.Renewal.PeriodStart, p.Renewal.PeriodEnd)
		if err != nil {
			return err
		}
		if intents.EvidenceString(in, "submitted_at") == "" && !h.now().Before(admissionEnd) {
			if in.Rail == "nmi" && intents.Origin(in.Origin) == intents.OriginSystem && in.SentAttempt == nil &&
				sub.Status == models.StatusPastDue && c.InvoiceID == p.InvoiceID && c.NextAttemptAt != nil {
				return errors.Join(errEngineObligationChanged, errUnsentRenewalRetryExpired)
			}
			return errors.Join(errEngineObligationChanged, errors.New("the accepted renewal period elapsed before submission"))
		}
		if len(p.Renewal.Items) > 0 {
			liveItems, err := q.ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
				MerchantID:     in.MerchantID,
				SubscriptionID: sub.ID,
			})
			if err != nil {
				return err
			}
			if !renewalItemsMatchLive(liveItems, p.Renewal) {
				return errEngineObligationChanged
			}
		}
		if p.Instrument.Proxied() {
			handle := payments.CustodianHandle{Custodian: p.Instrument.CustodianID, Method: p.Instrument.RailMethodRef}
			if err := payments.LockCustodianHandles(ctx, q, in.MerchantID, handle); err != nil {
				return err
			}
			if err := payments.RequireCustodianHandleAvailable(ctx, q, in.MerchantID, handle); err != nil {
				return errors.Join(payments.ErrInstrumentChanged, err)
			}
		}
		method, err = q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: in.MerchantID, ID: p.PaymentMethodID})
		if err != nil {
			return err
		}
		if method.CustomerID != p.Renewal.CustomerID || !payments.Chargeable(method) || method.ChargeVia != "pan_proxy" {
			return payments.ErrInstrumentChanged
		}
		if err := p.Instrument.Matches(method); err != nil {
			return err
		}
		if desc, ok := custodians.DescriptorOf(method.Custodian); ok && desc.PortableAcrossPSPs && !(in.FailoverGroupID != nil && p.Instrument.PSPID != p.Renewal.PSPID) {
			agreement, err := payments.SubscriptionAgreement(ctx, q, in.MerchantID, p.Renewal.CustomerID, sub.ID, method.ID)
			if err != nil {
				return errors.Join(payments.ErrInstrumentChanged, err)
			}
			if *payments.MandateLineage(agreement) != *p.Instrument.Mandate {
				return payments.ErrInstrumentChanged
			}
			if err := charge.ValidateRecurringAccount(agreement.PspID, p.Instrument.PSPID); err != nil {
				return err
			}
		} else if err := payments.RecheckMandate(ctx, q, in.MerchantID, p.Instrument.Mandate); err != nil {
			return errors.Join(payments.ErrInstrumentChanged, err)
		}
		var reg *custodians.Registry
		var deploymentURL string
		if h.Resolver != nil {
			reg = h.Resolver.Custodians
			if cfg := h.Resolver.effectiveConfig(); cfg != nil {
				deploymentURL = cfg.HyperSwitch.APIBaseURL
			}
		}
		if err := payments.RecheckCustodianBinding(ctx, reg, q, payments.CustodyOf(h.DB), method, p.Instrument.PSPID, deploymentURL, p.CustodianBinding); err != nil {
			return err
		}
		if fence != nil {
			// Open the renewal invoice (if deferred at stage time), bind the
			// live collection lock on billing.actions, and mark invoices.payment_status =
			// 'processing' atomically as execution fences submission so held
			// staged charges create zero live invoices and can be discarded cleanly.
			var inv gen.BillingInvoice
			if p.InvoiceID != uuid.Nil {
				var invErr error
				inv, invErr = q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: in.MerchantID, ID: p.InvoiceID})
				if invErr != nil {
					return invErr
				}
				if inv.Status != string(billing.InvoiceOpen) {
					return errEngineObligationChanged
				}
			} else if in.InvoiceID != nil && *in.InvoiceID != uuid.Nil {
				var invErr error
				inv, invErr = q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: in.MerchantID, ID: *in.InvoiceID})
				if invErr != nil {
					return invErr
				}
				if inv.Status != string(billing.InvoiceOpen) {
					return errEngineObligationChanged
				}
			} else {
				var invErr error
				inv, invErr = invoices.OpenRenewal(ctx, q, in.MerchantID, RenewalInvoiceOf(p.Renewal), h.now())
				if invErr != nil {
					return invErr
				}
				if err := q.SetActionInvoiceID(ctx, gen.SetActionInvoiceIDParams{
					MerchantID: in.MerchantID,
					ID:         in.ID,
					InvoiceID:  inv.ID,
				}); err != nil {
					return err
				}
			}
			if inv.CollectionActionID == nil || *inv.CollectionActionID != in.ID {
				if err := invoices.StartRenewalCollection(ctx, q, inv, in.ID, p.Instrument.PSPID, &p.PaymentMethodID, h.now()); err != nil {
					return err
				}
			}
			proof, first, err = fence(ctx, intents.NewStore(d))
			return err
		}
		return nil
	})
	return method, proof, first, err
}

func (h *SubscriptionCollectionHandler) Verify(ctx context.Context, in gen.BillingAction) intents.Outcome {
	current, err := intents.NewStore(h.DB).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	in = current
	p, err := subscriptions.DecodeSubscriptionCollectionPayload(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if outcome, done := h.completeEvidence(ctx, in, p); done {
		return outcome
	}
	unsubmitted := intents.EvidenceString(in, "submitted_at") == ""
	reference := ""
	if candidate, found, err := intents.LoadCollectionCandidate(in); err != nil {
		return intents.Ambiguous(err.Error())
	} else if found {
		reference = candidate.TransactionID
	}
	if in.Rail == "stripe" {
		if unsubmitted && reference == "" {
			engine, target, err := h.stripeEngineAdapter(in)
			if err != nil {
				return intents.Ambiguous(err.Error())
			}
			params, err := intents.StripeEngineParams(in)
			if err != nil {
				return intents.Ambiguous(err.Error())
			}
			found, exists, err := engine.ReadEngineRenewal(ctx, target, params)
			if found.PaymentIntentID != "" {
				if retainErr := intents.NewStore(h.DB).RetainCollectionCandidate(ctx, in, intents.CollectionCandidate{TransactionID: found.PaymentIntentID}); retainErr != nil {
					return intents.Ambiguous("retain existing Stripe renewal: " + retainErr.Error())
				}
			}
			if err != nil {
				return h.unresolved(ctx, in, p, "existing renewal observation is inconclusive: "+err.Error())
			}
			if !exists {
				return h.awaitRecoveredSubmission(ctx, in)
			}
			reference = found.PaymentIntentID
		}
		return h.verifyStripeEngine(ctx, in, p, reference)
	}
	receipt, found, err := intents.ReadNMICollectionReceipt(ctx, in, h.railRegistry(), reference)
	if err != nil && unsubmitted && reference == "" {
		return intents.Retryable("unsubmitted renewal's order cannot be read: " + err.Error())
	}
	if err != nil {
		return h.unresolved(ctx, in, p, "engine receipt did not qualify: "+err.Error())
	}
	if found {
		return h.completePaid(ctx, in, p, receipt)
	}
	if unsubmitted {
		return h.awaitRecoveredSubmission(ctx, in)
	}
	if p.Instrument.Proxied() {
		return h.unresolved(ctx, in, p, "custodian-held engine charge has no exact receipt")
	}
	attempts, err := intents.ReadNMIOrderAttempts(ctx, in, h.railRegistry())
	if err != nil {
		return h.unresolved(ctx, in, p, "invoice read is inconclusive: "+err.Error())
	}
	if attempts.Declined {
		if reference != "" && attempts.DeclineTransactionID != reference {
			return h.unresolved(ctx, in, p, "the invoice's decline contradicts the retained transaction reference")
		}
		if err := intents.NewStore(h.DB).RetainRecurringDecline(ctx, in, intents.RecurringDecline{ResponseCode: attempts.DeclineCode, Reference: attempts.DeclineTransactionID, Issuer: attempts.DeclineIssuer, At: attempts.DeclineAt}); err != nil {
			return h.unresolved(ctx, in, p, "retain the invoice's decline: "+err.Error())
		}
		return h.Verify(ctx, in)
	}
	if attempts.Transactions > 0 {
		return h.unresolvedWithOrderCode(ctx, in, p, "the invoice holds transactions that are not one approved or declined sale", attempts.UnverifiedResponseCode)
	}
	return h.lostSubmission(ctx, in, p)
}

// Resolve qualifies operator evidence through the renewal's normal completion paths.
func (h *SubscriptionCollectionHandler) Resolve(ctx context.Context, in gen.BillingAction, resolution intents.Resolution) (intents.Outcome, error) {
	if in.Rail != "nmi" {
		return intents.Outcome{}, intents.RejectResolution("only NMI engine renewals accept operator resolution")
	}
	if resolution.Step != "" {
		return intents.Outcome{}, intents.RejectResolution("engine renewal has no steps")
	}
	p, err := subscriptions.DecodeSubscriptionCollectionPayload(in)
	if err != nil {
		return intents.Outcome{}, err
	}
	if !resolution.NotExecuted {
		receipt, found, err := intents.ReadNMICollectionReceipt(ctx, in, h.railRegistry(), resolution.ProviderReference)
		if err != nil || !found {
			return intents.Outcome{}, intents.RejectResolution("exact renewal receipt is unavailable or contradicts accepted terms")
		}
		return h.completePaid(ctx, in, p, receipt), nil
	}
	if _, paid, err := intents.LoadCollectedReceipt(in); err != nil {
		return intents.Outcome{}, intents.RejectResolution("cannot read retained renewal receipt: %v", err)
	} else if paid {
		return intents.Outcome{}, intents.RejectResolution("renewal has a collected receipt; use --receipt")
	}
	// NMI answered approved with this transaction: only its receipt settles it.
	if _, retained, err := intents.LoadCollectionCandidate(in); err != nil {
		return intents.Outcome{}, intents.RejectResolution("cannot read retained renewal candidate: %v", err)
	} else if retained {
		return intents.Outcome{}, intents.RejectResolution("renewal has a retained collection candidate; use --receipt")
	}
	if _, paid, err := intents.ReadNMICollectionReceipt(ctx, in, h.railRegistry(), ""); err != nil {
		return intents.Outcome{}, intents.RejectResolution("NMI renewal receipt search is inconclusive: %v", err)
	} else if paid {
		return intents.Outcome{}, intents.RejectResolution("NMI shows a collected renewal; use --receipt")
	}
	order, err := intents.ReadNMIOrderAttempts(ctx, in, h.railRegistry())
	if err != nil {
		return intents.Outcome{}, intents.RejectResolution("NMI order search is unavailable: %v", err)
	}
	if order.Declined {
		refusal := intents.RecurringDecline{ResponseCode: order.DeclineCode, Reference: order.DeclineTransactionID, Issuer: order.DeclineIssuer, At: order.DeclineAt}
		if err := intents.NewStore(h.DB).RetainRecurringDecline(ctx, in, refusal); err != nil {
			return intents.Outcome{}, err
		}
		return h.completeDeclined(ctx, in, p, refusal), nil
	}
	if order.Transactions != 0 {
		return intents.Outcome{}, intents.RejectResolution("NMI order holds transactions without one definitive decline; use --receipt for a collected renewal")
	}
	return h.completeNotExecuted(ctx, in, p, "not_executed", "operator attested release after NMI order search showed zero transactions"), nil
}

func (h *SubscriptionCollectionHandler) completeEvidence(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload) (intents.Outcome, bool) {
	if receipt, found, err := intents.LoadCollectedReceipt(in); err != nil {
		return intents.Ambiguous(err.Error()), true
	} else if found {
		return h.completePaid(ctx, in, p, receipt), true
	}
	if refusal, found, err := intents.LoadStripeRecurringDecline(in); err != nil {
		return intents.Ambiguous(err.Error()), true
	} else if found {
		outcome := intents.TerminalWithEvidence("engine renewal declined", map[string]any{"declined": true, "failure_code": refusal.Code, "stripe_payment_intent_id": refusal.PaymentIntentID})
		return h.completeDecline(ctx, in, p, refusal.Evidence(), refusal.PaymentIntentID, time.Time{}, outcome), true
	}
	if refusal, found, err := intents.LoadRecurringDecline(in); err != nil {
		return intents.Ambiguous(err.Error()), true
	} else if found {
		return h.completeDeclined(ctx, in, p, refusal), true
	}
	if proof, found, err := intents.LoadCollectionNonexecution(in); err != nil {
		return intents.Ambiguous(err.Error()), true
	} else if found {
		code, reason := proof.Refusal()
		return h.completeNotExecuted(ctx, in, p, code, reason), true
	}
	return intents.Outcome{}, false
}
func (h *SubscriptionCollectionHandler) lifecycle(d *db.DB) *subscriptions.SubscriptionLifecycleService {
	lc := subscriptions.NewSubscriptionLifecycleService(d, nil, nil, nil, payments.NewPaymentService(d, h.Clock), h.Clock)
	lc.SetConfig(h.Config)
	if h.Resolver != nil {
		lc.SetConfigFunc(h.Resolver.effectiveConfig)
	}
	return lc
}
func (h *SubscriptionCollectionHandler) completion(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, outcome intents.Outcome, apply func(context.Context, *db.DB, *models.Subscription, gen.BillingAction) error) intents.Outcome {
	return h.completionWithFollowUp(ctx, in, p, outcome, apply, nil)
}

func (h *SubscriptionCollectionHandler) completionWithFollowUp(
	ctx context.Context,
	in gen.BillingAction,
	p subscriptions.SubscriptionCollectionPayload,
	outcome intents.Outcome,
	apply func(context.Context, *db.DB, *models.Subscription, gen.BillingAction) error,
	afterComplete func(context.Context, *db.DB, *models.Subscription, gen.BillingAction) error,
) intents.Outcome {
	if err := h.hit(ctx, in, failpoint.BeforeComplete); err != nil {
		return intents.Ambiguous(err.Error())
	}
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: p.Renewal.CustomerID}); err != nil {
			return err
		}
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, p.Renewal.SubscriptionID)
		if err != nil {
			return err
		}
		current, err := intents.NewStore(d).Get(ctx, in.ID)
		if err != nil {
			return err
		}
		ranApply := false
		if current.Status != intents.StatusSucceeded && current.Status != intents.StatusFailedTerminal {
			if err := apply(ctx, d, sub, current); err != nil {
				return err
			}
			ranApply = true
		}
		if _, err := incidents.ClearSubject(ctx, d.Gen(ctx), in.MerchantID, incidents.OperationUnsettled, SubmissionUnresolved, in.ID.String()); err != nil {
			return err
		}
		if _, err := incidents.ClearSubject(ctx, d.Gen(ctx), in.MerchantID, incidents.CardMissing, RenewalVaultMissing, in.ID.String()); err != nil {
			return err
		}
		if err := intents.NewStore(d).CompleteSubscriptionCollection(ctx, in, outcome, h.now()); err != nil {
			return err
		}
		if ranApply && afterComplete != nil {
			if err := afterComplete(ctx, d, sub, current); err != nil {
				return err
			}
		}
		if ranApply && intents.EvidenceString(current, unresolvedRenewalGraceKey) != "" {
			// Recompute after CompleteSubscriptionCollection clears the
			// in-flight action status so bounded held-renewal grace is restored.
			if err := h.lifecycle(d).EnsureRenewalGrace(ctx, d, sub); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return intents.Ambiguous("engine local completion resumes from retained custody: " + err.Error())
	}
	return outcome
}
func (h *SubscriptionCollectionHandler) completePaid(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, receipt intents.CollectedReceipt) intents.Outcome {
	retained, err := intents.NewStore(h.DB).RetainCollectedReceipt(ctx, in, receipt)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	params := &subscriptions.RenewMembershipParams{Prepared: &p.Renewal, PreviousPeriodEnd: &p.PreviousPeriodEnd, PaymentCustodian: p.Instrument.Custodian, PaymentMethodID: p.PaymentMethodID, Rail: models.Rail(in.Rail), TransactionID: retained.TransactionID(), Amount: p.ChargeAmount(), CreditedAmount: p.CreditedAmount, AmountProvided: true, Currency: p.Renewal.Currency}
	if desc, ok := custodians.DescriptorOf(p.Instrument.Custodian); ok && !desc.Bound {
		params.PaymentPSPID = p.Instrument.PSPID
		params.PaymentRail = models.Rail(in.Rail)
	}
	if retained.ReversalKind() == "dispute" {
		// A confirmed charge is a financial fact even while readonly or stale
		// coverage holds its cancellation. Commit the idempotent payment first;
		// this same retained operation keeps verifying the lifecycle separately.
		params.PaymentMetadata = map[string]any{"refund_review": "confirmed charge has a provider reversal"}
		if err := h.lifecycle(h.DB).RecordConfirmedChargeWithoutRenewal(ctx, params); err != nil {
			return intents.Ambiguous("record reversed charge: " + err.Error())
		}
	}
	outcome := intents.Succeeded(map[string]any{"transaction_id": retained.TransactionID(), "rail": in.Rail, "verified_existing": true})
	out := h.completion(ctx, in, p, outcome, func(ctx context.Context, d *db.DB, sub *models.Subscription, current gen.BillingAction) error {
		if err := h.renewMembership(ctx, d, current, p, retained, params, sub); err != nil {
			return err
		}
		if err := h.renewalInvoicePaid(ctx, d, in, p, retained.TransactionID(), params.KeepCanceled); err != nil {
			return err
		}
		if retained.ReversalKind() != "refund" {
			return nil
		}
		return h.refundedRenewalAccess(ctx, d, in, retained, params)
	})
	if out.Class == intents.OutcomeSucceeded {
		recordBreakerSuccess(ctx, h.Breaker, in.MerchantID, p.Instrument.PSPID, consumeActionProbeToken(in.ID))
	}
	return out
}

// renewMembership applies a paid renewal to its subscription: the next
// period, or, when the lifecycle moved on, the payment kept for review.
func (h *SubscriptionCollectionHandler) renewMembership(ctx context.Context, d *db.DB, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, retained intents.CollectedReceipt, params *subscriptions.RenewMembershipParams, sub *models.Subscription) error {
	{
		if err := recordEngineAttempt(ctx, d, in, p, payments.Attempt{Approved: true, TransactionID: retained.TransactionID()}, h.now()); err != nil {
			return err
		}
		current := sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.Equal(p.PreviousPeriodEnd) && sub.PriceID == p.Renewal.FromPriceID && sub.ProductID == p.Renewal.FromProductID
		replay := sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.Equal(p.Renewal.PeriodEnd) && sub.PriceID == p.Renewal.PriceID && sub.ProductID == p.Renewal.ProductID
		// A disputed renewal is a fraud response: the membership ends. A
		// refunded one renews as paid, then loses its own access by the
		// merchant's refund policy; renewal stays scheduled.
		if retained.ReversalKind() == "dispute" {
			if sub.Status != models.StatusEnded {
				_, err := h.lifecycle(d).CancelMembershipTx(ctx, d, &subscriptions.CancelMembershipParams{SubscriptionID: &sub.ID, EndReason: models.EndReasonChargeback, RevokeAccess: true})
				return err
			}
			return nil
		}
		isCanceled := sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd
		if current && isCanceled && sub.CanceledAt != nil && (sub.CancelAtPeriodEnd || (sub.EndedAt != nil && !sub.EndedAt.Before(p.PreviousPeriodEnd))) && sub.EndReason != nil && (*sub.EndReason == models.EndReasonUser || *sub.EndReason == models.EndReasonMerchant) {
			params.KeepCanceled = intents.EvidenceString(in, "cancel_revoked_access_at") == ""
			// A replacement holding the slot (live, paid through now, owned access,
			// awaiting its first payment or another purchase being paid) means the
			// late charge is refunded.
			if params.KeepCanceled {
				slot := intents.MembershipSlot{MerchantID: in.MerchantID, CustomerID: sub.CustomerID, ProductID: p.Renewal.ProductID, At: h.now(), Changes: &sub.ID}
				var held *apperr.Error
				if err := slot.Refuse(ctx, d.Gen(ctx)); errors.As(err, &held) {
					params.KeepCanceled = false
				} else if err != nil {
					return err
				}
			}
		}
		if isCanceled && !params.KeepCanceled || (!current && !replay) {
			params.PaymentMetadata = map[string]any{"refund_review": subscriptions.LateChargeReview}
			if err := h.lifecycle(d).RecordConfirmedChargeWithoutRenewal(ctx, params); err != nil || !isCanceled {
				return err
			}
			payment, err := payments.NewPaymentService(d, h.Clock).GetByPSPTransactionID(ctx, models.Rail(in.Rail), retained.TransactionID())
			if err != nil {
				return err
			}
			_, err = intents.RefundChargeAfterCancel(ctx, d, payment, h.Clock)
			return err
		}
		if err := h.lifecycle(d).RenewMembership(ctx, params); err != nil {
			return err
		}
		// A late renewal's next period may be due already: collect it now.
		// In a savepoint and only logged: the catch-up never holds up the
		// receipt, and the hourly pass collects the period otherwise.
		if !p.Renewal.PeriodEnd.After(h.now()) {
			if err := d.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return controls.QueueDue(ctx, d.NewWithPgxTx(tx).Gen(ctx), in.MerchantID)
			}); err != nil {
				h.Log.WarnContext(ctx, "renewal: could not queue the catch-up of the next due period", logx.Err(err), "subscription_id", p.Renewal.SubscriptionID)
			}
		}
		return nil
	}
}

// refundedRenewalAccess applies the merchant's refund policy to a renewal
// charge its provider reports refunded in full: that payment's access only.
func (h *SubscriptionCollectionHandler) refundedRenewalAccess(ctx context.Context, d *db.DB, in gen.BillingAction, retained intents.CollectedReceipt, params *subscriptions.RenewMembershipParams) error {
	psp := params.Prepared.PSPID
	if params.PaymentPSPID != uuid.Nil {
		psp = params.PaymentPSPID
	}
	payment, err := payments.NewPaymentService(d, h.Clock).GetByPSPTransactionID(db.WithPSPID(ctx, psp), models.Rail(in.Rail), retained.TransactionID())
	if err != nil {
		return err
	}
	revoke, waitForCredit, err := merchantconfig.ProviderRefundRevokes(ctx, d, payment.Amount, payment.Amount)
	if err != nil || !revoke {
		return err
	}
	return entitlements.NewEntitlementService(d, h.Clock).RevokeRefundedPaymentAccess(ctx, payment.ID, entitlements.RefundAccessPolicy{
		WaitForCredit: waitForCredit, ConfirmedCash: true,
	})
}
func (h *SubscriptionCollectionHandler) completeDeclined(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, refusal intents.RecurringDecline) intents.Outcome {
	outcome := intents.TerminalWithEvidence("engine renewal declined", map[string]any{"declined": true, "response_code": refusal.ResponseCode})
	return h.completeDecline(ctx, in, p, refusal.Evidence(), refusal.Reference, refusal.At, outcome)
}

// completeDecline settles a refusal: answer is the rail's code with the
// advice that came with it, declined when it was made (zero: now).
func (h *SubscriptionCollectionHandler) completeDecline(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, answer decline.Evidence, reference string, declined time.Time, outcome intents.Outcome) intents.Outcome {
	answer.Rail = in.Rail
	code := answer.Code
	verdict := decline.ClassifyEvidence(answer)
	if declined.IsZero() {
		declined = h.now()
	}
	recordBreakerVerdict(ctx, h.Breaker, h.DB, in.MerchantID, p.Instrument.PSPID, consumeActionProbeToken(in.ID), verdict)

	var nextHop *subscriptionFailoverNext
	var nextActionID uuid.UUID
	out := h.completionWithFollowUp(ctx, in, p, outcome, func(ctx context.Context, d *db.DB, sub *models.Subscription, current gen.BillingAction) error {
		if !sub.CancelAtPeriodEnd && (sub.Status == models.StatusActive || sub.Status == models.StatusPastDue) && sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.Equal(p.PreviousPeriodEnd) {
			if cand, err := h.prepareSubscriptionFailoverHop(ctx, d, sub, current, p, &verdict); err != nil {
				return err
			} else if cand != nil {
				nextHop = cand
				groupID := cand.groupID
				return recordEngineAttempt(ctx, d, current, p, payments.Attempt{
					Answer:               answer,
					TransactionID:        reference,
					FailoverGroupID:      &groupID,
					OutcomeCertainty:     billing.AttemptCertaintyDefinitive,
					IntermediateFailover: true,
				}, declined)
			}
		}
		if err := recordEngineAttempt(ctx, d, current, p, payments.Attempt{
			Answer:           answer,
			TransactionID:    reference,
			OutcomeCertainty: billing.AttemptCertaintyDefinitive,
		}, declined); err != nil {
			return err
		}
		if in.Rail == "nmi" {
			switch code {
			case "410", "411", "440", "441", "460":
				// NMI refused our account (410, 411) or our request (440, 441, 460),
				// never the card: the renewal is held, not dunned, and sent again
				// after a backoff.
				if err := h.renewalInvoiceUnpaid(ctx, d, in, p, billing.DeclineReason("try_again_later").Failure()); err != nil {
					return err
				}
				var retryAt *time.Time
				if p.Initiator != charge.InitiatorCustomer {
					sends := int32(min(max(p.Attempt, 0), 31)) + 1 // #nosec G115 -- clamped to 1..32
					at := declined.Add(intents.MerchantRefusalBackoff.Delay(sends))
					retryAt = &at
				}
				restore := intents.EvidenceString(current, unresolvedRenewalGraceKey) != ""
				return h.lifecycle(d).HoldRefusedRenewal(ctx, d, sub, p.PreviousPeriodEnd, retryAt, restore)
			}
		}
		reason := string(verdict.Reason)
		failure := verdict.Reason.Failure()
		if in.Rail == "stripe" && code == "canceled" {
			failure = billing.DeclineReason("authentication_required").Failure()
		}
		// The invoice is open again before the subscription's dunning runs, so
		// a subscription that ends voids it.
		if err := h.renewalInvoiceUnpaid(ctx, d, in, p, failure); err != nil {
			return err
		}
		c, _, err := subscriptions.LockCase(ctx, d, sub)
		if err != nil {
			return err
		}
		failures := c.Declines
		if !sub.CancelAtPeriodEnd && (sub.Status == models.StatusActive || sub.Status == models.StatusPastDue) && sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.Equal(p.PreviousPeriodEnd) && failures == p.FailureCount {
			action := verdict.Action
			if in.Rail == "stripe" && code == "canceled" {
				action = decline.FixPaymentMethod
			}
			certainty := ""
			if action == decline.NonRecoverable {
				certainty = collection.CertaintyNonRetryableDecline
			}
			return h.lifecycle(d).FailMembership(ctx, &subscriptions.FailMembershipParams{Prepared: &p.Renewal, DeclinedMethodRef: p.Instrument.RailMethodRef, Rail: models.Rail(in.Rail), SubscriptionID: &p.Renewal.SubscriptionID, FailureID: in.ID, FailureCode: &code, FailureReason: &reason, Classified: &verdict, Decline: action, AttemptRecorded: true, TerminalCertainty: certainty, RetryAfter: verdict.RetryAfter, DeclinedAt: declined, CustomerAttempt: p.Initiator == charge.InitiatorCustomer})
		}
		return nil
	}, func(ctx context.Context, d *db.DB, sub *models.Subscription, current gen.BillingAction) error {
		if nextHop == nil {
			return nil
		}
		var err error
		nextActionID, err = h.enqueueSubscriptionFailoverHop(ctx, d, sub, current, p, nextHop)
		return err
	})
	if nextHop != nil && nextActionID != uuid.Nil {
		rememberActionProbeToken(nextActionID, nextHop.cand.ProbeToken)
		if len(nextHop.skipped) > 0 {
			recordFailoverSkippedEvidence(ctx, h.DB, nextActionID, nextHop.skipped)
		}
	} else if nextHop != nil && nextHop.cand.ProbeToken != 0 && h.Breaker != nil {
		h.Breaker.ReleaseProbe(in.MerchantID, nextHop.cand.PSPID, nextHop.cand.ProbeToken)
	}
	return out
}
func (h *SubscriptionCollectionHandler) completeInvalidEngineRenewal(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, err error) intents.Outcome {
	code := "instrument_changed"
	switch {
	case errors.Is(err, errUnsentRenewalRetryExpired):
		code = intents.NonexecutionRenewalExpired
	case errors.Is(err, intents.ErrDuplicateSiblingActive):
		code = "not_executed"
	}
	return h.completeNotExecuted(ctx, in, p, code, err.Error())
}

func (h *SubscriptionCollectionHandler) completeNotExecuted(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, code, reason string, proof ...intents.CollectionNonexecutionProof) intents.Outcome {
	if len(proof) > 1 {
		return intents.Ambiguous("invalid engine nonexecution capability")
	}
	if len(proof) == 1 {
		if err := intents.NewStore(h.DB).RetainCollectionNonexecution(ctx, in, proof[0], code, reason); err != nil {
			return intents.Ambiguous(err.Error())
		}
	}
	if code == "not_dispatched" {
		recordBreakerFailure(ctx, h.Breaker, h.DB, in.MerchantID, p.Instrument.PSPID, consumeActionProbeToken(in.ID), false)
	} else {
		if tok := consumeActionProbeToken(in.ID); tok != 0 && h.Breaker != nil {
			h.Breaker.ReleaseProbe(in.MerchantID, p.Instrument.PSPID, tok)
		}
	}
	outcome := intents.TerminalWithEvidence(reason, map[string]any{"not_executed": true, "declined": false, "not_executed_code": code})
	var nextHop *subscriptionFailoverNext
	var nextActionID uuid.UUID
	out := h.completionWithFollowUp(ctx, in, p, outcome, func(ctx context.Context, d *db.DB, sub *models.Subscription, current gen.BillingAction) error {
		if code == "not_dispatched" && !sub.CancelAtPeriodEnd && (sub.Status == models.StatusActive || sub.Status == models.StatusPastDue) && sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.Equal(p.PreviousPeriodEnd) {
			if cand, err := h.prepareSubscriptionFailoverHop(ctx, d, sub, current, p, nil); err != nil {
				return err
			} else if cand != nil {
				nextHop = cand
				return nil
			}
		}
		if intents.EvidenceString(current, unresolvedRenewalGraceKey) != "" && sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.Equal(p.PreviousPeriodEnd) {
			if err := h.lifecycle(d).SetSubmittedRenewalGrace(ctx, d, sub, false); err != nil {
				return err
			}
		}
		if err := h.renewalInvoiceUnpaid(ctx, d, in, p, billing.DeclineReason("try_again_later").Failure()); err != nil {
			return err
		}
		if code == intents.NonexecutionRenewalExpired && current.SentAttempt == nil && intents.EvidenceString(current, "submitted_at") == "" {
			return h.stallExpiredRenewalRetry(ctx, d, sub, current, p)
		}
		return nil
	}, func(ctx context.Context, d *db.DB, sub *models.Subscription, current gen.BillingAction) error {
		if nextHop == nil {
			return nil
		}
		var err error
		nextActionID, err = h.enqueueSubscriptionFailoverHop(ctx, d, sub, current, p, nextHop)
		return err
	})
	if nextHop != nil && nextActionID != uuid.Nil {
		rememberActionProbeToken(nextActionID, nextHop.cand.ProbeToken)
		if len(nextHop.skipped) > 0 {
			recordFailoverSkippedEvidence(ctx, h.DB, nextActionID, nextHop.skipped)
		}
	} else if nextHop != nil && nextHop.cand.ProbeToken != 0 && h.Breaker != nil {
		h.Breaker.ReleaseProbe(in.MerchantID, nextHop.cand.PSPID, nextHop.cand.ProbeToken)
	}
	return out
}

type subscriptionFailoverNext struct {
	groupID uuid.UUID
	cand    mitFailoverCandidate
	method  gen.BillingPaymentMethod
	binding custodians.FrozenBinding
	skipped []failoverSkippedPSP
}

func (h *SubscriptionCollectionHandler) prepareSubscriptionFailoverHop(
	ctx context.Context,
	d *db.DB,
	sub *models.Subscription,
	current gen.BillingAction,
	p subscriptions.SubscriptionCollectionPayload,
	verdict *decline.Result,
) (*subscriptionFailoverNext, error) {
	if !p.Instrument.Proxied() || h.Resolver == nil {
		return nil, nil
	}
	fc := loadPaymentFailoverConfig(ctx, d)
	if fc == nil || !fc.Enabled || !fc.AllowMIT || int(current.FailoverHop) >= fc.MaxHops {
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
	ri := RoutingInput{Mode: models.PurchaseSubscription, Price: &models.Price{Currency: p.Renewal.Currency}}
	cands, skipped, err := resolveMITFailoverCandidates(ctx, d, configuration, h.Breaker, h.PSPDisarmed, fc, method, p.Instrument.Mandate, charge.AgreementRecurring, ri, tried)
	if err != nil || len(cands) == 0 {
		return nil, err
	}
	deploymentURL := ""
	if cfg := h.Resolver.effectiveConfig(); cfg != nil {
		deploymentURL = cfg.HyperSwitch.APIBaseURL
	}
	for i, cand := range cands {
		binding, bindErr := engineCollectionBinding(ctx, h.Resolver.custodiansRegistry(), q, configuration, method, cand.PSPID, deploymentURL)
		if bindErr != nil {
			if cand.ProbeToken != 0 && h.Breaker != nil {
				h.Breaker.ReleaseProbe(current.MerchantID, cand.PSPID, cand.ProbeToken)
			}
			continue
		}
		for j := i + 1; j < len(cands); j++ {
			if cands[j].ProbeToken != 0 && h.Breaker != nil {
				h.Breaker.ReleaseProbe(current.MerchantID, cands[j].PSPID, cands[j].ProbeToken)
			}
		}
		groupID := current.ID
		if current.FailoverGroupID != nil && *current.FailoverGroupID != uuid.Nil {
			groupID = *current.FailoverGroupID
		}
		return &subscriptionFailoverNext{
			groupID: groupID,
			cand:    cand,
			method:  method,
			binding: binding,
			skipped: skipped,
		}, nil
	}
	return nil, nil
}

func (h *SubscriptionCollectionHandler) enqueueSubscriptionFailoverHop(
	ctx context.Context,
	d *db.DB,
	sub *models.Subscription,
	prev gen.BillingAction,
	p subscriptions.SubscriptionCollectionPayload,
	next *subscriptionFailoverNext,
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
		return uuid.Nil, errors.New("subscription failover prior key invalid")
	}
	nextHop := lockedPrev.FailoverHop + 1
	nextKey := intents.FailoverHopIdempotencyKey(rootKey, nextHop)

	inst := payments.FreezeInstrument(next.method, next.cand.PSPID)
	inst.Mandate = next.cand.Mandate
	if next.cand.NetworkTransactionID != "" {
		inst.NetworkTransactionID = next.cand.NetworkTransactionID
	}
	nextPayload := p
	nextPayload.Attempt = p.Attempt + 1
	nextPayload.Instrument = inst
	nextPayload.CustodianBinding = next.binding

	invID := resolveRenewalInvoiceID(ctx, d.Gen(ctx), lockedPrev, p)
	var invIDPtr *uuid.UUID
	if invID != uuid.Nil {
		invIDPtr = &invID
		nextPayload.InvoiceID = invID
	}
	amount := p.ChargeAmount()
	groupID := next.groupID
	prevID := lockedPrev.ID
	actor := ""
	if lockedPrev.Actor != nil {
		actor = *lockedPrev.Actor
	}
	enqueued, err := store.Enqueue(ctx, intents.EnqueueParams{
		MerchantID:           lockedPrev.MerchantID,
		Provider:             next.cand.Rail,
		IntentType:           subscriptions.TypeSubscriptionCollection,
		SubscriptionID:       &sub.ID,
		PriceID:              &p.Renewal.PriceID,
		PaymentMethodID:      &next.method.ID,
		CustomerID:           &p.Renewal.CustomerID,
		InvoiceID:            invIDPtr,
		Amount:               &amount,
		Currency:             p.Renewal.Currency,
		PspID:                next.cand.PSPID,
		CustodianID:          engineCustodianID(next.method),
		Payload:              nextPayload,
		IdempotencyKey:       nextKey,
		NextAttemptAt:        h.now(),
		Origin:               intents.Origin(lockedPrev.Origin),
		Actor:                actor,
		OriginReason:         "accepted engine renewal failover",
		Inline:               p.Initiator == charge.InitiatorCustomer,
		FailoverGroupID:      &groupID,
		FailoverHop:          nextHop,
		FailoverFromActionID: &prevID,
	})
	if err != nil {
		return uuid.Nil, err
	}
	if invID != uuid.Nil {
		q := d.Gen(ctx)
		if n, berr := q.BindActionCollection(ctx, gen.BindActionCollectionParams{
			MerchantID: lockedPrev.MerchantID,
			ID:         enqueued.ID,
			CustomerID: p.Renewal.CustomerID,
			InvoiceID:  &invID,
			Amount:     amount,
			Currency:   p.Renewal.Currency,
			Now:        h.now(),
		}); berr != nil || n != 1 {
			return uuid.Nil, errors.Join(berr, fmt.Errorf("bind failover renewal collection %s", invID))
		}
		if n, aerr := q.AdvanceInvoiceActionCollection(ctx, gen.AdvanceInvoiceActionCollectionParams{
			MerchantID:      lockedPrev.MerchantID,
			ID:              invID,
			OperationID:     enqueued.ID,
			PspID:           next.cand.PSPID,
			PrevOperationID: prevID,
			Now:             h.now(),
		}); aerr != nil || n != 1 {
			return uuid.Nil, errors.Join(aerr, fmt.Errorf("advance failover renewal collection %s", invID))
		}
	}
	return enqueued.ID, nil
}

func (h *SubscriptionCollectionHandler) stallExpiredRenewalRetry(ctx context.Context, d *db.DB, sub *models.Subscription, current gen.BillingAction, p subscriptions.SubscriptionCollectionPayload) error {
	now := h.now()
	if sub.CollectionPolicy != models.CollectionPolicyEngine || sub.Status != models.StatusPastDue || !subscriptions.EngineRenewalDue(sub, now) || !sub.CurrentPeriodEndsAt.Equal(p.PreviousPeriodEnd) {
		return nil
	}
	c, ok, err := subscriptions.LockCase(ctx, d, sub)
	if err != nil || !ok {
		return err
	}
	if c.InvoiceID != p.InvoiceID || c.NextAttemptAt == nil || c.Declines != p.FailureCount {
		return nil
	}
	c.NextAttemptAt = nil
	if err := subscriptions.SaveCase(ctx, d, sub.MerchantID, c, now); err != nil {
		return err
	}
	evidence, _ := json.Marshal(map[string]any{
		"subscription_id": sub.ID, "invoice_id": c.InvoiceID, "operation_id": current.ID,
		"collection_policy": sub.CollectionPolicy, "status": sub.Status, "due_at": p.PreviousPeriodEnd.UTC(),
	})
	const action = "The renewal retry expired before submission. Charge the subscription from now or end it."
	_, err = incidents.Raise(ctx, d.Gen(ctx), incidents.Incident{
		Merchant: sub.MerchantID, Type: incidents.RenewalStalled, Subject: incidents.RenewalExpired, Action: action, Evidence: evidence,
	}, incidents.Item{Key: incidents.RenewalPeriodKey(sub.ID, p.PreviousPeriodEnd), Body: evidence})
	return err
}

var _ intents.Handler = (*SubscriptionCollectionHandler)(nil)
var _ intents.OperatorResolver = (*SubscriptionCollectionHandler)(nil)

// recordEngineAttempt records an engine charge's answer for its rebill cycle
// in the completion transaction.
func recordEngineAttempt(ctx context.Context, d *db.DB, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, a payments.Attempt, at time.Time) error {
	a.MerchantID, a.CustomerID, a.PSPID, a.Rail = in.MerchantID, p.Renewal.CustomerID, p.Instrument.PSPID, in.Rail
	a.Kind, a.Owner, a.At, a.Step = payments.RebillKind(p.Initiator == charge.InitiatorCustomer, p.FailureCount), payments.OwnerEngine, at, "charge"
	a.Amount, a.Currency, a.PaymentMethodID, a.ActionID = p.Renewal.Amount, p.Renewal.Currency, &p.PaymentMethodID, &in.ID
	a.Renewal = &payments.RenewalAttempt{SubscriptionID: p.Renewal.SubscriptionID, DueAt: p.PreviousPeriodEnd}
	// Each try names the renewal invoice its case runs on.
	if invID := resolveRenewalInvoiceID(ctx, d.Gen(ctx), in, p); invID != uuid.Nil {
		a.InvoiceID = &invID
	}
	a.TokenType = payments.DefaultTokenType(in.Rail, p.Instrument.Custodian)
	a.Sent = p.Instrument.Mandate
	if a.FailoverGroupID == nil {
		a.FailoverGroupID = in.FailoverGroupID
	}
	a.AttemptIndex = int(in.FailoverHop)
	return payments.RecordAttempt(ctx, d.Gen(ctx), a)
}

// A restored book may have lost the original operation, while its stable
// obligation is already paid. Verify may recover an exact positive receipt
// without inventing a local submission fence; absence never authorizes a POST.
func (h *SubscriptionCollectionHandler) awaitRecoveredSubmission(ctx context.Context, in gen.BillingAction) intents.Outcome {
	if out, held := h.submissionHeld(ctx, in); held {
		return out
	}
	return intents.Retryable("unsubmitted payment awaits gated execution")
}

// renewalItemsMatchLive verifies that the live subscription_items set and any
// due pending changes still match the renewal obligation fenced into payload.
func renewalItemsMatchLive(live []gen.BillingSubscriptionItem, renewal subscriptions.RenewalTerms) bool {
	if len(live) != len(renewal.Items)+len(renewal.RemovedItemIDs) {
		return false
	}
	removedSet := make(map[uuid.UUID]bool, len(renewal.RemovedItemIDs))
	for _, id := range renewal.RemovedItemIDs {
		removedSet[id] = true
	}
	billedByID := make(map[uuid.UUID]subscriptions.RenewalItemTerms, len(renewal.Items))
	for _, it := range renewal.Items {
		billedByID[it.SubscriptionItemID] = it
	}
	for _, li := range live {
		due := li.PendingEffectiveAt != nil && !li.PendingEffectiveAt.After(renewal.PeriodStart)
		if removedSet[li.ID] {
			if li.IsPrimary || !li.PendingRemove || !due {
				return false
			}
			continue
		}
		want, ok := billedByID[li.ID]
		if !ok {
			return false
		}
		if li.IsPrimary != want.IsPrimary || li.ProductID != want.FromProductID || li.PriceID == nil || *li.PriceID != want.FromPriceID {
			return false
		}
		if !subscriptions.SameQuantity(models.DerefIntPtr(li.Quantity), want.FromQuantity) {
			return false
		}
		if !li.IsPrimary {
			if li.PendingRemove && due {
				return false
			}
			if want.PendingAction == "change" {
				if li.PendingRemove || !due {
					return false
				}
				expectedPrice := want.FromPriceID
				if li.PendingPriceID != nil {
					expectedPrice = *li.PendingPriceID
				}
				if expectedPrice != want.PriceID {
					return false
				}
				if li.PendingQuantity != nil && !subscriptions.SameQuantity(models.DerefIntPtr(li.PendingQuantity), want.Quantity) {
					return false
				}
			} else if due {
				return false
			}
		}
	}
	return true
}
