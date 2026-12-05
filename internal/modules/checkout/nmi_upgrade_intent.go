package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const TypeTierChange = subscriptions.TypeTierChange

type nmiUpgradeSale struct {
	TransactionID string
}

type nmiUpgradeStep struct {
	SubmittedAt time.Time       `json:"submitted_at"`
	Sale        *nmiUpgradeSale `json:"sale,omitempty"`
	Refusal     string          `json:"refusal,omitempty"`
	// RefusalStatus/RefusalCode classify a provider refusal: a card decline
	// is 402 with its failure code, another rejection 400, a refusal the
	// provider attests it never executed 409 with its code.
	RefusalCode   string `json:"refusal_code,omitempty"`
	RefusalStatus int    `json:"refusal_status,omitempty"`
	// Resolution records operator evidence that supplied this step's outcome.
	Resolution map[string]any `json:"resolution,omitempty"`
}

// refuse records a definitive provider refusal of the step.
func (s *nmiUpgradeStep) refuse(err error) {
	s.Refusal, s.RefusalStatus = err.Error(), http.StatusBadRequest
	var cardRefusal *rails.CardRefusal
	if errors.As(err, &cardRefusal) && cardRefusal.ResponseCode >= 200 && cardRefusal.ResponseCode < 300 {
		code := strings.TrimSpace(cardRefusal.Code)
		if code == "" {
			code = fmt.Sprintf("nmi_response_%d", cardRefusal.ResponseCode)
		}
		s.RefusalStatus, s.RefusalCode = http.StatusPaymentRequired, code
	}
}

// refuseUnexecuted records that the provider holds no charge for the step, so
// nothing was charged and the customer may try again.
func (s *nmiUpgradeStep) refuseUnexecuted(code, reason string) {
	s.Refusal, s.RefusalStatus, s.RefusalCode = reason, http.StatusConflict, code
}

const duplicateProrationRefusal = "the payment provider refused the charge as a duplicate of an identical charge just made on this card; nothing was charged, try again in a few minutes"

// ProrationUnresolved is the operation.unsettled subject of submitted
// tier-change charges whose outcome the provider's reads cannot settle. Its
// action names the operator resolve path; it clears when the operation
// completes either way.
const ProrationUnresolved = incidents.OperationProration

// nmiScheduleUpdate is the in-place change of the existing NMI schedule's
// amount. It is a set-to-value operation verified by readback, so retries are
// idempotent and never touch the schedule's next billing date.
type nmiScheduleUpdate struct {
	Attempts  int    `json:"attempts"`
	LastError string `json:"last_error,omitempty"`
	Done      bool   `json:"done,omitempty"`
}

type nmiUpgradeProgress struct {
	Proration *nmiUpgradeStep    `json:"proration,omitempty"`
	Update    *nmiScheduleUpdate `json:"schedule_update,omitempty"`
}

func (p nmiUpgradeProgress) refused() *nmiUpgradeStep {
	if p.Proration != nil && p.Proration.Refusal != "" {
		return p.Proration
	}
	return nil
}

// ProviderUpdateStuck is the operation.unsettled subject of paid tier changes
// that cannot move the NMI schedule to the new amount; it clears once the
// update converges.
const ProviderUpdateStuck = incidents.OperationProviderUpdate

// nmiUpdateStuckAttempts is how many failed schedule updates raise the finding.
const nmiUpdateStuckAttempts = 3

var errNMIScheduleWriteRequired = errors.New("schedule amount update requires gated execution")

// NMITierChangeAdapter runs an in-place tier change of an NMI-billed
// subscription behind intents.TierChangeHandler: the prorated charge (upgrade
// only), then the schedule amount update, then the local commit. Each step
// resumes from recorded progress.
type NMITierChangeAdapter struct{ Purchases *PurchaseService }

func NewNMITierChangeAdapter(s *PurchaseService) *NMITierChangeAdapter {
	return &NMITierChangeAdapter{Purchases: s}
}

var (
	_ intents.TierChangeAdapter = (*NMITierChangeAdapter)(nil)
	_ intents.OperatorResolver  = (*NMITierChangeAdapter)(nil)
)

func (*NMITierChangeAdapter) Rail() string { return string(models.RailNMI) }
func (*NMITierChangeAdapter) Backoff(attempts int32) time.Duration {
	return intents.DefaultBackoff.Delay(attempts)
}
func (*NMITierChangeAdapter) CommitsTerminalOutcome() bool { return true }
func (*NMITierChangeAdapter) PrunePolicy() (bool, bool)    { return true, true }
func (*NMITierChangeAdapter) CheckRelevance(context.Context, gen.BillingProviderIntent) (intents.Relevance, error) {
	return intents.StillRelevant(), nil
}
func (h *NMITierChangeAdapter) Execute(ctx context.Context, in gen.BillingProviderIntent) intents.Outcome {
	return h.advance(ctx, in, true)
}
func (h *NMITierChangeAdapter) Verify(ctx context.Context, in gen.BillingProviderIntent) intents.Outcome {
	return h.advance(ctx, in, false)
}

