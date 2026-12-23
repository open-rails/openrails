package subscriptionderive

import (
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
)

const nmiDeleteSafetyMargin = 48 * time.Hour

func isLiveProviderRead(source string) bool {
	return source == "probe" || source == "roster"
}

type lcState int

const (
	lcStateActive lcState = iota
	lcStateCAPE
	lcStateEnded
)

func lcStateOf(out DerivedSubscription) lcState {
	if out.Status == models.StatusActive {
		if out.CancelAtPeriodEnd {
			return lcStateCAPE
		}
		return lcStateActive
	}
	return lcStateEnded
}

type lcEventKind int

const (
	lcEvSpan lcEventKind = iota + 1
	lcEvCancel
	lcEvDispute
	lcEvProviderDead
	lcEvProviderPaused
	lcEvResume
	lcEvReinstate
	lcEvProviderDeadResolved
	lcEvCancelReasonOnly
)

type lcEvent struct {
	at      time.Time
	kind    lcEventKind
	id      uuid.UUID
	span    *PaidSpan
	fact    *Fact
	dispute *DisputeFact
	obs     *ObservationFact
}

type stage4EventMeta struct {
	latestReinstateAt      time.Time
	latestNoticeDisputedAt time.Time
	latestNoticeDisputed   *Fact
	latestTerminalHoldFact *Fact
}

type lcTransitionKey struct {
	state lcState
	kind  lcEventKind
}

type lcReplayCtx struct {
	ci                    canonicalInput
	st                    stage1State
	dunning               *DerivedDunningCase
	rp                    railPolicy
	meta                  stage4EventMeta
	out                   *DerivedSubscription
	chargeAfterCancelSeen map[uuid.UUID]bool
	providerConfirmedGone bool
}

type lcTransitionHandler func(ctx *lcReplayCtx, ev lcEvent)

var lcTransitionTable = map[lcTransitionKey]lcTransitionHandler{
	{lcStateActive, lcEvSpan}:                 handleSpanActive,
	{lcStateCAPE, lcEvSpan}:                   handleSpanCanceledOrEnded,
	{lcStateEnded, lcEvSpan}:                  handleSpanCanceledOrEnded,
	{lcStateActive, lcEvCancel}:               handleCancelEvent,
	{lcStateCAPE, lcEvCancel}:                 handleCancelEvent,
	{lcStateEnded, lcEvCancel}:                handleCancelEvent,
	{lcStateActive, lcEvCancelReasonOnly}:     handleCancelEvent,
	{lcStateCAPE, lcEvCancelReasonOnly}:       handleCancelEvent,
	{lcStateEnded, lcEvCancelReasonOnly}:      handleCancelEvent,
	{lcStateActive, lcEvDispute}:              handleDisputeEvent,
	{lcStateCAPE, lcEvDispute}:                handleDisputeEvent,
	{lcStateEnded, lcEvDispute}:               handleDisputeEvent,
	{lcStateCAPE, lcEvResume}:                 handleResumeEvent,
	{lcStateEnded, lcEvResume}:                handleResumeEvent,
	{lcStateActive, lcEvReinstate}:            handleReinstateActive,
	{lcStateCAPE, lcEvReinstate}:              handleReinstateNonActive,
	{lcStateEnded, lcEvReinstate}:             handleReinstateNonActive,
	{lcStateActive, lcEvProviderDead}:         handleProviderDeadActive,
	{lcStateActive, lcEvProviderDeadResolved}: handleProviderDeadActive,
	{lcStateCAPE, lcEvProviderDead}:           handleProviderDeadCAPE,
	{lcStateCAPE, lcEvProviderDeadResolved}:   handleProviderDeadCAPE,
	{lcStateEnded, lcEvProviderDead}:          handleProviderDeadEnded,
	{lcStateEnded, lcEvProviderDeadResolved}:  handleProviderDeadEnded,
	{lcStateActive, lcEvProviderPaused}:       handleProviderPausedActive,
}

func resolveStage4(ci canonicalInput, st stage1State, s2 stage2Result, dunning *DerivedDunningCase, rp railPolicy) (DerivedSubscription, bool) {
	out := seedStage4Output(ci, st, s2)
	events, meta := collectStage4Events(ci, st, s2)
	providerConfirmedGone := replayLifecycleEvents(ci, st, dunning, rp, events, meta, &out)
	finalizeStage4(ci, st, s2, dunning, rp, meta, &out)
	return out, providerConfirmedGone
}

// Phase 1: Seed DerivedSubscription from Stage 1/2 outputs and import baseline.
func seedStage4Output(ci canonicalInput, st stage1State, s2 stage2Result) DerivedSubscription {
	out := DerivedSubscription{
		SubscriptionID:                ci.in.SubscriptionID,
		MerchantID:                    ci.in.MerchantID,
		CustomerID:                    ci.in.CustomerID,
		PspID:                         st.pspID,
		Rail:                          st.rail,
		CollectionPolicy:              st.collectionPolicy,
		RailSubscriptionID:            st.railSubscriptionID,
		PriceID:                       st.priceID,
		ProductID:                     st.productID,
		Quantity:                      cloneIntPtr(st.quantity),
		PaymentMethodID:               cloneUUIDPtr(st.paymentMethodID),
		CalendarAnchorAt:              cloneTimePtr(st.calendarAnchorAt),
		AccessDurationHoursSnapshot:   cloneIntPtr(st.accessDurationHoursSnapshot),
		ProviderAccessDefaultSnapshot: st.providerAccessDefaultSnapshot,
		Pending:                       cloneScheduledChange(st.pending),
		ProviderTerms:                 cloneProviderTerms(st.providerTerms),
		PaymentMethodCleared:          st.paymentMethodCleared,
		QuantityCleared:               st.quantityCleared,
		PendingClearDecision:          st.pendingClearDecision,
		Status:                        models.StatusActive,
		StartedAt:                     cloneTimePtr(st.startedAt),
		UnpaidCycleDue:                cloneTimePtr(s2.unpaidCycleDue),
		ProviderReadAt:                cloneTimePtr(st.providerReadAt),
		DeletedAt:                     cloneTimePtr(st.deletedAt),
		PaidSpans:                     slices.Clone(s2.spans),
	}

	// Import baseline (status / cancel_at_period_end). An imported ended
	// subscription remains ended after provider reads settle unless explicitly
	// reinstated or revived by a revivable post-end payment.
	if !st.hasImport {
		return out
	}
	if st.importStatus == models.StatusEnded {
		out.Status = models.StatusEnded
		out.BookOnlyEnd = true
		r := models.EndReasonUnknown
		if st.importReason != nil && *st.importReason != "" {
			r = *st.importReason
		}
		out.EndReason = &r
		out.CanceledAt = cloneTimePtr(st.importCancelAt)
		out.EndedAt = cloneTimePtr(st.importEndedAt)
	} else if st.importCAPE {
		out.Status = models.StatusActive
		out.CancelAtPeriodEnd = true
		out.BookOnlyEnd = true
		r := models.EndReasonUser
		if st.importReason != nil && *st.importReason != "" {
			r = *st.importReason
		}
		out.EndReason = &r
		if st.importCancelAt != nil {
			out.CanceledAt = cloneTimePtr(st.importCancelAt)
		} else if !ci.in.CreatedAt.IsZero() {
			t := ci.in.CreatedAt.UTC()
			out.CanceledAt = &t
		} else {
			t := ci.now
			out.CanceledAt = &t
		}
	}
	return out
}

