package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// stripeTierChangeReplayWindow bounds idempotent replay to well inside
// Stripe's 24h idempotency-key retention; after it only an exact receipt or
// operator resolution closes the operation.
const stripeTierChangeReplayWindow = 23 * time.Hour

// stripePaymentBehaviorPaidOrRefused is the upgrade's payment_behavior: a
// 2xx means the change applied with its invoice paid, a 402 that nothing
// changed (https://docs.stripe.com/api/subscriptions/update). Stripe's default,
// allow_incomplete, would apply the change with an unpaid invoice.
const stripePaymentBehaviorPaidOrRefused = "error_if_incomplete"

// StripeTierChangePayload freezes the commercial decision before the first
// provider request. Replays never recalculate proration, prices or dates.
type StripeTierChangePayload struct {
	Staff                 *subscriptions.StaffChange `json:"staff,omitempty"`
	AccessDurationHours   *int                       `json:"access_duration_hours"`
	ProviderAccessDefault bool                       `json:"provider_access_default,omitempty"`
	RequestedPrice        string                     `json:"requested_price"`
	UserID                string                     `json:"user_id"`
	SubscriptionID        uuid.UUID                  `json:"subscription_id"`
	StripeSubscriptionID  string                     `json:"stripe_subscription_id"`
	StripeItemID          string                     `json:"stripe_item_id"`
	Action                string                     `json:"action"`
	OldPriceID            uuid.UUID                  `json:"old_price_id"`
	OldStripePriceID      string                     `json:"old_stripe_price_id"`
	PriceID               uuid.UUID                  `json:"price_id"`
	ProductID             uuid.UUID                  `json:"product_id"`
	ProductName           string                     `json:"product_name"`
	StripePriceID         string                     `json:"stripe_price_id"`
	Currency              string                     `json:"currency"`
	RecurringAmount       int64                      `json:"recurring_amount"`
	// AmountDueNow is the local Model B estimate for an upgrade (Stripe
	// finalizes the exact proration) and 0 for a downgrade.
	AmountDueNow       int64  `json:"amount_due_now"`
	ProrationBehavior  string `json:"proration_behavior"`
	BillingCycleAnchor string `json:"billing_cycle_anchor,omitempty"`
	// PaymentBehavior is error_if_incomplete for an upgrade: Stripe either
	// applies the change with its invoice paid or refuses it (402) unchanged.
	PaymentBehavior string `json:"payment_behavior,omitempty"`
	// PeriodStart/PeriodEnd: the fresh period an upgrade opens; the current
	// period a downgrade keeps until the switch.
	PeriodStart           time.Time `json:"period_start"`
	PeriodEnd             time.Time `json:"period_end"`
	BillingCycleDays      *int      `json:"billing_cycle_days,omitempty"`
	BillingIntervalMonths *int      `json:"billing_interval_months,omitempty"`
}

func (p StripeTierChangePayload) validate() error {
	if p.ProviderAccessDefault && p.AccessDurationHours != nil {
		return errors.New("provider-default access contradicts an explicit hourly duration")
	}
	if p.Staff != nil && (strings.TrimSpace(p.Staff.Invoker) == "" || strings.TrimSpace(p.Staff.Reason) == "") {
		return errors.New("invalid staff change identity")
	}
	if p.SubscriptionID == uuid.Nil || p.StripeSubscriptionID == "" || p.OldPriceID == uuid.Nil || p.OldStripePriceID == "" || p.PriceID == uuid.Nil || p.StripePriceID == "" || p.UserID == "" || !p.PeriodEnd.After(p.PeriodStart) {
		return errors.New("incomplete frozen tier change payload")
	}
	switch p.Action {
	case "upgrade":
		if p.StripeItemID == "" {
			return errors.New("frozen upgrade has no subscription item")
		}
		if p.PaymentBehavior != stripePaymentBehaviorPaidOrRefused {
			return fmt.Errorf("frozen upgrade payment behavior %q is not %s", p.PaymentBehavior, stripePaymentBehaviorPaidOrRefused)
		}
	case "downgrade":
	default:
		return fmt.Errorf("unknown tier change action %q", p.Action)
	}
	return nil
}

// stripeTierChangeStep is one provider request: its write-ahead fence, then
// exactly one of a matched receipt or a definitive refusal.
type stripeTierChangeStep struct {
	SubmittedAt   time.Time                      `json:"submitted_at"`
	Subscription  *rails.StripeSubscriptionState `json:"subscription,omitempty"`
	Schedule      *rails.StripeScheduleState     `json:"schedule,omitempty"`
	Refusal       string                         `json:"refusal,omitempty"`
	RefusalCode   string                         `json:"refusal_code,omitempty"`
	RefusalStatus int                            `json:"refusal_status,omitempty"`
	Resolution    map[string]any                 `json:"resolution,omitempty"`
}

func (s *stripeTierChangeStep) settled() bool {
	return s != nil && (s.Subscription != nil || s.Schedule != nil || s.Refusal != "")
}

const (
	stripeStepUpdate   = "update"
	stripeStepSchedule = "schedule"
	stripeStepPhases   = "phases"
)

type stripeTierChangeProgress struct {
	Update   *stripeTierChangeStep `json:"update,omitempty"`
	Schedule *stripeTierChangeStep `json:"schedule,omitempty"`
	Phases   *stripeTierChangeStep `json:"phases,omitempty"`
}