func (h *NMITierChangeAdapter) advance(ctx context.Context, in gen.BillingProviderIntent, send bool) intents.Outcome {
	if h.Purchases == nil || h.Purchases.Lifecycle == nil {
		return intents.Parked("tier change lifecycle unavailable")
	}
	p, err := subscriptions.DecodeNMIUpgradePayload(in)
	if err != nil {
		return h.terminal(ctx, in, intents.Terminal("invalid tier change payload: "+err.Error()))
	}
	proration, err := moneyutil.NativeToRailMinorExact(p.Currency, p.ProrationAmount)
	if err != nil {
		return h.terminal(ctx, in, intents.Terminal(err.Error()))
	}
	database := h.Purchases.SubscriptionRepo.Database()
	store := intents.NewStore(database)
	current, err := store.Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous("read tier change progress: " + err.Error())
	}
	var progress nmiUpgradeProgress
	if len(current.ResultEvidence) > 0 {
		if err = json.Unmarshal(current.ResultEvidence, &progress); err != nil {
			return intents.Ambiguous("read tier change progress: " + err.Error())
		}
	}
	evidence := func() map[string]any {
		return map[string]any{"proration": progress.Proration, "schedule_update": progress.Update}
	}
	save := func(key string, step any) error {
		wctx, cancel := intents.LedgerWriteContext(ctx)
		defer cancel()
		return store.RecordProgress(wctx, in.ID, map[string]any{key: step})
	}
	receipt, receiptFound, err := intents.LoadCollectedReceipt(current)
	if err != nil {
		return intents.Ambiguous("invalid retained tier change payment: " + err.Error())
	}
	if receiptFound && progress.refused() != nil {
		return intents.Ambiguous("retained paid proration contradicts mutable refusal metadata")
	}
	if step := progress.refused(); step != nil {
		return h.terminal(ctx, in, intents.TerminalWithEvidence(step.Refusal, evidence()))
	}
	if in.PspID == nil || *in.PspID == uuid.Nil {
		return intents.Parked("tier change provider account is unavailable")
	}
	target := rails.PSPTarget{
		MerchantID: billing.MerchantID(in.MerchantID),
		ID:         *in.PspID,
		Rail:       models.Rail(in.Rail),
	}
	checkoutRail, ok := rails.As[rails.CardCheckoutAdapter](h.Purchases.RailsRegistry, target.Rail)
	if !ok {
		return intents.Parked("tier change provider account is unavailable")
	}
	changer, ok := rails.As[rails.SubscriptionChangeAdapter](h.Purchases.RailsRegistry, target.Rail)
	if !ok {
		return intents.Parked("tier change provider account is unavailable")
	}
	if armed, err := checkoutRail.CheckArmed(ctx, target); err != nil {
		return intents.Parked(err.Error())
	} else if !armed {
		return intents.Parked("tier change provider account is unavailable")
	}
	charged := p.ProrationAmount > 0
	if charged && progress.Proration == nil {
		if !send {
			return intents.Retryable("proration has not been submitted; execute under provider write gates")
		}
		if err := checkoutRail.CheckWritable(ctx, target); err != nil {
			if errors.Is(err, rails.ErrProviderReadOnly) {
				return intents.Parked("NMI writes are disabled")
			}
			return intents.Parked(err.Error())
		}
		sub, err := h.Purchases.SubscriptionRepo.GetByID(ctx, p.OldSubscriptionID)
		if err != nil {
			return intents.Parked(err.Error())
		}
		if sub.Status != models.StatusActive || sub.PriceID != p.OldPriceID || sub.PspID != *in.PspID || sub.RailSubscriptionID != p.OldProviderSubscriptionID || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(p.PeriodEnd) {
			return h.terminal(ctx, in, intents.Terminal("subscription changed before the tier change was charged"))
		}
		// The schedule must be one this upgrade can move before its
		// proration is charged: a paid proration it cannot apply strands.
		if refusal, err := h.scheduleMovable(ctx, changer, target, p); err != nil {
			return intents.Retryable("read the schedule before charging the proration: " + err.Error())
		} else if refusal != "" {
			return h.terminal(ctx, in, intents.Terminal(refusal+"; nothing was charged"))
		}
		progress.Proration = &nmiUpgradeStep{SubmittedAt: h.Purchases.now()}
		claimed, err := store.RecordProgressIfAbsent(ctx, in.ID, "proration", progress.Proration)
		if err != nil {
			return intents.Ambiguous("persist proration submission: " + err.Error())
		}
		if !claimed {
			return intents.Ambiguous("proration submission already owned; reconcile receipt")
		}
		chargeCtx := p.Instrument.Cites(charge.InitiatorCustomer, charge.AgreementCardOnFile)
		if err := charge.ValidateContext(chargeCtx); err != nil {
			return intents.Ambiguous("proration flow: " + err.Error())
		}
		sale, callErr := checkoutRail.SubmitCardSale(ctx, target, rails.CardSaleParams{
			CustomerRef:      p.Instrument.RailCustomerRef,
			MethodRef:        p.Instrument.RailMethodRef,
			AmountMinor:      moneyutil.Cents(proration),
			Currency:         p.Currency,
			OrderRef:         in.ID.String(),
			OrderDescription: "Upgrade: " + p.ProductName,
			ChargeContext:    chargeCtx,
		})
		if callErr != nil {
			if errors.Is(callErr, rails.ErrDuplicateTransaction) {
				// NMI's duplicate check refused this unique order unprocessed.
				progress.Proration.refuseUnexecuted(string(billing.CodePaymentDuplicateRefused), duplicateProrationRefusal)
				if err = save("proration", progress.Proration); err != nil {
					return intents.AmbiguousWithEvidence("persist proration refusal: "+err.Error(), evidence())
				}
				return h.terminal(ctx, in, intents.TerminalWithEvidence(progress.Proration.Refusal, evidence()))
			}
			if rails.RequiresVerification(callErr) {
				return intents.Ambiguous("proration submission has no exact receipt: " + callErr.Error())
			}
			progress.Proration.refuse(callErr)
			if err = save("proration", progress.Proration); err != nil {
				return intents.AmbiguousWithEvidence("persist proration refusal: "+err.Error(), evidence())
			}
			var refusal *rails.CardRefusal
			if errors.As(callErr, &refusal) {
				answer := decline.Evidence{Code: strconv.Itoa(refusal.ResponseCode), AVS: refusal.AVS, CVV: refusal.CVV, Text: refusal.ResponseText}
				if err := h.recordProration(ctx, in, p, payments.Attempt{Answer: answer, TransactionID: refusal.TransactionID}); err != nil {
					return intents.AmbiguousWithEvidence("record proration decline: "+err.Error(), evidence())
				}
			}
			return h.terminal(ctx, in, intents.TerminalWithEvidence(callErr.Error(), evidence()))
		}
		if sale.TransactionID == "" {
			return intents.Ambiguous("proration response omitted transaction identity")
		}
		progress.Proration.Sale = &nmiUpgradeSale{TransactionID: sale.TransactionID}
		if err = save("proration", progress.Proration); err != nil {
			return intents.AmbiguousWithEvidence("persist proration receipt: "+err.Error(), evidence())
		}
	}
	if charged && !receiptFound {
		candidate := ""
		if progress.Proration.Sale != nil {
			candidate = progress.Proration.Sale.TransactionID
		}
		receipt, receiptFound, err = intents.ReadNMICollectionReceipt(ctx, in, h.Purchases.RailsRegistry, candidate)
		if err != nil {
			return intents.Ambiguous("tier change proration receipt does not qualify: " + err.Error())
		}
		if !receiptFound {
			return h.absentProration(ctx, in, p, checkoutRail, target, progress.Proration, save, evidence)
		}
		receipt, err = store.RetainCollectedReceipt(ctx, in, receipt)
		if err != nil {
			return intents.Ambiguous("retain tier change proration receipt: " + err.Error())
		}
		progress.Proration.Sale = &nmiUpgradeSale{TransactionID: receipt.TransactionID()}
		if err = save("proration", progress.Proration); err != nil {
			return intents.Ambiguous("persist qualified proration reference: " + err.Error())
		}
	}
	if charged {
		// The charge is a qualified financial fact even when a policy hold or
		// provider outage prevents the separate schedule/access transition.
		if err := h.recordPaidProration(ctx, in, p, receipt); err != nil {
			return intents.Ambiguous("record qualified proration: " + err.Error())
		}
	}
	if progress.Update == nil || !progress.Update.Done {
		if progress.Update == nil {
			progress.Update = &nmiScheduleUpdate{}
		}
		if err := h.pushScheduleAmount(ctx, changer, target, in, p, send); err != nil {
			if errors.Is(err, errNMIScheduleWriteRequired) {
				readOnly := errors.Is(checkoutRail.CheckWritable(ctx, target), rails.ErrProviderReadOnly)
				if blocked, reason := intents.GateExecution(ctx, h.Purchases.Posture, in.MerchantID, intents.ActingOrigin(in)); blocked || readOnly {
					return intents.Parked("NMI schedule write held: " + reason)
				}
				return intents.Retryable(err.Error())
			}
			progress.Update.Attempts++
			progress.Update.LastError = err.Error()
			if serr := save("schedule_update", progress.Update); serr != nil {
				return intents.AmbiguousWithEvidence("persist schedule update attempt: "+serr.Error(), evidence())
			}
			if progress.Update.Attempts >= nmiUpdateStuckAttempts {
				if err := h.raiseUpdateStuck(ctx, in, p, err); err != nil {
					return intents.Retryable("raise schedule update finding: " + err.Error())
				}
			}
			return intents.Retryable("NMI schedule amount update pending: " + err.Error())
		}
		progress.Update.Done, progress.Update.LastError = true, ""
		if err := save("schedule_update", progress.Update); err != nil {
			return intents.AmbiguousWithEvidence("persist schedule update: "+err.Error(), evidence())
		}
	}
	out := evidence()
	out["subscription_id"] = p.OldSubscriptionID.String()
	if p.Downgrade() {
		out["message"] = "Change to " + p.ProductName + " scheduled for the end of the current period"
	} else {
		out["message"] = "Upgraded to " + p.ProductName
	}
	if progress.Proration != nil && progress.Proration.Sale != nil {
		out["transaction_id"] = progress.Proration.Sale.TransactionID
	}
	outcome := intents.Succeeded(out)
	if err = h.finalize(ctx, in, p, outcome); err != nil {
		return intents.Ambiguous("tier change receipts retained; local commit pending: " + err.Error())
	}
	return outcome
}

