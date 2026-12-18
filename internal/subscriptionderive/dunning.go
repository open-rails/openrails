package subscriptionderive

import (
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/collection"
)

type dunningEventKind int

const (
	dunningEvResumed dunningEventKind = iota + 1
	dunningEvSkipped
	dunningEvAttempt
	dunningEvCardAdvice
	dunningEvMethodWakeup
	dunningEvPassOver
	dunningEvAuthorizationLimit
)

type dunningEvent struct {
	at      time.Time
	kind    dunningEventKind
	id      uuid.UUID
	attempt *AttemptFact
	fact    *Fact
	retryAt time.Time
}

type dunningReplayConfig struct {
	due        time.Time
	isEngine   bool
	isNMISched bool
	resumed    *nmiResumedCase
}

type collectedDunningEvents struct {
	events             []dunningEvent
	hasFailedAttempt   bool
	hasOwnAttempt      bool
	hasSkipOrResume    bool
	hasBlockingDecline bool
	earliestDeclineAt  time.Time
	latestPreResume    *AttemptFact
}

type dunningReplayState struct {
	c             collection.Case
	out           *DerivedDunningCase
	allRecorded   bool
	anyAttempt    bool
	anyOwnAttempt bool
}

// resolveStage3 replays all dunning-relevant attempts and facts for the
// current unpaid cycle purely through collection.Decline.
func resolveStage3(ci canonicalInput, st stage1State, s2 stage2Result, rp railPolicy) *DerivedDunningCase {
	dunning := rp.resolveDunning(ci, st, s2)
	if dunning == nil {
		return nil
	}
	var handoffAt time.Time
	for _, action := range ci.actions {
		if action.RenewalHandoffDueAt.Equal(dunning.Due) {
			handoffAt = laterOf(handoffAt, action.RenewalHandoffAt)
		}
	}
	if handoffAt.IsZero() {
		return dunning
	}
	if a := dunning.TriggerAttempt; a != nil && !a.Unrecorded && a.AttemptedAt.After(handoffAt) {
		dunning.RetryHandoffResolved = true
		return dunning
	}
	// The old decline must not restore work after the retry's staff handoff.
	dunning.Open = true
	dunning.NextAttemptAt, dunning.EndsAt, dunning.TerminalAt = nil, nil, nil
	dunning.Wait, dunning.TerminalOutcome, dunning.TerminalCertainty = collection.WaitNone, 0, ""
	dunning.RetryReason, dunning.ScheduledWindow = "", ""
	c := dunningToCollectionCase(*dunning)
	dunning.State = collection.DeriveDunningStatePtr(models.StatusPastDue, st.collectionPolicy, c, true)
	return dunning
}