// Phase 2: Collect and canonically sort all Stage 4 lifecycle events.
func collectStage4Events(ci canonicalInput, st stage1State, s2 stage2Result) ([]lcEvent, stage4EventMeta) {
	var events []lcEvent
	var meta stage4EventMeta
	var latestLocalCancelAt time.Time

	for i := range s2.spans {
		sp := s2.spans[i]
		evAt := sp.EvidenceAt
		if evAt.IsZero() && sp.Start != nil {
			evAt = *sp.Start
		}
		if evAt.IsZero() {
			evAt = sp.End
		}
		var id uuid.UUID
		if sp.PaymentID != nil {
			id = *sp.PaymentID
		} else if sp.InvoiceID != nil {
			id = *sp.InvoiceID
		}
		cp := sp
		events = append(events, lcEvent{at: evAt.UTC(), kind: lcEvSpan, id: id, span: &cp})
	}

	for i := range ci.facts {
		f := &ci.facts[i]
		at := f.EffectiveAt.UTC()
		switch f.Type {
		case FactCancelRequested:
			if f.Cancel != nil && f.Cancel.ReasonOnly {
				events = append(events, lcEvent{at: at, kind: lcEvCancelReasonOnly, id: f.ID, fact: f})
			} else {
				if f.Source != "provider" && at.After(latestLocalCancelAt) {
					latestLocalCancelAt = at
				}
				events = append(events, lcEvent{at: at, kind: lcEvCancel, id: f.ID, fact: f})
			}
		case FactResumeRequested:
			events = append(events, lcEvent{at: at, kind: lcEvResume, id: f.ID, fact: f})
		case FactReinstateRequested:
			if f.Reinstate != nil && f.Reinstate.PeriodEnd.After(f.Reinstate.PeriodStart) {
				if at.After(meta.latestReinstateAt) {
					meta.latestReinstateAt = at
				}
				events = append(events, lcEvent{at: at, kind: lcEvReinstate, id: f.ID, fact: f})
			}
		case FactNoticeDisputed:
			if meta.latestNoticeDisputed == nil || !at.Before(meta.latestNoticeDisputedAt) {
				meta.latestNoticeDisputedAt = at
				meta.latestNoticeDisputed = f
			}
		case FactTerminalHoldRecorded:
			meta.latestTerminalHoldFact = f
		}
	}

	for i := range ci.disputes {
		d := &ci.disputes[i]
		if d.Status == "opened" || d.Status == "lost" || d.Status == "chargeback" {
			events = append(events, lcEvent{at: d.OccurredAt.UTC(), kind: lcEvDispute, id: d.ID, dispute: d})
		}
	}

	// Include provider-confirmed dead observations and externally paused NMI observations.
	for i := range st.activeObs {
		o := &st.activeObs[i]
		isDead := o.Status == ObsStatusCanceled || o.Status == ObsStatusExpired || (o.Status == ObsStatusAbsent && o.ExhaustiveRoster)
		if isDead {
			at := o.ObservedAt.UTC()
			kind := lcEvProviderDead
			resolvesDispute := isLiveProviderRead(o.Source) && !meta.latestNoticeDisputedAt.IsZero() && !o.ObservedAt.UTC().Before(meta.latestNoticeDisputedAt)
			if resolvesDispute {
				kind = lcEvProviderDeadResolved
			} else if o.CanceledAt != nil && !o.CanceledAt.IsZero() && !(st.rail == models.RailCCBill && o.Source == "webhook" && o.KeepsPaidTime) {
				// A CCBill paid cancellation mirror is excluded: it follows the
				// scheduled cancel fact rather than sorting before it.
				// Provider APIs (e.g. Stripe Unix seconds) truncate CanceledAt to
				// whole seconds; do not let sub-second truncation sort a provider
				// deletion response before the local cancel request that caused it.
				cAt := o.CanceledAt.UTC()
				sameSecondAfterLocalCancel := !latestLocalCancelAt.IsZero() &&
					!o.ObservedAt.UTC().Before(latestLocalCancelAt) &&
					cAt.Before(latestLocalCancelAt) &&
					latestLocalCancelAt.Sub(cAt) < time.Second
				if !sameSecondAfterLocalCancel {
					at = cAt
				}
			}
			events = append(events, lcEvent{at: at, kind: kind, id: o.ID, obs: o})
			continue
		}
		isLatest := st.latestObs != nil && o.ID == st.latestObs.ID && o.ObservedAt.Equal(st.latestObs.ObservedAt)
		if isLatest && st.rail == models.RailNMI && st.collectionPolicy == models.CollectionPolicyNMISchedule && o.Paused {
			events = append(events, lcEvent{at: o.ObservedAt.UTC(), kind: lcEvProviderPaused, id: o.ID, obs: o})
		}
	}

	slices.SortFunc(events, func(a, b lcEvent) int {
		if cmp := compareTime(a.at, b.at); cmp != 0 {
			return cmp
		}
		if a.kind != b.kind {
			return int(a.kind) - int(b.kind)
		}
		return compareUUID(a.id, b.id)
	})

	return events, meta
}

// Phase 3: Replay sorted lifecycle events through the declarative (state, event) transition table.
func replayLifecycleEvents(
	ci canonicalInput,
	st stage1State,
	dunning *DerivedDunningCase,
	rp railPolicy,
	events []lcEvent,
	meta stage4EventMeta,
	out *DerivedSubscription,
) bool {
	rctx := &lcReplayCtx{
		ci:                    ci,
		st:                    st,
		dunning:               dunning,
		rp:                    rp,
		meta:                  meta,
		out:                   out,
		chargeAfterCancelSeen: make(map[uuid.UUID]bool),
	}
	for _, ev := range events {
		if handler := lcTransitionTable[lcTransitionKey{lcStateOf(*out), ev.kind}]; handler != nil {
			handler(rctx, ev)
		}
	}
	return rctx.providerConfirmedGone
}

func resetToActive(ctx *lcReplayCtx) {
	ctx.out.Status = models.StatusActive
	ctx.out.CancelAtPeriodEnd = false
	ctx.out.EndReason = nil
	ctx.out.CancelReason = ""
	ctx.out.CanceledAt = nil
	ctx.out.EndedAt = nil
	ctx.out.DeletionScheduledAt = nil
	ctx.providerConfirmedGone = false
	ctx.out.BookOnlyEnd = false
}

func handleSpanActive(ctx *lcReplayCtx, ev lcEvent) {
	adoptSpan(ctx.out, *ev.span)
}

