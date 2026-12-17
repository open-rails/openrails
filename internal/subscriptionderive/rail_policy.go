package subscriptionderive

import (
	"fmt"
	"time"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
)

type stage2PolicyCtx struct {
	hasSettledPayment bool
	hasPaidInvoice    bool
	hasDeclines       bool
	currentSpanCount  int
}

// railPolicy isolates rail- and collection-policy-specific derivation rules
// behind a narrow interface with three implementations: enginePolicy,
// nmiSchedulePolicy, and providerPolicy.
type railPolicy interface {
	isEngine() bool
	preferProviderTermsCycle() bool
	cycleAnchor(st stage1State) *time.Time
	filterObservations(st *stage1State, obs []ObservationFact)
	alignPaidSpanEnd(st stage1State, start, end time.Time, isLatest, isInitial, isUndatedImport bool, failedAttempts []AttemptFact) time.Time
	addPolicySpans(ci canonicalInput, st stage1State, ctx stage2PolicyCtx, addSpan func(PaidSpan))
	fallbackUnpaidCycleDue(ci canonicalInput, st stage1State) *time.Time
	resolveDunning(ci canonicalInput, st stage1State, s2 stage2Result) *DerivedDunningCase
	isRevivableEnd(reason models.EndReason) bool
	providerImmediateEnd(obs *ObservationFact) bool
	emitCollectionIntents(ci canonicalInput, st stage1State, out DerivedSubscription) []DesiredIntent
	deletionAnchor(ci canonicalInput, st stage1State, out DerivedSubscription, providerConfirmedGone bool) *time.Time
}

func railPolicyFor(policy models.CollectionPolicy, rail models.Rail) railPolicy {
	switch policy {
	case models.CollectionPolicyEngine:
		return enginePolicy{rail: rail}
	case models.CollectionPolicyNMISchedule:
		return nmiSchedulePolicy{}
	default:
		return providerPolicy{rail: rail}
	}
}

// --- enginePolicy (Engine-owned NMI, Stripe, Solana) ---

type enginePolicy struct {
	rail models.Rail
}

func (enginePolicy) isEngine() bool                 { return true }
func (enginePolicy) preferProviderTermsCycle() bool { return false }

func (enginePolicy) cycleAnchor(st stage1State) *time.Time {
	return st.calendarAnchorAt
}

func (p enginePolicy) filterObservations(st *stage1State, obs []ObservationFact) {
	for _, o := range obs {
		if st.takeoverActive && p.rail == models.RailNMI {
			isOldSchedule := o.RailSubscriptionID != "" && st.oldRailSubIDs[o.RailSubscriptionID]
			isDeadObs := o.Status == ObsStatusCanceled || o.Status == ObsStatusExpired || o.Status == ObsStatusAbsent
			if isOldSchedule || isDeadObs {
				continue
			}
		}
		if st.takeoverCompleted {
			// After takeover to engine, provider schedule observations no longer govern.
			continue
		}
		appendActiveObservation(st, o)
	}
}

func (enginePolicy) alignPaidSpanEnd(_ stage1State, _, end time.Time, _, _, _ bool, _ []AttemptFact) time.Time {
	return end
}

func (enginePolicy) addPolicySpans(ci canonicalInput, st stage1State, _ stage2PolicyCtx, addSpan func(PaidSpan)) {
	for _, f := range ci.facts {
		switch f.Type {
		case FactOpeningAgreement:
			if p := f.Opening; p != nil && p.PeriodEnd != nil && !p.PeriodEnd.IsZero() {
				addSpan(PaidSpan{
					Start:      cloneTimePtr(p.PeriodStart),
					End:        p.PeriodEnd.UTC(),
					Source:     "opening_agreement",
					EvidenceAt: f.EffectiveAt.UTC(),
				})
			}
		case FactRenewalReanchored:
			if p := f.RenewalReanchored; p != nil {
				at := p.At
				if at.IsZero() {
					at = f.EffectiveAt
				}
				at = at.UTC()
				start := cloneTimePtr(p.NewPeriodStart)
				if start == nil && st.cycle.known() {
					s := st.cycle.add(at, -1)
					start = &s
				}
				addSpan(PaidSpan{
					Start:      start,
					End:        at,
					Source:     "renewal_reanchored",
					EvidenceAt: at,
				})
			}
		}
	}
}

