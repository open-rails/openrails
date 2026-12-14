package subscriptionderive

import (
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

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
	dunningEvPassOverRejected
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
	// Provider-owned subscriptions mirror provider past_due; OpenRails never
	// runs its own retry schedule or exhausts dunning locally.
	if st.collectionPolicy == models.CollectionPolicyProvider {
		return resolveProviderDunningMirror(ci, st, s2)
	}

	if s2.unpaidCycleDue == nil {
		return nil
	}
	due := *s2.unpaidCycleDue

	periodEnd := resolveDunningPeriodEnd(ci, st, due)
	method := resolveOpenInvoiceMethod(ci, due)
	c := collection.Case{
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
				events = append(events, dunningEvent{at: at, kind: dunningEvSkipped, id: f.ID, fact: f})
			}
		case FactCollectionResumed:
			if f.CollectionResumed != nil && (f.CollectionResumed.Due.IsZero() || f.CollectionResumed.Due.UTC().Equal(due)) {
				evAt := at
				if f.CollectionResumed.ResumedAt != nil && !f.CollectionResumed.ResumedAt.IsZero() {
					evAt = f.CollectionResumed.ResumedAt.UTC()
				}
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
			if s2.rejectedPassOverNext != nil {
				events = append(events, dunningEvent{at: at, kind: dunningEvPassOverRejected, id: f.ID, fact: f})
			}
		}
	}

	// NMI account-updater card advice without a decline: past NMIRebillDeadline,
	// pause collection and await a replacement payment method.
	if len(events) == 0 {
		if st.collectionPolicy == models.CollectionPolicyNMISchedule {
			if cutoffOut := checkNMIResumeCutoff(ci, st, s2, due, earliestDeclineAt, hasFailedAttempt); cutoffOut != nil {
				return cutoffOut
			}
		}
		if st.collectionPolicy == models.CollectionPolicyNMISchedule &&
			st.activeAdvice != "" &&
			!ci.now.Before(due.Add(NMIRebillDeadline)) {
			c.Wait = collection.WaitPaymentMethod
			if w, err := ci.policy.Window(c.CycleHours()); err == nil {
				end := c.Start().Add(w)
				c.EndsAt = &end
			}
			ds := collection.DeriveDunningStatePtr(models.StatusPastDue, st.collectionPolicy, c, true)
			return &DerivedDunningCase{
				Open:        true,
				Due:         c.Due,
				PeriodStart: c.PeriodStart,
				PeriodEnd:   c.PeriodEnd,
				Method:      c.Method,
				Wait:        c.Wait,
				EndsAt:      cloneTimePtr(c.EndsAt),
				State:       ds,
			}
		}
		return nil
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
			}

		case dunningEvSkipped:
			if !out.Open {
				at := ev.at
				c.NextAttemptAt = &at
				out.Open = true
			}

		case dunningEvCardAdvice:
			if st.collectionPolicy == models.CollectionPolicyNMISchedule && !out.Open && !ci.now.Before(due.Add(NMIRebillDeadline)) {
				c.Wait = collection.WaitPaymentMethod
				c.NextAttemptAt = nil
				if w, err := ci.policy.Window(c.CycleHours()); err == nil {
					end := c.Start().Add(w)
					c.EndsAt = &end
				}
				out.Open = true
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
			if most, err := ci.policy.MaxFailures(c.CycleHours()); err == nil && c.Declines >= most {
				c.Declines = most - 1
			}
			out.Open = true
			out.TerminalOutcome = 0
			out.TerminalAt = nil
			out.TerminalCertainty = ""
			out.IssuerDeferred = false
			id := ev.id
			out.WakeFactID = &id

		case dunningEvPassOverRejected:
			if out.Open && s2.rejectedPassOverNext != nil {
				waitEnd := s2.rejectedPassOverNext.Add(PeriodGrace)
				c.Close()
				c.Wait = collection.WaitProvider
				c.EndsAt = &waitEnd
			}

		case dunningEvAttempt:
			a := ev.attempt
			out.Open = true
			anyAttempt = true
			if a.Unrecorded {
				allRecorded = false
			}
			rail := a.Rail
			if rail == "" {
				rail = string(st.rail)
			}
			var classified decline.Result
			if a.Classified != nil {
				classified = *a.Classified
			} else {
				classified = decline.ClassifyEvidence(decline.Evidence{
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

			ans := collection.Answer{
				Decline:           classified,
				Action:            a.ActionOverride,
				At:                ev.at,
				RetryAfter:        a.RetryAfter,
				Customer:          a.CustomerAttempt && !a.Terminal,
				Terminal:          a.Terminal,
				ProviderRetries:   st.collectionPolicy == models.CollectionPolicyNMISchedule,
				ProviderGraceEnds: laterOf(due, ev.at).Add(PeriodGrace),
			}

			dec, err := collection.Decline(ci.policy, c, ans)
			if err != nil {
				if errors.Is(err, collection.ErrUnknownCycle) {
					out.UnknownCycle = true
					c.NextAttemptAt = nil
				}
				continue
			}
			c = dec.Case
			aid := a.ID
			out.TriggerAttemptID = &aid
			out.TriggerAttempt = cloneAttemptPtr(a)

			switch dec.Outcome {
			case collection.NonRecoverable:
				out.TerminalOutcome = collection.NonRecoverable
				at := ev.at
				out.TerminalAt = &at
				out.TerminalCertainty = collection.CertaintyNonRetryableDecline
				out.IssuerDeferred = false
			case collection.Exhausted:
				out.TerminalOutcome = collection.Exhausted
				at := ev.at
				out.TerminalAt = &at
				out.IssuerDeferred = dec.IssuerDeferred
				if allRecorded && anyAttempt {
					out.TerminalCertainty = collection.CertaintyDunningExhausted
				} else {
					out.TerminalCertainty = ""
				}
			}
		}
	}

	if !out.Open {
		return nil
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
		graceEnd := laterOf(due, ci.now).Add(PeriodGrace)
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
	// exists for the current unpaid due, mirror past_due.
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
				graceEnd := laterOf(due, at).Add(PeriodGrace)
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
	if st.cycle.known() {
		return st.cycle.add(due, 1)
	}
	for i := len(ci.invoices) - 1; i >= 0; i-- {
		inv := ci.invoices[i]
		if inv.PeriodStartsAt != nil && inv.PeriodEndsAt != nil && withinOneDay(*inv.PeriodStartsAt, due) && inv.PeriodEndsAt.After(due) {
			return inv.PeriodEndsAt.UTC()
		}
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

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