// replayDunningEvents is the unified dunning reducer for engine renewals,
// standard NMI schedule cycles, and resumed NMI schedule cycles.
func replayDunningEvents(ci canonicalInput, st stage1State, s2 stage2Result, cfg dunningReplayConfig) *DerivedDunningCase {
	due := cfg.due
	col := collectDunningEvents(ci, st, s2, cfg)

	// On a resumed NMI case, enforce the 6-month ResumeCutoff before replaying post-resume work.
	if cfg.resumed != nil {
		if cutoffOut := checkNMIResumeCutoff(ci, st, s2, due, col.earliestDeclineAt, col.hasFailedAttempt); cutoffOut != nil {
			if col.latestPreResume != nil {
				aid := col.latestPreResume.ID
				cutoffOut.TriggerAttemptID = &aid
				cutoffOut.TriggerAttempt = cloneAttemptPtr(col.latestPreResume)
			}
			return cutoffOut
		}
	}

	periodEnd := resolveDunningPeriodEnd(ci, st, due)
	method := resolveOpenInvoiceMethod(ci, due)
	invoiceID := resolveDunningInvoiceID(ci, due)
	c := collection.Case{
		InvoiceID:   invoiceID,
		Due:         due,
		PeriodStart: due,
		PeriodEnd:   periodEnd,
		Renewal:     true,
		Method:      method,
	}

	if cfg.resumed == nil {
		if len(col.events) == 0 {
			return replayNoEventsFallback(ci, st, s2, cfg, c, col)
		}
		// On NMI schedules whose unpaid due is already past its dunning window with
		// only provider-schedule soft declines (no OpenRails attempts, skip/resume,
		// or live future observation for detectNMIResumedCase), wait for psp_reads
		// to observe the live schedule rather than replaying stale provider declines
		// on an expired window; still enforce the 6-month ResumeCutoff.
		if cfg.isNMISched && col.hasFailedAttempt && !col.hasOwnAttempt && !col.hasSkipOrResume && !col.hasBlockingDecline {
			if w, err := ci.policy.Window(c.CycleHours()); err == nil && ci.now.Sub(due) > w {
				return checkNMIResumeCutoff(ci, st, s2, due, col.earliestDeclineAt, col.hasFailedAttempt)
			}
		}
	}

	rs := &dunningReplayState{
		c: c,
		out: &DerivedDunningCase{
			Due:         c.Due,
			PeriodStart: c.PeriodStart,
			PeriodEnd:   c.PeriodEnd,
			Method:      c.Method,
		},
		allRecorded: true,
	}

	if cfg.resumed != nil {
		resumedAt := cfg.resumed.resumedAt
		nextAt := resumedAt
		if cfg.resumed.deferredTo != nil && cfg.resumed.deferredTo.After(nextAt) {
			nextAt = *cfg.resumed.deferredTo
		}
		rs.c.ResumedAt = &resumedAt
		rs.c.NextAttemptAt = &nextAt
		rs.out.Open = true

		// Pre-resume soft declines spend none of the resumed case's retry budget.
		// A blocking latest pre-resume decline still prevents automatic retries.
		if a := col.latestPreResume; a != nil {
			verdict := classifyAttempt(a, st.rail)
			act := verdict.Action
			if a.ActionOverride == decline.NonRecoverable ||
				(a.ActionOverride == decline.FixPaymentMethod && act != decline.NonRecoverable) {
				act = a.ActionOverride
			}
			if act == decline.FixPaymentMethod || act == decline.NonRecoverable {
				applyDunningAttempt(ci, st, due, a.AttemptedAt.UTC(), a, rs)
			}
		}
	}

	slices.SortFunc(col.events, func(a, b dunningEvent) int {
		if cmp := compareTime(a.at, b.at); cmp != 0 {
			return cmp
		}
		if a.kind != b.kind {
			return int(a.kind) - int(b.kind)
		}
		return compareUUID(a.id, b.id)
	})

	for _, ev := range col.events {
		applyDunningEvent(ci, st, s2, cfg, due, periodEnd, method, invoiceID, ev, rs)
	}

	if cfg.isEngine &&
		rs.out.TerminalOutcome == 0 &&
		st.activeAdvice != "" &&
		(st.activeAdvice != billing.DeclineCallIssuer || !st.activeAdviceAt.Before(s2.latestSettledPaymentAt)) &&
		rs.c.Wait != collection.WaitPaymentMethod {
		pauseCaseForCardAdvice(ci.policy, &rs.c, rs.out, st.activeAdvice)
	}

	if !rs.out.Open {
		return nil
	}

	applyDunningPostSteps(ci, st, s2, cfg, due, col, rs)

	// NMI 6-month ResumeCutoff check on non-resumed cycles (resumed checked upfront).
	if cfg.isNMISched && cfg.resumed == nil && rs.out.TerminalOutcome != collection.NonRecoverable {
		if cutoffOut := checkNMIResumeCutoff(ci, st, s2, due, col.earliestDeclineAt, col.hasFailedAttempt); cutoffOut != nil {
			cutoffOut.TriggerAttemptID = rs.out.TriggerAttemptID
			cutoffOut.TriggerAttempt = rs.out.TriggerAttempt
			return cutoffOut
		}
	}

	// NMI 72h cutoff: suppress manual_rebill and wait for NMI's next scheduled
	// rebill when now is within 72h of next_billing_at.
	if cfg.isNMISched && rs.out.TerminalOutcome == 0 && rs.c.Wait == collection.WaitNone {
		if nextPtr := liveScheduleNextBilling(st); nextPtr != nil {
			next := nextPtr.UTC()
			if next.After(due) && collection.WithinNMIDunningCutoff(ci.now, next) {
				waitEnd := next.Add(PeriodGrace)
				rs.c.NextAttemptAt = nil
				rs.c.RetryReason, rs.c.ScheduledWindow = "", ""
				rs.c.Wait = collection.WaitProvider
				rs.c.EndsAt = &waitEnd
			}
		}
	}

	return finalizeDunningOutput(st.collectionPolicy, rs)
}