func (p *stripeTierChangeProgress) step(name string) **stripeTierChangeStep {
	switch name {
	case stripeStepUpdate:
		return &p.Update
	case stripeStepSchedule:
		return &p.Schedule
	case stripeStepPhases:
		return &p.Phases
	}
	return nil
}

func (p stripeTierChangeProgress) evidence() map[string]any {
	out := map[string]any{}
	for name, step := range map[string]*stripeTierChangeStep{stripeStepUpdate: p.Update, stripeStepSchedule: p.Schedule, stripeStepPhases: p.Phases} {
		if step != nil {
			out[name] = step
		}
	}
	return out
}

func (p stripeTierChangeProgress) refused() *stripeTierChangeStep {
	for _, step := range []*stripeTierChangeStep{p.Update, p.Schedule, p.Phases} {
		if step != nil && step.Refusal != "" {
			return step
		}
	}
	return nil
}

func decodeStripeTierChange(in gen.BillingAction) (StripeTierChangePayload, stripeTierChangeProgress, error) {
	var p StripeTierChangePayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return p, stripeTierChangeProgress{}, fmt.Errorf("invalid tier change payload: %w", err)
	}
	if err := p.validate(); err != nil {
		return p, stripeTierChangeProgress{}, err
	}
	var progress stripeTierChangeProgress
	if len(in.ResultEvidence) > 0 {
		if err := json.Unmarshal(in.ResultEvidence, &progress); err != nil {
			return p, progress, fmt.Errorf("read tier change receipts: %w", err)
		}
	}
	return p, progress, nil
}

// StripeTierChangeAdapter submits each Stripe step behind a write-ahead
// fence under intents.TierChangeHandler, keeps its exact receipt or definitive
// refusal, replays a lost response only through Stripe's idempotency key inside
// the retention window, and commits the local subscription change only from a
// matched receipt.
type StripeTierChangeAdapter struct{ Collector *Collector }

func NewStripeTierChangeAdapter(s *Collector) *StripeTierChangeAdapter {
	return &StripeTierChangeAdapter{Collector: s}
}

var (
	_ intents.TierChangeAdapter = (*StripeTierChangeAdapter)(nil)
	_ intents.OperatorResolver  = (*StripeTierChangeAdapter)(nil)
	_ intents.UnsentResolver    = (*StripeTierChangeAdapter)(nil)
)

func (*StripeTierChangeAdapter) Rail() string { return string(models.RailStripe) }
func (*StripeTierChangeAdapter) Backoff(attempts int32) time.Duration {
	return intents.DefaultBackoff.Delay(attempts)
}
func (*StripeTierChangeAdapter) CheckRelevance(context.Context, gen.BillingAction) (intents.Relevance, error) {
	return intents.StillRelevant(), nil
}
func (h *StripeTierChangeAdapter) Execute(ctx context.Context, in gen.BillingAction) intents.Outcome {
	return h.advance(ctx, in, true)
}
func (h *StripeTierChangeAdapter) Verify(ctx context.Context, in gen.BillingAction) intents.Outcome {
	return h.advance(ctx, in, false)
}

func (h *StripeTierChangeAdapter) changer(in gen.BillingAction) (rails.StripeSubscriptionChangeAdapter, rails.PSPTarget, error) {
	if h.Collector == nil {
		return nil, rails.PSPTarget{}, errors.New("tier change service unavailable")
	}
	ch, ok := rails.As[rails.StripeSubscriptionChangeAdapter](h.Collector.deps.railsRegistry, models.RailStripe)
	if !ok {
		return nil, rails.PSPTarget{}, errors.New("stripe subscription change adapter is not configured")
	}
	var pspID uuid.UUID
	if in.PspID != nil {
		pspID = *in.PspID
	}
	return ch, rails.PSPTarget{
		MerchantID: billing.MerchantID(in.MerchantID),
		ID:         pspID,
		Rail:       models.RailStripe,
	}, nil
}

func (h *StripeTierChangeAdapter) replayable(step *stripeTierChangeStep) bool {
	return h.Collector.now().Before(step.SubmittedAt.Add(stripeTierChangeReplayWindow))
}

// stripeRefusalIsDefinitive: a parsed 4xx is Stripe rejecting the request
// without executing it, except the idempotency-key-in-use and rate-limit
// answers, which say nothing about the original request.
func stripeRefusalIsDefinitive(err error) (*rails.CardRefusal, bool) {
	var apiErr *rails.CardRefusal
	if !errors.As(err, &apiErr) || apiErr.StatusCode < 400 || apiErr.StatusCode >= 500 {
		return nil, false
	}
	return apiErr, apiErr.StatusCode != http.StatusConflict && apiErr.StatusCode != http.StatusTooManyRequests
}

type stripeStepRun struct {
	ctx      context.Context
	in       gen.BillingAction
	p        StripeTierChangePayload
	progress *stripeTierChangeProgress
	store    *intents.Store
	changer  rails.StripeSubscriptionChangeAdapter
	target   rails.PSPTarget
	send     bool
}

func (r *stripeStepRun) getSubscriptionState(id string) (rails.StripeSubscriptionState, bool, error) {
	state, err := r.changer.GetSubscriptionState(r.ctx, r.target, id)
	if errors.Is(err, rails.ErrNotFound) {
		return rails.StripeSubscriptionState{}, false, nil
	}
	if err != nil {
		return rails.StripeSubscriptionState{}, false, err
	}
	return state, true, nil
}