func handleSpanCanceledOrEnded(ctx *lcReplayCtx, ev lcEvent) {
	out := ctx.out
	sp := ev.span
	cancelBoundary := out.CanceledAt
	if cancelBoundary == nil {
		cancelBoundary = out.EndedAt
	}
	if !sp.FromPayment {
		// Non-payment spans (e.g. provider observation or reanchor) do not
		// revive a canceled subscription, except pre-cancel spans that date
		// the period before the cancellation.
		if out.Status == models.StatusEnded && cancelBoundary == nil {
			return
		}
		if cancelBoundary == nil || !sp.EvidenceAt.After(*cancelBoundary) {
			if out.CancelAtPeriodEnd || (out.EndedAt == nil || !out.EndedAt.Before(sp.End)) {
				adoptSpan(out, *sp)
			}
		}
		return
	}
	// Undated imported end: historical charges date ended_at at the last
	// settled payment in clampInvariants rather than extending a paid period
	// or raising charge-after-cancel.
	if out.Status == models.StatusEnded && cancelBoundary == nil {
		return
	}
	var curReason models.EndReason
	if out.EndReason != nil {
		curReason = *out.EndReason
	}
	// KeepCanceled: in-flight engine payment accepted before non-revoking user/merchant cancel.
	if sp.KeepCanceled && ctx.rp.isEngine() &&
		(curReason == models.EndReasonUser || curReason == models.EndReasonMerchant) &&
		(out.CancelAtPeriodEnd || (out.EndedAt != nil && (out.CurrentPeriodEndsAt == nil || !out.EndedAt.Before(*out.CurrentPeriodEndsAt)))) {
		adoptSpan(out, *sp)
		if out.Status == models.StatusEnded && (out.EndedAt == nil || sp.End.After(*out.EndedAt)) {
			e := sp.End
			out.EndedAt = &e
		}
		return
	}
	// Payment occurred before or at cancellation/end: pre-cancel paid period.
	if cancelBoundary != nil && !sp.EvidenceAt.After(*cancelBoundary) {
		if out.CancelAtPeriodEnd || out.EndedAt == nil || !out.EndedAt.Before(sp.End) {
			adoptSpan(out, *sp)
		}
		return
	}
	// Revivable end: later settled payment restores Active.
	if ctx.rp.isRevivableEnd(curReason) {
		resetToActive(ctx)
		adoptSpan(out, *sp)
		return
	}
	// Non-revivable terminal end: keep ended/canceling, emit ChargeAfterCancelIDs.
	if sp.PaymentID != nil && !ctx.chargeAfterCancelSeen[*sp.PaymentID] {
		ctx.chargeAfterCancelSeen[*sp.PaymentID] = true
		out.ChargeAfterCancelIDs = append(out.ChargeAfterCancelIDs, *sp.PaymentID)
	}
}

func handleCancelEvent(ctx *lcReplayCtx, ev lcEvent) {
	reason := models.EndReasonUser
	immediate := false
	reasonOnly := false
	overwriteImport := false
	var providerPaidThrough, canceledAt, explicitEndedAt *time.Time
	if ev.fact.Cancel != nil {
		if ev.fact.Cancel.Reason != "" {
			reason = ev.fact.Cancel.Reason
		}
		immediate = ev.fact.Cancel.Immediate
		reasonOnly = ev.fact.Cancel.ReasonOnly
		overwriteImport = ev.fact.Cancel.OverwriteImport
		providerPaidThrough = cloneTimePtr(ev.fact.Cancel.ProviderPaidThrough)
		canceledAt = cloneTimePtr(ev.fact.Cancel.CanceledAt)
		explicitEndedAt = cloneTimePtr(ev.fact.Cancel.EndedAt)
	}
	applyCancel(ctx.out, ev.at, canceledAt, explicitEndedAt, reason, immediate, providerPaidThrough, reasonOnly, overwriteImport)
	if !reasonOnly && ev.fact.Source != "import" && ev.fact.Source != "provider" {
		ctx.out.BookOnlyEnd = false
	}
}

func handleDisputeEvent(ctx *lcReplayCtx, ev lcEvent) {
	applyCancel(ctx.out, ev.at, nil, nil, models.EndReasonChargeback, true, nil, false, false)
	ctx.out.BookOnlyEnd = false
}

func handleResumeEvent(ctx *lcReplayCtx, ev lcEvent) {
	if canResume(*ctx.out, ev.at) {
		resetToActive(ctx)
	}
}

func handleReinstateActive(ctx *lcReplayCtx, ev lcEvent) {
	resetToActive(ctx)
	s := ev.fact.Reinstate.PeriodStart.UTC()
	e := ev.fact.Reinstate.PeriodEnd.UTC()
	adoptSpan(ctx.out, PaidSpan{Start: &s, End: e})
}

func handleReinstateNonActive(ctx *lcReplayCtx, ev lcEvent) {
	resetToActive(ctx)
	s := ev.fact.Reinstate.PeriodStart.UTC()
	e := ev.fact.Reinstate.PeriodEnd.UTC()
	ctx.out.CurrentPeriodStartsAt = &s
	ctx.out.CurrentPeriodEndsAt = &e
}

func handleProviderDeadCAPE(ctx *lcReplayCtx, ev lcEvent) {
	// While a scheduled period-end cancel is in effect, a provider reporting
	// canceled/absent confirms it without moving CanceledAt or cutting EndedAt
	// short of CurrentPeriodEndsAt (except chargeback).
	if ctx.out.CurrentPeriodEndsAt != nil && ev.obs.EndReason != models.EndReasonChargeback {
		ctx.providerConfirmedGone = true
		if !ctx.out.CurrentPeriodEndsAt.After(ctx.ci.now) {
			end := *ctx.out.CurrentPeriodEndsAt
			ctx.out.Status = models.StatusEnded
			ctx.out.CancelAtPeriodEnd = false
			ctx.out.EndedAt = &end
		}
		return
	}
	handleProviderDeadActive(ctx, ev)
}

func handleProviderDeadEnded(ctx *lcReplayCtx, _ lcEvent) {
	ctx.providerConfirmedGone = true
}

func handleProviderDeadActive(ctx *lcReplayCtx, ev lcEvent) {
	obs := ev.obs
	out := ctx.out
	if !gateProviderObsTerminal(ctx.ci.in.Controls, obs, ctx.st.settledProviderReadAt, collection.CertaintyProviderConfirmedDead, out) {
		return
	}

	ctx.providerConfirmedGone = true
	reason, decisionAt := resolveProviderDeadReason(ctx, obs)
	canceledAt := decisionAt

	if obs.KeepsPaidTime {
		adoptProviderDeadPaidThrough(ctx.st, obs, out)
		end := decisionAt
		if out.CurrentPeriodEndsAt != nil && out.CurrentPeriodEndsAt.After(end) {
			end = *out.CurrentPeriodEndsAt
		}
		setEnded(out, reason, canceledAt, end)
		return
	}

	end := decisionAt
	if reason == models.EndReasonChargeback {
		end = canceledAt
		clampPeriodEndAt(out, end)
	} else if ctx.rp.providerImmediateEnd(obs) {
		end = canceledAt
	} else if out.CurrentPeriodEndsAt != nil && out.CurrentPeriodEndsAt.After(end) {
		end = *out.CurrentPeriodEndsAt
	}
	setEnded(out, reason, canceledAt, end)
}

func resolveProviderDeadReason(ctx *lcReplayCtx, obs *ObservationFact) (models.EndReason, time.Time) {
	reason := models.EndReasonProviderEnded
	if obs.EndReason != "" {
		reason = obs.EndReason
	} else if ctx.out.CancelAtPeriodEnd && ctx.out.EndReason != nil && ctx.out.EndReason.Reasoned() {
		reason = *ctx.out.EndReason
	}

	decisionAt := obs.ObservedAt.UTC()
	if obs.CanceledAt != nil && !obs.CanceledAt.IsZero() {
		decisionAt = obs.CanceledAt.UTC()
	}
	if !reason.Reasoned() {
		if f := ctx.meta.latestNoticeDisputed; f != nil && f.NoticeDisputed != nil && f.NoticeDisputed.EndReason.Reasoned() {
			reason = f.NoticeDisputed.EndReason
			ctx.out.CancelReason = f.NoticeDisputed.Reason
		} else if ctx.st.importReason != nil && ctx.st.importReason.Reasoned() {
			reason = *ctx.st.importReason
			if (obs.CanceledAt == nil || obs.CanceledAt.IsZero()) && ctx.st.importCancelAt != nil && !ctx.st.importCancelAt.IsZero() {
				decisionAt = ctx.st.importCancelAt.UTC()
			}
		}
	}
	return reason, decisionAt
}