func collectDunningEvents(ci canonicalInput, st stage1State, s2 stage2Result, cfg dunningReplayConfig) collectedDunningEvents {
	due := cfg.due
	dueFloor := due.Add(-AlignmentSlack(s2.periodStart, &due))
	var paidFloor time.Time
	if cfg.resumed != nil && s2.paidThrough != nil {
		paidFloor = s2.paidThrough.Add(-AlignmentSlack(s2.periodStart, s2.paidThrough))
	}

	var col collectedDunningEvents

	for i := range ci.attempts {
		a := &ci.attempts[i]
		if a.Kind == "verify" || a.Outcome == "approved" {
			continue
		}
		at := a.AttemptedAt.UTC()
		if !s2.latestSettledPaymentAt.IsZero() && !at.After(s2.latestSettledPaymentAt) {
			continue
		}
		if cfg.resumed != nil {
			if !paidFloor.IsZero() && at.Before(paidFloor) && (a.PeriodStartsAt == nil || !withinOneDay(*a.PeriodStartsAt, due)) {
				continue
			}
			col.hasFailedAttempt = true
			if col.earliestDeclineAt.IsZero() || at.Before(col.earliestDeclineAt) {
				col.earliestDeclineAt = at
			}
			isPreResume := (a.ProviderSchedule && !at.After(cfg.resumed.resumedAt)) || at.Before(cfg.resumed.resumedAt)
			if isPreResume {
				if col.latestPreResume == nil || at.After(col.latestPreResume.AttemptedAt.UTC()) {
					col.latestPreResume = a
				}
				continue
			}
			if !at.Before(dueFloor) || (a.PeriodStartsAt != nil && withinOneDay(*a.PeriodStartsAt, due)) {
				col.events = append(col.events, dunningEvent{at: at, kind: dunningEvAttempt, id: a.ID, attempt: a})
			}
			continue
		}

		if at.Before(dueFloor) && (a.PeriodStartsAt == nil || !withinOneDay(*a.PeriodStartsAt, due)) {
			continue
		}
		col.hasFailedAttempt = true
		if !a.ProviderSchedule {
			col.hasOwnAttempt = true
		}
		act := a.ActionOverride
		if act == "" {
			act = classifyAttempt(a, st.rail).Action
		}
		if act == decline.NonRecoverable || act == decline.FixPaymentMethod {
			col.hasBlockingDecline = true
		}
		if col.earliestDeclineAt.IsZero() || at.Before(col.earliestDeclineAt) {
			col.earliestDeclineAt = at
		}
		col.events = append(col.events, dunningEvent{at: at, kind: dunningEvAttempt, id: a.ID, attempt: a})
	}

	for i := range ci.facts {
		f := &ci.facts[i]
		at := f.EffectiveAt.UTC()
		if !s2.latestSettledPaymentAt.IsZero() && !at.After(s2.latestSettledPaymentAt) {
			continue
		}
		switch f.Type {
		case FactRenewalSkipped:
			if cfg.resumed == nil && f.RenewalSkipped != nil && (f.RenewalSkipped.PeriodStart.IsZero() || f.RenewalSkipped.PeriodStart.UTC().Equal(due)) {
				col.hasSkipOrResume = true
				col.events = append(col.events, dunningEvent{at: at, kind: dunningEvSkipped, id: f.ID, fact: f})
			}
		case FactCollectionResumed:
			if cfg.resumed == nil && f.CollectionResumed != nil && (f.CollectionResumed.Due.IsZero() || withinOneDay(f.CollectionResumed.Due, due)) {
				evAt := at
				if f.CollectionResumed.ResumedAt != nil && !f.CollectionResumed.ResumedAt.IsZero() {
					evAt = f.CollectionResumed.ResumedAt.UTC()
				}
				col.hasSkipOrResume = true
				col.events = append(col.events, dunningEvent{at: evAt, kind: dunningEvResumed, id: f.ID, fact: f})
			}
		case FactCardAdviceObserved:
			if f.CardAdvice != nil && f.CardAdvice.Reason != "" && !at.Before(dueFloor) {
				col.events = append(col.events, dunningEvent{at: at, kind: dunningEvCardAdvice, id: f.ID, fact: f})
			}
		case FactPaymentMethodUpdated:
			if f.PaymentMethod != nil && f.PaymentMethod.Replaced && !at.Before(dueFloor) {
				col.events = append(col.events, dunningEvent{at: at, kind: dunningEvMethodWakeup, id: f.ID, fact: f})
			}
		case FactRecurringAgreementRestored:
			if !at.Before(dueFloor) {
				col.events = append(col.events, dunningEvent{at: at, kind: dunningEvMethodWakeup, id: f.ID, fact: f})
			}
		case FactNMIPassOver:
			if f.PassOver != nil && f.PassOver.FromDue.Equal(due) && f.PassOver.NextBillingAt.After(due) {
				col.events = append(col.events, dunningEvent{at: at, kind: dunningEvPassOver, id: f.ID, fact: f})
			}
		}
	}

	for _, a := range ci.actions {
		if a.Kind == IntentSubscriptionCollection && a.AuthorizationDueAt.Equal(due) &&
			a.AuthorizationDeferredAt.After(s2.latestSettledPaymentAt) && !a.AuthorizationDeferredAt.After(ci.now) {
			col.events = append(col.events, dunningEvent{
				at: a.AuthorizationDeferredAt, kind: dunningEvAuthorizationLimit, id: a.ID, retryAt: a.AuthorizationRetryAt,
			})
		}
	}
	return col
}

func replayNoEventsFallback(
	ci canonicalInput,
	st stage1State,
	s2 stage2Result,
	cfg dunningReplayConfig,
	c collection.Case,
	col collectedDunningEvents,
) *DerivedDunningCase {
	if cfg.isNMISched {
		if cutoffOut := checkNMIResumeCutoff(ci, st, s2, cfg.due, col.earliestDeclineAt, col.hasFailedAttempt); cutoffOut != nil {
			return cutoffOut
		}
	}
	adviceActive := st.activeAdvice != "" &&
		(st.activeAdvice != billing.DeclineCallIssuer || !st.activeAdviceAt.Before(s2.latestSettledPaymentAt))
	if adviceActive &&
		((cfg.isNMISched && !ci.now.Before(cfg.due.Add(NMIRebillDeadline))) || cfg.isEngine) {
		out := &DerivedDunningCase{
			Due:         c.Due,
			PeriodStart: c.PeriodStart,
			PeriodEnd:   c.PeriodEnd,
			Method:      c.Method,
		}
		pauseCaseForCardAdvice(ci.policy, &c, out, st.activeAdvice)
		out.Wait = c.Wait
		out.EndsAt = cloneTimePtr(c.EndsAt)
		out.State = collection.DeriveDunningStatePtr(models.StatusPastDue, st.collectionPolicy, c, true)
		return out
	}
	return nil
}

func pauseCaseForCardAdvice(policy collection.Policy, c *collection.Case, out *DerivedDunningCase, reason billing.DeclineReason) {
	c.Wait = collection.WaitPaymentMethod
	c.NextAttemptAt = nil
	c.AdvisedAt = nil
	c.RetryReason, c.ScheduledWindow = "", ""
	if w, err := policy.Window(c.CycleHours()); err == nil {
		end := c.Start().Add(w)
		c.EndsAt = &end
	}
	out.Open = true
	out.AdviceReason = reason
}