func (r *stripeStepRun) getScheduleState(id string) (rails.StripeScheduleState, bool, error) {
	state, err := r.changer.GetScheduleState(r.ctx, r.target, id)
	if errors.Is(err, rails.ErrNotFound) {
		return rails.StripeScheduleState{}, false, nil
	}
	if err != nil {
		return rails.StripeScheduleState{}, false, err
	}
	return state, true, nil
}

func (r *stripeStepRun) save(name string, step *stripeTierChangeStep) error {
	return r.store.RecordProgress(r.ctx, r.in.ID, map[string]any{name: step})
}

func (*StripeTierChangeAdapter) CommitsTerminalOutcome() bool { return true }
func (*StripeTierChangeAdapter) PrunePolicy() (bool, bool)    { return true, true }

func (h *StripeTierChangeAdapter) advance(ctx context.Context, in gen.BillingAction, send bool) intents.Outcome {
	if h.Collector == nil || h.Collector.deps.subscriptions == nil {
		return intents.Parked("tier change service unavailable")
	}
	p, _, err := decodeStripeTierChange(in)
	if err != nil {
		return commitTierRefusal(ctx, h.Collector.deps.db, in, intents.Terminal(err.Error()), h.Collector.now())
	}
	store := intents.NewStore(h.Collector.deps.db)
	// Always reload progress: a preceding submission may have committed its
	// receipt immediately before this lease was reclaimed.
	current, err := store.Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous("read tier change progress: " + err.Error())
	}
	_, progress, err := decodeStripeTierChange(current)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	changer, target, err := h.changer(in)
	if err != nil {
		return intents.Parked(err.Error())
	}
	run := &stripeStepRun{ctx: ctx, in: in, p: p, progress: &progress, store: store, changer: changer, target: target, send: send}
	if step := progress.refused(); step != nil {
		return h.refusedOutcome(ctx, in, progress, step)
	}
	if p.Action == "downgrade" {
		return h.advanceDowngrade(run)
	}
	return h.advanceUpgrade(run)
}

func (h *StripeTierChangeAdapter) refusedOutcome(ctx context.Context, in gen.BillingAction, progress stripeTierChangeProgress, step *stripeTierChangeStep) intents.Outcome {
	reason := "stripe refused the tier change: " + step.Refusal
	if step.Resolution != nil {
		reason = "tier change closed by operator: " + step.Refusal
	}
	if progress.Schedule != nil && progress.Schedule.Schedule != nil && step == progress.Phases {
		reason += " (schedule " + progress.Schedule.Schedule.ID + " keeps the current price and releases at period end)"
	}
	return commitTierRefusal(ctx, h.Collector.deps.db, in, intents.TerminalWithEvidence(reason, progress.evidence()), h.Collector.now())
}

// fence records the step's submission marker; false means another executor
// owns the submission and this attempt must reconcile instead of sending.
func (h *StripeTierChangeAdapter) fence(r *stripeStepRun, name string) (*stripeTierChangeStep, intents.Outcome, bool) {
	step := &stripeTierChangeStep{SubmittedAt: h.Collector.now()}
	claimed, err := r.store.RecordProgressIfAbsent(r.ctx, r.in.ID, name, step)
	if err != nil {
		return nil, intents.Parked("persist " + name + " submission: " + err.Error()), false
	}
	if !claimed {
		return nil, intents.Ambiguous(name + " submission already owned; reconcile receipt"), false
	}
	*r.progress.step(name) = step
	return step, intents.Outcome{}, true
}

// classify persists one submission answer: a definitive refusal terminates,
// a matched object is the receipt, anything else is a possible submission.
func (h *StripeTierChangeAdapter) classify(r *stripeStepRun, name string, step *stripeTierChangeStep, err error, match func() error) (intents.Outcome, bool) {
	if apiErr, definitive := stripeRefusalIsDefinitive(err); definitive {
		step.Refusal, step.RefusalCode, step.RefusalStatus = apiErr.Message, apiErr.Code, apiErr.StatusCode
		if serr := r.save(name, step); serr != nil {
			return intents.Ambiguous("persist " + name + " refusal: " + serr.Error()), false
		}
		return h.refusedOutcome(r.ctx, r.in, *r.progress, step), false
	}
	if err != nil {
		return intents.Ambiguous(name + " outcome unknown: " + err.Error()), false
	}
	if merr := match(); merr != nil {
		// Stripe answered 2xx with an object that is not the frozen outcome:
		// nothing commits from it and nothing is resent.
		return intents.AmbiguousWithEvidence("stripe answered with an object that is not the frozen tier change: "+merr.Error(), map[string]any{"provider_contradiction": merr.Error()}), false
	}
	if serr := r.save(name, step); serr != nil {
		return intents.Ambiguous("persist " + name + " receipt: " + serr.Error()), false
	}
	return intents.Outcome{}, true
}