func adoptProviderDeadPaidThrough(st stage1State, obs *ObservationFact, out *DerivedSubscription) {
	if obs.NextBillingAt == nil {
		return
	}
	pt := obs.NextBillingAt.UTC()
	if out.CurrentPeriodEndsAt != nil && !pt.After(*out.CurrentPeriodEndsAt) {
		return
	}
	var start *time.Time
	if out.CurrentPeriodEndsAt != nil && out.CurrentPeriodEndsAt.Before(pt) {
		s := *out.CurrentPeriodEndsAt
		start = &s
	} else if st.cycle.known() {
		if s := st.cycle.add(pt, -1); s.Before(pt) {
			start = &s
		}
	}
	out.CurrentPeriodStartsAt = start
	out.CurrentPeriodEndsAt = &pt
}

func handleProviderPausedActive(ctx *lcReplayCtx, ev lcEvent) {
	obs := ev.obs
	out := ctx.out
	// Keep OpenRails's own dunning (awaiting_method), pending card-replacement
	// wakeups, or updater card-advice pauses untouched.
	if isIntentionallyPaused(ctx.ci, ctx.st, ctx.dunning, obs) {
		return
	}
	if !gateProviderObsTerminal(ctx.ci.in.Controls, obs, ctx.st.settledProviderReadAt, collection.CertaintyProviderPaused, out) {
		return
	}
	at := obs.ObservedAt.UTC()
	reason := models.EndReasonProviderEnded
	if out.CurrentPeriodEndsAt != nil && out.CurrentPeriodEndsAt.After(ctx.ci.now) {
		// Paid time remains: active + cancel_at_period_end through PaidThrough.
		out.Status = models.StatusActive
		out.CancelAtPeriodEnd = true
		out.EndReason = &reason
		out.CanceledAt = &at
		out.EndedAt = nil
		return
	}
	// Paid time elapsed or never paid: requires transaction coverage to prove dead.
	if !pausedHasTxnCoverage(obs, ctx.st.providerReadAt, ctx.st.providerReadHasTxnCoverage, ctx.st.providerReadTxnWindowSince, ctx.st.cycle, out.StartedAt, out.CurrentPeriodStartsAt, out.CurrentPeriodEndsAt, ctx.ci.now) {
		out.UnverifiedRisk = true
		return
	}
	end := at
	if out.CurrentPeriodEndsAt != nil {
		end = *out.CurrentPeriodEndsAt
	} else if out.StartedAt != nil && out.StartedAt.Before(at) {
		end = *out.StartedAt
	}
	setEnded(out, reason, end, end)
}

func setEnded(out *DerivedSubscription, reason models.EndReason, canceledAt, endedAt time.Time) {
	out.Status = models.StatusEnded
	out.CancelAtPeriodEnd = false
	out.EndReason = &reason
	out.CanceledAt = &canceledAt
	out.EndedAt = &endedAt
}

func clampPeriodEndAt(out *DerivedSubscription, at time.Time) {
	if out.CurrentPeriodEndsAt != nil && out.CurrentPeriodEndsAt.After(at) {
		t := at
		out.CurrentPeriodEndsAt = &t
		if out.CurrentPeriodStartsAt != nil && !out.CurrentPeriodStartsAt.Before(at) {
			out.CurrentPeriodStartsAt = nil
		}
	}
}

// gateProviderObsTerminal is the single gate for provider observation terminal
// transitions, eliminating duplicated EvidenceFloor / PSPStale hold handling.
func gateProviderObsTerminal(
	ctrl MerchantControls,
	obs *ObservationFact,
	settledReadAt *time.Time,
	certainty string,
	out *DerivedSubscription,
) bool {
	settledByRead := obsSettledByProviderRead(obs, settledReadAt)
	ok, floored := gateProviderTerminal(ctrl, obs.ObservedAt.UTC(), settledByRead)
	if ok {
		return true
	}
	out.UnverifiedRisk = true
	if floored {
		out.EvidenceFloored = true
	}
	if ctrl.PSPStale && !settledByRead {
		out.TerminalHold = &DerivedTerminalHold{
			Held:      true,
			Reason:    "psp_stale",
			Certainty: certainty,
			Stale:     true,
		}
	}
	return false
}

// Phase 4: Apply period-end finalization, disputes, book grace cutoff, Stage 3
// dunning, overdue probe flags, and final invariant clamps.
func finalizeStage4(
	ci canonicalInput,
	st stage1State,
	s2 stage2Result,
	dunning *DerivedDunningCase,
	rp railPolicy,
	meta stage4EventMeta,
	out *DerivedSubscription,
) {
	// Period-end auto-finalization: once Now >= PaidThrough, active + cancel_at_period_end -> ended.
	if out.Status == models.StatusActive && out.CancelAtPeriodEnd &&
		out.CurrentPeriodEndsAt != nil && !out.CurrentPeriodEndsAt.After(ci.now) {
		end := *out.CurrentPeriodEndsAt
		out.Status = models.StatusEnded
		out.CancelAtPeriodEnd = false
		out.EndedAt = &end
	}

	// Disputed provider notice (e.g. CCBill cancel contradicting newer reactivation):
	// never revokes access; marks UnverifiedRisk so a provider probe resolves it.
	if out.Status.Live() && !out.CancelAtPeriodEnd && !rp.isEngine() && !meta.latestNoticeDisputedAt.IsZero() {
		if !disputeResolvedByLiveRead(st.activeObs, meta.latestNoticeDisputedAt) {
			out.UnverifiedRisk = true
		}
	}

	if !rp.isEngine() &&
		st.providerReadAt != nil && !st.providerReadAt.Before(st.bookCutover) &&
		st.bookAccessEnd != nil && st.bookAccessEnd.Before(st.bookCutover) {
		applyBookGraceCutoff(st, s2, out)
	}

	// Apply Stage 3 dunning state only while live and not cancel_at_period_end,
	// and never let declines predating a reinstatement re-end or mark past_due.
	if out.Status.Live() && !out.CancelAtPeriodEnd && dunning != nil && dunning.Open {
		supersededByReinstate := !meta.latestReinstateAt.IsZero() &&
			((dunning.TerminalAt != nil && !dunning.TerminalAt.After(meta.latestReinstateAt)) ||
				(dunning.DeclinedAt != nil && !dunning.DeclinedAt.After(meta.latestReinstateAt)) ||
				!dunning.Due.After(meta.latestReinstateAt))
		if !supersededByReinstate {
			applyDunningStage4(ci, st, dunning, meta.latestTerminalHoldFact, out)
		}
	}

	// Paid engine enrollment awaiting initial card storage stays past_due /
	// awaiting_method until a payment method is stored or a dunning case takes over.
	if out.Status == models.StatusActive && !out.CancelAtPeriodEnd && out.Dunning == nil &&
		st.awaitingMethodOpening && rp.isEngine() {
		out.Status = models.StatusPastDue
		ds := models.DunningStateAwaitingMethod
		out.DunningState = &ds
	}

	// Ended-book shortening: once provider history has been read, shorten an
	// ended or period-end-canceled subscription whose recorded end exceeds its
	// proven paid-through (settled payments/invoices or provider-stated expiry).
	shortenEndedBookPeriod(ci, st, s2, out)

	// Clock-only overdue check on non-engine subscriptions (LIFE law):
	// stays active, sets UnverifiedRisk = true so Stage 5 emits a provider probe.
	if !rp.isEngine() {
		applyNonEngineOverdueRisk(ci.now, out)
	}

	// Final invariant clamps so ValidateDerivedInvariants holds by construction.
	clampInvariants(ci, st, out, s2.latestSettledPaymentAt)
}