func applyDunningEvent(
	ci canonicalInput,
	st stage1State,
	s2 stage2Result,
	cfg dunningReplayConfig,
	due, periodEnd time.Time,
	method string,
	invoiceID uuid.UUID,
	ev dunningEvent,
	rs *dunningReplayState,
) {
	switch ev.kind {
	case dunningEvResumed:
		resumedAt := ev.at
		switch {
		case rs.out.Open && rs.c.Wait == collection.WaitPaymentMethod:
			rs.c.ResumedAt = &resumedAt
			if w, werr := ci.policy.Window(rs.c.CycleHours()); werr == nil {
				end := resumedAt.Add(w)
				rs.c.EndsAt = &end
			}
			rs.c.NextAttemptAt = nil
		case rs.out.Open && rs.c.Wait == collection.WaitNone && rs.c.Attempted() && rs.out.TerminalOutcome != collection.NonRecoverable:
			rs.c.ResumedAt = &resumedAt
			if rs.c.NextAttemptAt == nil || rs.c.NextAttemptAt.Before(resumedAt) {
				rs.c.NextAttemptAt = &resumedAt
			}
			clearTerminalOutcome(rs.out)
		default:
			rs.c = collection.Case{
				InvoiceID:     invoiceID,
				Due:           due,
				PeriodStart:   due,
				PeriodEnd:     periodEnd,
				Renewal:       true,
				Method:        method,
				ResumedAt:     &resumedAt,
				NextAttemptAt: &resumedAt,
			}
			rs.out.Open = true
			clearTerminalOutcome(rs.out)
			rs.allRecorded = true
			rs.anyOwnAttempt = false
		}

	case dunningEvSkipped:
		if !rs.out.Open {
			at := ev.at
			rs.c.NextAttemptAt = &at
			rs.out.Open = true
		}

	case dunningEvCardAdvice:
		var reason billing.DeclineReason
		if ev.fact != nil && ev.fact.CardAdvice != nil {
			reason = ev.fact.CardAdvice.Reason
		}
		if reason == "" {
			reason = st.activeAdvice
		}
		if reason == billing.DeclineCallIssuer && ev.at.Before(s2.latestSettledPaymentAt) {
			return
		}
		switch {
		case cfg.isNMISched:
			if rs.out.TerminalOutcome == 0 && rs.c.Wait == collection.WaitNone && !ci.now.Before(due.Add(NMIRebillDeadline)) {
				pauseCaseForCardAdvice(ci.policy, &rs.c, rs.out, reason)
			}
		case cfg.isEngine && rs.out.TerminalOutcome == 0:
			pauseCaseForCardAdvice(ci.policy, &rs.c, rs.out, reason)
		}

	case dunningEvMethodWakeup:
		if !rs.out.Open && rs.out.TerminalOutcome == 0 {
			return
		}
		// Exact ReplaceMethod wakeup: clear advice/wait, schedule immediate
		// retry, and clamp Declines to MaxFailures-1 so the new card gets
		// one attempt even if the old card exhausted or was held.
		at := ev.at
		rs.c.Method = collection.MethodChargeAutomatically
		rs.c.AdvisedAt = nil
		rs.c.Wait = collection.WaitNone
		rs.c.EndsAt = nil
		rs.c.NextAttemptAt = &at
		rs.c.RetryReason, rs.c.ScheduledWindow = "", ""
		if most, err := ci.policy.MaxFailures(rs.c.CycleHours()); err == nil && rs.c.Declines >= most {
			rs.c.Declines = most - 1
		}
		rs.out.Open = true
		clearTerminalOutcome(rs.out)
		rs.out.AdviceReason = ""
		id := ev.id
		rs.out.WakeFactID = &id

	case dunningEvPassOver:
		if rs.out.Open && rs.out.TerminalOutcome == 0 {
			waitEnd := ev.fact.PassOver.NextBillingAt.Add(PeriodGrace)
			rs.c.NextAttemptAt, rs.c.AdvisedAt = nil, nil
			rs.c.RetryReason, rs.c.ScheduledWindow = "", ""
			rs.c.Wait = collection.WaitProvider
			rs.c.EndsAt = &waitEnd
		}

	case dunningEvAuthorizationLimit:
		if rs.out.TerminalOutcome != 0 || rs.c.Wait == collection.WaitPaymentMethod {
			return
		}
		exhausted, err := rs.c.LimitAuthorizationRetry(ci.policy, ev.retryAt)
		if err != nil {
			rs.out.UnknownCycle = errors.Is(err, collection.ErrUnknownCycle)
			return
		}
		if exhausted {
			rs.out.Open = true
			rs.out.TerminalOutcome = collection.Exhausted
			rs.out.TerminalCertainty = collection.CertaintyDunningExhausted
			rs.out.TerminalAt = cloneTimePtr(&ev.at)
		}

	case dunningEvAttempt:
		applyDunningAttempt(ci, st, due, ev.at, ev.attempt, rs)
	}
}

func clearTerminalOutcome(out *DerivedDunningCase) {
	out.TerminalOutcome = 0
	out.TerminalAt = nil
	out.TerminalCertainty = ""
	out.IssuerDeferred = false
}