func (enginePolicy) fallbackUnpaidCycleDue(_ canonicalInput, _ stage1State) *time.Time { return nil }

func (enginePolicy) resolveDunning(ci canonicalInput, st stage1State, s2 stage2Result) *DerivedDunningCase {
	if s2.unpaidCycleDue == nil {
		return nil
	}
	return replayDunningEvents(ci, st, s2, dunningReplayConfig{
		due:      *s2.unpaidCycleDue,
		isEngine: true,
	})
}

func (enginePolicy) isRevivableEnd(reason models.EndReason) bool {
	return reason == models.EndReasonDunningExhausted ||
		reason == models.EndReasonUnpaidCutoff ||
		reason == models.EndReasonUnknown
}

func (enginePolicy) providerImmediateEnd(_ *ObservationFact) bool { return false }

func (p enginePolicy) emitCollectionIntents(ci canonicalInput, _ stage1State, out DerivedSubscription) []DesiredIntent {
	if !out.Status.Live() || out.CancelAtPeriodEnd {
		return nil
	}
	kind := IntentSubscriptionCollection
	if p.rail == models.RailSolana {
		kind = IntentSolanaPull
	}
	switch out.Status {
	case models.StatusActive:
		if out.CurrentPeriodEndsAt != nil && !out.CurrentPeriodEndsAt.After(ci.now) {
			due := out.CurrentPeriodEndsAt.UTC()
			key := fmt.Sprintf("%s:%s:%s:d0:t0", kind, out.SubscriptionID, due.Format(time.RFC3339))
			if !actionSucceeded(ci.actions, kind, key) {
				return []DesiredIntent{{
					Kind:               kind,
					IdempotencyKey:     key,
					DueAt:              &due,
					Reason:             "engine_renewal_due",
					RailSubscriptionID: out.RailSubscriptionID,
				}}
			}
		}
	case models.StatusPastDue:
		if out.Dunning != nil && out.Dunning.Open && out.Dunning.Wait == collection.WaitNone &&
			out.Dunning.NextAttemptAt != nil && !out.Dunning.UnknownCycle {
			key := retryIntentKey(kind, out.SubscriptionID, out.Dunning)
			if !actionSucceeded(ci.actions, kind, key) {
				return []DesiredIntent{{
					Kind:               kind,
					IdempotencyKey:     key,
					DueAt:              cloneTimePtr(out.Dunning.NextAttemptAt),
					Reason:             "engine_dunning_retry",
					RailSubscriptionID: out.RailSubscriptionID,
				}}
			}
		}
	}
	return nil
}

func (enginePolicy) deletionAnchor(_ canonicalInput, _ stage1State, _ DerivedSubscription, _ bool) *time.Time {
	return nil
}

// --- nmiSchedulePolicy (NMI gateway-managed schedule with OpenRails dunning) ---

type nmiSchedulePolicy struct{}

func (nmiSchedulePolicy) isEngine() bool                 { return false }
func (nmiSchedulePolicy) preferProviderTermsCycle() bool { return true }

func (nmiSchedulePolicy) cycleAnchor(st stage1State) *time.Time {
	return st.termsAnchorAt
}

func (nmiSchedulePolicy) filterObservations(st *stage1State, obs []ObservationFact) {
	for _, o := range obs {
		if st.takeoverActive && st.rail == models.RailNMI {
			isOldSchedule := o.RailSubscriptionID != "" && st.oldRailSubIDs[o.RailSubscriptionID]
			isDeadObs := o.Status == ObsStatusCanceled || o.Status == ObsStatusExpired || o.Status == ObsStatusAbsent
			if isOldSchedule || isDeadObs {
				continue
			}
		}
		appendActiveObservation(st, o)
	}
}