// scheduleMovable reads the schedule the upgrade moves and answers why it
// could not move it: gone, billing another vault, or past another boundary.
func (h *NMITierChangeAdapter) scheduleMovable(ctx context.Context, changer rails.SubscriptionChangeAdapter, target rails.PSPTarget, p subscriptions.NMIUpgradePayload) (string, error) {
	remote, err := changer.InspectSchedule(ctx, target, p.OldProviderSubscriptionID, p.Currency)
	switch {
	case err != nil:
		return "", err
	case !remote.Found || remote.ID != p.OldProviderSubscriptionID:
		return fmt.Sprintf("schedule %s is not live at NMI", p.OldProviderSubscriptionID), nil
	case remote.CustomerVaultID != "" && remote.CustomerVaultID != p.Instrument.RailCustomerRef:
		return fmt.Sprintf("schedule %s bills another vault", p.OldProviderSubscriptionID), nil
	case !nmiScheduleBoundaryMatches(remote.NextBillingDate, p.PeriodEnd):
		return "provider schedule billing boundary changed before the upgrade", nil
	}
	return "", nil
}

// pushScheduleAmount moves the existing NMI schedule to the accepted recurring
// amount (Direct Post recurring=update_subscription; NMI has no working v5
// update route) and verifies it by readback; the next billing date must not
// move. A custom schedule takes plan_amount (plan_payments preserved, no
// frequency or date). NMI ignores plan_amount on a named-plan schedule, so a
// named plan switches to the target price's linked plan instead. The mode is
// decided from a fresh read of the schedule on every attempt, so an operation
// admitted before a plan was linked converges once the link exists. A
// schedule already at the target is left untouched.
func (h *NMITierChangeAdapter) pushScheduleAmount(ctx context.Context, changer rails.SubscriptionChangeAdapter, target rails.PSPTarget, in gen.BillingProviderIntent, p subscriptions.NMIUpgradePayload, send bool) error {
	cents, err := moneyutil.NativeToRailMinorExact(p.Currency, p.RecurringAmount)
	if err != nil {
		return err
	}
	remote, err := changer.InspectSchedule(ctx, target, p.OldProviderSubscriptionID, p.Currency)
	if err != nil {
		return fmt.Errorf("read schedule: %w", err)
	}
	if !remote.Found || remote.ID != p.OldProviderSubscriptionID {
		return fmt.Errorf("schedule %s is not live at NMI", p.OldProviderSubscriptionID)
	}
	if v := remote.CustomerVaultID; v != "" && v != p.Instrument.RailCustomerRef {
		return fmt.Errorf("schedule %s bills another vault", p.OldProviderSubscriptionID)
	}
	planID := ""
	if remote.NamedPlanID != "" {
		if planID, err = h.targetPlan(ctx, changer, target, p); err != nil {
			return err
		}
	}
	atTarget := func(s rails.ScheduleCheckResult) bool {
		return s.AmountKnown && s.AmountMinor == cents && (planID == "" || s.NamedPlanID == planID)
	}
	if atTarget(remote) {
		return nil
	}
	// Verify may observe an already-applied update, but it never performs one.
	// Recheck the gates at the write boundary after reading the current plan.
	if blocked, _ := intents.GateExecution(ctx, h.Purchases.Posture, in.MerchantID, intents.ActingOrigin(in)); !send || blocked || remote.ReadOnly {
		return errNMIScheduleWriteRequired
	}
	sub, err := h.Purchases.SubscriptionRepo.GetByID(ctx, p.OldSubscriptionID)
	if err != nil {
		return err
	}
	if sub.CollectionPolicy == models.CollectionPolicyEngine || sub.PriceID != p.OldPriceID || sub.PspID != *in.PspID || sub.RailSubscriptionID != p.OldProviderSubscriptionID || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(p.PeriodEnd) || (sub.Status != models.StatusActive && sub.Status != models.StatusPastDue) {
		return errors.New("subscription changed before the accepted schedule update")
	}
	if !nmiScheduleBoundaryMatches(remote.NextBillingDate, p.PeriodEnd) {
		return errors.New("provider schedule billing boundary changed before the accepted update")
	}
	if err := intents.NewStore(h.Purchases.SubscriptionRepo.Database()).RequireClaim(ctx, in.ID); err != nil {
		return err
	}
	if planID != "" {
		if err := changer.UpdateSchedulePlan(ctx, target, p.OldProviderSubscriptionID, planID); err != nil {
			return fmt.Errorf("update schedule plan: %w", err)
		}
	} else {
		paymentsCount := 0
		if remote.PlanPaymentsRaw != "" {
			if paymentsCount, err = strconv.Atoi(remote.PlanPaymentsRaw); err != nil || paymentsCount < 0 {
				return fmt.Errorf("schedule %s has unparseable plan_payments", p.OldProviderSubscriptionID)
			}
		}
		if err := changer.UpdateScheduleAmount(ctx, target, p.OldProviderSubscriptionID, p.Currency, cents, paymentsCount); err != nil {
			return fmt.Errorf("update schedule: %w", err)
		}
	}
	after, err := changer.InspectSchedule(ctx, target, p.OldProviderSubscriptionID, p.Currency)
	if err != nil || !after.Found {
		return fmt.Errorf("verify schedule: %v", err)
	}
	if !atTarget(after) {
		return fmt.Errorf("schedule %s reads amount %s on plan %q after the update", p.OldProviderSubscriptionID, after.AmountRaw, after.NamedPlanID)
	}
	if after.NextBillingDate != remote.NextBillingDate {
		return fmt.Errorf("schedule %s next billing date moved from %s to %s", p.OldProviderSubscriptionID, remote.NextBillingDate, after.NextBillingDate)
	}
	return nil
}