func applyDunningPostSteps(
	ci canonicalInput,
	_ stage1State,
	_ stage2Result,
	cfg dunningReplayConfig,
	due time.Time,
	_ collectedDunningEvents,
	rs *dunningReplayState,
) {
	if cfg.resumed != nil {
		if cfg.resumed.deferredTo != nil && rs.out.TerminalOutcome == 0 && rs.c.Wait == collection.WaitNone &&
			rs.c.NextAttemptAt != nil && cfg.resumed.deferredTo.After(*rs.c.NextAttemptAt) {
			d := *cfg.resumed.deferredTo
			rs.c.NextAttemptAt = &d
		}
		return
	}

	// Preserve budget deferral on an open resumed renewal invoice when explicit
	// FactCollectionResumed was later deferred via DeferResumedAttempt.
	if cfg.isNMISched && rs.out.TerminalOutcome == 0 && rs.c.Wait == collection.WaitNone && rs.c.ResumedAt != nil {
		for i := len(ci.invoices) - 1; i >= 0; i-- {
			inv := ci.invoices[i]
			if inv.Status == "open" && inv.BillKind == "renewal" && inv.PeriodStartsAt != nil && withinOneDay(*inv.PeriodStartsAt, due) && inv.DunningResumedAt != nil {
				if !rs.c.Attempted() && inv.DunningResumedAt.UTC().After(*rs.c.ResumedAt) {
					r := inv.DunningResumedAt.UTC()
					rs.c.ResumedAt = &r
					if rs.c.NextAttemptAt == nil || r.After(*rs.c.NextAttemptAt) {
						n := r
						rs.c.NextAttemptAt = &n
					}
				}
				if inv.NextAttemptAt != nil && rs.c.NextAttemptAt != nil && inv.NextAttemptAt.UTC().After(*rs.c.NextAttemptAt) {
					n := inv.NextAttemptAt.UTC()
					rs.c.NextAttemptAt = &n
				}
				break
			}
		}
	}
}

func finalizeDunningOutput(policy models.CollectionPolicy, rs *dunningReplayState) *DerivedDunningCase {
	rs.out.Method = rs.c.Method
	rs.out.Declines = rs.c.Declines
	rs.out.TransientDeclines = rs.c.TransientDeclines
	rs.out.DeclinedAt = cloneTimePtr(rs.c.DeclinedAt)
	rs.out.AdvisedAt = cloneTimePtr(rs.c.AdvisedAt)
	rs.out.NextAttemptAt = cloneTimePtr(rs.c.NextAttemptAt)
	rs.out.Wait = rs.c.Wait
	rs.out.EndsAt = cloneTimePtr(rs.c.EndsAt)
	rs.out.ResumedAt = cloneTimePtr(rs.c.ResumedAt)
	rs.out.RetryReason = rs.c.RetryReason
	rs.out.ScheduledWindow = rs.c.ScheduledWindow
	rs.out.State = collection.DeriveDunningStatePtr(models.StatusPastDue, policy, rs.c, true)
	return rs.out
}

func resolveProviderDunningMirror(ci canonicalInput, st stage1State, s2 stage2Result) *DerivedDunningCase {
	if st.latestObs != nil && st.latestObs.Status == ObsStatusPastDue {
		due := ci.now
		if s2.unpaidCycleDue != nil {
			due = *s2.unpaidCycleDue
		} else if st.latestObs.PeriodStartsAt != nil {
			due = st.latestObs.PeriodStartsAt.UTC()
		} else if s2.paidThrough != nil {
			due = *s2.paidThrough
		}
		periodEnd := resolveDunningPeriodEnd(ci, st, due)
		// Anchor provider grace to the earliest uninterrupted past_due
		// observation for this same cycle so an inconclusive post-grace probe
		// returning the unchanged past_due period does not slide grace forward.
		obsAt := st.latestObs.ObservedAt.UTC()
		for i := len(st.activeObs) - 2; i >= 0; i-- {
			prev := &st.activeObs[i]
			if prev.Status != ObsStatusPastDue {
				break
			}
			if !equalTimePtr(prev.PeriodStartsAt, st.latestObs.PeriodStartsAt) ||
				!equalTimePtr(prev.NextBillingAt, st.latestObs.NextBillingAt) {
				break
			}
			if !prev.ObservedAt.IsZero() && prev.ObservedAt.UTC().Before(obsAt) {
				obsAt = prev.ObservedAt.UTC()
			}
		}
		if obsAt.IsZero() {
			obsAt = ci.now
		}
		graceEnd := laterOf(due, obsAt).Add(PeriodGrace)
		if ci.now.After(graceEnd) {
			return nil
		}
		return buildProviderMirrorCase(st.collectionPolicy, due, periodEnd, graceEnd)
	}
	// If provider observation is not active for a future period and a failed attempt
	// exists for the current unpaid due, mirror past_due until its provider grace ends.
	if s2.unpaidCycleDue != nil && (st.latestObs == nil || st.latestObs.Status != ObsStatusActive || st.latestObs.NextBillingAt == nil || !st.latestObs.NextBillingAt.UTC().After(ci.now)) {
		due := *s2.unpaidCycleDue
		slack := AlignmentSlack(s2.periodStart, &due)
		cutoff := due.Add(-slack)
		for _, a := range ci.attempts {
			if a.Kind == "verify" || a.Outcome == "approved" {
				continue
			}
			at := a.AttemptedAt.UTC()
			if !s2.latestSettledPaymentAt.IsZero() && !at.After(s2.latestSettledPaymentAt) {
				continue
			}
			if !at.Before(cutoff) {
				periodEnd := resolveDunningPeriodEnd(ci, st, due)
				graceEnd := due.Add(PeriodGrace)
				if ci.now.After(graceEnd) {
					return nil
				}
				return buildProviderMirrorCase(st.collectionPolicy, due, periodEnd, graceEnd)
			}
		}
	}
	return nil
}

