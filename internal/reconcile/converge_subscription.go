package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
)

// A verified webhook is only a wake-up signal: the coalesced fetch job probes
// provider truth for one subscription and converges it through the same
// snapshot → Decide → side effects → ApplyDecision pipeline the Verifier
// uses.

// SubscriptionConvergence reports one converge pass.
type SubscriptionConvergence struct {
	Decision   Decision
	Applied    bool
	Backfilled int
}

// SubscriptionStateOf maps a local row onto the decider's view of it.
func SubscriptionStateOf(sub *models.Subscription) SubscriptionState {
	var hours, months int
	if p := sub.Price; p != nil {
		switch {
		case p.BillingIntervalMonths != nil && *p.BillingIntervalMonths > 0:
			months = *p.BillingIntervalMonths
		case p.BillingIntervalHours != nil && *p.BillingIntervalHours > 0:
			hours = *p.BillingIntervalHours
		}
	}
	var dunningState string
	if sub.DunningState != nil {
		dunningState = string(*sub.DunningState)
	}
	return SubscriptionState{
		CycleHours:       hours,
		CycleMonths:      months,
		CollectionPolicy: sub.CollectionPolicy,
		Status:           string(sub.Status),
		DunningState:     dunningState,
		Unread: sub.CollectionPolicy != models.CollectionPolicyEngine &&
			sub.Status != models.StatusEnded &&
			!sub.CancelAtPeriodEnd &&
			sub.ProviderReadAt == nil &&
			sub.CurrentPeriodEndsAt == nil,
		CancelAtPeriodEnd:  sub.CancelAtPeriodEnd,
		Rail:               string(sub.Rail),
		RailSubscriptionID: sub.RailSubscriptionID,
		PeriodStart:        sub.CurrentPeriodStartsAt,
		PeriodEnd:          sub.CurrentPeriodEndsAt,
	}
}

// withCase is state with sub's dunning case, on its renewal invoice: a
// provider-run row has none (OpenRails runs no schedule for it).
func withCase(state SubscriptionState, c collection.Case, ok bool) SubscriptionState {
	if !ok {
		return state
	}
	state.GraceEndsAt, state.NextRetryScheduled, state.AdviceDeferred = c.EndsAt, c.NextAttemptAt != nil, c.Wait == collection.WaitAdvice
	state.LastRetryAt, state.ResumedAt, state.NextRetryAt = c.DeclinedAt, c.ResumedAt, c.NextAttemptAt
	return state
}

// stateOf is SubscriptionStateOf with sub's dunning case.
// StateOf builds the decider's SubscriptionState for sub.
func StateOf(ctx context.Context, database *db.DB, sub *models.Subscription) (SubscriptionState, error) {
	return stateOf(ctx, database, sub)
}

func stateOf(ctx context.Context, database *db.DB, sub *models.Subscription) (SubscriptionState, error) {
	c, ok, err := subscriptions.CaseFor(ctx, database, sub)
	return withCase(SubscriptionStateOf(sub), c, ok), err
}

// subscriptionStateFor is SubscriptionStateOf with what an updater said of
// an NMI schedule's card this period.
func subscriptionStateFor(ctx context.Context, database *db.DB, sub *models.Subscription) (SubscriptionState, error) {
	state, err := stateOf(ctx, database, sub)
	if err != nil || sub.CollectionPolicy != models.CollectionPolicyNMISchedule || sub.CurrentPeriodStartsAt == nil {
		return state, err
	}
	q := database.Gen(ctx)
	id, err := subscriptions.PaymentMethodOf(ctx, q, sub)
	if err != nil || id == nil {
		return state, err
	}
	m, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: sub.MerchantID, ID: *id})
	if db.IsNotFound(err) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	switch {
	case m.Status == payments.CardStatusClosed:
		state.CardAdvice = billing.DeclineInvalidAccount
	case m.ContactCardholderAt != nil && !m.ContactCardholderAt.Before(*sub.CurrentPeriodStartsAt):
		state.CardAdvice = billing.DeclineCallIssuer
	}
	return state, nil
}