func (h *StripeTierChangeAdapter) submitUpdate(r *stripeStepRun, step *stripeTierChangeStep) (intents.Outcome, bool) {
	state, err := r.changer.ChangeSubscriptionPrice(r.ctx, r.target, rails.StripePriceChangeParams{
		SubscriptionID: r.p.StripeSubscriptionID, ItemID: r.p.StripeItemID, StripePriceID: r.p.StripePriceID,
		InternalPriceID: r.p.PriceID.String(), Key: r.in.ID.String(),
		ProrationBehavior: r.p.ProrationBehavior, BillingCycleAnchor: r.p.BillingCycleAnchor, PaymentBehavior: r.p.PaymentBehavior,
	})
	return h.classify(r, stripeStepUpdate, step, err, func() error {
		if err := state.MatchesPriceChange(r.p.StripeSubscriptionID, r.in.ID.String(), r.p.StripePriceID, r.p.PriceID.String()); err != nil {
			return err
		}
		step.Subscription = &state
		return nil
	})
}

// reconcile settles a fenced step without a receipt: an exact provider read
// first; then, while Stripe still holds the key, the executor replays the
// identical request; after that only operator resolution.
func (h *StripeTierChangeAdapter) reconcile(r *stripeStepRun, name string, step *stripeTierChangeStep, read func() (bool, error), replay func() (intents.Outcome, bool)) (intents.Outcome, bool) {
	matched, err := read()
	if err != nil {
		return intents.Ambiguous("read " + name + " receipt: " + err.Error()), false
	}
	if matched {
		if serr := r.save(name, step); serr != nil {
			return intents.Ambiguous("persist " + name + " readback: " + serr.Error()), false
		}
		return intents.Outcome{}, true
	}
	if !h.replayable(step) {
		return intents.Ambiguous("stripe idempotency window elapsed for " + name + "; resolve with the exact stripe object or provider-confirmed non-execution"), false
	}
	if !r.send {
		return intents.Retryable("stripe " + name + " replay through provider idempotency key"), false
	}
	return replay()
}

func (h *StripeTierChangeAdapter) advanceUpgrade(r *stripeStepRun) intents.Outcome {
	step := r.progress.Update
	if step == nil {
		if !r.send {
			return intents.Retryable("price change was not submitted; execute under provider write gates")
		}
		if err := h.requireFrozenSubscription(r.ctx, r.p); err != nil {
			return commitTierRefusal(r.ctx, h.Collector.deps.db, r.in, intents.Terminal(err.Error()), h.Collector.now())
		}
		var outcome intents.Outcome
		var ok bool
		if step, outcome, ok = h.fence(r, stripeStepUpdate); !ok {
			return outcome
		}
		if outcome, ok = h.submitUpdate(r, step); !ok {
			return outcome
		}
	}
	if step.Subscription == nil {
		outcome, ok := h.reconcile(r, stripeStepUpdate, step, func() (bool, error) {
			state, found, err := r.getSubscriptionState(r.p.StripeSubscriptionID)
			if err != nil || !found || state.MatchesPriceChange(r.p.StripeSubscriptionID, r.in.ID.String(), r.p.StripePriceID, r.p.PriceID.String()) != nil {
				return false, err
			}
			step.Subscription = &state
			return true, nil
		}, func() (intents.Outcome, bool) { return h.submitUpdate(r, step) })
		if !ok {
			return outcome
		}
	}
	outcome := intents.Succeeded(h.result(r.p, *r.progress))
	if err := h.finalizeUpgrade(r.ctx, r.in, r.p, *step.Subscription, outcome); err != nil {
		return intents.AmbiguousWithEvidence("price change receipt retained; local commit pending: "+err.Error(), r.progress.evidence())
	}
	return outcome
}

func (h *StripeTierChangeAdapter) submitSchedule(r *stripeStepRun, step *stripeTierChangeStep) (intents.Outcome, bool) {
	state, err := r.changer.CreateScheduleFromSubscription(r.ctx, r.target, r.p.StripeSubscriptionID, r.in.ID.String())
	return h.classify(r, stripeStepSchedule, step, err, func() error {
		if err := state.MatchesCreation(r.p.StripeSubscriptionID, r.p.OldStripePriceID); err != nil {
			return err
		}
		step.Schedule = &state
		return nil
	})
}

// currentPhase is the phase Stripe copied from the subscription at schedule
// creation, completed from the frozen period where the receipt omits it.
func currentPhase(created *rails.StripeScheduleState, p StripeTierChangePayload) rails.StripeSchedulePhase {
	phase := rails.StripeSchedulePhase{PriceID: p.OldStripePriceID, StartDate: p.PeriodStart.Unix(), EndDate: p.PeriodEnd.Unix(), Quantity: 1}
	if created != nil && len(created.Phases) > 0 {
		first := created.Phases[0]
		if first.StartDate > 0 {
			phase.StartDate = first.StartDate
		}
		if first.EndDate > 0 {
			phase.EndDate = first.EndDate
		}
		if first.Quantity > 0 {
			phase.Quantity = first.Quantity
		}
	}
	return phase
}

func (h *StripeTierChangeAdapter) submitPhases(r *stripeStepRun, step *stripeTierChangeStep) (intents.Outcome, bool) {
	created := r.progress.Schedule.Schedule
	phase := currentPhase(created, r.p)
	state, err := r.changer.SetSchedulePhases(r.ctx, r.target, rails.StripeSchedulePhasesParams{
		ScheduleID: created.ID, Key: r.in.ID.String(), Current: phase, NewPriceID: r.p.StripePriceID,
		BillingCycleDays: r.p.BillingCycleDays, BillingIntervalMonths: r.p.BillingIntervalMonths,
	})
	return h.classify(r, stripeStepPhases, step, err, func() error {
		if err := state.MatchesPhases(r.p.StripeSubscriptionID, r.in.ID.String(), r.p.OldStripePriceID, r.p.StripePriceID, phase.EndDate); err != nil {
			return err
		}
		step.Schedule = &state
		return nil
	})
}