func buildProviderMirrorCase(policy models.CollectionPolicy, due, periodEnd, graceEnd time.Time) *DerivedDunningCase {
	c := collection.Case{
		Due:         due,
		PeriodStart: due,
		PeriodEnd:   periodEnd,
		Renewal:     true,
		Method:      collection.MethodChargeAutomatically,
		EndsAt:      &graceEnd,
	}
	return &DerivedDunningCase{
		Open:        true,
		Due:         due,
		PeriodStart: due,
		PeriodEnd:   periodEnd,
		Method:      c.Method,
		EndsAt:      &graceEnd,
		State:       collection.DeriveDunningStatePtr(models.StatusPastDue, policy, c, true),
	}
}

func checkNMIResumeCutoff(ci canonicalInput, st stage1State, s2 stage2Result, due, earliestDeclineAt time.Time, hasFailedAttempt bool) *DerivedDunningCase {
	if !hasFailedAttempt && !hasFactType(ci.facts, FactCollectionResumed) {
		return nil
	}
	// Only applies when the schedule is live or declined beyond the 6-month cutoff.
	var cutoffDue time.Time
	switch {
	case !s2.latestSettledPaymentAt.IsZero() && st.cycle.known():
		cutoffDue = st.cycle.add(s2.latestSettledPaymentAt, 1)
	case s2.paidThrough != nil:
		cutoffDue = *s2.paidThrough
	case st.startedAt != nil && st.cycle.known():
		cutoffDue = st.cycle.add(*st.startedAt, 1)
		if !earliestDeclineAt.IsZero() && earliestDeclineAt.Before(cutoffDue) {
			cutoffDue = earliestDeclineAt
		}
	case !earliestDeclineAt.IsZero():
		cutoffDue = earliestDeclineAt
	default:
		return nil
	}
	if !cutoffDue.AddDate(0, collection.ResumeCutoffMonths, 0).Before(ci.now) {
		return nil
	}
	// Require either a settled payment anchor or history covering ResumeCutoff.
	historyCoversCutoff := ci.in.Controls.HistoryCursor != nil && !ci.in.Controls.HistoryCursor.UTC().After(ci.now.AddDate(0, -collection.ResumeCutoffMonths, 0))
	if s2.latestSettledPaymentAt.IsZero() && !historyCoversCutoff {
		return nil
	}
	termAt := ci.now
	if st.providerReadAt != nil && !st.providerReadAt.IsZero() && !st.providerReadAt.UTC().After(ci.now) {
		termAt = st.providerReadAt.UTC()
	} else if st.latestObs != nil && !st.latestObs.ObservedAt.IsZero() && !st.latestObs.ObservedAt.UTC().After(ci.now) {
		termAt = st.latestObs.ObservedAt.UTC()
	} else if !earliestDeclineAt.IsZero() && !earliestDeclineAt.After(ci.now) {
		termAt = earliestDeclineAt
	}
	periodEnd := resolveDunningPeriodEnd(ci, st, due)
	c := collection.Case{
		Due:         due,
		PeriodStart: due,
		PeriodEnd:   periodEnd,
		Renewal:     true,
		Method:      collection.MethodChargeAutomatically,
	}
	return &DerivedDunningCase{
		Open:              true,
		Due:               due,
		PeriodStart:       due,
		PeriodEnd:         periodEnd,
		Method:            c.Method,
		TerminalOutcome:   collection.Exhausted,
		TerminalAt:        &termAt,
		TerminalCertainty: collection.CertaintyResumeCutoff,
		State:             collection.DeriveDunningStatePtr(models.StatusPastDue, st.collectionPolicy, c, true),
	}
}

func resolveDunningPeriodEnd(ci canonicalInput, st stage1State, due time.Time) time.Time {
	for i := len(ci.invoices) - 1; i >= 0; i-- {
		inv := ci.invoices[i]
		if inv.PeriodStartsAt != nil && inv.PeriodEndsAt != nil && withinOneDay(*inv.PeriodStartsAt, due) && inv.PeriodEndsAt.After(due) {
			return inv.PeriodEndsAt.UTC()
		}
	}
	if st.cycle.known() {
		return st.cycle.addAnchored(cycleAnchorOf(st), due, 1)
	}
	for i := len(ci.attempts) - 1; i >= 0; i-- {
		a := ci.attempts[i]
		if a.PeriodEndsAt != nil && a.PeriodEndsAt.After(due) {
			return a.PeriodEndsAt.UTC()
		}
	}
	if nextPtr := liveScheduleNextBilling(st); nextPtr != nil && nextPtr.After(due) {
		return nextPtr.UTC()
	}
	return time.Time{}
}

func cloneAttemptPtr(a *AttemptFact) *AttemptFact {
	if a == nil {
		return nil
	}
	cp := *a
	cp.InvoiceID = cloneUUIDPtr(a.InvoiceID)
	cp.PeriodStartsAt = cloneTimePtr(a.PeriodStartsAt)
	cp.PeriodEndsAt = cloneTimePtr(a.PeriodEndsAt)
	if a.Classified != nil {
		c := *a.Classified
		cp.Classified = &c
	}
	return &cp
}