// dunningWindowOf is how long past its period end a failed renewal of sub stays
// recoverable: its dunning case's schedule when OpenRails runs its dunning,
// the built-in one when the provider retries on its own, for its cycle.
// DunningWindowOf returns the merchant's dunning window for sub.
func DunningWindowOf(ctx context.Context, database *db.DB, sub *models.Subscription) (time.Duration, error) {
	return dunningWindowOf(ctx, database, sub)
}

func dunningWindowOf(ctx context.Context, database *db.DB, sub *models.Subscription) (time.Duration, error) {
	policy := collection.DefaultPolicy
	if sub.CollectionPolicy != models.CollectionPolicyProvider {
		var err error
		if policy, err = subscriptions.DunningPolicy(ctx, database); err != nil {
			return 0, err
		}
	}
	// The cycle is the price's: a period's width is no cycle.
	hours, err := cycleHours(ctx, database, sub)
	if err != nil {
		return 0, err
	}
	if len(policy.Tiers) == 0 {
		policy = collection.DefaultPolicy
	}
	if hours > 0 {
		if window, err := policy.Window(hours); err == nil {
			return window, nil
		}
	}
	return windowOf(policy, sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt), nil
}

// windowOf is a policy's dunning window for the cycle the period spans; an
// unknown cycle gets its longest. A policy with no tiers is the built-in one.
func windowOf(policy collection.Policy, start, end *time.Time) time.Duration {
	if len(policy.Tiers) == 0 {
		policy = collection.DefaultPolicy
	}
	if start != nil && end != nil {
		if window, err := policy.Window(collection.CycleHoursBetween(*start, *end)); err == nil {
			return window
		}
	}
	return policy.LongestWindow()
}

// policyFor is the dunning policy a subscription's failures are judged by:
// the merchant's when OpenRails runs its dunning, else the built-in one.
func policyFor(collectionPolicy models.CollectionPolicy, merchantPolicy collection.Policy) collection.Policy {
	if collectionPolicy == models.CollectionPolicyProvider {
		return collection.DefaultPolicy
	}
	return merchantPolicy
}

// merchantDunningPolicy is the merchant's dunning policy, the built-in one
// when it cannot be read: the window it gives is the one used before.
func merchantDunningPolicy(ctx context.Context, database *db.DB) collection.Policy {
	if database == nil {
		return collection.DefaultPolicy
	}
	policy, err := subscriptions.DunningPolicy(ctx, database)
	if err != nil {
		return collection.DefaultPolicy
	}
	return policy
}

// ConvergeSubscriptionFromSnapshot converges one local subscription to fetched
// provider truth: Decide, backfill the provider's charges (idempotent by
// transaction id), materialize the provider customer id, then ApplyDecision.
// Repeat calls against the same truth are no-ops. Must run merchant-scoped.
// Terminal/pending rows take no transition, but their charges are still
// backfilled: money truth is not lifecycle truth. Nor does lifecycle truth
// wait on money truth: a charge no bill can hold stays its finding and the
// decision, which rests on the provider's record, applies. An NMI schedule
// its provider ended is ended first, so its charges land as an ended
// subscription's history.
func ConvergeSubscriptionFromSnapshot(ctx context.Context, logger *slog.Logger, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, snap *RemoteSnapshot, now time.Time, dunningWindow time.Duration) (SubscriptionConvergence, error) {
	var floor time.Time
	if database != nil && sub != nil {
		floor = EvidenceFloorFor(ctx, database, sub.MerchantID)
	}
	return convergeSubscriptionFromSnapshotLookback(ctx, logger, database, lc, sub, snap, now, dunningWindow, defaultBackfillLookback, floor)
}