func disputeResolvedByLiveRead(activeObs []ObservationFact, disputedAt time.Time) bool {
	for i := len(activeObs) - 1; i >= 0; i-- {
		o := activeObs[i]
		if o.ObservedAt.UTC().Before(disputedAt) {
			return false
		}
		if isLiveProviderRead(o.Source) {
			return true
		}
	}
	return false
}

func applyBookGraceCutoff(st stage1State, s2 stage2Result, out *DerivedSubscription) {
	paidThrough := *st.bookAccessEnd
	for _, span := range s2.spans {
		// An NMI schedule date alone cannot establish paid coverage.
		if (span.FromPayment || span.Source == "ccbill_active_span" || span.Source == "stripe_live_span" ||
			span.Source == "reinstate_requested") && span.End.After(paidThrough) {
			paidThrough = span.End
		}
	}
	if !paidThrough.After(st.bookCutover) {
		out.GraceCutoffAt = &paidThrough
	}
}

func applyNonEngineOverdueRisk(now time.Time, out *DerivedSubscription) {
	if out.Status == models.StatusActive && !out.CancelAtPeriodEnd &&
		out.ProviderReadAt != nil && out.CurrentPeriodEndsAt != nil &&
		now.Sub(*out.CurrentPeriodEndsAt) > PeriodGrace {
		out.UnverifiedRisk = true
	}
	if out.Status == models.StatusPastDue &&
		out.Dunning != nil && out.Dunning.Wait == collection.WaitNone &&
		out.Dunning.NextAttemptAt == nil && out.Dunning.EndsAt != nil &&
		out.Dunning.EndsAt.Before(now) {
		out.UnverifiedRisk = true
	}
}

func applyDunningStage4(ci canonicalInput, st stage1State, dunning *DerivedDunningCase, holdFact *Fact, out *DerivedSubscription) {
	dc := *dunning
	// A recorded final failure ends grace even when the schedule stop is held.
	if out.GraceCutoffAt == nil && dc.ConfirmedFailureAt != nil {
		cutoff := *dc.ConfirmedFailureAt
		if out.CurrentPeriodEndsAt != nil && out.CurrentPeriodEndsAt.After(cutoff) {
			cutoff = *out.CurrentPeriodEndsAt
		}
		out.GraceCutoffAt = &cutoff
	}

	if dc.TerminalOutcome != 0 {
		hold, floored := evaluateTerminalHold(ci, st, dc, holdFact)
		if hold != nil {
			out.TerminalHold = hold
			out.Status = models.StatusPastDue
			if out.CurrentPeriodEndsAt == nil || (dc.ResumedAt != nil && dc.Due.After(*out.CurrentPeriodEndsAt)) {
				d := dc.Due
				out.CurrentPeriodEndsAt = &d
			}
			if dc.ResumedAt != nil && (out.UnpaidCycleDue == nil || dc.Due.After(*out.UnpaidCycleDue)) {
				d := dc.Due
				out.UnpaidCycleDue = &d
			}
			if floored {
				out.EvidenceFloored = true
			}
			if st.collectionPolicy == models.CollectionPolicyEngine {
				dc.Wait = collection.WaitHeld
				t := ci.now
				dc.EndsAt = &t
				dc.NextAttemptAt = nil
			} else {
				dc.NextAttemptAt = nil
				out.UnverifiedRisk = true
			}
			c := dunningToCollectionCase(dc)
			dc.State = collection.DeriveDunningStatePtr(models.StatusPastDue, st.collectionPolicy, c, true)
			out.Dunning = &dc
			out.DunningState = dc.State
			return
		}

		// Terminal outcome cleared all gates: transition to Ended.
		reason := models.EndReasonDunningExhausted
		if dc.TerminalCertainty == collection.CertaintyResumeCutoff {
			reason = models.EndReasonUnpaidCutoff
		}
		at := ci.now
		if dc.TerminalAt != nil && !dc.TerminalAt.IsZero() {
			at = dc.TerminalAt.UTC()
		}
		end := at
		if out.CurrentPeriodEndsAt != nil && out.CurrentPeriodEndsAt.After(end) {
			end = *out.CurrentPeriodEndsAt
		}
		setEnded(out, reason, at, end)
		dc.Open = false
		dc.State = nil
		out.Dunning = &dc
		out.DunningState = nil
		return
	}

	// Active recovery (past_due).
	out.Status = models.StatusPastDue
	if out.CurrentPeriodEndsAt == nil {
		d := dc.Due
		out.CurrentPeriodEndsAt = &d
		// Never-paid delayed-start decline has Start = nil, End = Due.
		out.CurrentPeriodStartsAt = nil
	} else if dc.ResumedAt != nil && dc.Due.After(*out.CurrentPeriodEndsAt) {
		d := dc.Due
		out.CurrentPeriodEndsAt = &d
	}
	if dc.ResumedAt != nil && (out.UnpaidCycleDue == nil || dc.Due.After(*out.UnpaidCycleDue)) {
		d := dc.Due
		out.UnpaidCycleDue = &d
	}
	if dc.UnknownCycle {
		out.UnverifiedRisk = true
	}
	out.Dunning = &dc
	out.DunningState = dc.State
}

func evaluateTerminalHold(ci canonicalInput, st stage1State, dc DerivedDunningCase, holdFact *Fact) (*DerivedTerminalHold, bool) {
	if dc.TerminalCertainty == "" {
		return &DerivedTerminalHold{
			Held:   true,
			Reason: "no certainty leg for terminal outcome",
		}, false
	}
	if ci.in.Controls.PSPStale {
		return &DerivedTerminalHold{
			Held:      true,
			Reason:    "psp_stale",
			Certainty: dc.TerminalCertainty,
			Stale:     true,
		}, false
	}
	if st.collectionPolicy != models.CollectionPolicyEngine && !ci.in.Controls.EvidenceFloor.IsZero() {
		evAt := time.Time{}
		if dc.TerminalAt != nil {
			evAt = dc.TerminalAt.UTC()
		}
		if evAt.IsZero() || evAt.Before(ci.in.Controls.EvidenceFloor.UTC()) {
			return &DerivedTerminalHold{
				Held:      true,
				Reason:    "evidence_predates_first_pull",
				Certainty: dc.TerminalCertainty,
			}, true
		}
	}
	if holdFact != nil && holdFact.Hold != nil && dc.TerminalAt != nil && !holdFact.EffectiveAt.UTC().Before(*dc.TerminalAt) {
		return &DerivedTerminalHold{
			Held:      true,
			Reason:    holdFact.Hold.Reason,
			Certainty: holdFact.Hold.Certainty,
			Stale:     holdFact.Hold.Stale,
		}, false
	}
	return nil, false
}