func resolveOpenInvoiceMethod(ci canonicalInput, due time.Time) string {
	for i := len(ci.invoices) - 1; i >= 0; i-- {
		inv := ci.invoices[i]
		if inv.Status == "open" && inv.CollectionMethod != "" && inv.PeriodStartsAt != nil && withinOneDay(*inv.PeriodStartsAt, due) {
			return inv.CollectionMethod
		}
	}
	return collection.MethodChargeAutomatically
}

// resolveDunningInvoiceID resolves the renewal invoice ID for due so smart
// retry jitter uses the exact same seed as live collection.Decline.
func resolveDunningInvoiceID(ci canonicalInput, due time.Time) uuid.UUID {
	for _, inv := range ci.invoices {
		if inv.Status == "open" && inv.Origin == "subscription" && inv.BillKind == "renewal" &&
			inv.PeriodStartsAt != nil && inv.PeriodStartsAt.UTC().Equal(due.UTC()) {
			return inv.ID
		}
	}
	for _, inv := range ci.invoices {
		if inv.Origin == "subscription" && inv.BillKind == "renewal" &&
			inv.PeriodStartsAt != nil && withinOneDay(*inv.PeriodStartsAt, due) {
			return inv.ID
		}
	}
	for i := len(ci.attempts) - 1; i >= 0; i-- {
		a := ci.attempts[i]
		if a.InvoiceID != nil && *a.InvoiceID != uuid.Nil &&
			(a.PeriodStartsAt == nil || withinOneDay(*a.PeriodStartsAt, due)) {
			return *a.InvoiceID
		}
	}
	return uuid.Nil
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func classifyAttempt(a *AttemptFact, defaultRail models.Rail) decline.Result {
	if a.Classified != nil {
		return *a.Classified
	}
	rail := a.Rail
	if rail == "" {
		rail = string(defaultRail)
	}
	return decline.ClassifyEvidence(decline.Evidence{
		Rail:          rail,
		Code:          a.FailureCode,
		Text:          a.FailureText,
		IssuerCode:    a.IssuerCode,
		IssuerText:    a.IssuerText,
		AVS:           a.AVS,
		CVV:           a.CVV,
		Advice:        a.Advice,
		NetworkAdvice: a.NetworkAdvice,
	})
}

func applyDunningAttempt(
	ci canonicalInput,
	st stage1State,
	due time.Time,
	evAt time.Time,
	a *AttemptFact,
	rs *dunningReplayState,
) {
	rs.out.Open = true
	rs.anyAttempt = true
	if !a.ProviderSchedule {
		rs.anyOwnAttempt = true
	}
	if a.Unrecorded {
		rs.allRecorded = false
	}
	classified := classifyAttempt(a, st.rail)
	retryAfter := a.RetryAfter
	if retryAfter == 0 {
		retryAfter = classified.RetryAfter
	}
	seed := rs.c.InvoiceID
	if seed == uuid.Nil && a.InvoiceID != nil {
		seed = *a.InvoiceID
	}
	ans := collection.Answer{
		Decline:              classified,
		Action:               a.ActionOverride,
		At:                   evAt,
		RetryAfter:           retryAfter,
		AuthorizationRetryAt: a.AuthorizationRetryAt,
		Customer:             a.CustomerAttempt && !a.Terminal,
		Terminal:             a.Terminal,
		ProviderRetries:      st.collectionPolicy == models.CollectionPolicyNMISchedule,
		ProviderGraceEnds:    laterOf(due, evAt).Add(PeriodGrace),
		Timezone:             ci.in.RetryTimezone,
		JitterSeed:           seed,
	}

	dec, err := collection.Decline(ci.policy, rs.c, ans)
	if err != nil {
		if errors.Is(err, collection.ErrUnknownCycle) {
			rs.out.UnknownCycle = true
			rs.c.NextAttemptAt = nil
			rs.c.RetryReason, rs.c.ScheduledWindow = "", ""
		}
		return
	}
	rs.c = dec.Case
	aid := a.ID
	rs.out.TriggerAttemptID = &aid
	rs.out.TriggerAttempt = cloneAttemptPtr(a)

	switch dec.Outcome {
	case collection.NonRecoverable:
		rs.out.TerminalOutcome = collection.NonRecoverable
		at := evAt
		rs.out.TerminalAt = &at
		rs.out.TerminalCertainty = collection.CertaintyNonRetryableDecline
		rs.out.IssuerDeferred = false
	case collection.Exhausted:
		rs.out.TerminalOutcome = collection.Exhausted
		at := evAt
		rs.out.TerminalAt = &at
		rs.out.IssuerDeferred = dec.IssuerDeferred
		if rs.allRecorded && rs.anyAttempt && (st.collectionPolicy != models.CollectionPolicyNMISchedule || rs.anyOwnAttempt) {
			rs.out.TerminalCertainty = collection.CertaintyDunningExhausted
		} else {
			rs.out.TerminalCertainty = ""
		}
	}
	if dec.Terminal() && rs.out.TerminalCertainty != "" && rs.out.ConfirmedFailureAt == nil &&
		!a.Unrecorded && !a.ProviderSchedule &&
		(st.collectionPolicy == models.CollectionPolicyEngine || !evAt.Before(ci.in.Controls.EvidenceFloor)) {
		rs.out.ConfirmedFailureAt = cloneTimePtr(rs.out.TerminalAt)
	}
}

type nmiResumedCase struct {
	due        time.Time
	resumedAt  time.Time
	deferredTo *time.Time
}

// detectNMIResumedCase detects an NMI schedule renewal missed during a pause
// (or already carrying a resumed renewal case) when no explicit
// FactCollectionResumed fact governs the cycle.
func detectNMIResumedCase(ci canonicalInput, st stage1State, s2 stage2Result) *nmiResumedCase {
	if st.collectionPolicy != models.CollectionPolicyNMISchedule {
		return nil
	}
	for i := len(ci.facts) - 1; i >= 0; i-- {
		f := ci.facts[i]
		if f.Type == FactCollectionResumed && (s2.latestSettledPaymentAt.IsZero() || f.EffectiveAt.UTC().After(s2.latestSettledPaymentAt)) {
			return nil
		}
	}

	// 1. Open resumed renewal invoice (preserves budget deferrals from DeferResumedAttempt).
	for i := len(ci.invoices) - 1; i >= 0; i-- {
		inv := ci.invoices[i]
		if inv.Status != "open" || inv.BillKind != "renewal" || inv.PeriodStartsAt == nil || inv.DunningResumedAt == nil {
			continue
		}
		invDue := inv.PeriodStartsAt.UTC()
		if s2.paidThrough != nil && invDue.Before(*s2.paidThrough) {
			continue
		}
		if !s2.latestSettledPaymentAt.IsZero() && !invDue.After(s2.latestSettledPaymentAt) {
			continue
		}
		resumedAt := inv.DunningResumedAt.UTC()
		var deferredTo *time.Time
		if inv.NextAttemptAt != nil && inv.NextAttemptAt.UTC().After(resumedAt) {
			t := inv.NextAttemptAt.UTC()
			deferredTo = &t
		}
		return &nmiResumedCase{
			due:        invDue,
			resumedAt:  resumedAt,
			deferredTo: deferredTo,
		}
	}

	// 2. Post-pause OpenRails-owned attempts on a cycle after PaidThrough
	// (keeps post-exhaustion re-derivation stable after the open invoice closes).
	if s2.paidThrough != nil {
		paid := *s2.paidThrough
		var latestDue time.Time
		var earliestOwnAt time.Time
		for i := range ci.attempts {
			a := &ci.attempts[i]
			if a.Kind == "verify" || a.Outcome == "approved" || a.ProviderSchedule || a.PeriodStartsAt == nil {
				continue
			}
			at := a.AttemptedAt.UTC()
			if !s2.latestSettledPaymentAt.IsZero() && !at.After(s2.latestSettledPaymentAt) {
				continue
			}
			ps := a.PeriodStartsAt.UTC()
			if !ps.After(paid) {
				continue
			}
			if latestDue.IsZero() || ps.After(latestDue) {
				latestDue = ps
				earliestOwnAt = at
			} else if ps.Equal(latestDue) && at.Before(earliestOwnAt) {
				earliestOwnAt = at
			}
		}
		if !latestDue.IsZero() {
			return &nmiResumedCase{
				due:       latestDue,
				resumedAt: earliestOwnAt,
			}
		}
	}

	// 3. Pause-resume detection on a live NMI schedule whose paid-through is
	// beyond its dunning window with provider-schedule declines and no
	// OpenRails-owned case already run on the paid-through cycle.
	nextPtr := liveScheduleNextBilling(st)
	if !st.cycle.known() || s2.paidThrough == nil || nextPtr == nil || !nextPtr.UTC().After(ci.now) {
		return nil
	}
	paid := *s2.paidThrough
	window, err := ci.policy.Window(st.cycle.hoursAt(paid))
	if err != nil || ci.now.Sub(paid) <= window {
		return nil
	}
	paidFloor := paid.Add(-AlignmentSlack(s2.periodStart, s2.paidThrough))
	next := nextPtr.UTC()
	resumeDue := st.cycle.add(next, -1)
	if resumeDue.After(ci.now) {
		resumeDue = ci.now
	}
	if resumeDue.Before(paid) {
		resumeDue = paid
	}
	hasDecline := false
	for i := range ci.attempts {
		a := &ci.attempts[i]
		if a.Kind == "verify" || a.Outcome == "approved" {
			continue
		}
		at := a.AttemptedAt.UTC()
		if !s2.latestSettledPaymentAt.IsZero() && !at.After(s2.latestSettledPaymentAt) {
			continue
		}
		if at.Before(paidFloor) {
			continue
		}
		hasDecline = true
		if !a.ProviderSchedule {
			if resumeDue.Equal(paid) || a.PeriodStartsAt == nil || !withinOneDay(*a.PeriodStartsAt, resumeDue) {
				return nil
			}
		}
	}
	if !hasDecline {
		return nil
	}
	resumedAt := ci.now
	if st.providerReadAt != nil && !st.providerReadAt.IsZero() && !st.providerReadAt.UTC().After(ci.now) {
		resumedAt = st.providerReadAt.UTC()
	} else if st.latestLiveObs != nil && !st.latestLiveObs.ObservedAt.IsZero() && !st.latestLiveObs.ObservedAt.UTC().After(ci.now) {
		resumedAt = st.latestLiveObs.ObservedAt.UTC()
	}
	return &nmiResumedCase{
		due:       resumeDue,
		resumedAt: resumedAt,
	}
}