func nmiScheduleBoundaryMatches(raw string, accepted time.Time) bool {
	raw = strings.TrimSpace(raw)
	next, err := timeutil.ParseFirstUTC(raw, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02")
	if err != nil {
		return false
	}
	if len(raw) == len("2006-01-02") {
		return next.Format("2006-01-02") == accepted.UTC().Format("2006-01-02")
	}
	return next.Equal(accepted)
}

// targetPlan is the named plan a named-plan schedule switches to: the plan
// frozen at admission, else (an operation admitted before the price was
// linked) the target price's current link, verified at NMI.
func (h *NMITierChangeAdapter) targetPlan(ctx context.Context, changer rails.SubscriptionChangeAdapter, target rails.PSPTarget, p subscriptions.NMIUpgradePayload) (string, error) {
	price, err := h.Purchases.PriceService.GetByID(ctx, p.PriceID)
	if err != nil {
		return "", fmt.Errorf("load target price: %w", err)
	}
	link := map[string]string{"plan_id": p.TargetPlanID}
	if p.TargetPlanID == "" {
		rt, err := h.Purchases.resolveRailTargetForPSP(ctx, "nmi", p.Instrument.PSPID)
		if err != nil {
			return "", err
		}
		link = pspLinkForTarget(price, rt)
	}
	planID, err := linkedTargetPlan(ctx, changer, target, price, link)
	if err != nil {
		return "", fmt.Errorf("schedule %s is on a named NMI plan and the target price has no linked NMI plan of the same amount and cycle; link one in the catalog", p.OldProviderSubscriptionID)
	}
	return planID, nil
}

// absentProration keeps a submitted charge unresolved without a definitive
// provider outcome. Empty Query history cannot establish non-execution, even
// after the settle delay; a positively observed refused sale can settle it.
func (h *NMITierChangeAdapter) absentProration(ctx context.Context, in gen.BillingProviderIntent, p subscriptions.NMIUpgradePayload, checkoutRail rails.CardCheckoutAdapter, target rails.PSPTarget, step *nmiUpgradeStep, save func(string, any) error, evidence func() map[string]any) intents.Outcome {
	if h.Purchases.now().Before(step.SubmittedAt.Add(intents.LostSubmissionSettle)) {
		return intents.Ambiguous("tier change proration receipt is not yet visible")
	}
	order, err := checkoutRail.ReadOrderAttempts(ctx, target, in.ID.String(), "", 0, "", "", "", false)
	switch {
	case err != nil:
		if err := h.raiseProrationUnresolved(ctx, in, p, "the provider's transaction search failed: "+err.Error()); err != nil {
			return intents.Ambiguous("raise unresolved proration finding: " + err.Error())
		}
		return intents.Ambiguous("tier change proration cannot be read: " + err.Error())
	case order.Transactions == 0:
		if err := h.raiseProrationUnresolved(ctx, in, p, "no outcome is visible; NMI Query does not prove the submitted charge was never executed"); err != nil {
			return intents.Ambiguous("raise unresolved proration finding: " + err.Error())
		}
		return intents.Ambiguous("submitted proration has no visible definitive outcome")
	case order.Declined:
		refusal := &rails.CardRefusal{Rail: "nmi", Message: "sale declined", ResponseCode: order.DeclineCode, Code: decline.NMILocalizationID(order.DeclineCode)}
		step.refuse(refusal)
		if err := h.recordProration(ctx, in, p, payments.Attempt{Answer: decline.Evidence{Code: strconv.Itoa(order.DeclineCode)}, ObservedVia: "pull"}); err != nil {
			return intents.Ambiguous("record proration decline: " + err.Error())
		}
	default:
		if err := h.raiseProrationUnresolved(ctx, in, p, fmt.Sprintf("the provider holds %d transaction(s) under this order but none qualifies as the accepted charge", order.Transactions)); err != nil {
			return intents.Ambiguous("raise unresolved proration finding: " + err.Error())
		}
		return intents.Ambiguous("tier change proration receipt does not qualify")
	}
	// A failed clear must retry before the refusal is persisted.
	if err := h.clearItem(ctx, in.MerchantID, ProrationUnresolved, in.ID.String()); err != nil {
		return intents.Ambiguous("clear unresolved proration finding: " + err.Error())
	}
	if err := save("proration", step); err != nil {
		return intents.AmbiguousWithEvidence("persist proration outcome: "+err.Error(), evidence())
	}
	return h.terminal(ctx, in, intents.TerminalWithEvidence(step.Refusal, evidence()))
}

func (h *NMITierChangeAdapter) clearItem(ctx context.Context, merchantID uuid.UUID, subject, key string) error {
	wctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	_, err := incidents.ClearSubject(wctx, h.Purchases.SubscriptionRepo.Database().Gen(wctx), merchantID, incidents.OperationUnsettled, subject, key)
	return err
}

func (h *NMITierChangeAdapter) raiseProrationUnresolved(ctx context.Context, in gen.BillingProviderIntent, p subscriptions.NMIUpgradePayload, reason string) error {
	raw, _ := json.Marshal(map[string]any{"operation_id": in.ID.String(), "subscription_id": billing.SubscriptionID(p.OldSubscriptionID).String(), "order_id": in.ID.String(), "reason": reason})
	action := fmt.Sprintf("A tier change charge (order %s) cannot be settled from NMI: %s. Nothing further is charged while this stands. Confirm at NMI, then run `openrails intents resolve --intent %s --step proration --receipt <transaction id>` if it was charged. An empty provider lookup cannot establish non-execution.", in.ID, reason, in.ID)
	wctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	_, err := incidents.Raise(wctx, h.Purchases.SubscriptionRepo.Database().Gen(wctx), incidents.Incident{Merchant: in.MerchantID, Type: incidents.OperationUnsettled,
		Subject: ProrationUnresolved, Action: action, Evidence: raw}, incidents.Item{Key: in.ID.String(), Body: raw})
	return err
}

func (h *NMITierChangeAdapter) raiseUpdateStuck(ctx context.Context, in gen.BillingProviderIntent, p subscriptions.NMIUpgradePayload, cause error) error {
	raw, _ := json.Marshal(map[string]any{"operation_id": in.ID.String(), "subscription_id": billing.SubscriptionID(p.OldSubscriptionID).String(),
		"rail_subscription_id": p.OldProviderSubscriptionID, "action": p.Action, "error": cause.Error()})
	action := "A tier change could not move the NMI schedule to its new amount; NMI still bills the previous amount. If the schedule is on a named NMI plan, link the target price to an NMI plan of the same amount and cycle; the operation keeps retrying and completes once NMI accepts the change."
	wctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	_, err := incidents.Raise(wctx, h.Purchases.SubscriptionRepo.Database().Gen(wctx), incidents.Incident{Merchant: in.MerchantID, Type: incidents.OperationUnsettled,
		Subject: ProviderUpdateStuck, Action: action, Evidence: raw}, incidents.Item{Key: p.OldSubscriptionID.String(), Body: raw})
	return err
}

// Resolve accepts exact provider evidence for a submitted proration that has
// no receipt; the verifier then converges through the same path.
func (h *NMITierChangeAdapter) Resolve(ctx context.Context, in gen.BillingProviderIntent, resolution intents.Resolution) (intents.Outcome, error) {
	if h.Purchases == nil || h.Purchases.Lifecycle == nil {
		return intents.Outcome{}, errors.New("tier change lifecycle unavailable")
	}
	if _, err := subscriptions.DecodeNMIUpgradePayload(in); err != nil {
		return intents.Outcome{}, err
	}
	var progress nmiUpgradeProgress
	if len(in.ResultEvidence) > 0 {
		if err := json.Unmarshal(in.ResultEvidence, &progress); err != nil {
			return intents.Outcome{}, err
		}
	}
	if resolution.Step != "proration" {
		return intents.Outcome{}, fmt.Errorf("%w: tier change step must be proration", intents.ErrResolutionInvalid)
	}
	step := progress.Proration
	if step == nil {
		return intents.Outcome{}, intents.RejectResolution("proration step was never submitted")
	}
	if step.Refusal != "" {
		return intents.Outcome{}, intents.RejectResolution("proration step already has an outcome")
	}
	if in.PspID == nil || *in.PspID == uuid.Nil {
		return intents.Outcome{}, intents.RejectResolution("provider account reader is unavailable")
	}
	checkoutRail, ok := rails.As[rails.CardCheckoutAdapter](h.Purchases.RailsRegistry, models.Rail(in.Rail))
	if !ok {
		return intents.Outcome{}, intents.RejectResolution("provider account reader is unavailable")
	}
	target := rails.PSPTarget{MerchantID: billing.MerchantID(in.MerchantID), ID: *in.PspID, Rail: models.Rail(in.Rail)}
	if armed, err := checkoutRail.CheckArmed(ctx, target); err != nil {
		return intents.Outcome{}, fmt.Errorf("resolve nmi client: %w", err)
	} else if !armed {
		return intents.Outcome{}, intents.RejectResolution("provider account reader is unavailable")
	}
	store := intents.NewStore(h.Purchases.SubscriptionRepo.Database())
	if resolution.NotExecuted {
		return intents.Outcome{}, intents.RejectResolution("NMI Query absence cannot prove that a submitted proration was not executed; recover an exact provider outcome")
	}
	receipt, found, err := intents.ReadNMICollectionReceipt(ctx, in, h.Purchases.RailsRegistry, resolution.ProviderReference)
	if err != nil || !found {
		return intents.Outcome{}, intents.RejectResolution("exact tier change proration receipt is unavailable or contradicts accepted terms")
	}
	if _, err = store.RetainCollectedReceipt(ctx, in, receipt); err != nil {
		return intents.Outcome{}, err
	}
	step.Sale = &nmiUpgradeSale{TransactionID: receipt.TransactionID()}
	step.Resolution = resolution.Record(h.Purchases.now())
	if err := store.RecordProgress(ctx, in.ID, map[string]any{"proration": step}); err != nil {
		return intents.Outcome{}, fmt.Errorf("persist resolved proration step: %w", err)
	}
	return h.advance(ctx, in, false), nil
}

// finalize commits the accepted change on the same subscription, keeping its
// period end: an upgrade switches price, product and access now; its qualified
// proration is already recorded. A downgrade schedules the price for the renewal NMI
// already bills at the new amount.
func (h *NMITierChangeAdapter) finalize(ctx context.Context, in gen.BillingProviderIntent, p subscriptions.NMIUpgradePayload, outcome intents.Outcome) error {
	database := h.Purchases.SubscriptionRepo.Database()
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := database.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(txDB).GetByIDForUpdate(ctx, p.OldSubscriptionID)
		if err != nil {
			return err
		}
		completion, err := prepareTierCompletion(ctx, txDB, in, outcome, h.Purchases.now())
		if err != nil {
			return err
		}
		if completion.committed {
			return nil
		}
		change := subscriptions.InPlaceTierChange{SubscriptionID: p.OldSubscriptionID, FromPriceID: p.OldPriceID, PriceID: p.PriceID, ProductID: p.ProductID, RailSubscriptionID: p.OldProviderSubscriptionID, PeriodEnd: p.PeriodEnd, At: p.PeriodStart, AccessDurationHours: p.AccessDurationHours, ProviderAccessDefault: p.ProviderAccessDefault, Downgrade: p.Downgrade()}
		if err := h.Purchases.Lifecycle.ChangeTierInPlaceTx(ctx, txDB, change); err != nil {
			return err
		}
		bill := acceptedNMIChangeBill(in, p, sub.CustomerID, nil)
		result, err := observed.Record(ctx, txDB, bill, h.Purchases.now())
		if err != nil {
			return err
		}
		if err := observed.SeedScheduleCadence(ctx, txDB, result.Invoice.ID, sub.ID, p.PeriodEnd, p.CalendarAnchor, p.RecurringIntervalHours, p.RecurringIntervalMonths, p.RecurringAmount, h.Purchases.now()); err != nil {
			return err
		}
		for subject, key := range map[string]string{ProviderUpdateStuck: p.OldSubscriptionID.String(), ProrationUnresolved: in.ID.String()} {
			if _, err := incidents.ClearSubject(ctx, txDB.Gen(ctx), in.MerchantID, incidents.OperationUnsettled, subject, key); err != nil {
				return err
			}
		}
		if p.Staff != nil && p.Downgrade() {
			if _, err := subscriptions.QueueStaffChangeNotice(ctx, txDB, sub, subscriptions.StaffChangeNotice{Key: in.ID.String(), PriceID: p.PriceID, ProductName: p.ProductName, Currency: p.Currency, NextAmount: p.RecurringAmount, EffectiveAt: p.PeriodEnd}); err != nil {
				return err
			}
		}
		return completion.commit(ctx)
	})
}