func (h *StripeTierChangeAdapter) advanceDowngrade(r *stripeStepRun) intents.Outcome {
	step := r.progress.Schedule
	if step == nil {
		if !r.send {
			return intents.Retryable("schedule was not submitted; execute under provider write gates")
		}
		if err := h.requireFrozenSubscription(r.ctx, r.p); err != nil {
			return commitTierRefusal(r.ctx, h.Collector.deps.db, r.in, intents.Terminal(err.Error()), h.Collector.now())
		}
		var outcome intents.Outcome
		var ok bool
		if step, outcome, ok = h.fence(r, stripeStepSchedule); !ok {
			return outcome
		}
		if outcome, ok = h.submitSchedule(r, step); !ok {
			return outcome
		}
	}
	if step.Schedule == nil {
		// A schedule attached to the subscription is not read as this
		// operation's: only the idempotent replay or an operator names it.
		outcome, ok := h.reconcile(r, stripeStepSchedule, step, func() (bool, error) { return false, nil },
			func() (intents.Outcome, bool) { return h.submitSchedule(r, step) })
		if !ok {
			return outcome
		}
	}
	phases := r.progress.Phases
	if phases == nil {
		if !r.send {
			return intents.Retryable("schedule created; phases have not been submitted")
		}
		var outcome intents.Outcome
		var ok bool
		if phases, outcome, ok = h.fence(r, stripeStepPhases); !ok {
			return outcome
		}
		if outcome, ok = h.submitPhases(r, phases); !ok {
			return outcome
		}
	}
	if phases.Schedule == nil {
		outcome, ok := h.reconcile(r, stripeStepPhases, phases, func() (bool, error) {
			state, found, err := r.getScheduleState(step.Schedule.ID)
			if err != nil || !found || state.MatchesPhases(r.p.StripeSubscriptionID, r.in.ID.String(), r.p.OldStripePriceID, r.p.StripePriceID, currentPhase(step.Schedule, r.p).EndDate) != nil {
				return false, err
			}
			phases.Schedule = &state
			return true, nil
		}, func() (intents.Outcome, bool) { return h.submitPhases(r, phases) })
		if !ok {
			return outcome
		}
	}
	outcome := intents.Succeeded(h.result(r.p, *r.progress))
	if err := h.finalizeDowngrade(r.ctx, r.in, r.p, outcome); err != nil {
		return intents.AmbiguousWithEvidence("schedule receipt retained; local commit pending: "+err.Error(), r.progress.evidence())
	}
	return outcome
}

// requireFrozenSubscription refuses the first submission when the local
// subscription no longer matches the frozen predecessor.
func (h *StripeTierChangeAdapter) requireFrozenSubscription(ctx context.Context, p StripeTierChangePayload) error {
	sub, err := h.Collector.deps.subscriptions.GetByID(ctx, p.SubscriptionID)
	if err != nil {
		return fmt.Errorf("load subscription before submission: %w", err)
	}
	if (sub.Status != models.StatusActive && sub.Status != models.StatusPastDue) || sub.PriceID != p.OldPriceID || sub.RailSubscriptionID != p.StripeSubscriptionID {
		return errors.New("subscription changed before submission")
	}
	if sub.Pending != nil {
		return errors.New("subscription changed before submission")
	}
	return nil
}