func applyCancel(out *DerivedSubscription, at time.Time, canceledAt, explicitEndedAt *time.Time, reason models.EndReason, immediate bool, providerPaidThrough *time.Time, reasonOnly, overwriteImport bool) {
	at = at.UTC()
	if reasonOnly {
		applyCancelReasonOnly(out, canceledAt, reason, overwriteImport)
		return
	}
	cAt := at
	if canceledAt != nil && !canceledAt.IsZero() {
		cAt = canceledAt.UTC()
	}
	if reason == "" {
		reason = models.EndReasonUser
	}
	isChargeback := reason == models.EndReasonChargeback
	isLapse := reason.IsPaymentLapse()
	isImmediate := immediate || isChargeback

	if providerPaidThrough != nil && !providerPaidThrough.IsZero() && !isImmediate {
		pt := providerPaidThrough.UTC()
		if out.CurrentPeriodEndsAt == nil || pt.After(*out.CurrentPeriodEndsAt) {
			out.CurrentPeriodEndsAt = &pt
		}
	}

	if out.Status == models.StatusEnded {
		if isImmediate {
			if !isLapse && (out.EndReason == nil || *out.EndReason != models.EndReasonChargeback) {
				r := reason
				out.EndReason = &r
			}
			if out.EndedAt == nil || out.EndedAt.After(at) {
				t := at
				out.EndedAt = &t
			}
			clampPeriodEndAt(out, at)
		}
		return
	}

	if out.CancelAtPeriodEnd {
		if isImmediate {
			if !isLapse && (out.EndReason == nil || *out.EndReason != models.EndReasonChargeback) {
				r := reason
				out.EndReason = &r
			}
			out.Status = models.StatusEnded
			out.CancelAtPeriodEnd = false
			t := at
			out.EndedAt = &t
			clampPeriodEndAt(out, at)
		} else if explicitEndedAt != nil && !explicitEndedAt.IsZero() {
			if out.EndReason == nil || !out.EndReason.Reasoned() {
				r := reason
				out.EndReason = &r
			}
			end := explicitEndedAt.UTC()
			if out.CurrentPeriodEndsAt != nil && out.CurrentPeriodEndsAt.After(end) {
				end = *out.CurrentPeriodEndsAt
			}
			if out.CanceledAt != nil && end.Before(*out.CanceledAt) {
				end = *out.CanceledAt
			}
			out.Status = models.StatusEnded
			out.CancelAtPeriodEnd = false
			out.EndedAt = &end
		}
		return
	}

	r := reason
	out.EndReason = &r
	out.CanceledAt = &cAt

	hasExplicitEnd := explicitEndedAt != nil && !explicitEndedAt.IsZero()
	if out.Status == models.StatusActive && !isImmediate && !hasExplicitEnd && out.CurrentPeriodEndsAt != nil && out.CurrentPeriodEndsAt.After(at) {
		out.Status = models.StatusActive
		out.CancelAtPeriodEnd = true
		out.EndedAt = nil
		return
	}

	end := cAt
	if !isImmediate {
		if hasExplicitEnd {
			if explicitEndedAt.UTC().After(end) {
				end = explicitEndedAt.UTC()
			}
			if providerPaidThrough != nil && !providerPaidThrough.IsZero() && providerPaidThrough.UTC().After(end) {
				end = providerPaidThrough.UTC()
			}
		}
		if out.CurrentPeriodEndsAt != nil && out.CurrentPeriodEndsAt.After(end) {
			end = *out.CurrentPeriodEndsAt
		}
	}
	if isImmediate {
		clampPeriodEndAt(out, at)
	}
	out.Status = models.StatusEnded
	out.CancelAtPeriodEnd = false
	out.EndedAt = &end
}

func applyCancelReasonOnly(out *DerivedSubscription, canceledAt *time.Time, reason models.EndReason, overwriteImport bool) {
	if out.Status != models.StatusEnded && !out.CancelAtPeriodEnd {
		return
	}
	var endBound *time.Time
	if out.Status == models.StatusEnded {
		endBound = out.EndedAt
	} else {
		endBound = out.CurrentPeriodEndsAt
	}
	if reason == models.EndReasonChargeback {
		if out.Status != models.StatusEnded {
			return
		}
		if out.EndReason == nil || *out.EndReason == models.EndReasonUnknown || *out.EndReason == models.EndReasonUser || *out.EndReason == models.EndReasonProviderEnded {
			r := models.EndReasonChargeback
			out.EndReason = &r
			if canceledAt != nil && !canceledAt.IsZero() {
				c := canceledAt.UTC()
				if endBound != nil && c.After(*endBound) {
					c = endBound.UTC()
				}
				out.CanceledAt = &c
			}
		}
		return
	}
	if out.EndReason != nil && *out.EndReason == models.EndReasonChargeback {
		return
	}
	unstated := out.EndReason == nil || !out.EndReason.Reasoned()
	if overwriteImport {
		if reason != "" {
			r := reason
			out.EndReason = &r
		}
		if canceledAt != nil && !canceledAt.IsZero() && (endBound == nil || !canceledAt.UTC().After(*endBound)) {
			c := canceledAt.UTC()
			out.CanceledAt = &c
		}
		return
	}
	if unstated && reason.Reasoned() {
		r := reason
		out.EndReason = &r
	}
	if (unstated || out.CanceledAt == nil) && canceledAt != nil && !canceledAt.IsZero() {
		c := canceledAt.UTC()
		if endBound != nil && c.After(*endBound) {
			c = endBound.UTC()
		}
		out.CanceledAt = &c
	}
}

func canResume(out DerivedSubscription, at time.Time) bool {
	if out.EndReason == nil || out.CurrentPeriodEndsAt == nil || !out.CurrentPeriodEndsAt.After(at.UTC()) {
		return false
	}
	switch *out.EndReason {
	case models.EndReasonUser, models.EndReasonMerchant, models.EndReasonDunningExhausted, models.EndReasonUnpaidCutoff, models.EndReasonUnknown:
	default:
		return false
	}
	if out.Status == models.StatusActive && out.CancelAtPeriodEnd {
		return true
	}
	if out.Status == models.StatusEnded && out.EndedAt != nil && !out.EndedAt.Before(*out.CurrentPeriodEndsAt) {
		return true
	}
	return false
}

func isIntentionallyPaused(ci canonicalInput, st stage1State, dunning *DerivedDunningCase, obs *ObservationFact) bool {
	if dunning != nil && dunning.Open && dunning.Wait == collection.WaitPaymentMethod {
		return true
	}
	for _, inv := range ci.invoices {
		if inv.Status == "open" && inv.DunningWait == string(collection.WaitPaymentMethod) {
			return true
		}
	}
	if st.activeAdvice != "" {
		return true
	}
	for _, f := range ci.facts {
		// A verified swap can carry a pause over even with no open dunning case.
		if f.PaymentMethod != nil && f.PaymentMethod.ScheduleReadbackID != uuid.Nil && f.PaymentMethod.ScheduleReadbackID == obs.ID {
			return true
		}
		// A dunning wakeup can also supersede a pause already on the record.
		if dunning != nil && dunning.Open && dunning.WakeFactID != nil &&
			f.ID == *dunning.WakeFactID && !f.EffectiveAt.UTC().Before(obs.ObservedAt) {
			return true
		}
	}
	return false
}