func (nmiSchedulePolicy) alignPaidSpanEnd(
	st stage1State,
	start, end time.Time,
	isLatest, isInitial, isUndatedImport bool,
	failedAttempts []AttemptFact,
) time.Time {
	return alignNMIPaidSpanEnd(st, start, end, isLatest, isInitial, isUndatedImport, failedAttempts)
}

func (nmiSchedulePolicy) addPolicySpans(ci canonicalInput, st stage1State, ctx stage2PolicyCtx, addSpan func(PaidSpan)) {
	// Unread import provisional baseline: dropped automatically once ProviderReadAt != nil,
	// except imported cancel_at_period_end rows that have no other proven spans yet.
	if st.providerReadAt == nil || (st.hasImport && st.importCAPE && ctx.currentSpanCount == 0) {
		addUnreadImportSpans(ci, addSpan)
	}
	addOpeningAgreementBaselineSpans(ci, st, ctx.hasSettledPayment || ctx.hasPaidInvoice, ctx.hasDeclines, addSpan)

	// Delayed-start NMI schedule: zero payments + zero declines + start_date >= truncDay(Now) + next > Now.
	if !ctx.hasSettledPayment && !ctx.hasDeclines && st.latestLiveObs != nil &&
		st.latestLiveObs.NextBillingAt != nil && st.latestLiveObs.NextBillingAt.UTC().After(ci.now) {
		next := st.latestLiveObs.NextBillingAt.UTC()
		today := ci.now.Truncate(24 * time.Hour)
		if st.latestLiveObs.StartedAt != nil && !st.latestLiveObs.StartedAt.UTC().Before(today) {
			start := ci.now
			if st.cycle.known() {
				if cs := st.cycle.add(next, -1); cs.Before(next) && !cs.After(ci.now) {
					start = cs
				}
			}
			if st.statedStartedAt != nil {
				s := st.statedStartedAt.UTC()
				if !s.After(ci.now) && s.Before(next) && s.After(start) {
					start = s
				}
			}
			if st.latestLiveObs.StartedAt != nil {
				s := st.latestLiveObs.StartedAt.UTC()
				if !s.After(ci.now) && s.Before(next) && s.After(start) {
					start = s
				}
			}
			addSpan(PaidSpan{
				Start:      &start,
				End:        next,
				Source:     "nmi_delayed_start",
				EvidenceAt: st.latestLiveObs.ObservedAt.UTC(),
			})
		}
	}

	// Long-cycle NMI schedule: zero declines + cycleStart < Now - 35d + HistoryCursor <= cycleStart.
	if !ctx.hasDeclines && st.cycle.known() {
		if nextPtr := liveScheduleNextBilling(st); nextPtr != nil && nextPtr.UTC().After(ci.now) {
			next := nextPtr.UTC()
			cycleStart := st.cycle.add(next, -1)
			if st.statedStartedAt != nil && st.statedStartedAt.After(cycleStart) && st.statedStartedAt.Before(next) {
				cycleStart = *st.statedStartedAt
			}
			hotCutoff := ci.now.Add(-LongCycleLookback)
			if cycleStart.Before(hotCutoff) && ci.in.Controls.HistoryCursor != nil && !ci.in.Controls.HistoryCursor.UTC().After(cycleStart) {
				evAt := ci.now
				if st.latestLiveObs != nil && !st.latestLiveObs.ObservedAt.IsZero() {
					evAt = st.latestLiveObs.ObservedAt.UTC()
				} else if st.providerReadAt != nil {
					evAt = st.providerReadAt.UTC()
				}
				addSpan(PaidSpan{
					Start:      &cycleStart,
					End:        next,
					Source:     "nmi_long_cycle",
					EvidenceAt: evAt,
				})
			}
		}
	}
}

func (nmiSchedulePolicy) fallbackUnpaidCycleDue(_ canonicalInput, _ stage1State) *time.Time {
	return nil
}