// finalizeUpgrade commits the upgrade from its matched receipt. The period is
// the one Stripe opened (billing_cycle_anchor=now is Stripe's clock at
// execution), never the enqueue-time estimate. The webhook converger may
// have mirrored the same Stripe subscription first: a subscription already on
// the target price is complete, and only a period older than the receipt's
// is brought up to it.
func (h *StripeTierChangeAdapter) finalizeUpgrade(ctx context.Context, in gen.BillingAction, p StripeTierChangePayload, receipt rails.StripeSubscriptionState, outcome intents.Outcome) error {
	start, end, ok := receipt.Period()
	if !ok {
		return fmt.Errorf("price change receipt for %s carries no billing period", receipt.ID)
	}
	database := h.Collector.deps.db
	now := h.Collector.now()
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		bound := database.NewWithPgxTx(tx)
		repo := subscriptions.NewSubscriptionRepo(bound)
		sub, err := repo.GetByIDForUpdate(ctx, p.SubscriptionID)
		if err != nil {
			return err
		}
		completion, err := prepareTierCompletion(ctx, bound, in, outcome, now)
		if err != nil {
			return err
		}
		if completion.committed {
			return nil
		}

		if in.PspID == nil || sub.PspID != *in.PspID || sub.CustomerID.String() != p.UserID || sub.RailSubscriptionID != p.StripeSubscriptionID {
			return fmt.Errorf("subscription %s no longer references stripe subscription %s", sub.ID, p.StripeSubscriptionID)
		}
		switch sub.PriceID {
		case p.PriceID:
			if sub.CurrentPeriodEndsAt != nil && !sub.CurrentPeriodEndsAt.Before(end) {
				return completion.commit(ctx)
			}
		case p.OldPriceID:
			if err := subscriptions.ProviderMovedPrice(ctx, bound, sub, p.PriceID, now); err != nil {
				return err
			}
			sub.PriceID, sub.ProductID = p.PriceID, p.ProductID
		default:
			return fmt.Errorf("subscription %s is on price %s, neither the frozen predecessor %s nor the target %s", sub.ID, sub.PriceID, p.OldPriceID, p.PriceID)
		}
		q := bound.Gen(ctx)
		by := subscriptionlog.By(ctx, "tier_change_paid")
		factAt := now.UTC()
		if facts, ferr := q.ListSubscriptionFactsBySubscriptionIDs(ctx, gen.ListSubscriptionFactsBySubscriptionIDsParams{
			MerchantID:      sub.MerchantID,
			SubscriptionIds: []uuid.UUID{sub.ID},
		}); ferr == nil {
			for i := range facts {
				if facts[i].FactType == subscriptionlog.FactProviderTermsObserved {
					continue
				}
				if !facts[i].EffectiveAt.UTC().Before(factAt) {
					factAt = facts[i].EffectiveAt.UTC().Add(time.Microsecond)
				}
			}
		}
		priceID := p.PriceID
		productID := p.ProductID
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactPlanChanged,
			EffectiveAt:    factAt,
			ObservedAt:     now.UTC(),
			DedupeKey:      "stripe_tier_change_paid:" + in.ID.String() + ":" + uuidutil.NewV7().String(),
			Source:         "provider",
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			PriceID:        &priceID,
			ProductID:      &productID,
			Payload: map[string]any{
				"price_id":                         p.PriceID,
				"product_id":                       p.ProductID,
				"access_duration_hours_snapshot":   p.AccessDurationHours,
				"provider_access_default_snapshot": p.ProviderAccessDefault,
				"period_start":                     start.UTC(),
				"period_end":                       end.UTC(),
			},
		}); err != nil {
			return err
		}
		reprojNow := now.UTC()
		if factAt.After(reprojNow) {
			reprojNow = factAt
		}
		if _, err := subscriptions.ReprojectEngine(ctx, bound, sub, reprojNow, by, subscriptionlog.WithSkipVerification()); err != nil {
			return err
		}
		return completion.commit(ctx)
	})
}

func (h *StripeTierChangeAdapter) finalizeDowngrade(ctx context.Context, in gen.BillingAction, p StripeTierChangePayload, outcome intents.Outcome) error {
	database := h.Collector.deps.db
	now := h.Collector.now()
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		bound := database.NewWithPgxTx(tx)
		repo := subscriptions.NewSubscriptionRepo(bound)
		sub, err := repo.GetByIDForUpdate(ctx, p.SubscriptionID)
		if err != nil {
			return err
		}
		completion, err := prepareTierCompletion(ctx, bound, in, outcome, now)
		if err != nil {
			return err
		}
		if completion.committed {
			return nil
		}

		if in.PspID == nil || sub.PspID != *in.PspID || sub.CustomerID.String() != p.UserID || sub.RailSubscriptionID != p.StripeSubscriptionID {
			return errors.New("subscription no longer names accepted tier target")
		}
		commit := func() error {
			if p.Staff != nil {
				if _, err := subscriptions.QueueStaffChangeNotice(ctx, bound, sub, subscriptions.StaffChangeNotice{Key: in.ID.String(), PriceID: p.PriceID, ProductName: p.ProductName, Currency: p.Currency, NextAmount: p.RecurringAmount, EffectiveAt: p.PeriodEnd}); err != nil {
					return err
				}
			}
			return completion.commit(ctx)
		}
		if pending := sub.Pending; pending != nil {
			if pending.PriceID == p.PriceID {
				return commit()
			}
			return fmt.Errorf("subscription %s already schedules price %s", sub.ID, pending.PriceID)
		}
		if sub.PriceID != p.OldPriceID {
			return fmt.Errorf("subscription %s is on price %s, not the frozen predecessor %s", sub.ID, sub.PriceID, p.OldPriceID)
		}
		if err := subscriptions.RecordProviderChange(ctx, bound, sub, p.PriceID, now); err != nil {
			return err
		}
		return commit()
	})
}

func (h *StripeTierChangeAdapter) result(p StripeTierChangePayload, progress stripeTierChangeProgress) map[string]any {
	out := progress.evidence()
	out["subscription_id"] = p.SubscriptionID.String()
	if progress.Update != nil && progress.Update.Subscription != nil && progress.Update.Subscription.LatestInvoiceID != "" {
		out["transaction_id"] = progress.Update.Subscription.LatestInvoiceID
	}
	return out
}