func pausedHasTxnCoverage(
	obs *ObservationFact,
	providerReadAt *time.Time,
	readHasTxnCoverage bool,
	readTxnWindowSince *time.Time,
	cycle billingCycle,
	startedAt, periodStart, periodEnd *time.Time,
	now time.Time,
) bool {
	if obs == nil {
		return false
	}
	hasCov := obs.HasTransactionCoverage
	since := obs.TransactionWindowSince
	if readHasTxnCoverage && providerReadAt != nil && !obs.ObservedAt.UTC().After(providerReadAt.UTC()) {
		if !hasCov {
			hasCov = true
			since = readTxnWindowSince
		} else if readTxnWindowSince == nil {
			since = nil
		} else if since != nil && readTxnWindowSince.UTC().Before(since.UTC()) {
			since = readTxnWindowSince
		}
	}
	if !hasCov {
		return false
	}
	if since == nil {
		return true
	}
	if cycle.known() && !since.UTC().After(cycle.add(now, -1)) {
		return true
	}
	if periodEnd != nil && !since.UTC().After(periodEnd.Add(-AlignmentSlack(periodStart, periodEnd))) {
		return true
	}
	if obs.StartedAt != nil && !since.UTC().After(obs.StartedAt.UTC()) {
		return true
	}
	if startedAt != nil && !since.UTC().After(startedAt.UTC()) {
		return true
	}
	return false
}

func obsSettledByProviderRead(obs *ObservationFact, settledReadAt *time.Time) bool {
	return obs != nil &&
		isLiveProviderRead(obs.Source) &&
		settledReadAt != nil &&
		!settledReadAt.UTC().Truncate(time.Microsecond).Before(obs.ObservedAt.UTC().Truncate(time.Microsecond))
}

func gateProviderTerminal(ctrl MerchantControls, evidenceAt time.Time, settledByRead bool) (ok bool, floored bool) {
	if ctrl.PSPStale && !settledByRead {
		return false, false
	}
	if !ctrl.EvidenceFloor.IsZero() {
		if evidenceAt.IsZero() || evidenceAt.UTC().Before(ctrl.EvidenceFloor.UTC()) {
			return false, true
		}
	}
	return true, false
}

func shortenEndedBookPeriod(ci canonicalInput, st stage1State, s2 stage2Result, out *DerivedSubscription) {
	if out.CollectionPolicy == models.CollectionPolicyEngine {
		return
	}
	scheduledCancel := out.Status == models.StatusActive && out.CancelAtPeriodEnd && out.CurrentPeriodEndsAt != nil
	ended := out.Status == models.StatusEnded && out.EndedAt != nil
	if !scheduledCancel && !ended {
		return
	}

	var through *time.Time
	later := func(t *time.Time) {
		if t == nil || t.IsZero() {
			return
		}
		u := t.UTC()
		if through == nil || u.After(*through) {
			cp := u
			through = &cp
		}
	}

	for _, sp := range s2.spans {
		if sp.FromPayment {
			e := sp.End
			later(&e)
			if !out.ProviderAccessDefaultSnapshot && out.AccessDurationHoursSnapshot != nil && *out.AccessDurationHoursSnapshot > 0 && sp.Start != nil {
				ae := sp.Start.UTC().Add(time.Duration(*out.AccessDurationHoursSnapshot) * time.Hour)
				later(&ae)
			}
		} else if sp.Source == "ccbill_cancel_paid_through" || sp.Source == "ccbill_active_span" || sp.Source == "stripe_live_span" {
			e := sp.End
			later(&e)
		}
	}
	for _, obs := range st.activeObs {
		if (obs.Status == ObsStatusCanceled || obs.Status == ObsStatusExpired) && obs.KeepsPaidTime && obs.NextBillingAt != nil {
			later(obs.NextBillingAt)
		}
	}
	if through == nil {
		return
	}

	if ended {
		discoveryEnded := out.EndReason != nil &&
			(*out.EndReason == models.EndReasonProviderEnded || *out.EndReason == models.EndReasonUnpaidCutoff) &&
			(out.CanceledAt == nil || out.CanceledAt.UTC().Equal(out.EndedAt.UTC()))
		newEnd := *through
		shortened := false
		if discoveryEnded {
			if out.StartedAt != nil && out.StartedAt.UTC().After(newEnd) {
				newEnd = out.StartedAt.UTC()
			}
			if newEnd.Before(out.EndedAt.UTC()) {
				e := newEnd
				out.EndedAt = &e
				shortened = true
				if out.CanceledAt != nil && newEnd.Before(out.CanceledAt.UTC()) {
					c := newEnd
					out.CanceledAt = &c
				}
			}
		} else {
			if out.CanceledAt != nil && out.CanceledAt.UTC().After(newEnd) {
				newEnd = out.CanceledAt.UTC()
			}
			if newEnd.Before(out.EndedAt.UTC()) {
				e := newEnd
				out.EndedAt = &e
				shortened = true
			}
		}
		if shortened {
			clampPeriodEndAt(out, newEnd)
		}
		return
	}

	newEnd := *through
	if out.CanceledAt != nil && out.CanceledAt.UTC().After(newEnd) {
		newEnd = out.CanceledAt.UTC()
	}
	if !newEnd.Before(out.CurrentPeriodEndsAt.UTC()) {
		return
	}
	out.CurrentPeriodEndsAt = &newEnd
	if out.CurrentPeriodStartsAt != nil && !out.CurrentPeriodStartsAt.UTC().Before(newEnd) {
		out.CurrentPeriodStartsAt = nil
	}
	if !newEnd.After(ci.now) {
		end := newEnd
		out.Status = models.StatusEnded
		out.CancelAtPeriodEnd = false
		out.EndedAt = &end
	}
}

func adoptSpan(out *DerivedSubscription, sp PaidSpan) {
	if sp.End.IsZero() {
		return
	}
	if out.CurrentPeriodEndsAt == nil || sp.End.After(*out.CurrentPeriodEndsAt) ||
		(sp.End.Equal(*out.CurrentPeriodEndsAt) && out.CurrentPeriodStartsAt == nil && sp.Start != nil) {
		e := sp.End.UTC()
		out.CurrentPeriodEndsAt = &e
		if sp.Start != nil && sp.Start.Before(e) {
			s := sp.Start.UTC()
			out.CurrentPeriodStartsAt = &s
		} else if sp.Start == nil {
			out.CurrentPeriodStartsAt = nil
		}
	}
}