// convergeSubscriptionFromSnapshotLookback is the core with a backfill
// lookback. floor is the evidence staleness floor: the merchant's first-pull
// instant (see EvidenceBundle.EvidenceFloor).
func convergeSubscriptionFromSnapshotLookback(ctx context.Context, _ *slog.Logger, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, snap *RemoteSnapshot, now time.Time, dunningWindow time.Duration, lookback time.Duration, floor time.Time) (SubscriptionConvergence, error) {
	out := SubscriptionConvergence{}
	if database == nil || lc == nil || sub == nil || snap == nil {
		return out, fmt.Errorf("converge subscription: db, lifecycle, subscription and snapshot are required")
	}
	if dunningWindow <= 0 {
		var err error
		if dunningWindow, err = dunningWindowOf(ctx, database, sub); err != nil {
			return out, fmt.Errorf("converge subscription %s: %w", sub.ID, err)
		}
	}

	state, err := subscriptionStateFor(ctx, database, sub)
	if err != nil {
		return out, fmt.Errorf("converge subscription %s: %w", sub.ID, err)
	}
	d := Decide(state, EvidenceBundle{Snapshot: snap, EvidenceFloor: floor}, now, dunningWindow)
	if d.EvidenceFloored {
		if err := recordEvidenceStaleFinding(ctx, database.Gen(ctx), billing.MerchantID(sub.MerchantID), snap.Provider, sub.ID.String(), d.Reason); err != nil {
			return out, fmt.Errorf("converge subscription %s: %w", sub.ID, err)
		}
	}
	// Money truth is mirrored UNCONDITIONALLY: every fetched charge event for
	// this subscription is imported idempotently (by transaction id), even when
	// the decider refuses a transition (terminal/pending rows, early renewals,
	// mid-cycle upgrade invoices outside the decider's boundary window). The
	// lookback cap in backfillSubscriptionPayments bounds age.
	d.Backfill = snapshotChargesFor(sub, snap)
	if (d.Kind == TransitionCancel && d.RemoteGone) || snapshotSchedulePaused(sub, snap) {
		for i := range d.Backfill {
			d.Backfill[i].HistoryOnly = true
		}
	}
	if err := resolveDecisionHistoricalEndedAt(ctx, database, sub, &d, now); err != nil {
		return out, fmt.Errorf("converge subscription %s: resolve historical end: %w", sub.ID, err)
	}
	out.Decision = d

	mirror := func() error {
		backfilled, _, err := applyDecisionSideEffects(ctx, database, sub, d, now, lookback, snapshotScheduleActive(sub, snap))
		out.Backfilled += backfilled
		return err
	}
	endFirst := d.Kind == TransitionCancel && (d.RemoteGone || (d.Certainty == collection.CertaintyProviderPaused && !d.KeepsPaidTime)) && sub.CollectionPolicy == models.CollectionPolicyNMISchedule
	if !endFirst {
		// A renewal rests on the bills its charges settle.
		if err := mirror(); err != nil {
			return out, err
		}
	}

	beforeStatus := sub.Status
	beforeCancelAtPeriodEnd := sub.CancelAtPeriodEnd
	var beforeCanceledAt *time.Time
	if sub.CanceledAt != nil {
		at := *sub.CanceledAt
		beforeCanceledAt = &at
	}

	applied, err := ApplyDecision(ctx, database, lc, sub, d, now)
	if err != nil {
		return out, err
	}
	if !applied && d.Kind != TransitionNone {
		// Another writer moved the row (a park, a decline) after it was read:
		// decide once more on the current row from the same provider truth.
		cur, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, sub.ID)
		if err != nil {
			return out, fmt.Errorf("converge subscription: reload %s: %w", sub.ID, err)
		}
		if d.stale(cur) {
			*sub = *cur
			beforeStatus = sub.Status
			beforeCancelAtPeriodEnd = sub.CancelAtPeriodEnd
			beforeCanceledAt = nil
			if sub.CanceledAt != nil {
				at := *sub.CanceledAt
				beforeCanceledAt = &at
			}
			if state, err = subscriptionStateFor(ctx, database, sub); err != nil {
				return out, fmt.Errorf("converge subscription %s: %w", sub.ID, err)
			}
			d = Decide(state, EvidenceBundle{Snapshot: snap, EvidenceFloor: floor}, now, dunningWindow)
			d.Backfill = snapshotChargesFor(sub, snap)
			if (d.Kind == TransitionCancel && d.RemoteGone) || snapshotSchedulePaused(sub, snap) {
				for i := range d.Backfill {
					d.Backfill[i].HistoryOnly = true
				}
			}
			if err := resolveDecisionHistoricalEndedAt(ctx, database, sub, &d, now); err != nil {
				return out, fmt.Errorf("converge subscription %s: resolve historical end: %w", sub.ID, err)
			}
			endFirst = d.Kind == TransitionCancel && (d.RemoteGone || (d.Certainty == collection.CertaintyProviderPaused && !d.KeepsPaidTime)) && sub.CollectionPolicy == models.CollectionPolicyNMISchedule
			if !endFirst {
				// Re-run mirror() on the reloaded row so d.Backfill carries
				// ObservedBill and TransitionRenew is never silently dropped.
				if err := mirror(); err != nil {
					return out, err
				}
			}
			out.Decision = d
			if applied, err = ApplyDecision(ctx, database, lc, sub, d, now); err != nil {
				return out, err
			}
		}
	}
	out.Applied = applied
	if applied && d.Reason == reasonRenewedBeforeDecline {
		// The renewed row now ends where the later decline's period begins.
		state, err := stateOf(ctx, database, sub)
		if err != nil {
			return out, fmt.Errorf("converge subscription %s: %w", sub.ID, err)
		}
		next := Decide(state, EvidenceBundle{Snapshot: snap, EvidenceFloor: floor}, now, dunningWindow)
		if next.Kind == TransitionPastDue {
			if _, err := ApplyDecision(ctx, database, lc, sub, next, now); err != nil {
				return out, err
			}
			out.Decision = next
		}
	}
	if endFirst {
		if err := mirror(); err != nil {
			return out, err
		}
	}
	canceledTransition := (sub.Status == models.StatusEnded && beforeStatus != models.StatusEnded) ||
		(sub.CancelAtPeriodEnd && !beforeCancelAtPeriodEnd) ||
		(sub.CanceledAt != nil && (beforeCanceledAt == nil || sub.CanceledAt.Before(*beforeCanceledAt)))
	if canceledTransition && (sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd) {
		if err := RaiseRefundsAfterCancel(ctx, database, sub, now, snapshotScheduleActive(sub, snap)); err != nil {
			return out, fmt.Errorf("converge subscription %s: charges after cancel: %w", sub.ID, err)
		}
	}
	if beforeStatus == models.StatusEnded && sub.Status == models.StatusEnded && snapshotSchedulePaused(sub, snap) {
		if _, err := StagePausedEndedNMICancel(ctx, database, sub, now); err != nil {
			return out, fmt.Errorf("converge subscription %s: stage paused ended cancel: %w", sub.ID, err)
		}
	}
	return out, nil
}