func (nmiSchedulePolicy) resolveDunning(ci canonicalInput, st stage1State, s2 stage2Result) *DerivedDunningCase {
	if s2.unpaidCycleDue == nil {
		return nil
	}
	if resumed := detectNMIResumedCase(ci, st, s2); resumed != nil {
		return replayDunningEvents(ci, st, s2, dunningReplayConfig{
			due:        resumed.due,
			isNMISched: true,
			resumed:    resumed,
		})
	}
	return replayDunningEvents(ci, st, s2, dunningReplayConfig{
		due:        *s2.unpaidCycleDue,
		isNMISched: true,
	})
}

func (nmiSchedulePolicy) isRevivableEnd(_ models.EndReason) bool {
	// Ended NMI schedules that continue billing stay ended for operator
	// drift resolution and revive only via explicit reinstatement.
	return false
}

func (nmiSchedulePolicy) providerImmediateEnd(_ *ObservationFact) bool { return false }

func (nmiSchedulePolicy) emitCollectionIntents(ci canonicalInput, st stage1State, out DerivedSubscription) []DesiredIntent {
	var intents []DesiredIntent

	// nmi_schedule_pause (pause & resume).
	if out.Rail == models.RailNMI && out.RailSubscriptionID != "" && out.Status.Live() && !out.CancelAtPeriodEnd {
		obsPaused := st.latestObs != nil && st.latestObs.Paused
		if out.Status == models.StatusPastDue && out.Dunning != nil && out.Dunning.Wait == collection.WaitPaymentMethod && !obsPaused {
			pauseAnchor := out.Dunning.Due.UTC().Format(time.RFC3339)
			if out.Dunning.TriggerAttemptID != nil {
				pauseAnchor = out.Dunning.TriggerAttemptID.String()
			}
			key := fmt.Sprintf("nmi_schedule_pause:pause:%s:%s:%s", out.SubscriptionID, out.RailSubscriptionID, pauseAnchor)
			if !actionSucceeded(ci.actions, IntentNMISchedulePause, key) {
				intents = append(intents, DesiredIntent{
					Kind:               IntentNMISchedulePause,
					IdempotencyKey:     key,
					Pause:              true,
					Reason:             "awaiting_payment_method",
					RailSubscriptionID: out.RailSubscriptionID,
				})
			}
		} else if obsPaused && (out.Dunning == nil || out.Dunning.Wait != collection.WaitPaymentMethod) {
			if wakeFact := latestMethodWakeupFact(ci.facts); wakeFact != nil {
				key := fmt.Sprintf("nmi_schedule_pause:resume:%s:%s:%s", out.SubscriptionID, out.RailSubscriptionID, wakeFact.ID)
				if !actionSucceeded(ci.actions, IntentNMISchedulePause, key) {
					intents = append(intents, DesiredIntent{
						Kind:               IntentNMISchedulePause,
						IdempotencyKey:     key,
						Pause:              false,
						Reason:             "payment_method_replaced",
						RailSubscriptionID: out.RailSubscriptionID,
					})
				}
			}
		}
	}

	// manual_rebill: NMI dunning retry outside the 72h cutoff.
	if out.Status == models.StatusPastDue &&
		!out.CancelAtPeriodEnd &&
		out.Dunning != nil && out.Dunning.Open &&
		out.Dunning.Wait == collection.WaitNone &&
		out.Dunning.NextAttemptAt != nil &&
		!out.Dunning.UnknownCycle {
		key := retryIntentKey(IntentManualRebill, out.SubscriptionID, out.Dunning)
		if !actionSucceeded(ci.actions, IntentManualRebill, key) {
			intents = append(intents, DesiredIntent{
				Kind:               IntentManualRebill,
				IdempotencyKey:     key,
				DueAt:              cloneTimePtr(out.Dunning.NextAttemptAt),
				Reason:             "nmi_dunning_retry",
				RailSubscriptionID: out.RailSubscriptionID,
			})
		}
	}

	return intents
}

func (nmiSchedulePolicy) deletionAnchor(ci canonicalInput, st stage1State, out DerivedSubscription, providerConfirmedGone bool) *time.Time {
	return computeNMIDeletionAnchor(ci, st, out, providerConfirmedGone)
}