// Resolve accepts exact provider evidence for one submitted step that has no
// receipt, or provider-confirmed non-execution of it. A receipt is read back
// by its exact id and must match the frozen operation; non-execution is
// refused while the provider shows the step's effect.
func (h *StripeTierChangeAdapter) Resolve(ctx context.Context, in gen.BillingAction, resolution intents.Resolution) (intents.Outcome, error) {
	if h.Collector == nil || h.Collector.deps.subscriptions == nil {
		return intents.Outcome{}, errors.New("tier change service unavailable")
	}
	p, progress, err := decodeStripeTierChange(in)
	if err != nil {
		return intents.Outcome{}, err
	}
	name := resolution.Step
	if name == "" {
		switch {
		case p.Action == "upgrade":
			name = stripeStepUpdate
		case progress.Phases != nil:
			name = stripeStepPhases
		default:
			name = stripeStepSchedule
		}
	}
	slot := progress.step(name)
	if slot == nil || (p.Action == "upgrade") != (name == stripeStepUpdate) {
		expected := "schedule or phases"
		if p.Action == "upgrade" {
			expected = stripeStepUpdate
		}
		return intents.Outcome{}, fmt.Errorf("%w: %s step must be %s", intents.ErrResolutionInvalid, p.Action, expected)
	}
	step := *slot
	if step == nil {
		return intents.Outcome{}, intents.RejectResolution("%s step was never submitted", name)
	}
	if step.settled() {
		return intents.Outcome{}, intents.RejectResolution("%s step already has an outcome", name)
	}
	changer, target, err := h.changer(in)
	if err != nil {
		return intents.Outcome{}, err
	}
	getSub := func(id string) (rails.StripeSubscriptionState, bool, error) {
		state, err := changer.GetSubscriptionState(ctx, target, id)
		if errors.Is(err, rails.ErrNotFound) {
			return rails.StripeSubscriptionState{}, false, nil
		}
		if err != nil {
			return rails.StripeSubscriptionState{}, false, err
		}
		return state, true, nil
	}
	getSched := func(id string) (rails.StripeScheduleState, bool, error) {
		state, err := changer.GetScheduleState(ctx, target, id)
		if errors.Is(err, rails.ErrNotFound) {
			return rails.StripeScheduleState{}, false, nil
		}
		if err != nil {
			return rails.StripeScheduleState{}, false, err
		}
		return state, true, nil
	}
	ref := resolution.ProviderReference
	switch {
	case name == stripeStepUpdate && resolution.NotExecuted:
		state, found, err := getSub(p.StripeSubscriptionID)
		if err != nil {
			return intents.Outcome{}, fmt.Errorf("read stripe subscription: %w", err)
		}
		if found && state.MatchesPriceChange(p.StripeSubscriptionID, in.ID.String(), p.StripePriceID, p.PriceID.String()) == nil {
			return intents.Outcome{}, intents.RejectResolution("provider shows the price change on subscription %s", p.StripeSubscriptionID)
		}
		step.Refusal = "provider confirmed the price change was not executed"
	case name == stripeStepUpdate:
		if ref != p.StripeSubscriptionID {
			return intents.Outcome{}, intents.RejectResolution("receipt %s is not the frozen subscription %s", ref, p.StripeSubscriptionID)
		}
		state, found, err := getSub(ref)
		if err != nil {
			return intents.Outcome{}, fmt.Errorf("read stripe subscription: %w", err)
		}
		if !found {
			return intents.Outcome{}, intents.RejectResolution("subscription %s does not exist at stripe", ref)
		}
		if err := state.MatchesPriceChange(p.StripeSubscriptionID, in.ID.String(), p.StripePriceID, p.PriceID.String()); err != nil {
			return intents.Outcome{}, intents.RejectResolution("%v", err)
		}
		step.Subscription = &state
	case name == stripeStepSchedule && resolution.NotExecuted:
		state, found, err := getSub(p.StripeSubscriptionID)
		if err != nil {
			return intents.Outcome{}, fmt.Errorf("read stripe subscription: %w", err)
		}
		if found && state.ScheduleID != "" {
			return intents.Outcome{}, intents.RejectResolution("subscription %s carries schedule %s; name it with --receipt or release it at stripe first", p.StripeSubscriptionID, state.ScheduleID)
		}
		step.Refusal = "provider confirmed the schedule was not created"
	case name == stripeStepSchedule:
		state, found, err := getSched(ref)
		if err != nil {
			return intents.Outcome{}, fmt.Errorf("read stripe schedule: %w", err)
		}
		if !found {
			return intents.Outcome{}, intents.RejectResolution("schedule %s does not exist at stripe", ref)
		}
		if err := state.MatchesCreation(p.StripeSubscriptionID, p.OldStripePriceID); err != nil {
			return intents.Outcome{}, intents.RejectResolution("%v", err)
		}
		step.Schedule = &state
	default:
		created := progress.Schedule.Schedule
		state, found, err := getSched(created.ID)
		if err != nil {
			return intents.Outcome{}, fmt.Errorf("read stripe schedule: %w", err)
		}
		matched := found && state.MatchesPhases(p.StripeSubscriptionID, in.ID.String(), p.OldStripePriceID, p.StripePriceID, currentPhase(created, p).EndDate) == nil
		if resolution.NotExecuted {
			if matched {
				return intents.Outcome{}, intents.RejectResolution("provider shows the phases on schedule %s", created.ID)
			}
			step.Refusal = "provider confirmed the phases were not written"
			break
		}
		if ref != created.ID {
			return intents.Outcome{}, intents.RejectResolution("receipt %s is not the operation's schedule %s", ref, created.ID)
		}
		if !matched {
			return intents.Outcome{}, intents.RejectResolution("schedule %s does not show the frozen phases", created.ID)
		}
		step.Schedule = &state
	}
	step.Resolution = resolution.Record(h.Collector.now())
	if err := intents.NewStore(h.Collector.deps.db).RecordProgress(ctx, in.ID, map[string]any{name: step}); err != nil {
		return intents.Outcome{}, fmt.Errorf("persist resolved %s step: %w", name, err)
	}
	return h.advance(ctx, in, false), nil
}