// defaultBackfillLookback bounds how old a provider charge may be and still be
// imported.
const defaultBackfillLookback = 3 * 365 * 24 * time.Hour

// snapshotChargesFor returns ALL of the snapshot's charge events for one
// subscription (successes and declines) — the money-truth mirror set.
func snapshotChargesFor(sub *models.Subscription, snap *RemoteSnapshot) []RemoteTransaction {
	if sub.RailSubscriptionID == "" {
		return nil
	}
	var txns []RemoteTransaction
	for i := range snap.Transactions {
		if rails.SameSubscription(string(sub.Rail), snap.Transactions[i].SubscriptionID, sub.RailSubscriptionID) {
			txns = append(txns, snap.Transactions[i])
		}
	}
	return txns
}

// snapshotScheduleActive reports whether snap states that sub's provider
// schedule is still billing (true) or stopped (false); nil when snap states no
// status for it.
func snapshotScheduleActive(sub *models.Subscription, snap *RemoteSnapshot) *bool {
	if sub == nil || snap == nil || sub.RailSubscriptionID == "" {
		return nil
	}
	for i := range snap.Subscriptions {
		rs := snap.Subscriptions[i]
		if !rails.SameSubscription(string(sub.Rail), rs.RailSubscriptionID, sub.RailSubscriptionID) {
			continue
		}
		if rs.Paused {
			return nil
		}
		switch rs.Status {
		case SubscriptionStatusActive, SubscriptionStatusPastDue:
			active := true
			return &active
		case SubscriptionStatusCanceled, SubscriptionStatusExpired:
			active := false
			return &active
		}
	}
	return nil
}