// recordPaidProration commits only provider-confirmed money. It grants no new
// tier access and does not depend on the schedule write succeeding first.
func (h *NMITierChangeAdapter) recordPaidProration(ctx context.Context, in gen.BillingProviderIntent, p subscriptions.NMIUpgradePayload, receipt intents.CollectedReceipt) error {
	if err := receipt.Validate(in); err != nil {
		return err
	}
	customer, err := customerIDFromUser(p.UserID)
	if err != nil {
		return err
	}
	payment := &models.Payment{ID: p.NewPaymentID, CustomerID: customer, SubscriptionID: &p.OldSubscriptionID, Rail: models.Rail(in.Rail), PspID: in.PspID, TransactionID: receipt.TransactionID(), Amount: p.ProrationAmount, Currency: p.Currency, OccurredAt: p.PeriodStart, Metadata: map[string]any{"upgrade_intent_id": in.ID.String()}}
	if p.PaymentMethodID != uuid.Nil {
		payment.PaymentMethodID = &p.PaymentMethodID
	}
	database := h.Purchases.SubscriptionRepo.Database()
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := database.NewWithPgxTx(tx)
		if _, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, p.OldSubscriptionID); err != nil {
			return err
		}
		service := payments.NewPaymentService(d, h.Purchases.Clock())
		if in.PspID == nil {
			return errors.New("proration requires its accepted PSP")
		}
		if _, err := observed.Record(ctx, d, acceptedNMIChangeBill(in, p, customer, payment), h.Purchases.now()); err != nil {
			return err
		}
		stored, err := service.GetByID(ctx, payment.ID)
		if err != nil {
			return err
		}
		if stored.CustomerID != customer || stored.SubscriptionID == nil || *stored.SubscriptionID != p.OldSubscriptionID || stored.PspID == nil || *stored.PspID != *in.PspID || stored.Rail != models.RailNMI || stored.TransactionID != receipt.TransactionID() || stored.Amount != p.ProrationAmount || stored.Currency != p.Currency || !stored.IsCharge() || !stored.OccurredAt.Equal(p.PeriodStart) || stored.Metadata["upgrade_intent_id"] != in.ID.String() {
			return errors.New("recorded proration contradicts the accepted tier change")
		}
		if err := recordProrationAttempt(ctx, d, in, p, customer, payments.Attempt{Approved: true, TransactionID: payment.TransactionID, PaymentID: &payment.ID}, h.Purchases.now()); err != nil {
			return err
		}
		if p.Instrument.Mandate != nil {
			return nil
		}
		return payments.RecordStoredMandate(ctx, d.Gen(ctx), payments.StoredMandate{MerchantID: in.MerchantID, CustomerID: customer, PaymentMethodID: p.PaymentMethodID, PSPID: *in.PspID,
			Rail: in.Rail, Lineage: charge.Mandate{InitialTransactionID: payment.TransactionID}, AcceptedAt: h.Purchases.now()})
	})
}

