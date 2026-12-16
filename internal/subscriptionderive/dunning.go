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
)

type dunningEvent struct {
	at      time.Time
	kind    dunningEventKind
	id      uuid.UUID
	attempt *AttemptFact
	fact    *Fact
}

// resolveStage3 replays all dunning-relevant attempts and facts for the
// current unpaid cycle purely through collection.Decline.
func resolveStage3(ci canonicalInput, st stage1State, s2 stage2Result) *DerivedDunningCase {
	dunning := replayDunning(ci, st, s2)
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

func replayDunning(ci canonicalInput, st stage1State, s2 stage2Result) *DerivedDunningCase {
	// Provider-owned subscriptions mirror provider past_due; OpenRails never
	// runs its own retry schedule or exhausts dunning locally.
	if st.collectionPolicy == models.CollectionPolicyProvider {
		return resolveProviderDunningMirror(ci, st, s2)
	}

	if s2.unpaidCycleDue == nil {
		return nil
	}
	due := *s2.unpaidCycleDue

	if resumed := detectNMIResumedCase(ci, st, s2, due); resumed != nil {
		return resolveResumedNMICase(ci, st, s2, resumed)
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

	slack := AlignmentSlack(s2.periodStart, &due)
	attemptFloor := due.Add(-slack)

	var events []dunningEvent
	var hasFailedAttempt bool
	var hasOwnAttempt bool
	var hasSkipOrResume bool
	var hasBlockingDecline bool
	var earliestDeclineAt time.Time

	for i := range ci.attempts {
		a := &ci.attempts[i]
		if a.Kind == "verify" || a.Outcome == "approved" {
			continue
		}
		at := a.AttemptedAt.UTC()
		if !s2.latestSettledPaymentAt.IsZero() && !at.After(s2.latestSettledPaymentAt) {
			continue
		}
		matchesCycle := !at.Before(attemptFloor) || (a.PeriodStartsAt != nil && withinOneDay(*a.PeriodStartsAt, due))
		if !matchesCycle {
			continue
		}
		hasFailedAttempt = true
		if !a.ProviderSchedule {
			hasOwnAttempt = true
		}
		act := a.ActionOverride
		if act == "" {
			act = classifyAttempt(a, st.rail).Action
		}
		if act == decline.NonRecoverable || act == decline.FixPaymentMethod {
			hasBlockingDecline = true
		}
		if earliestDeclineAt.IsZero() || at.Before(earliestDeclineAt) {
			earliestDeclineAt = at
		}
		events = append(events, dunningEvent{
			at:      at,
			kind:    dunningEvAttempt,
			id:      a.ID,
			attempt: a,
		})
	}

	for i := range ci.facts {
		f := &ci.facts[i]
		at := f.EffectiveAt.UTC()
		if !s2.latestSettledPaymentAt.IsZero() && !at.After(s2.latestSettledPaymentAt) {
			continue
		}
		switch f.Type {
		case FactRenewalSkipped:
			if f.RenewalSkipped != nil && (f.RenewalSkipped.PeriodStart.IsZero() || f.RenewalSkipped.PeriodStart.UTC().Equal(due)) {
				hasSkipOrResume = true
				events = append(events, dunningEvent{at: at, kind: dunningEvSkipped, id: f.ID, fact: f})
			}
		case FactCollectionResumed:
			if f.CollectionResumed != nil && (f.CollectionResumed.Due.IsZero() || f.CollectionResumed.Due.UTC().Equal(due)) {
				evAt := at
				if f.CollectionResumed.ResumedAt != nil && !f.CollectionResumed.ResumedAt.IsZero() {
					evAt = f.CollectionResumed.ResumedAt.UTC()
				}
				hasSkipOrResume = true
				events = append(events, dunningEvent{at: evAt, kind: dunningEvResumed, id: f.ID, fact: f})
			}
		case FactCardAdviceObserved:
			if f.CardAdvice != nil && f.CardAdvice.Reason != "" && !at.Before(attemptFloor) {
				events = append(events, dunningEvent{at: at, kind: dunningEvCardAdvice, id: f.ID, fact: f})
			}
		case FactPaymentMethodUpdated:
			if f.PaymentMethod != nil && f.PaymentMethod.Replaced && !at.Before(attemptFloor) {
				events = append(events, dunningEvent{at: at, kind: dunningEvMethodWakeup, id: f.ID, fact: f})
			}
		case FactRecurringAgreementRestored:
			if !at.Before(attemptFloor) {
				events = append(events, dunningEvent{at: at, kind: dunningEvMethodWakeup, id: f.ID, fact: f})
			}
		case FactNMIPassOver:
			if f.PassOver != nil && f.PassOver.FromDue.Equal(due) && f.PassOver.NextBillingAt.After(due) {
				events = append(events, dunningEvent{at: at, kind: dunningEvPassOver, id: f.ID, fact: f})
			}
		}
	}

	// Account-updater / card advice without a decline: pause collection and
	// await a replacement payment method.
	if len(events) == 0 {
		if st.collectionPolicy == models.CollectionPolicyNMISchedule {
			if cutoffOut := checkNMIResumeCutoff(ci, st, s2, due, earliestDeclineAt, hasFailedAttempt); cutoffOut != nil {
				return cutoffOut
			}
		}
		adviceActive := st.activeAdvice != "" &&
			(st.activeAdvice != billing.DeclineCallIssuer || !st.activeAdviceAt.Before(s2.latestSettledPaymentAt))
		if adviceActive &&
			((st.collectionPolicy == models.CollectionPolicyNMISchedule && !ci.now.Before(due.Add(NMIRebillDeadline))) ||
				st.collectionPolicy == models.CollectionPolicyEngine) {
			c.Wait = collection.WaitPaymentMethod
			c.NextAttemptAt = nil
			c.AdvisedAt = nil
			if w, err := ci.policy.Window(c.CycleHours()); err == nil {
				end := c.Start().Add(w)
				c.EndsAt = &end
			}
			ds := collection.DeriveDunningStatePtr(models.StatusPastDue, st.collectionPolicy, c, true)
			return &DerivedDunningCase{
				Open:         true,
				Due:          c.Due,
				PeriodStart:  c.PeriodStart,
				PeriodEnd:    c.PeriodEnd,
				Method:       c.Method,
				Wait:         c.Wait,
				EndsAt:       cloneTimePtr(c.EndsAt),
				State:        ds,
				AdviceReason: st.activeAdvice,
			}
		}
		return nil
	}

	// On NMI schedules whose unpaid due is already past its dunning window with
	// only provider-schedule soft declines (no OpenRails attempts, skip/resume,
	// or live future observation for detectNMIResumedCase), wait for psp_reads
	// to observe the live schedule rather than replaying stale provider declines
	// on an expired window; still enforce the 6-month ResumeCutoff.
	if st.collectionPolicy == models.CollectionPolicyNMISchedule &&
		hasFailedAttempt && !hasOwnAttempt && !hasSkipOrResume && !hasBlockingDecline {
		if w, err := ci.policy.Window(c.CycleHours()); err == nil && ci.now.Sub(due) > w {
			if cutoffOut := checkNMIResumeCutoff(ci, st, s2, due, earliestDeclineAt, hasFailedAttempt); cutoffOut != nil {
				return cutoffOut
			}
			return nil
		}
	}

	slices.SortFunc(events, func(a, b dunningEvent) int {
		if cmp := compareTime(a.at, b.at); cmp != 0 {
			return cmp
		}
		if a.kind != b.kind {
			return int(a.kind) - int(b.kind)
		}
		return compareUUID(a.id, b.id)
	})

	out := &DerivedDunningCase{
		Due:         c.Due,
		PeriodStart: c.PeriodStart,
		PeriodEnd:   c.PeriodEnd,
		Method:      c.Method,
	}

	allRecorded := true
	anyAttempt := false
	anyOwnAttempt := false

	for _, ev := range events {
		switch ev.kind {
		case dunningEvResumed:
			resumedAt := ev.at
			switch {
			case out.Open && c.Wait == collection.WaitPaymentMethod:
				// Anchor an expired awaiting_method window onto resumedAt so
				// the subscriber still gets a full card-update window.
				c.ResumedAt = &resumedAt
				if w, werr := ci.policy.Window(c.CycleHours()); werr == nil {
					end := resumedAt.Add(w)
					c.EndsAt = &end
				}
				c.NextAttemptAt = nil
			case out.Open && c.Wait == collection.WaitNone && c.Attempted() && out.TerminalOutcome != collection.NonRecoverable:
				// Anchor a backlogged or near-expiring retrying case onto
				// resumedAt while keeping its recorded decline evidence.
				c.ResumedAt = &resumedAt
				if c.NextAttemptAt == nil || c.NextAttemptAt.Before(resumedAt) {
					c.NextAttemptAt = &resumedAt
				}
				out.TerminalOutcome = 0
				out.TerminalAt = nil
				out.TerminalCertainty = ""
				out.IssuerDeferred = false
			default:
				// Resumed collection opens a fresh case on Due so earlier declines
				// during a pause do not consume this case's retry budget.
				c = collection.Case{
					InvoiceID:     invoiceID,
					Due:           due,
					PeriodStart:   due,
					PeriodEnd:     periodEnd,
					Renewal:       true,
					Method:        method,
					ResumedAt:     &resumedAt,
					NextAttemptAt: &resumedAt,
				}
				out.Open = true
				out.TerminalOutcome = 0
				out.TerminalAt = nil
				out.TerminalCertainty = ""
				out.IssuerDeferred = false
				allRecorded = true
				anyOwnAttempt = false
			}

		case dunningEvSkipped:
			if !out.Open {
				at := ev.at
				c.NextAttemptAt = &at
				out.Open = true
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
				continue
			}
			switch {
			case st.collectionPolicy == models.CollectionPolicyNMISchedule && !out.Open && !ci.now.Before(due.Add(NMIRebillDeadline)):
				c.Wait = collection.WaitPaymentMethod
				c.NextAttemptAt = nil
				c.AdvisedAt = nil
				c.RetryReason, c.ScheduledWindow = "", ""
				if w, err := ci.policy.Window(c.CycleHours()); err == nil {
					end := c.Start().Add(w)
					c.EndsAt = &end
				}
				out.Open = true
				out.AdviceReason = reason
			case st.collectionPolicy == models.CollectionPolicyEngine && out.TerminalOutcome == 0:
				c.Wait = collection.WaitPaymentMethod
				c.NextAttemptAt = nil
				c.AdvisedAt = nil
				c.RetryReason, c.ScheduledWindow = "", ""
				if w, err := ci.policy.Window(c.CycleHours()); err == nil {
					end := c.Start().Add(w)
					c.EndsAt = &end
				}
				out.Open = true
				out.AdviceReason = reason
			}

		case dunningEvMethodWakeup:
			if !out.Open && out.TerminalOutcome == 0 {
				continue
			}
			// Exact ReplaceMethod wakeup: clear advice/wait, schedule immediate
			// retry, and clamp Declines to MaxFailures-1 so the new card gets
			// one attempt even if the old card exhausted or was held.
			at := ev.at
			c.Method = collection.MethodChargeAutomatically
			c.AdvisedAt = nil
			c.Wait = collection.WaitNone
			c.EndsAt = nil
			c.NextAttemptAt = &at
			c.RetryReason, c.ScheduledWindow = "", ""
			if most, err := ci.policy.MaxFailures(c.CycleHours()); err == nil && c.Declines >= most {
				c.Declines = most - 1
			}
			out.Open = true
			out.TerminalOutcome = 0
			out.TerminalAt = nil
			out.TerminalCertainty = ""
			out.IssuerDeferred = false
			out.AdviceReason = ""
			id := ev.id
			out.WakeFactID = &id

		case dunningEvPassOver:
			if out.Open && out.TerminalOutcome == 0 {
				waitEnd := ev.fact.PassOver.NextBillingAt.Add(PeriodGrace)
				c.NextAttemptAt, c.AdvisedAt = nil, nil
				c.RetryReason, c.ScheduledWindow = "", ""
				c.Wait = collection.WaitProvider
				c.EndsAt = &waitEnd
			}

		case dunningEvAttempt:
			applyDunningAttempt(ci, st, due, ev.at, ev.attempt, &c, out, &allRecorded, &anyAttempt, &anyOwnAttempt)
		}
	}

	if st.collectionPolicy == models.CollectionPolicyEngine &&
		out.TerminalOutcome == 0 &&
		st.activeAdvice != "" &&
		(st.activeAdvice != billing.DeclineCallIssuer || !st.activeAdviceAt.Before(s2.latestSettledPaymentAt)) &&
		c.Wait != collection.WaitPaymentMethod {
		c.Wait = collection.WaitPaymentMethod
		c.NextAttemptAt = nil
		c.AdvisedAt = nil
		c.RetryReason, c.ScheduledWindow = "", ""
		if w, err := ci.policy.Window(c.CycleHours()); err == nil {
			end := c.Start().Add(w)
			c.EndsAt = &end
		}
		out.Open = true
		out.AdviceReason = st.activeAdvice
	}

	if !out.Open {
		return nil
	}

	// Preserve budget deferral on an open resumed renewal invoice when explicit
	// FactCollectionResumed was later deferred via DeferResumedAttempt.
	if st.collectionPolicy == models.CollectionPolicyNMISchedule && out.TerminalOutcome == 0 && c.Wait == collection.WaitNone && c.ResumedAt != nil {
		for i := len(ci.invoices) - 1; i >= 0; i-- {
			inv := ci.invoices[i]
			if inv.Status == "open" && inv.BillKind == "renewal" && inv.PeriodStartsAt != nil && withinOneDay(*inv.PeriodStartsAt, due) && inv.DunningResumedAt != nil {
				if !c.Attempted() && inv.DunningResumedAt.UTC().After(*c.ResumedAt) {
					r := inv.DunningResumedAt.UTC()
					c.ResumedAt = &r
					if c.NextAttemptAt == nil || r.After(*c.NextAttemptAt) {
						n := r
						c.NextAttemptAt = &n
					}
				}
				if inv.NextAttemptAt != nil && c.NextAttemptAt != nil && inv.NextAttemptAt.UTC().After(*c.NextAttemptAt) {
					n := inv.NextAttemptAt.UTC()
					c.NextAttemptAt = &n
				}
				break
			}
		}
	}

	// NMI 6-month ResumeCutoff check: if unpaid renewal due is older than 6 months
	// and not already ended by a non-recoverable decline, end unpaid under
	// CertaintyResumeCutoff once settled history covers the cutoff.
	if st.collectionPolicy == models.CollectionPolicyNMISchedule && out.TerminalOutcome != collection.NonRecoverable {
		if cutoffOut := checkNMIResumeCutoff(ci, st, s2, due, earliestDeclineAt, hasFailedAttempt); cutoffOut != nil {
			cutoffOut.TriggerAttemptID = out.TriggerAttemptID
			cutoffOut.TriggerAttempt = out.TriggerAttempt
			return cutoffOut
		}
	}

	// NMI 72h cutoff: suppress manual_rebill and wait for NMI's next scheduled
	// rebill when now is within 72h of next_billing_at.
	if st.collectionPolicy == models.CollectionPolicyNMISchedule &&
		out.TerminalOutcome == 0 &&
		c.Wait == collection.WaitNone {
		if nextPtr := liveScheduleNextBilling(st); nextPtr != nil {
			next := nextPtr.UTC()
			if next.After(due) && collection.WithinNMIDunningCutoff(ci.now, next) {
				waitEnd := next.Add(PeriodGrace)
				c.NextAttemptAt = nil
				c.RetryReason, c.ScheduledWindow = "", ""
				c.Wait = collection.WaitProvider
				c.EndsAt = &waitEnd
			}
		}
	}

	out.Method = c.Method
	out.Declines = c.Declines
	out.TransientDeclines = c.TransientDeclines
	out.DeclinedAt = cloneTimePtr(c.DeclinedAt)
	out.AdvisedAt = cloneTimePtr(c.AdvisedAt)
	out.NextAttemptAt = cloneTimePtr(c.NextAttemptAt)
	out.Wait = c.Wait
	out.EndsAt = cloneTimePtr(c.EndsAt)
	out.ResumedAt = cloneTimePtr(c.ResumedAt)
	out.RetryReason = c.RetryReason
	out.ScheduledWindow = c.ScheduledWindow
	out.State = collection.DeriveDunningStatePtr(models.StatusPastDue, st.collectionPolicy, c, true)

	return out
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
			State:       collection.DeriveDunningStatePtr(models.StatusPastDue, st.collectionPolicy, c, true),
		}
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
					State:       collection.DeriveDunningStatePtr(models.StatusPastDue, st.collectionPolicy, c, true),
				}
			}
		}
	}
	return nil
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
	c *collection.Case,
	out *DerivedDunningCase,
	allRecorded *bool,
	anyAttempt *bool,
	anyOwnAttempt *bool,
) {
	out.Open = true
	*anyAttempt = true
	if !a.ProviderSchedule {
		*anyOwnAttempt = true
	}
	if a.Unrecorded {
		*allRecorded = false
	}
	classified := classifyAttempt(a, st.rail)
	retryAfter := a.RetryAfter
	if retryAfter == 0 {
		retryAfter = classified.RetryAfter
	}
	seed := c.InvoiceID
	if seed == uuid.Nil && a.InvoiceID != nil {
		seed = *a.InvoiceID
	}
	ans := collection.Answer{
		Decline:           classified,
		Action:            a.ActionOverride,
		At:                evAt,
		RetryAfter:        retryAfter,
		Customer:          a.CustomerAttempt && !a.Terminal,
		Terminal:          a.Terminal,
		ProviderRetries:   st.collectionPolicy == models.CollectionPolicyNMISchedule,
		ProviderGraceEnds: laterOf(due, evAt).Add(PeriodGrace),
		Timezone:          ci.in.RetryTimezone,
		JitterSeed:        seed,
	}

	dec, err := collection.Decline(ci.policy, *c, ans)
	if err != nil {
		if errors.Is(err, collection.ErrUnknownCycle) {
			out.UnknownCycle = true
			c.NextAttemptAt = nil
		}
		return
	}
	*c = dec.Case
	aid := a.ID
	out.TriggerAttemptID = &aid
	out.TriggerAttempt = cloneAttemptPtr(a)

	switch dec.Outcome {
	case collection.NonRecoverable:
		out.TerminalOutcome = collection.NonRecoverable
		at := evAt
		out.TerminalAt = &at
		out.TerminalCertainty = collection.CertaintyNonRetryableDecline
		out.IssuerDeferred = false
	case collection.Exhausted:
		out.TerminalOutcome = collection.Exhausted
		at := evAt
		out.TerminalAt = &at
		out.IssuerDeferred = dec.IssuerDeferred
		if *allRecorded && *anyAttempt && (st.collectionPolicy != models.CollectionPolicyNMISchedule || *anyOwnAttempt) {
			out.TerminalCertainty = collection.CertaintyDunningExhausted
		} else {
			out.TerminalCertainty = ""
		}
	}
	if dec.Terminal() && out.TerminalCertainty != "" && out.ConfirmedFailureAt == nil &&
		!a.Unrecorded && !a.ProviderSchedule &&
		(st.collectionPolicy == models.CollectionPolicyEngine || !evAt.Before(ci.in.Controls.EvidenceFloor)) {
		out.ConfirmedFailureAt = cloneTimePtr(out.TerminalAt)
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
func detectNMIResumedCase(ci canonicalInput, st stage1State, s2 stage2Result, _ time.Time) *nmiResumedCase {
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
	if !st.cycle.known() || s2.paidThrough == nil || st.latestLiveObs == nil ||
		st.latestLiveObs.NextBillingAt == nil || !st.latestLiveObs.NextBillingAt.UTC().After(ci.now) {
		return nil
	}
	paid := *s2.paidThrough
	window, err := ci.policy.Window(st.cycle.hoursAt(paid))
	if err != nil || ci.now.Sub(paid) <= window {
		return nil
	}
	paidFloor := paid.Add(-AlignmentSlack(s2.periodStart, s2.paidThrough))
	next := st.latestLiveObs.NextBillingAt.UTC()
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
	} else if !st.latestLiveObs.ObservedAt.IsZero() && !st.latestLiveObs.ObservedAt.UTC().After(ci.now) {
		resumedAt = st.latestLiveObs.ObservedAt.UTC()
	}
	return &nmiResumedCase{
		due:       resumeDue,
		resumedAt: resumedAt,
	}
}

func resolveResumedNMICase(ci canonicalInput, st stage1State, s2 stage2Result, res *nmiResumedCase) *DerivedDunningCase {
	due := res.due
	resumedAt := res.resumedAt

	var earliestDeclineAt time.Time
	hasFailedAttempt := false
	var paidFloor time.Time
	if s2.paidThrough != nil {
		paidFloor = s2.paidThrough.Add(-AlignmentSlack(s2.periodStart, s2.paidThrough))
	}
	var latestPreResume *AttemptFact
	var postEvents []dunningEvent
	dueFloor := due.Add(-AlignmentSlack(s2.periodStart, &due))

	for i := range ci.attempts {
		a := &ci.attempts[i]
		if a.Kind == "verify" || a.Outcome == "approved" {
			continue
		}
		at := a.AttemptedAt.UTC()
		if !s2.latestSettledPaymentAt.IsZero() && !at.After(s2.latestSettledPaymentAt) {
			continue
		}
		if !paidFloor.IsZero() && at.Before(paidFloor) && (a.PeriodStartsAt == nil || !withinOneDay(*a.PeriodStartsAt, due)) {
			continue
		}
		hasFailedAttempt = true
		if earliestDeclineAt.IsZero() || at.Before(earliestDeclineAt) {
			earliestDeclineAt = at
		}
		isPreResume := (a.ProviderSchedule && !at.After(resumedAt)) || at.Before(resumedAt)
		if isPreResume {
			if latestPreResume == nil || at.After(latestPreResume.AttemptedAt.UTC()) {
				latestPreResume = a
			}
			continue
		}
		matchesCycle := !at.Before(dueFloor) || (a.PeriodStartsAt != nil && withinOneDay(*a.PeriodStartsAt, due))
		if matchesCycle {
			postEvents = append(postEvents, dunningEvent{
				at:      at,
				kind:    dunningEvAttempt,
				id:      a.ID,
				attempt: a,
			})
		}
	}

	// 6-month ResumeCutoff ends unpaid before making any charge unless a
	// post-resume non-recoverable decline already terminated the case.
	if cutoffOut := checkNMIResumeCutoff(ci, st, s2, due, earliestDeclineAt, hasFailedAttempt); cutoffOut != nil {
		if latestPreResume != nil {
			aid := latestPreResume.ID
			cutoffOut.TriggerAttemptID = &aid
			cutoffOut.TriggerAttempt = cloneAttemptPtr(latestPreResume)
		}
		return cutoffOut
	}

	for i := range ci.facts {
		f := &ci.facts[i]
		at := f.EffectiveAt.UTC()
		if !s2.latestSettledPaymentAt.IsZero() && !at.After(s2.latestSettledPaymentAt) {
			continue
		}
		switch f.Type {
		case FactCardAdviceObserved:
			if f.CardAdvice != nil && f.CardAdvice.Reason != "" && !at.Before(dueFloor) {
				postEvents = append(postEvents, dunningEvent{at: at, kind: dunningEvCardAdvice, id: f.ID, fact: f})
			}
		case FactPaymentMethodUpdated:
			if f.PaymentMethod != nil && f.PaymentMethod.Replaced && !at.Before(dueFloor) {
				postEvents = append(postEvents, dunningEvent{at: at, kind: dunningEvMethodWakeup, id: f.ID, fact: f})
			}
		case FactRecurringAgreementRestored:
			if !at.Before(dueFloor) {
				postEvents = append(postEvents, dunningEvent{at: at, kind: dunningEvMethodWakeup, id: f.ID, fact: f})
			}
		case FactNMIPassOver:
			if f.PassOver != nil && f.PassOver.FromDue.Equal(due) && f.PassOver.NextBillingAt.After(due) {
				postEvents = append(postEvents, dunningEvent{at: at, kind: dunningEvPassOver, id: f.ID, fact: f})
			}
		}
	}

	periodEnd := resolveDunningPeriodEnd(ci, st, due)
	method := resolveOpenInvoiceMethod(ci, due)
	invoiceID := resolveDunningInvoiceID(ci, due)
	nextAt := resumedAt
	if res.deferredTo != nil && res.deferredTo.After(nextAt) {
		nextAt = *res.deferredTo
	}
	c := collection.Case{
		InvoiceID:     invoiceID,
		Due:           due,
		PeriodStart:   due,
		PeriodEnd:     periodEnd,
		Renewal:       true,
		Method:        method,
		ResumedAt:     &resumedAt,
		NextAttemptAt: &nextAt,
	}
	out := &DerivedDunningCase{
		Open:        true,
		Due:         c.Due,
		PeriodStart: c.PeriodStart,
		PeriodEnd:   c.PeriodEnd,
		Method:      c.Method,
	}

	allRecorded := true
	anyAttempt := false
	anyOwnAttempt := false

	// Pre-resume soft declines spend none of the resumed case's retry budget.
	// A blocking latest pre-resume decline (fix_payment_method or non_recoverable)
	// still prevents automatic retries on a broken or stolen card.
	if latestPreResume != nil {
		verdict := classifyAttempt(latestPreResume, st.rail)
		act := verdict.Action
		if latestPreResume.ActionOverride == decline.NonRecoverable ||
			(latestPreResume.ActionOverride == decline.FixPaymentMethod && act != decline.NonRecoverable) {
			act = latestPreResume.ActionOverride
		}
		if act == decline.FixPaymentMethod || act == decline.NonRecoverable {
			applyDunningAttempt(ci, st, due, latestPreResume.AttemptedAt.UTC(), latestPreResume, &c, out, &allRecorded, &anyAttempt, &anyOwnAttempt)
		}
	}

	slices.SortFunc(postEvents, func(a, b dunningEvent) int {
		if cmp := compareTime(a.at, b.at); cmp != 0 {
			return cmp
		}
		if a.kind != b.kind {
			return int(a.kind) - int(b.kind)
		}
		return compareUUID(a.id, b.id)
	})

	for _, ev := range postEvents {
		switch ev.kind {
		case dunningEvCardAdvice:
			var reason billing.DeclineReason
			if ev.fact != nil && ev.fact.CardAdvice != nil {
				reason = ev.fact.CardAdvice.Reason
			}
			if reason == "" {
				reason = st.activeAdvice
			}
			if reason == billing.DeclineCallIssuer && ev.at.Before(s2.latestSettledPaymentAt) {
				continue
			}
			if c.Wait == collection.WaitNone && !c.Attempted() && !ci.now.Before(due.Add(NMIRebillDeadline)) {
				c.Wait = collection.WaitPaymentMethod
				c.NextAttemptAt = nil
				c.AdvisedAt = nil
				c.RetryReason, c.ScheduledWindow = "", ""
				if w, err := ci.policy.Window(c.CycleHours()); err == nil {
					end := c.Start().Add(w)
					c.EndsAt = &end
				}
				out.AdviceReason = reason
			}
		case dunningEvMethodWakeup:
			at := ev.at
			c.Method = collection.MethodChargeAutomatically
			c.AdvisedAt = nil
			c.Wait = collection.WaitNone
			c.EndsAt = nil
			c.NextAttemptAt = &at
			c.RetryReason, c.ScheduledWindow = "", ""
			if most, err := ci.policy.MaxFailures(c.CycleHours()); err == nil && c.Declines >= most {
				c.Declines = most - 1
			}
			out.Open = true
			out.TerminalOutcome = 0
			out.TerminalAt = nil
			out.TerminalCertainty = ""
			out.IssuerDeferred = false
			out.AdviceReason = ""
			id := ev.id
			out.WakeFactID = &id
		case dunningEvPassOver:
			if out.Open && out.TerminalOutcome == 0 {
				waitEnd := ev.fact.PassOver.NextBillingAt.Add(PeriodGrace)
				c.NextAttemptAt, c.AdvisedAt = nil, nil
				c.RetryReason, c.ScheduledWindow = "", ""
				c.Wait = collection.WaitProvider
				c.EndsAt = &waitEnd
			}
		case dunningEvAttempt:
			applyDunningAttempt(ci, st, due, ev.at, ev.attempt, &c, out, &allRecorded, &anyAttempt, &anyOwnAttempt)
		}
	}

	if res.deferredTo != nil && out.TerminalOutcome == 0 && c.Wait == collection.WaitNone && c.NextAttemptAt != nil && res.deferredTo.After(*c.NextAttemptAt) {
		d := *res.deferredTo
		c.NextAttemptAt = &d
	}

	if out.TerminalOutcome == 0 && c.Wait == collection.WaitNone {
		if nextPtr := liveScheduleNextBilling(st); nextPtr != nil {
			next := nextPtr.UTC()
			if next.After(due) && collection.WithinNMIDunningCutoff(ci.now, next) {
				waitEnd := next.Add(PeriodGrace)
				c.NextAttemptAt = nil
				c.RetryReason, c.ScheduledWindow = "", ""
				c.Wait = collection.WaitProvider
				c.EndsAt = &waitEnd
			}
		}
	}

	out.Method = c.Method
	out.Declines = c.Declines
	out.TransientDeclines = c.TransientDeclines
	out.DeclinedAt = cloneTimePtr(c.DeclinedAt)
	out.AdvisedAt = cloneTimePtr(c.AdvisedAt)
	out.NextAttemptAt = cloneTimePtr(c.NextAttemptAt)
	out.Wait = c.Wait
	out.EndsAt = cloneTimePtr(c.EndsAt)
	out.ResumedAt = cloneTimePtr(c.ResumedAt)
	out.RetryReason = c.RetryReason
	out.ScheduledWindow = c.ScheduledWindow
	out.State = collection.DeriveDunningStatePtr(models.StatusPastDue, st.collectionPolicy, c, true)

	return out
}