// ResolveUnsent releases an operation that never crossed a submission fence.
func (h *StripeTierChangeAdapter) ResolveUnsent(ctx context.Context, in gen.BillingAction, resolution intents.Resolution) (intents.Outcome, error) {
	if !resolution.NotExecuted {
		return intents.Outcome{}, fmt.Errorf("%w: a never-submitted tier change accepts only --not-executed", intents.ErrResolutionInvalid)
	}
	_, progress, err := decodeStripeTierChange(in)
	if err != nil {
		return intents.Outcome{}, err
	}
	if progress.Update != nil || progress.Schedule != nil || progress.Phases != nil {
		return intents.Outcome{}, intents.RejectResolution("a submission fence exists; only the verifier or an exact receipt can close this operation")
	}
	return commitTierRefusal(ctx, h.Collector.deps.db, in, intents.Terminal("operator released the never-submitted tier change: "+resolution.Reason), h.Collector.now()), nil
}

// enqueueStripeTierChange records the frozen operation and runs it inline.
// A conflict on the subject index means another unresolved tier change owns
// the subscription; the caller is pointed at it.
func (s *Collector) enqueueStripeTierChange(ctx context.Context, existingSub *models.Subscription, payload StripeTierChangePayload, key string) (*TierChangeResponse, error) {
	if s.deps.intents == nil {
		return nil, errors.New("durable tier change service unavailable")
	}
	ctx = db.WithPSPID(ctx, existingSub.PspID)
	intent, err := s.deps.intents.EnqueueOwnedAndExecute(ctx, intents.EnqueueParams{
		MerchantID: existingSub.MerchantID, Provider: string(models.RailStripe), PspID: existingSub.PspID,
		IntentType: TypeTierChange, SubscriptionID: &existingSub.ID, PriceID: &payload.PriceID,
		Payload: payload, IdempotencyKey: key, NextAttemptAt: s.now(), Origin: intents.OriginUser,
		OriginReason: "customer tier " + payload.Action,
	}, func(row gen.BillingAction) error { return tierChangeOwnedBy(row, payload.subject()) })
	var conflict *pgconn.PgError
	if errors.As(err, &conflict) && conflict.Code == "23505" && conflict.ConstraintName == tierChangeSubjectConstraint {
		return nil, s.tierChangeInFlight(ctx, existingSub.ID)
	}
	if err != nil {
		return nil, err
	}
	return s.tierChangeResponse(ctx, intent)
}

// stripeTierChangeResponse renders a Stripe tier change (tierChangeResponse).
func stripeTierChangeResponse(in gen.BillingAction, priceID billing.PriceID) (*TierChangeResponse, error) {
	var p StripeTierChangePayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return nil, err
	}
	subID := billing.SubscriptionID(p.SubscriptionID)
	end := p.PeriodEnd
	money := moneyutil.Wire{}
	resp := &TierChangeResponse{
		PriceID: priceID,
		Rail:    billing.RailStripe, SubscriptionID: &subID,
		Currency: catalog.Currency(p.Currency), AmountDueNow: money.Amount(p.AmountDueNow, p.Currency), NextChargeAmount: money.Amount(p.RecurringAmount, p.Currency), NextChargeDate: &end,
		Effective: effectiveOf(p.Action),
	}
	if money.Err != nil {
		return nil, money.Err
	}
	switch in.Status {
	case intents.StatusSucceeded:
		resp.Status = "succeeded"
		if tx := intents.EvidenceString(in, "transaction_id"); tx != "" {
			resp.TransactionID = &tx
		}
		// Dates come from the receipt Stripe answered with, not the estimate.
		var progress stripeTierChangeProgress
		_ = json.Unmarshal(in.ResultEvidence, &progress)
		if progress.Update != nil && progress.Update.Subscription != nil {
			if _, periodEnd, ok := progress.Update.Subscription.Period(); ok {
				end = periodEnd
			}
		}
		if progress.Phases != nil && progress.Phases.Schedule != nil && len(progress.Phases.Schedule.Phases) > 0 && progress.Phases.Schedule.Phases[0].EndDate > 0 {
			end = time.Unix(progress.Phases.Schedule.Phases[0].EndDate, 0).UTC()
		}
		if p.Action == "downgrade" {
			resp.DelayedStart = &end
			resp.Message = fmt.Sprintf("Change to %s scheduled. The current plan stays active until %s.", p.ProductName, end.UTC().Format("January 2, 2006"))
		} else {
			resp.Message = "Plan updated"
		}
		return resp, nil
	case intents.StatusFailedTerminal:
		// Stripe's own 402 is a decline; any other refusal, or an operator
		// closure, is subscription_change_refused.
		var progress stripeTierChangeProgress
		_ = json.Unmarshal(in.ResultEvidence, &progress)
		if step := progress.refused(); step != nil {
			return nil, tierChangeRefused(in, string(models.RailStripe), step.RefusalStatus, step.RefusalCode)
		}
		return nil, tierChangeRefused(in, string(models.RailStripe), 0, "")
	default:
		return tierChangeProcessing(resp)
	}
}