// The accepted operation is the adjustment bill identity; the provider sale
// is its payment. A zero-price downgrade records terms without invented money.
func acceptedNMIChangeBill(in gen.BillingProviderIntent, p subscriptions.NMIUpgradePayload, customer uuid.UUID, payment *models.Payment) observed.Bill {
	var interval *int
	if p.RecurringIntervalHours > 0 {
		interval = &p.RecurringIntervalHours
	}
	return observed.Bill{PSPID: p.Instrument.PSPID, CustomerID: customer, SubscriptionID: &p.OldSubscriptionID,
		Owner: observed.OwnerNMISchedule, Kind: "adjustment", SourceKind: "nmi_proration", SourceKey: in.ID.String(),
		Currency: p.Currency, Total: p.ProrationAmount, PeriodStart: p.PeriodStart, PeriodEnd: p.PeriodEnd,
		ProviderReference: in.ID.String(), Payment: payment, Settled: true, SettlementSource: "cash",
		Lines: []observed.Line{{PriceID: &p.PriceID, ProductID: &p.ProductID, Description: p.ProductName,
			UnitAmount: p.ProrationAmount, Amount: p.ProrationAmount, BillingIntervalHours: interval,
			AccessDurationHours: p.AccessDurationHours, ProviderAccessDefault: p.ProviderAccessDefault}},
	}
}