// --- providerPolicy (Provider-owned Stripe, CCBill, etc.) ---

type providerPolicy struct {
	rail models.Rail
}

func (providerPolicy) isEngine() bool                 { return false }
func (providerPolicy) preferProviderTermsCycle() bool { return true }

func (providerPolicy) cycleAnchor(st stage1State) *time.Time {
	return st.termsAnchorAt
}

func (providerPolicy) filterObservations(st *stage1State, obs []ObservationFact) {
	for _, o := range obs {
		appendActiveObservation(st, o)
	}
}

func (providerPolicy) alignPaidSpanEnd(_ stage1State, _, end time.Time, _, _, _ bool, _ []AttemptFact) time.Time {
	return end
}

func (p providerPolicy) addPolicySpans(ci canonicalInput, st stage1State, ctx stage2PolicyCtx, addSpan func(PaidSpan)) {
	if st.providerReadAt == nil || (st.hasImport && st.importCAPE && ctx.currentSpanCount == 0) {
		addUnreadImportSpans(ci, addSpan)
	}
	addOpeningAgreementBaselineSpans(ci, st, ctx.hasSettledPayment || ctx.hasPaidInvoice, ctx.hasDeclines, addSpan)

	switch p.rail {
	case models.RailStripe:
		if st.latestObs != nil {
			obs := st.latestObs
			switch {
			case (obs.Status == ObsStatusActive || obs.Status == ObsStatusTrialing) && !obs.Paused && obs.NextBillingAt != nil:
				addSpan(PaidSpan{
					Start:      cloneTimePtr(obs.PeriodStartsAt),
					End:        obs.NextBillingAt.UTC(),
					Source:     "stripe_live_span",
					EvidenceAt: obs.ObservedAt.UTC(),
				})
			case obs.Status == ObsStatusPastDue && obs.PeriodStartsAt != nil:
				// Stripe past_due caps the paid span at PeriodStartsAt (the unpaid renewal start).
				end := obs.PeriodStartsAt.UTC()
				var start *time.Time
				if st.cycle.known() {
					s := st.cycle.add(end, -1)
					start = &s
				}
				addSpan(PaidSpan{
					Start:      start,
					End:        end,
					Source:     "stripe_past_due_cap",
					EvidenceAt: obs.ObservedAt.UTC(),
				})
			}
		}

	case models.RailCCBill:
		// CCBill ACTIVEMEMBERS live span & CANCEL keeps_paid_time ProviderPaidThrough.
		if st.latestLiveObs != nil && st.latestLiveObs.NextBillingAt != nil {
			obs := st.latestLiveObs
			to := obs.NextBillingAt.UTC()
			start := cloneTimePtr(obs.PeriodStartsAt)
			if start == nil && st.cycle.known() {
				s := st.cycle.add(to, -1)
				start = &s
			}
			addSpan(PaidSpan{
				Start:      start,
				End:        to,
				Source:     "ccbill_active_span",
				EvidenceAt: obs.ObservedAt.UTC(),
			})
		}
		for _, obs := range st.activeObs {
			if (obs.Status == ObsStatusCanceled || obs.Status == ObsStatusExpired) && obs.KeepsPaidTime && obs.NextBillingAt != nil {
				to := obs.NextBillingAt.UTC()
				start := cloneTimePtr(obs.PeriodStartsAt)
				if start == nil && st.cycle.known() {
					s := st.cycle.add(to, -1)
					start = &s
				}
				evAt := obs.ObservedAt.UTC()
				if start != nil && start.Before(evAt) {
					evAt = *start
				} else if obs.CanceledAt != nil && obs.CanceledAt.UTC().Before(evAt) {
					evAt = obs.CanceledAt.UTC()
				}
				addSpan(PaidSpan{
					Start:      start,
					End:        to,
					Source:     "ccbill_cancel_paid_through",
					EvidenceAt: evAt,
				})
			}
		}
	}
}