func clampInvariants(ci canonicalInput, st stage1State, out *DerivedSubscription, latestSettledPaymentAt time.Time) {
	// Ensure valid period (Start < End).
	if out.CurrentPeriodStartsAt != nil && out.CurrentPeriodEndsAt != nil && !out.CurrentPeriodStartsAt.Before(*out.CurrentPeriodEndsAt) {
		out.CurrentPeriodStartsAt = nil
	}

	// Ensure CanceledAt <= EndedAt.
	if out.EndedAt != nil && out.CanceledAt != nil && out.CanceledAt.After(*out.EndedAt) {
		t := out.EndedAt.UTC()
		out.CanceledAt = &t
	}

	// Ensure Ended has EndedAt whenever ProviderReadAt != nil or engine.
	if out.Status == models.StatusEnded && out.EndedAt == nil && (out.ProviderReadAt != nil || out.CollectionPolicy == models.CollectionPolicyEngine) {
		var fallback time.Time
		cands := []*time.Time{out.CurrentPeriodEndsAt, out.CanceledAt, out.StartedAt}
		if !latestSettledPaymentAt.IsZero() {
			t := latestSettledPaymentAt.UTC()
			cands = append(cands, &t)
		}
		for _, cand := range cands {
			if cand != nil && !cand.IsZero() && cand.After(fallback) {
				fallback = cand.UTC()
			}
		}
		if fallback.IsZero() && !ci.in.CreatedAt.IsZero() {
			fallback = ci.in.CreatedAt.UTC()
		}
		if fallback.IsZero() {
			fallback = ci.now
		}
		out.EndedAt = &fallback
		if out.CanceledAt != nil && out.CanceledAt.After(*out.EndedAt) {
			t := *out.EndedAt
			out.CanceledAt = &t
		}
	}

	// Ensure CancelAtPeriodEnd has required fields.
	if out.CancelAtPeriodEnd {
		if out.CurrentPeriodEndsAt == nil {
			// Cannot be cancel_at_period_end without a period end; finalize to ended.
			out.CancelAtPeriodEnd = false
			out.Status = models.StatusEnded
			end := ci.now
			if out.CanceledAt != nil {
				end = *out.CanceledAt
			}
			out.EndedAt = &end
		} else {
			out.Status = models.StatusActive
			out.EndedAt = nil
			if out.CanceledAt == nil {
				t := ci.now
				out.CanceledAt = &t
			}
			if out.EndReason == nil {
				r := models.EndReasonUser
				out.EndReason = &r
			}
		}
	}

	// Ensure EndReason matches status / CancelAtPeriodEnd.
	if out.Status == models.StatusEnded || out.CancelAtPeriodEnd {
		if out.EndReason == nil || !validEndReason(*out.EndReason) {
			r := models.EndReasonUnknown
			out.EndReason = &r
		}
	} else {
		out.EndReason = nil
		out.CancelReason = ""
		out.CanceledAt = nil
		out.EndedAt = nil
		out.DeletionScheduledAt = nil
	}

	// Ensure StartedAt incorporates any earlier derived period start <= Now,
	// and is always non-nil whenever ProviderReadAt != nil.
	unreadProviderImport := st.hasImport && out.ProviderReadAt == nil && out.CollectionPolicy != models.CollectionPolicyEngine
	if !unreadProviderImport && out.CurrentPeriodStartsAt != nil && !out.CurrentPeriodStartsAt.UTC().After(ci.now) {
		if out.StartedAt == nil || out.CurrentPeriodStartsAt.UTC().Before(*out.StartedAt) {
			s := out.CurrentPeriodStartsAt.UTC()
			out.StartedAt = &s
		}
	}
	if out.ProviderReadAt != nil && out.StartedAt == nil {
		var best *time.Time
		consider := func(t *time.Time) {
			if t == nil || t.IsZero() || t.UTC().After(ci.now) {
				return
			}
			u := t.UTC()
			if best == nil || u.Before(*best) {
				cp := u
				best = &cp
			}
		}
		consider(out.CurrentPeriodStartsAt)
		consider(out.CurrentPeriodEndsAt)
		consider(out.CanceledAt)
		consider(out.EndedAt)
		if !ci.in.CreatedAt.IsZero() {
			t := ci.in.CreatedAt
			consider(&t)
		}
		consider(out.ProviderReadAt)
		if best == nil {
			t := ci.now
			best = &t
		}
		out.StartedAt = best
	}
	if out.StartedAt != nil && out.EndedAt != nil && out.EndedAt.UTC().Before(out.StartedAt.UTC()) {
		s := out.EndedAt.UTC()
		out.StartedAt = &s
	}

	// Ensure non-past_due has nil DunningState.
	if out.Status != models.StatusPastDue {
		out.DunningState = nil
	}
}

// computeDeletionScheduledAt computes DeletionScheduledAt once after Stage 5
// intents from active/settled provider_cancel actions and Stage 5 intents.
func computeDeletionScheduledAt(
	ci canonicalInput,
	st stage1State,
	out DerivedSubscription,
	rp railPolicy,
	providerConfirmedGone bool,
) *time.Time {
	if (out.Status != models.StatusEnded && !out.CancelAtPeriodEnd) ||
		rp.isEngine() ||
		out.RailSubscriptionID == "" {
		return nil
	}
	var (
		hasCancelAction bool
		activeCancel    *ActionFact
		settledCancel   bool
	)
	for i := range ci.actions {
		act := &ci.actions[i]
		if act.Kind != IntentProviderCancel {
			continue
		}
		hasCancelAction = true
		switch act.Status {
		case "pending", "in_flight", "unknown_needs_verify", "failed_retryable":
			activeCancel = act
			settledCancel = false
		case "succeeded", "discarded":
			activeCancel = nil
			settledCancel = true
		}
	}
	if activeCancel != nil {
		if providerAlreadyGone(st) && st.latestObs != nil && !st.latestObs.ObservedAt.UTC().Before(activeCancel.CreatedAt.UTC()) {
			return nil
		}
		if activeCancel.Status != "pending" {
			if anchor := rp.deletionAnchor(ci, st, out, providerConfirmedGone); anchor != nil {
				return anchor
			}
		}
		if activeCancel.NextAttemptAt != nil && !activeCancel.NextAttemptAt.IsZero() {
			t := activeCancel.NextAttemptAt.UTC()
			return &t
		}
		t := activeCancel.CreatedAt.UTC()
		return &t
	}
	if settledCancel || providerAlreadyGone(st) || hasCancelAction {
		return nil
	}
	for _, intent := range out.DesiredIntents {
		if intent.Kind == IntentProviderCancel {
			return rp.deletionAnchor(ci, st, out, providerConfirmedGone)
		}
	}
	return nil
}

func dunningToCollectionCase(dc DerivedDunningCase) collection.Case {
	return collection.Case{
		Due:               dc.Due,
		PeriodStart:       dc.PeriodStart,
		PeriodEnd:         dc.PeriodEnd,
		Renewal:           true,
		Method:            dc.Method,
		NextAttemptAt:     cloneTimePtr(dc.NextAttemptAt),
		Declines:          dc.Declines,
		TransientDeclines: dc.TransientDeclines,
		DeclinedAt:        cloneTimePtr(dc.DeclinedAt),
		AdvisedAt:         cloneTimePtr(dc.AdvisedAt),
		Wait:              dc.Wait,
		EndsAt:            cloneTimePtr(dc.EndsAt),
		ResumedAt:         cloneTimePtr(dc.ResumedAt),
		RetryReason:       dc.RetryReason,
		ScheduledWindow:   dc.ScheduledWindow,
	}
}

func cloneScheduledChange(sc *models.ScheduledChange) *models.ScheduledChange {
	if sc == nil {
		return nil
	}
	cp := *sc
	cp.Quantity = cloneIntPtr(sc.Quantity)
	cp.PriceMigrationID = cloneUUIDPtr(sc.PriceMigrationID)
	return &cp
}

func cloneProviderTerms(pt *models.ProviderTerms) *models.ProviderTerms {
	if pt == nil {
		return nil
	}
	cp := *pt
	return &cp
}