// nmiUpgradeTierChangeResponse renders an NMI upgrade (tierChangeResponse).
// While unresolved it names the predecessor the operation owns; once
// committed, the successor.
func nmiUpgradeTierChangeResponse(in gen.BillingProviderIntent, priceID billing.PriceID) (*TierChangeResponse, error) {
	var p subscriptions.NMIUpgradePayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return nil, err
	}
	subID := billing.SubscriptionID(p.OldSubscriptionID)
	end := p.PeriodEnd
	action := "upgrade"
	if p.Downgrade() {
		action = "downgrade"
	}
	resp := &TierChangeResponse{
		Effective: effectiveOf(action), PriceID: priceID,
		Rail: billing.Rail(in.Rail), SubscriptionID: &subID,
		Currency: catalog.Currency(p.Currency), AmountDueNow: moneyutil.FormatWire(p.ProrationAmount, p.Currency), NextChargeAmount: moneyutil.FormatWire(p.RecurringAmount, p.Currency), NextChargeDate: &end,
	}
	if p.Downgrade() {
		resp.DelayedStart = &end
	}
	switch in.Status {
	case intents.StatusSucceeded:
		resp.Status = "succeeded"
		if tx := intents.EvidenceString(in, "transaction_id"); tx != "" {
			resp.TransactionID = &tx
		}
		resp.Message = intents.EvidenceString(in, "message")
		return resp, nil
	case intents.StatusFailedTerminal:
		var progress nmiUpgradeProgress
		_ = json.Unmarshal(in.ResultEvidence, &progress)
		if step := progress.refused(); step != nil {
			return nil, tierChangeRefused(in, string(models.RailNMI), step.RefusalStatus, step.RefusalCode)
		}
		return nil, tierChangeRefused(in, string(models.RailNMI), 0, "")
	default:
		return tierChangeProcessing(resp)
	}
}