func (providerPolicy) fallbackUnpaidCycleDue(ci canonicalInput, st stage1State) *time.Time {
	if st.collectionPolicy == models.CollectionPolicyProvider && st.latestObs != nil &&
		st.latestObs.Status == ObsStatusPastDue && st.latestObs.PeriodStartsAt != nil && !st.latestObs.PeriodStartsAt.UTC().After(ci.now) {
		d := st.latestObs.PeriodStartsAt.UTC()
		return &d
	}
	return nil
}

func (providerPolicy) resolveDunning(ci canonicalInput, st stage1State, s2 stage2Result) *DerivedDunningCase {
	if st.collectionPolicy != models.CollectionPolicyProvider {
		if s2.unpaidCycleDue == nil {
			return nil
		}
		return replayDunningEvents(ci, st, s2, dunningReplayConfig{
			due: *s2.unpaidCycleDue,
		})
	}
	return resolveProviderDunningMirror(ci, st, s2)
}

func (providerPolicy) isRevivableEnd(reason models.EndReason) bool {
	return reason == models.EndReasonDunningExhausted ||
		reason == models.EndReasonUnpaidCutoff ||
		reason == models.EndReasonUnknown
}

func (p providerPolicy) providerImmediateEnd(obs *ObservationFact) bool {
	return !obs.KeepsPaidTime && p.rail != models.RailCCBill
}

func (providerPolicy) emitCollectionIntents(_ canonicalInput, _ stage1State, _ DerivedSubscription) []DesiredIntent {
	return nil
}

func (p providerPolicy) deletionAnchor(ci canonicalInput, st stage1State, out DerivedSubscription, providerConfirmedGone bool) *time.Time {
	if p.rail == models.RailNMI {
		return computeNMIDeletionAnchor(ci, st, out, providerConfirmedGone)
	}
	return nil
}

// --- shared helpers for rail policies ---

func appendActiveObservation(st *stage1State, obs ObservationFact) {
	st.activeObs = append(st.activeObs, obs)
	isReadSnapshot := obs.Source != "webhook" && obs.Source != "action" && obs.Source != "history"
	if isReadSnapshot && !obs.ObservedAt.IsZero() && (st.providerReadAt == nil || obs.ObservedAt.UTC().After(*st.providerReadAt)) {
		t := obs.ObservedAt.UTC()
		st.providerReadAt = &t
	}
}

func computeNMIDeletionAnchor(ci canonicalInput, st stage1State, out DerivedSubscription, providerConfirmedGone bool) *time.Time {
	if (out.Status != models.StatusEnded && !out.CancelAtPeriodEnd) ||
		out.Rail != models.RailNMI ||
		out.RailSubscriptionID == "" ||
		out.CollectionPolicy == models.CollectionPolicyEngine ||
		providerConfirmedGone ||
		out.BookOnlyEnd ||
		isHistoricalBackfillEnd(ci, st, out) {
		return nil
	}
	coolingOff := ci.in.Controls.DeferredDeleteCoolingOff
	if out.EndReason != nil {
		switch *out.EndReason {
		case models.EndReasonChargeback, models.EndReasonMerchant, models.EndReasonRefund, models.EndReasonUser:
			coolingOff = 0
		}
	}
	var anchor time.Time
	switch {
	case out.CancelAtPeriodEnd && out.CurrentPeriodEndsAt != nil:
		if out.EndReason != nil && *out.EndReason == models.EndReasonMerchant {
			if out.CanceledAt != nil {
				anchor = out.CanceledAt.UTC()
			} else {
				anchor = ci.now
			}
		} else {
			anchor = out.CurrentPeriodEndsAt.UTC().Add(-nmiDeleteSafetyMargin)
			if out.CanceledAt != nil && !anchor.After(out.CanceledAt.UTC()) {
				anchor = out.CanceledAt.UTC()
			}
		}
	case out.CanceledAt != nil:
		anchor = out.CanceledAt.UTC().Add(coolingOff)
	case out.EndedAt != nil:
		anchor = out.EndedAt.UTC().Add(coolingOff)
	default:
		anchor = ci.now.Add(coolingOff)
	}
	return &anchor
}