// snapshotSchedulePaused reports whether snap's record for sub states that the
// provider holds its recurring schedule paused.
func snapshotSchedulePaused(sub *models.Subscription, snap *RemoteSnapshot) bool {
	if sub == nil || snap == nil || sub.RailSubscriptionID == "" {
		return false
	}
	for i := range snap.Subscriptions {
		if rails.SameSubscription(string(sub.Rail), snap.Subscriptions[i].RailSubscriptionID, sub.RailSubscriptionID) {
			return snap.Subscriptions[i].Paused
		}
	}
	return false
}

// applyDecisionSideEffects lands a decision's evidence-derived side data:
// payment backfill and rail-customer materialization. Returns the backfilled
// payment count and whether a rail customer row was materialized.
func applyDecisionSideEffects(ctx context.Context, database *db.DB, sub *models.Subscription, d Decision, now time.Time, lookbackCap time.Duration, scheduleActive *bool) (int, bool, error) {
	q := database.Gen(ctx)
	backfilled, err := backfillSubscriptionPayments(ctx, database, sub, d.Backfill, now, lookbackCap)
	var unplaced *UnresolvedReceiptError
	if err != nil && !errors.As(err, &unplaced) {
		return 0, false, fmt.Errorf("converge: backfill %s: %w", sub.ID, err)
	}
	if err := recordScheduleAttempts(ctx, q, sub, d.Backfill); err != nil {
		return backfilled, false, fmt.Errorf("converge: record schedule attempts %s: %w", sub.ID, err)
	}
	if err := refundChargesAfterCancel(ctx, database, sub, d.Backfill, now, scheduleActive); err != nil {
		return backfilled, false, fmt.Errorf("converge: charges after cancel %s: %w", sub.ID, err)
	}

	railCustomer := false
	if d.RemoteCustomerID != "" && rails.HasRemoteCustomer(sub.Rail) {
		// The mapping belongs to the account that owns the subscription, whose
		// remote customer id this is.
		if err := payments.LinkPSPCustomer(ctx, database, sub.CustomerID, sub.PspID, d.RemoteCustomerID, now); err != nil {
			return backfilled, false, fmt.Errorf("converge: materialize rail_customer %s: %w", sub.ID, err)
		}
		railCustomer = true
	}
	return backfilled, railCustomer, nil
}

// refundChargesAfterCancel raises the refund of each mirrored provider
// charge that landed after sub was canceled for good (a provider stop that
// has not taken effect, or a member's cancel the provider ignored), and
// makes sure a member's schedule is stopped. Nothing is refunded
// automatically: a person decides each (refund_charge). Idempotent per charge.
func refundChargesAfterCancel(ctx context.Context, database *db.DB, sub *models.Subscription, txns []RemoteTransaction, now time.Time, scheduleActive *bool) error {
	endReason := ""
	if sub.EndReason != nil {
		endReason = string(*sub.EndReason)
	}
	charged := false
	for _, t := range txns {
		if !t.Success || !chargeAttempt(t.Type) || t.TransactionID == "" || !chargedAfterCancel(string(sub.Status), sub.CancelAtPeriodEnd, endReason, sub.StartedAt, sub.CanceledAt, sub.EndedAt, t.OccurredAt, now) {
			continue
		}
		if err := raiseRefundAfterCancel(ctx, database, sub, t.TransactionID, now, scheduleActive); err != nil {
			return err
		}
		charged = true
	}
	if sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd {
		if err := RaiseRefundsAfterCancel(ctx, database, sub, now, scheduleActive); err != nil {
			return err
		}
	}
	if !charged {
		return nil
	}
	return StopMemberCanceled(ctx, database, sub, now)
}