func (h *NMITierChangeAdapter) terminal(ctx context.Context, in gen.BillingProviderIntent, outcome intents.Outcome) intents.Outcome {
	return commitTierRefusal(ctx, h.Purchases.SubscriptionRepo.Database(), in, outcome, h.Purchases.now())
}

// recordProration records a refused proration charge; an approved one is
// recorded separately from its qualified receipt before the tier changes.
func (h *NMITierChangeAdapter) recordProration(ctx context.Context, in gen.BillingProviderIntent, p subscriptions.NMIUpgradePayload, a payments.Attempt) error {
	customer, err := customerIDFromUser(p.UserID)
	if err != nil {
		return err
	}
	database := h.Purchases.SubscriptionRepo.Database()
	return recordProrationAttempt(ctx, database, in, p, customer, a, h.Purchases.now())
}

func recordProrationAttempt(ctx context.Context, d *db.DB, in gen.BillingProviderIntent, p subscriptions.NMIUpgradePayload, customer uuid.UUID, a payments.Attempt, at time.Time) error {
	a.MerchantID, a.CustomerID, a.PSPID, a.Rail = in.MerchantID, customer, *in.PspID, in.Rail
	a.Kind, a.Owner, a.At, a.Target, a.Step = payments.AttemptKindUpgrade, payments.OwnerNMISchedule, at, p.PriceID.String(), "proration"
	a.Amount, a.Currency, a.TokenType = p.ProrationAmount, p.Currency, charge.TokenTypePSPToken
	a.SubscriptionID, a.PaymentMethodID, a.ProviderIntentID = &p.OldSubscriptionID, &p.PaymentMethodID, &in.ID
	a.Sent = p.Instrument.Mandate
	return payments.RecordAttempt(ctx, d.Gen(ctx), a)
}
