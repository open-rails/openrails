package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// The one subscription state-machine decider. Every plane (bulk pull
// snapshots, per-sub probes, verifier reads, webhook-triggered fetches)
// produces an EvidenceBundle; only Decide maps (row, evidence) →
// transition, and only ApplyDecision moves state. Decide is pure (no DB, no
// IO), so the decision table is fixture-testable and scheduler ordering cannot
// change outcomes; an evidence-less bundle can only park.

// PeriodGrace dates the grace_ends_at pacing marker when a lapsed sub enters
// dunning, and is the debounce before an evidence-less lapsed row parks as
// `unknown`. It carries no access stakes: an auto-renew sub's entitlement
// window is standing and closes only on proof. A constant because Decide is
// pure and price-less.
const PeriodGrace = 48 * time.Hour

// renewalAlignmentSlack: providers bill on their own day boundary, so the
// renewal charge for the next period can land up to a day before the local
// period-end instant. Charge classification and backfill both honor it.
const renewalAlignmentSlack = 24 * time.Hour

// AlignmentSlack is the renewal alignment window for a period: a day, but
// never more than half the period, so a short (daily) cycle's PREVIOUS charge
// can never pass for this period's renewal. Unknown bounds use the day.
func AlignmentSlack(start, end *time.Time) time.Duration {
	if start == nil || end == nil || !end.After(*start) {
		return renewalAlignmentSlack
	}
	return min(renewalAlignmentSlack, end.Sub(*start)/2)
}

// boundaryAdvanced reports that a provider's next billing date lies at least
// half a period (a day when the period is unknown) beyond the local period
// end: the provider billed, or tried to bill, a period this row never saw.
func boundaryAdvanced(next time.Time, start, end *time.Time) bool {
	if end == nil {
		return false
	}
	gap := renewalAlignmentSlack
	if start != nil && end.After(*start) {
		gap = end.Sub(*start) / 2
	}
	return next.Sub(*end) >= gap
}

// DefaultDunningWindow bounds how far past the period end a FAILED renewal is
// still recoverable (past_due) vs terminal: the built-in schedule's longest
// window, used only where no subscription's own window is given.
var DefaultDunningWindow = collection.DefaultPolicy.LongestWindow()

// SubscriptionState is the decider's view of the local row.
type SubscriptionState struct {
	CollectionPolicy   models.CollectionPolicy
	Status             string // subscriptions.status
	DunningState       string // subscriptions.dunning_state
	Unread             bool   // non-engine subscription with provider_read_at IS NULL
	CancelAtPeriodEnd  bool   // subscriptions.cancel_at_period_end
	Rail               string
	RailSubscriptionID string
	PeriodStart        *time.Time // current_period_starts_at
	PeriodEnd          *time.Time // current_period_ends_at
	// CycleHours or CycleMonths is the price's billing cycle, both zero when
	// unknown: a period's width is no cycle (an import's runway spans many).
	CycleHours, CycleMonths int
	GraceEndsAt             *time.Time
	NextRetryScheduled      bool // next_retry_at IS NOT NULL
	// AdviceDeferred: the network's advice deferred the case to the next
	// renewal, where the due pass ends it.
	AdviceDeferred bool
	// CardAdvice is the reason an updater gave for the card the subscription
	// charges this period, closed account or contact cardholder ("" for
	// none): NMI pauses a schedule on either.
	CardAdvice billing.DeclineReason
	// LastRetryAt is the last decline its dunning recorded (last_retry_at);
	// ResumedAt marks a resumed case and where its window runs from, and
	// NextRetryAt is its next attempt (next_retry_at).
	LastRetryAt, ResumedAt, NextRetryAt *time.Time
}

// EvidenceBundle unifies what the planes produce: provider snapshots (pull,
// probe, webhook fetch; coverage-absence proof rides in Snapshot.Coverage)
// and watermark freshness. The decider consumes only this, so its inputs are
// testable as data.
type EvidenceBundle struct {
	// Snapshot is provider truth. Nil = no provider fetch happened.
	Snapshot *RemoteSnapshot
	// EvidenceFloor is the instant this deployment first completed a
	// provider pull for the merchant (first_pull_completed_at). Older
	// evidence was never corroborated by our own observation; on an imported
	// book it is inherited history.
	//
	// Zero means no completed pull is on record: the floor falls back to this
	// pass's Snapshot.FetchedAt, so a caller that forgets it gets the stricter
	// answer. With neither, the floor is inert; the only plane in that
	// position (LIFE, no snapshot) cannot reach a cancel.
	EvidenceFloor time.Time
}

// evidenceFloor is the instant before which this bundle can vouch for nothing.
func (ev EvidenceBundle) evidenceFloor() time.Time {
	if !ev.EvidenceFloor.IsZero() {
		return ev.EvidenceFloor
	}
	if ev.Snapshot != nil {
		return ev.Snapshot.FetchedAt
	}
	return time.Time{}
}

// TransitionKind is the decider's transition vocabulary.
type TransitionKind int

const (
	// TransitionNone: no evidence-justified move (incl. "stay unknown").
	TransitionNone TransitionKind = iota
	// TransitionRenew: a verified successful renewal charge exists → active
	// with a renewal-shaped period advance. The only transition that extends
	// access (entitlements extend only through a real charge).
	TransitionRenew
	// TransitionAdoptPeriodEnd: roster alive with a future next billing and
	// no charge → re-anchor the period end only; adoption alone never grants
	// access (start untouched → DERIVE projects nothing).
	TransitionAdoptPeriodEnd
	// TransitionPastDue: evidence the rebill is ours (or provider-declared
	// failure still within the dunning window) → dunning.
	TransitionPastDue
	// TransitionParkUnknown: no evidence → park (access intact), provider
	// verification resolves it. The only transition an evidence-less bundle
	// can produce.
	TransitionParkUnknown
	// TransitionCancel: terminal, certainty only — provider-confirmed dead or
	// a provider-observed non-retryable decline.
	TransitionCancel
	// TransitionAwaitMethod: an NMI schedule's renewal went uncharged after
	// its updater closed or flagged the card, which pauses the schedule →
	// awaiting_method, as a fix-card decline would.
	TransitionAwaitMethod
	// TransitionResume: a renewal missed while OpenRails was not collecting,
	// found unpaid on a live schedule by this read → a resumed dunning case
	// on the schedule's current renewal (ResumeDue), the earlier periods
	// passed over unbilled.
	TransitionResume
	// TransitionFirstPeriod: a subscription no source dated, whose provider
	// holds it paid (NMI: its live schedule's last attempt approved; Stripe:
	// active) → active with the period it is in (NewPeriodStart,
	// NewPeriodEnd), granted.
	TransitionFirstPeriod
)

func (k TransitionKind) String() string {
	switch k {
	case TransitionRenew:
		return "renew"
	case TransitionAdoptPeriodEnd:
		return "adopt_period_end"
	case TransitionPastDue:
		return "past_due"
	case TransitionParkUnknown:
		return "park_unknown"
	case TransitionCancel:
		return "cancel"
	case TransitionAwaitMethod:
		return "await_method"
	case TransitionResume:
		return "resume"
	case TransitionFirstPeriod:
		return "first_period"
	default:
		return "none"
	}
}

// Decision is one decider transition plus the evidence-derived side data.
type Decision struct {
	Kind TransitionKind
	// CardAdvice is the updater's reason behind a TransitionAwaitMethod.
	CardAdvice billing.DeclineReason
	// ResumeDue is the renewal a TransitionResume collects: the start of the
	// period the provider's schedule is in.
	ResumeDue *time.Time
	// NewPeriodEnd is the provider-confirmed next period end
	// (TransitionRenew / TransitionAdoptPeriodEnd).
	NewPeriodEnd *time.Time
	// NewPeriodStart is the provider-stated start of that period, when known.
	NewPeriodStart *time.Time
	// RenewalBill is the verified bill a provider TransitionRenew rests on.
	RenewalBill *observed.Bill
	// GraceEndsAt dates the dunning grace window (TransitionPastDue):
	// PeriodGrace after the missed period end, or after a decline is seen
	// when that is later.
	GraceEndsAt time.Time
	// RemoteGone (TransitionCancel): the provider-side subscription is
	// confirmed gone (roster canceled/expired, or absent from an exhaustive
	// roster). False for the stale-decline cancel, where the remote sub may
	// still exist and keep retrying: the apply path then queues the deferred
	// provider delete.
	RemoteGone bool
	// KeepsPaidTime (RemoteGone): the provider only stopped rebilling (a
	// CCBill cancellation); the member keeps the period paid for, through
	// PaidThrough when the provider states it.
	KeepsPaidTime bool
	PaidThrough   *time.Time
	// ProviderReason and ProviderCanceledAt (RemoteGone) are the end reason the
	// provider states and its decision's date, for every rail: a CCBill
	// cancellation is its member's, a Stripe dispute's end a chargeback. ""
	// and nil when it states none.
	ProviderReason     lifecycle.EndReason
	ProviderCanceledAt *time.Time
	// Backfill are the provider's charge-level events for this subscription
	// at or after the lapsed period end: successes become missing payments,
	// declines are attempts. Populated whenever a snapshot was consulted,
	// even on TransitionNone.
	Backfill []RemoteTransaction
	// RemoteCustomerID is the provider's customer-scope object id when it has
	// one (Stripe cus_*; NMI reports the per-card vault id, so only Stripe
	// materializes psp_customers).
	RemoteCustomerID string
	// Certainty names the leg that justified TransitionCancel (a Certainty*
	// constant). A TransitionCancel with an empty Certainty is impossible:
	// Decide downgrades it to TransitionParkUnknown.
	Certainty string
	// EvidenceAt dates the observation that justified the transition, which
	// the staleness floor measures. Zero = undated, never treated as fresh.
	EvidenceAt time.Time
	// EvidenceFloored records that the staleness floor downgraded a
	// TransitionCancel to a park: the evidence predates this deployment's
	// first pull of the merchant (or has no date). The planes raise it as an
	// operator finding; a floored row must be visible, not a silent no-op.
	EvidenceFloored bool
	// Decline is the provider's declined renewal behind a TransitionPastDue,
	// when one was seen: the attempt OpenRails dunning counts and classifies.
	Decline *RemoteTransaction
	// UnpaidDue, when set alongside Decline, names the unpaid cycle due on an
	// active NMI schedule whose current_period_ends_at was prematurely stamped
	// to a future next_billing_at before the decline arrived.
	UnpaidDue *time.Time
	// Reason is a short cause slug for finding evidence / logs.
	Reason string
	// DecidedStatus and DecidedPeriodEnd are the row the decision was made
	// on. ApplyDecision drops the decision when the row has since moved: a
	// renewal or decline that landed during a pull must not be overwritten.
	DecidedStatus    string
	DecidedPeriodEnd *time.Time
	// ReadAt is when the provider read the decision rests on was made; zero
	// for first-party evidence, which rests on what OpenRails knows of the
	// PSP.
	ReadAt time.Time
	// StatedStart is the start the read's provider record states, nil when
	// it states none: the read settles a row's unknown start to it.
	StatedStart *time.Time
}

// DunsDecline reports that OpenRails' dunning owns the retries after this
// decision's decline: an NMI schedule entering past_due off a
// seen decline. FailMembership then counts, classifies and schedules it.
func DunsDecline(sub *models.Subscription, d Decision) bool {
	return d.Kind == TransitionPastDue && d.Decline != nil && sub != nil && sub.CollectionPolicy == models.CollectionPolicyNMISchedule
}

// Decide maps (current row, evidence bundle) → transition. Pure.
// dunningWindow bounds how far past the period end a provider-declared
// failure is still recoverable; <=0 uses DefaultDunningWindow.
//
// Law, in evidence order:
//  1. A provider snapshot (when present and the row has a provider handle)
//     decides. A row no source dated takes the period its live NMI schedule
//     is in, or resumes collection on it, or the period Stripe holds it
//     active in (firstPeriodDecision). Otherwise:
//     verified renewal charge → renew; roster alive with a future
//     boundary and no decline → adopt end (never lifting past_due); declared
//     failure → past_due within the window, cancel beyond; roster dead or
//     absent from an exhaustive roster → cancel.
//  2. First-party evidence (LIFE law): a lapsed active row parks after
//     PeriodGrace; a payment is no renewal until the renewal path advances
//     its period. A lapse is never dunning: only a seen decline opens it (the
//     provider may have billed, unobserved). A stalled past_due row
//     (grace elapsed, no retry) parks.
//  3. Nothing → no-op. An `unknown` row without a snapshot stays unknown.
//
// Every cancel-shaped outcome then passes one chokepoint (gateCancelCertainty
// → gateEvidenceFloor): the evidence must prove death and be dated at or
// after this deployment's first pull of the merchant. Anything else parks as
// `unknown` with access intact.
func Decide(sub SubscriptionState, ev EvidenceBundle, now time.Time, dunningWindow time.Duration) Decision {
	d := awaitAdvisedCard(sub, decide(sub, ev, now, dunningWindow), now)
	d.DecidedStatus, d.DecidedPeriodEnd = sub.Status, sub.PeriodEnd
	if snap := ev.Snapshot; snap != nil {
		d.ReadAt = snap.FetchedAt
		for _, r := range snap.Subscriptions {
			if r.StartedAt != nil && !r.StartedAt.After(now) && rails.SameSubscription(sub.Rail, r.RailSubscriptionID, sub.RailSubscriptionID) {
				at := r.StartedAt.UTC()
				d.StatedStart = &at
				break
			}
		}
	}
	return d
}

// awaitAdvisedCard reads an NMI schedule's uncharged renewal as its updater's
// pause: past NMI's rebill deadline with no charge and no decline, a card the
// updater closed or flagged waits for another card. A charge, a decline or
// the provider's end decides as before.
func awaitAdvisedCard(sub SubscriptionState, d Decision, now time.Time) Decision {
	if sub.CardAdvice == "" || sub.CollectionPolicy != models.CollectionPolicyNMISchedule || sub.PeriodEnd == nil ||
		now.Before(sub.PeriodEnd.Add(NMIRebillDeadline)) ||
		sub.Status != string(models.StatusActive) {
		return d
	}
	switch {
	case d.Kind == TransitionNone, d.Kind == TransitionParkUnknown, d.Kind == TransitionPastDue && d.Decline == nil:
		return Decision{Kind: TransitionAwaitMethod, CardAdvice: sub.CardAdvice, Backfill: d.Backfill, RemoteCustomerID: d.RemoteCustomerID, Reason: "updater_paused_schedule"}
	}
	return d
}

func decide(sub SubscriptionState, ev EvidenceBundle, now time.Time, dunningWindow time.Duration) Decision {
	if dunningWindow <= 0 {
		dunningWindow = DefaultDunningWindow
	}
	switch sub.Status {
	case string(models.StatusActive), string(models.StatusPastDue):
	default:
		return Decision{Kind: TransitionNone, Reason: "terminal_or_pending_status"}
	}

	// The lapsed period boundary the snapshot law anchors on.
	periodEnd := now
	if sub.PeriodEnd != nil {
		periodEnd = *sub.PeriodEnd
	}

	if sub.CancelAtPeriodEnd {
		// Scheduled to cancel at period end: never renew, enter dunning, or
		// park unverified on the clock. While paid time still remains, a
		// provider reporting the schedule canceled or absent is expected (NMI
		// deletes schedules on cancel, and imported future-dated cancels land
		// active + cancel_at_period_end); only a chargeback ends it ahead of
		// the period-end finalization sweeper.
		if ev.Snapshot != nil && sub.RailSubscriptionID != "" {
			cycle := billingCycle{sub.CycleHours, sub.CycleMonths}
			d := decideFromSnapshot(sub, cycle, periodEnd, caseStart(sub, periodEnd), ev.Snapshot, now, dunningWindow)
			if d.Kind == TransitionCancel {
				if sub.PeriodEnd != nil && sub.PeriodEnd.After(now) && d.ProviderReason != lifecycle.EndChargeback {
					return Decision{Kind: TransitionNone, Backfill: d.Backfill, RemoteCustomerID: d.RemoteCustomerID, Reason: "cancel_at_period_end_scheduled"}
				}
				return gateCancelCertainty(d, ev)
			}
			return Decision{Kind: TransitionNone, Backfill: d.Backfill, RemoteCustomerID: d.RemoteCustomerID, Reason: "cancel_at_period_end_scheduled"}
		}
		return Decision{Kind: TransitionNone, Reason: "cancel_at_period_end_scheduled"}
	}

	// Stage 1: provider truth.
	var carried Decision // backfill/customer-id survive an inconclusive snapshot
	if ev.Snapshot != nil && sub.RailSubscriptionID != "" {
		if d, ok := firstPeriodDecision(sub, ev.Snapshot, now); ok {
			return gateCancelCertainty(d, ev)
		}
		cycle := billingCycle{sub.CycleHours, sub.CycleMonths}
		d := decideFromSnapshot(sub, cycle, periodEnd, caseStart(sub, periodEnd), ev.Snapshot, now, dunningWindow)
		if d.Kind == TransitionCancel && d.Reason == reasonDeclinedBeyondWindow && d.Certainty == "" && !d.RemoteGone {
			// Not a death: a renewal missed while OpenRails was not collecting.
			if r, ok := ResumeDecision(sub, ev.Snapshot, now); ok {
				r.Backfill, r.RemoteCustomerID = d.Backfill, d.RemoteCustomerID
				return gateCancelCertainty(r, ev)
			}
		}
		if d.Kind == TransitionAdoptPeriodEnd && sub.Status == string(models.StatusPastDue) {
			// A recorded decline stands until a verified charge renews the row.
			// A future provider date is not payment: NMI advances it on a decline too.
			d.Kind, d.NewPeriodEnd, d.NewPeriodStart, d.Reason = TransitionNone, nil, nil, "past_due_awaits_verified_charge"
		}
		if d.Kind != TransitionNone || d.Reason == reasonProviderSchedulePaused {
			return gateCancelCertainty(d, ev)
		}
		carried = d
	}

	// Stage 2: first-party freshness evidence.
	d := decideFromFirstParty(sub, now)
	d.Backfill = carried.Backfill
	if d.RemoteCustomerID == "" {
		d.RemoteCustomerID = carried.RemoteCustomerID
	}
	if d.Reason == "" {
		d.Reason = carried.Reason
	}
	return gateCancelCertainty(d, ev)
}

// gateCancelCertainty is the chokepoint: no plane may reach TransitionCancel
// (and the irreversible provider delete it queues) without a named certainty
// leg, either the provider's own word (RemoteGone: roster dead, or absent from
// a proven exhaustive roster) or a provider-observed non-retryable decline.
// A date is not evidence: NMI rebills forever, so a lapsed next_billing_date
// is normal for every dunning customer. Without certainty the row parks as
// `unknown`, access intact, and a per-subscription probe resolves it.
// GateCancelCertainty enforces the destructive cancellation chokepoint on d.
func GateCancelCertainty(d Decision, ev EvidenceBundle) Decision {
	return gateCancelCertainty(d, ev)
}

func gateCancelCertainty(d Decision, ev EvidenceBundle) Decision {
	if d.Kind != TransitionCancel {
		return d
	}
	if d.Certainty == "" && d.RemoteGone {
		d.Certainty = collection.CertaintyProviderConfirmedDead
	}
	if d.Certainty == "" {
		return parkCancel(d, "_no_certainty", false)
	}
	return gateEvidenceFloor(d, ev)
}

// gateEvidenceFloor is the staleness floor, the second half of the one
// destructive chokepoint. It is reachable only from gateCancelCertainty, so no
// plane passes certainty and skips the floor. Certainty says the evidence is
// the right kind; the floor says it is ours: a destructive action may not rest
// on a record older than this deployment's first completed pull for the
// merchant (on an imported book, inherited history). No evidence, no action
// applies to inherited evidence too. It gates only the terminal cancel +
// entitlement revoke and the provider delete they queue.
func gateEvidenceFloor(d Decision, ev EvidenceBundle) Decision {
	floor := ev.evidenceFloor()
	if floor.IsZero() {
		// Neither a recorded first pull nor a dated observation: there is
		// nothing to measure against. Unreachable for a cancel on any wired
		// plane — all of them either carry the merchant's floor or a dated
		// provider snapshot.
		return d
	}
	at := cancelEvidenceAt(d, ev)
	switch {
	case at.IsZero():
		return parkCancel(d, "_evidence_undated", true)
	case at.Before(floor):
		return parkCancel(d, "_evidence_predates_first_pull", true)
	}
	d.EvidenceAt = at
	return d
}

// cancelEvidenceAt dates the certainty leg that justified this cancel:
//
//	provider-confirmed dead  the roster read THIS pass performed — the
//	                         provider's current word, whatever leg was named
//	non-retryable decline    the declined attempt's OccurredAt (provider
//	                         snapshot)
func cancelEvidenceAt(d Decision, ev EvidenceBundle) time.Time {
	if d.RemoteGone && ev.Snapshot != nil {
		return ev.Snapshot.FetchedAt
	}
	return d.EvidenceAt
}

// parkCancel downgrades a refused cancel to the park every ungated transition
// falls back to: access intact, provider verification resolves it. The reason
// suffix names which half of the chokepoint refused it.
func parkCancel(d Decision, suffix string, floored bool) Decision {
	return Decision{
		Kind:             TransitionParkUnknown,
		Backfill:         d.Backfill,
		RemoteCustomerID: d.RemoteCustomerID,
		EvidenceAt:       d.EvidenceAt,
		EvidenceFloored:  floored,
		Reason:           d.Reason + suffix,
	}
}

// EvidenceFloorFor reads the merchant's staleness floor. Every plane that can
// reach a destructive transition loads it here, from the merchant's own
// destructive policy, rather than accepting it from a caller: a floor passed
// in is a floor a call site can forget. ctx must be merchant-scoped.
func EvidenceFloorFor(ctx context.Context, database *db.DB, merchantID uuid.UUID) time.Time {
	return destructive.New(database).EvidenceFloor(ctx, merchantID)
}

// decideFromSnapshot is the provider-truth law. TransitionNone = inconclusive.
// The snapshot names the subscription by its identity on the rail: a CCBill
// roster may spell an id with the leading zero a stored id lost.
func decideFromSnapshot(sub SubscriptionState, cycle billingCycle, periodEnd, windowFrom time.Time, snap *RemoteSnapshot, now time.Time, dunningWindow time.Duration) Decision {
	rail, railSubID, localStart, localEnd := sub.Rail, sub.RailSubscriptionID, sub.PeriodStart, sub.PeriodEnd
	// This subscription's charge events + roster entry from the pull.
	var txns []RemoteTransaction
	for i := range snap.Transactions {
		if rails.SameSubscription(rail, snap.Transactions[i].SubscriptionID, railSubID) {
			txns = append(txns, snap.Transactions[i])
		}
	}
	var remoteSub *RemoteSubscription
	for i := range snap.Subscriptions {
		if rails.SameSubscription(rail, snap.Subscriptions[i].RailSubscriptionID, railSubID) {
			remoteSub = &snap.Subscriptions[i]
			break
		}
	}
	base := Decision{Kind: TransitionNone, Reason: "snapshot_inconclusive"}
	if remoteSub != nil {
		// Carry the provider's customer-scope id so the orchestration can
		// materialize a psp_customers row.
		base.RemoteCustomerID = remoteSub.CustomerID
	}

	// The renewal for the next period can land up to renewalAlignmentSlack before
	// the local period-end instant (provider day boundaries); classify and
	// backfill from that floor so the aligned renewal charge is never dropped.
	chargeCutoff := periodEnd.Add(-AlignmentSlack(localStart, localEnd))
	base.Backfill = subscriptionBackfill(txns, chargeCutoff)

	// Latest successful renewal vs latest decline at/after the aligned cutoff.
	var renewTxn, declineTxn *RemoteTransaction
	for i := range txns {
		t := &txns[i]
		if t.OccurredAt.Before(chargeCutoff) {
			continue
		}
		switch {
		case (t.Type == TransactionTypeSale || t.Type == TransactionTypeSettlement) && t.Success:
			if renewTxn == nil || t.OccurredAt.After(renewTxn.OccurredAt) {
				renewTxn = t
			}
		case t.Type == TransactionTypeDecline || (t.Type == TransactionTypeSale && !t.Success):
			if declineTxn == nil || t.OccurredAt.After(declineTxn.OccurredAt) {
				declineTxn = t
			}
		}
	}

	with := func(d Decision) Decision {
		d.Backfill = base.Backfill
		d.RemoteCustomerID = base.RemoteCustomerID
		return d
	}

	// Externally/legacy paused NMI schedules never auto-resume and roll
	// next_billing_at endlessly: reconcile them into the 3-state model on
	// settled payment evidence (active+cancel_at_period_end if paid_through >
	// now, else ended) while keeping OpenRails's own dunning/updater pauses
	// untouched.
	if snap.Provider == ProviderNMI && remoteSub != nil && remoteSub.Paused && !holdPausedSchedule(sub) {
		return with(decideExternallyPausedNMI(sub, remoteSub, txns, snap, now))
	}

	// A roster-declared dead sub is provider certainty: it will never bill
	// again, so a renewal charge cannot resurrect it (the charge is still
	// backfilled — money truth is separate from lifecycle truth).
	rosterDead := remoteSub != nil &&
		(remoteSub.Status == SubscriptionStatusCanceled || remoteSub.Status == SubscriptionStatusExpired)

	// 1) A verified successful renewal charge → the provider billed the new
	//    period. The only renewal-shaped outcome.
	if renewTxn != nil && !rosterDead {
		if declineTxn != nil && declineTxn.OccurredAt.After(renewTxn.OccurredAt) {
			// A later decline: NMI's next date runs past the unpaid period.
			// Renew only the periods the charges paid; the decline then dunns.
			return with(renewPaidPeriods(txns, chargeCutoff, declineTxn.OccurredAt, localEnd, cycle, base))
		}
		start, end := paidPeriod(txns, chargeCutoff, localEnd, cycle, remoteSub)
		if end == nil {
			base.Reason = "renewal_period_unknown"
			return base
		}
		return with(Decision{Kind: TransitionRenew, NewPeriodStart: start, NewPeriodEnd: end, Reason: "verified_renewal_charge"})
	}
	// 2) Roster alive with a future boundary but no charge → adopt the
	//    provider's clock (adoption alone never grants access). A future
	//    scheduled date cannot overrule a verified decline: NMI moves to the
	//    next regular date even when the current charge fails. Leave that
	//    unpaid period eligible for the failure handling below.
	traits := TraitsFor(snap.Provider)
	if declineTxn == nil && remoteSub != nil && remoteSub.Status == SubscriptionStatusActive && !remoteSub.Paused {
		if next := remoteSub.NextBillingAt; next != nil && next.After(now) {
			if renewTxn == nil && traits.RosterAdvanceNeedsChargeEvidence && boundaryAdvanced(*next, localStart, localEnd) {
				// The provider moved past a boundary this snapshot cannot
				// explain (NMI's bulk transaction report carries no schedule
				// id). Adopting would skip a period without its charge; a
				// per-subscription probe decides it on real evidence.
				base.Reason = "roster_advanced_without_charge_evidence"
				return base
			}
			return with(Decision{Kind: TransitionAdoptPeriodEnd, NewPeriodEnd: next, NewPeriodStart: remoteSub.PeriodStart, Reason: "roster_alive_future_boundary"})
		}
	}
	if remoteSub != nil && remoteSub.Paused && (declineTxn == nil || holdPausedSchedule(sub)) {
		return with(Decision{Kind: TransitionNone, Reason: reasonProviderSchedulePaused})
	}
	// remoteGone: the provider-side sub is confirmed gone (roster says
	// canceled/expired, or it is absent from an exhaustive roster).
	remoteGone := false
	if remoteSub != nil {
		remoteGone = remoteSub.Status == SubscriptionStatusCanceled || remoteSub.Status == SubscriptionStatusExpired
	} else {
		remoteGone = snap.Coverage.SubscriptionsExhaustive
	}

	// 3) A failed/declined renewal: past_due if still recoverable, else
	//    terminal, but only when the decline itself is certainty. A soft
	//    decline (NSF, do-not-honor, comms) beyond the window is a customer
	//    still in dunning on a schedule the rail keeps retrying; it falls
	//    through gateCancelCertainty and parks.
	// Providers running their own retries keep past_due live while retrying.
	if traits.ProviderOwnsPastDueRetries && remoteSub != nil && remoteSub.Status == SubscriptionStatusPastDue {
		return with(Decision{Kind: TransitionPastDue, GraceEndsAt: laterOf(periodEnd, now).Add(PeriodGrace), Decline: declineTxn, Reason: "stripe_retrying"})
	}
	if declineTxn != nil {
		if now.Sub(windowFrom) <= dunningWindow {
			// Grace runs from when the decline is seen: one found late still
			// gets its whole window.
			return with(Decision{Kind: TransitionPastDue, GraceEndsAt: laterOf(periodEnd, now).Add(PeriodGrace), Decline: declineTxn, Reason: "declined_renewal_within_window"})
		}
		// The decline attempt itself dates this cancel: on an imported book it
		// can be years older than anything this deployment observed.
		d := Decision{Kind: TransitionCancel, RemoteGone: remoteGone, EvidenceAt: declineTxn.OccurredAt, Reason: reasonDeclinedBeyondWindow}
		if decline.ClassifyEvidence(declineTxn.dunningAnswer(string(snap.Provider))).Action == decline.NonRecoverable {
			d.Certainty = collection.CertaintyNonRetryableDecline
		}
		return with(d)
	}
	// 4) The roster says the renewal stalled/failed (NMI next-charge wedged in
	//    the past, Stripe past_due/unpaid): recoverable inside the window.
	//    Beyond it there is still no evidence of death: the remote record
	//    exists and NMI rebills forever. Emit the cancel-shaped decision and
	//    let gateCancelCertainty downgrade it to a park.
	if remoteSub != nil && remoteSub.Status == SubscriptionStatusPastDue {
		if periodEnd.After(now) {
			// A paid-through row: OpenRails' own recovery charge does not move
			// NMI's date, so a stale roster date is no failure of this period.
			base.Reason = "roster_past_due_within_paid_period"
			return base
		}
		if now.Sub(windowFrom) <= dunningWindow {
			return with(Decision{Kind: TransitionPastDue, GraceEndsAt: periodEnd.Add(PeriodGrace), Reason: "roster_past_due_within_window"})
		}
		return with(Decision{Kind: TransitionCancel, RemoteGone: remoteGone, Reason: "roster_past_due_beyond_window"})
	}
	// 5) The provider says canceled/expired. The evidence is the roster read
	//    itself, so it dates from this pass. A cancellation that only stopped
	//    rebilling keeps the paid period.
	if remoteSub != nil && (remoteSub.Status == SubscriptionStatusCanceled || remoteSub.Status == SubscriptionStatusExpired) {
		if stoppedRebillingOnly(snap.Provider, remoteSub) {
			// CCBill's paid-through, or the period a rebill read with the
			// cancellation paid when that ends later. A rebill its refund or
			// chargeback in the read reverses paid for nothing.
			paid := remoteSub.NextBillingAt
			if kept := unreversedSales(txns); renewedSince(kept, chargeCutoff) {
				if _, end := paidPeriod(kept, chargeCutoff, localEnd, cycle, remoteSub); end != nil && (paid == nil || end.After(*paid)) {
					paid = end
				}
			}
			return with(Decision{Kind: TransitionCancel, RemoteGone: true, KeepsPaidTime: true, PaidThrough: paid, EvidenceAt: snap.FetchedAt, Reason: "provider_stopped_rebilling",
				ProviderReason: lifecycle.EndReason(remoteSub.EndReason), ProviderCanceledAt: remoteSub.CanceledAt})
		}
		// The end is of the reason its provider states, when it states one.
		return with(Decision{Kind: TransitionCancel, RemoteGone: true, EvidenceAt: snap.FetchedAt, Reason: "roster_dead",
			ProviderReason: lifecycle.EndReason(remoteSub.EndReason), ProviderCanceledAt: remoteSub.CanceledAt})
	}
	// 6) The sub is absent AND the pull exhaustively covered subscriptions → it
	//    was deleted at the provider (coverage-absence proof).
	if remoteSub == nil && snap.Coverage.SubscriptionsExhaustive {
		return with(Decision{Kind: TransitionCancel, RemoteGone: true, EvidenceAt: snap.FetchedAt, Reason: reasonAbsentFromRoster})
	}
	// 7) No conclusive provider evidence.
	return base
}

// decideFromFirstParty is the LIFE law over local state + freshness evidence.
func decideFromFirstParty(sub SubscriptionState, now time.Time) Decision {
	// Engine cadence and uncertain recovery belong to the accepted operation.
	// Native roster freshness and a saved card cannot supply that ownership.
	if sub.CollectionPolicy == models.CollectionPolicyEngine {
		return Decision{Kind: TransitionNone, Reason: "engine_collection_owned"}
	}
	if sub.Unread {
		return Decision{Kind: TransitionNone, Reason: "awaiting_provider_verification"}
	}
	switch sub.Status {
	case string(models.StatusActive):
		if sub.PeriodEnd == nil || !sub.PeriodEnd.Before(now) {
			return Decision{Kind: TransitionNone}
		}
		// No decline seen: the provider may have billed a renewal we have not
		// observed yet. Dunning here could charge the period twice; the
		// provider probe resolves the parked row.
		if now.Sub(*sub.PeriodEnd) > PeriodGrace {
			return Decision{Kind: TransitionParkUnknown, Reason: "no_decline_observed"}
		}
		return Decision{Kind: TransitionNone, Reason: "within_grace_slack"}

	case string(models.StatusPastDue):
		if sub.DunningState == string(models.DunningStateAwaitingMethod) {
			return Decision{Kind: TransitionNone}
		}
		graceElapsed := sub.GraceEndsAt != nil && sub.GraceEndsAt.Before(now)
		if graceElapsed && !sub.NextRetryScheduled && !sub.AdviceDeferred {
			return Decision{Kind: TransitionParkUnknown, Reason: "dunning_stalled_past_grace"}
		}
		return Decision{Kind: TransitionNone}

	default: // unknown without a conclusive snapshot stays unknown
		return Decision{Kind: TransitionNone, Reason: "awaiting_provider_verification"}
	}
}

// billingCycle is a price's billing cycle: hours, or calendar months.
type billingCycle struct{ hours, months int }

func (c billingCycle) known() bool { return c.hours > 0 || c.months > 0 }

// add moves t by n cycles.
func (c billingCycle) add(t time.Time, n int) time.Time {
	if c.months > 0 {
		return calendarutil.AddMonths(t, n*c.months)
	}
	return t.Add(time.Duration(n*c.hours) * time.Hour)
}

// renewPaidPeriods renews one cycle of its price per verified charge between
// the cutoff and a later decline, from the local end. Without its price's
// cycle it is inconclusive.
func renewPaidPeriods(txns []RemoteTransaction, cutoff, declinedAt time.Time, end *time.Time, cycle billingCycle, base Decision) Decision {
	if end == nil || !cycle.known() {
		base.Reason = "renewal_before_decline_cycle_unknown"
		return base
	}
	paid := map[string]bool{}
	for i := range txns {
		t := txns[i]
		if (t.Type == TransactionTypeSale || t.Type == TransactionTypeSettlement) && t.Success && !t.OccurredAt.Before(cutoff) && t.OccurredAt.Before(declinedAt) {
			paid[t.TransactionID] = true
		}
	}
	newEnd := cycle.add(*end, len(paid))
	newStart := cycle.add(newEnd, -1)
	return Decision{Kind: TransitionRenew, NewPeriodStart: &newStart, NewPeriodEnd: &newEnd, Reason: reasonRenewedBeforeDecline}
}

const reasonRenewedBeforeDecline = "verified_renewal_before_decline"

// reasonDeclinedBeyondWindow is a declined renewal older than its dunning
// window: an end only with certainty, else a renewal missed while OpenRails
// was not collecting (ResumeDecision).
const reasonDeclinedBeyondWindow = "declined_renewal_beyond_window"

// ResumeCutoff is collection.ResumeCutoffMonths.
const ResumeCutoff = collection.ResumeCutoffMonths

// caseStart is where sub's dunning window runs from, as
// subscriptions.CaseStart: a resumed case's own start, else its renewal's
// due date.
func caseStart(sub SubscriptionState, due time.Time) time.Time {
	if sub.ResumedAt == nil {
		return due
	}
	start := *sub.ResumedAt
	if sub.LastRetryAt == nil && sub.NextRetryAt != nil && sub.NextRetryAt.After(start) {
		start = *sub.NextRetryAt
	}
	if start.After(due) {
		return start
	}
	return due
}

// ResumeDecision is what a provider read newer than a pause decides of an
// NMI schedule's renewal missed while OpenRails was not collecting, which
// the read found unpaid with the schedule live (NMI's next charge ahead):
// collection resumes on the renewal the schedule's current period starts
// at, the earlier periods passed over unbilled (TransitionResume), unless
// its unpaid renewal due date is more than ResumeCutoff months ago, when it
// ends unpaid (a cancel on CertaintyResumeCutoff). A renewal whose own case
// ran already is not resumed again. ok is false for anything else.
func ResumeDecision(sub SubscriptionState, snap *RemoteSnapshot, now time.Time) (Decision, bool) {
	cycle := billingCycle{sub.CycleHours, sub.CycleMonths}
	if sub.CollectionPolicy != models.CollectionPolicyNMISchedule || snap == nil || !TraitsFor(snap.Provider).SupportsResumeDecision || sub.PeriodEnd == nil || !cycle.known() {
		return Decision{}, false
	}
	var remote *RemoteSubscription
	for i := range snap.Subscriptions {
		if rails.SameSubscription(sub.Rail, snap.Subscriptions[i].RailSubscriptionID, sub.RailSubscriptionID) {
			remote = &snap.Subscriptions[i]
			break
		}
	}
	if remote == nil || remote.Status != SubscriptionStatusActive || remote.Paused || remote.NextBillingAt == nil || !remote.NextBillingAt.After(now) {
		return Decision{}, false
	}
	// NMI charges on its own dates, which OpenRails cannot move: the renewal
	// collected is the one NMI's current period starts at.
	paid := sub.PeriodEnd.UTC()
	due := cycle.add(remote.NextBillingAt.UTC(), -1)
	if due.After(now) {
		due = now
	}
	if due.Before(paid) {
		due = paid
	}
	if due.Equal(paid) && sub.LastRetryAt != nil && !sub.LastRetryAt.Before(paid) {
		return Decision{}, false // its case ran
	}
	last := cycle.add(paid, -1)
	if sub.PeriodStart != nil {
		last = sub.PeriodStart.UTC()
	}
	if paid.AddDate(0, ResumeCutoff, 0).Before(now) {
		return Decision{Kind: TransitionCancel, Certainty: collection.CertaintyResumeCutoff, EvidenceAt: snap.FetchedAt, ReadAt: snap.FetchedAt, Reason: reasonResumeCutoff}, true
	}
	return Decision{Kind: TransitionResume, ResumeDue: &due, NewPeriodStart: &last, ReadAt: snap.FetchedAt, Reason: "resumed_after_pause"}, true
}

// reasonResumeCutoff is a renewal missed during a pause on a subscription
// last paid more than ResumeCutoff months before: it ends unpaid.
const reasonResumeCutoff = "unpaid_past_resume_cutoff"

// reasonProviderSchedulePaused reports that the provider currently holds the
// schedule paused without billing (intentionally held, Stripe pause_collection,
// or awaiting transaction evidence).
const reasonProviderSchedulePaused = "provider_schedule_paused"

// reasonProviderSchedulePausedPeriodEnd reports an externally paused NMI
// schedule reconciled to active + cancel_at_period_end through its settled
// paid_through boundary.
const reasonProviderSchedulePausedPeriodEnd = "provider_schedule_paused_period_end"

// reasonProviderSchedulePausedExpired reports an externally paused NMI
// schedule reconciled to ended because its settled paid_through has elapsed
// (or it was never paid).
const reasonProviderSchedulePausedExpired = "provider_schedule_paused_expired"

// holdPausedSchedule reports whether OpenRails or NMI's account updater
// intentionally holds this schedule paused while waiting for a new card.
func holdPausedSchedule(sub SubscriptionState) bool {
	if sub.Status == string(models.StatusPastDue) && sub.DunningState == string(models.DunningStateAwaitingMethod) {
		return true
	}
	if sub.Status == string(models.StatusActive) && sub.CardAdvice != "" {
		return true
	}
	return false
}

// pausedHasTxnCoverage reports whether snap's transaction view is broad enough
// to conclude that no unseen settled payment keeps an externally paused NMI
// schedule paid past now.
func pausedHasTxnCoverage(sub SubscriptionState, remote *RemoteSubscription, cycle billingCycle, snap *RemoteSnapshot, now time.Time) bool {
	if snap == nil || !snap.Capabilities.Transactions {
		return false
	}
	since := snap.Coverage.TransactionWindowSince
	if since == nil {
		return true
	}
	if cycle.known() && !since.After(cycle.add(now, -1)) {
		return true
	}
	if sub.PeriodEnd != nil && !since.After(sub.PeriodEnd.Add(-AlignmentSlack(sub.PeriodStart, sub.PeriodEnd))) {
		return true
	}
	if remote != nil && remote.StartedAt != nil && !since.After(*remote.StartedAt) {
		return true
	}
	return false
}

// decideExternallyPausedNMI reconciles an externally/legacy paused NMI schedule
// into the 3-state model using settled payment evidence only (never NMI's
// rolling next_billing_at):
//   - paid_through > now: active + cancel_at_period_end through paid_through;
//   - paid_through <= now (or never paid, once transaction coverage proves it):
//     ended as provider_ended.
//
// RemoteGone is false because the dead paused schedule still exists on NMI,
// queuing provider_cancel so merchants can delete it cleanly.
func decideExternallyPausedNMI(sub SubscriptionState, remote *RemoteSubscription, txns []RemoteTransaction, snap *RemoteSnapshot, now time.Time) Decision {
	base := Decision{
		Kind:             TransitionNone,
		Backfill:         txns,
		RemoteCustomerID: remote.CustomerID,
		ReadAt:           snap.FetchedAt,
		Reason:           reasonProviderSchedulePaused,
	}
	if holdPausedSchedule(sub) {
		return base
	}
	cycle := billingCycle{remote.IntervalDays * 24, remote.IntervalMonths}
	if !cycle.known() {
		cycle = billingCycle{sub.CycleHours, sub.CycleMonths}
	}
	var approved *RemoteTransaction
	kept := unreversedSales(txns)
	for i := range kept {
		t := &kept[i]
		if (t.Type == TransactionTypeSale || t.Type == TransactionTypeSettlement) && t.Success && !t.OccurredAt.IsZero() {
			if approved == nil || t.OccurredAt.After(approved.OccurredAt) {
				approved = t
			}
		}
	}
	var paidStart, paidThrough *time.Time
	if sub.PeriodEnd != nil {
		e := sub.PeriodEnd.UTC()
		paidThrough = &e
		if sub.PeriodStart != nil {
			s := sub.PeriodStart.UTC()
			paidStart = &s
		}
	}
	if approved != nil && cycle.known() {
		s := approved.OccurredAt.UTC()
		e := cycle.add(s, 1)
		if paidThrough == nil || e.After(*paidThrough) {
			paidStart = &s
			paidThrough = &e
		}
	}
	if paidThrough != nil && paidThrough.After(now) {
		base.Kind = TransitionCancel
		base.RemoteGone = false
		base.KeepsPaidTime = true
		base.NewPeriodStart = paidStart
		base.PaidThrough = paidThrough
		base.ProviderReason = lifecycle.EndProviderEnded
		base.Certainty = collection.CertaintyProviderPaused
		base.EvidenceAt = snap.FetchedAt
		base.Reason = reasonProviderSchedulePausedPeriodEnd
		return base
	}
	if approved != nil && !cycle.known() && sub.PeriodEnd == nil {
		return base
	}
	if !pausedHasTxnCoverage(sub, remote, cycle, snap, now) {
		return base
	}
	base.Kind = TransitionCancel
	base.RemoteGone = false
	base.KeepsPaidTime = false
	base.PaidThrough = paidThrough
	base.ProviderReason = lifecycle.EndProviderEnded
	base.Certainty = collection.CertaintyProviderPaused
	base.EvidenceAt = snap.FetchedAt
	base.Reason = reasonProviderSchedulePausedExpired
	return base
}

// firstPeriodDecision is what a read decides of an NMI schedule's
// subscription no source dated (an import's: no paid period) while NMI holds
// the schedule live with its next charge ahead. Its last attempt approved, it
// is active in the period that charge paid, from it to the next charge NMI
// holds (TransitionFirstPeriod): NMI recorded no failure since, and an
// introduction may run longer than the cycle after it. Its last attempt
// declined, the renewal is unpaid and collection resumes on the period the
// schedule is in, from its next charge less one cycle (NMI's, else its
// price's), never before its last approved charge, as after any pause
// (TransitionResume), or it ends past ResumeCutoff. NMI recording no attempt
// at all proves nothing:
// it stays as it is. Stripe's and CCBill's are stripeFirstPeriod's and ccbillFirstPeriod's. ok is
// false for anything else.
func firstPeriodDecision(sub SubscriptionState, snap *RemoteSnapshot, now time.Time) (Decision, bool) {
	if sub.PeriodEnd != nil || snap == nil {
		return Decision{}, false
	}
	switch TraitsFor(snap.Provider).FirstPeriod {
	case FirstPeriodStripe:
		if sub.CollectionPolicy == models.CollectionPolicyProvider {
			return stripeFirstPeriod(sub, snap, now)
		}
		return Decision{}, false
	case FirstPeriodCCBill:
		if sub.CollectionPolicy == models.CollectionPolicyProvider {
			return ccbillFirstPeriod(sub, snap, now)
		}
		return Decision{}, false
	case FirstPeriodNMISchedule:
		if sub.CollectionPolicy != models.CollectionPolicyNMISchedule {
			return Decision{}, false
		}
	default:
		return Decision{}, false
	}
	var remote *RemoteSubscription
	for i := range snap.Subscriptions {
		if rails.SameSubscription(sub.Rail, snap.Subscriptions[i].RailSubscriptionID, sub.RailSubscriptionID) {
			remote = &snap.Subscriptions[i]
			break
		}
	}
	if remote == nil {
		return Decision{}, false
	}
	if remote.Paused {
		return decideExternallyPausedNMI(sub, remote, subscriptionTransactions(sub, snap), snap, now), true
	}
	if remote.Status != SubscriptionStatusActive || remote.NextBillingAt == nil || !remote.NextBillingAt.After(now) {
		return Decision{}, false
	}
	var txns []RemoteTransaction
	var approved, declined, earliestDecline *RemoteTransaction
	for i := range snap.Transactions {
		t := snap.Transactions[i]
		if !rails.SameSubscription(sub.Rail, t.SubscriptionID, sub.RailSubscriptionID) {
			continue
		}
		txns = append(txns, t)
		switch {
		case (t.Type == TransactionTypeSale || t.Type == TransactionTypeSettlement) && t.Success:
			if approved == nil || t.OccurredAt.After(approved.OccurredAt) {
				approved = &t
			}
		case t.Type == TransactionTypeDecline || t.Type == TransactionTypeSale && !t.Success:
			if declined == nil || t.OccurredAt.After(declined.OccurredAt) {
				declined = &t
			}
			if earliestDecline == nil || t.OccurredAt.Before(earliestDecline.OccurredAt) {
				earliestDecline = &t
			}
		}
	}
	base := Decision{Backfill: txns, RemoteCustomerID: remote.CustomerID, ReadAt: snap.FetchedAt}
	next := remote.NextBillingAt.UTC()
	switch {
	case approved == nil && declined == nil:
		// A delayed-start NMI schedule whose first scheduled recurring billing
		// date (start_date) has not arrived yet has legitimately made zero
		// recurring attempts: settle its initial period through next_billing_at
		// so it clears psp_reads instead of re-probing hourly.
		if schedStart := nmiScheduleStartDate(remote); schedStart != nil && !schedStart.Before(now.UTC().Truncate(24*time.Hour)) {
			cycle := billingCycle{remote.IntervalDays * 24, remote.IntervalMonths}
			if !cycle.known() {
				cycle = billingCycle{sub.CycleHours, sub.CycleMonths}
			}
			from := now.UTC()
			if cycle.known() {
				if cStart := cycle.add(next, -1); cStart.Before(next) && !cStart.After(now) {
					from = cStart
				}
			}
			base.Kind, base.NewPeriodStart, base.NewPeriodEnd, base.Reason = TransitionFirstPeriod, &from, &next, "first_read_delayed_start"
			return base, true
		}
		base.Reason = "first_read_no_attempt"
		return base, true
	case declined == nil || approved != nil && !declined.OccurredAt.After(approved.OccurredAt):
		paid := approved.OccurredAt.UTC()
		base.Kind, base.NewPeriodStart, base.NewPeriodEnd, base.Reason = TransitionFirstPeriod, &paid, &next, "first_read_current_period"
		return base, true
	}
	// Unpaid: collected on the period NMI's schedule is in, unless its unpaid
	// renewal due date is more than ResumeCutoff months ago. That period needs
	// a cycle: NMI's, else its price's.
	cycle := billingCycle{remote.IntervalDays * 24, remote.IntervalMonths}
	if !cycle.known() {
		cycle = billingCycle{sub.CycleHours, sub.CycleMonths}
	}
	if !cycle.known() {
		return Decision{}, false
	}
	start := cycle.add(next, -1)
	if approved != nil && approved.OccurredAt.After(start) {
		start = approved.OccurredAt.UTC()
	}
	due := start
	if due.After(now) {
		due = now
	}
	var last *time.Time
	var cutoffDue *time.Time
	switch {
	case approved != nil:
		t := approved.OccurredAt.UTC()
		last = &t
		d := cycle.add(t, 1)
		cutoffDue = &d
	case remote.StartedAt != nil && !remote.StartedAt.After(now):
		t := remote.StartedAt.UTC()
		last = &t
		d := cycle.add(t, 1)
		if earliestDecline != nil && earliestDecline.OccurredAt.UTC().Before(d) {
			d = earliestDecline.OccurredAt.UTC()
		}
		cutoffDue = &d
	case earliestDecline != nil:
		d := earliestDecline.OccurredAt.UTC()
		cutoffDue = &d
	}
	if cutoffDue != nil && cutoffDue.AddDate(0, ResumeCutoff, 0).Before(now) {
		base.Kind, base.Certainty, base.EvidenceAt, base.Reason = TransitionCancel, collection.CertaintyResumeCutoff, snap.FetchedAt, reasonResumeCutoff
		return base, true
	}
	base.Kind, base.ResumeDue, base.NewPeriodStart, base.Reason = TransitionResume, &due, last, "first_read_unpaid"
	return base, true
}

// nmiScheduleStartDate extracts NMI Recurring v5's declared start_date (first
// scheduled recurring billing date) from r.StartedAt or r.Raw.
func nmiScheduleStartDate(r *RemoteSubscription) *time.Time {
	if r == nil {
		return nil
	}
	if r.StartedAt != nil && !r.StartedAt.IsZero() {
		t := r.StartedAt.UTC()
		return &t
	}
	if len(r.Raw) == 0 {
		return nil
	}
	var wrap struct {
		Subscription *struct {
			StartDate string `json:"start_date"`
		} `json:"subscription"`
	}
	if json.Unmarshal(r.Raw, &wrap) != nil || wrap.Subscription == nil {
		return nil
	}
	raw := strings.TrimSpace(wrap.Subscription.StartDate)
	if raw == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02", "20060102"} {
		if ts, err := time.ParseInLocation(layout, raw, time.UTC); err == nil {
			t := ts.UTC()
			return &t
		}
	}
	return nil
}

// stripeFirstPeriod is what a read decides of a Stripe subscription no source
// dated (an import's): Stripe holds a subscription active (or trialing) only
// while its invoices are paid, and states the period it is in. Active, with
// that period running, the row is active in it (TransitionFirstPeriod); any
// other status is decided as any read is. Its invoices are its backfill.
func stripeFirstPeriod(sub SubscriptionState, snap *RemoteSnapshot, now time.Time) (Decision, bool) {
	var remote *RemoteSubscription
	for i := range snap.Subscriptions {
		if rails.SameSubscription(sub.Rail, snap.Subscriptions[i].RailSubscriptionID, sub.RailSubscriptionID) {
			remote = &snap.Subscriptions[i]
			break
		}
	}
	if remote != nil && remote.Status == SubscriptionStatusPastDue {
		// Stripe retries the renewal that opened its current period: the row
		// was paid through that period's start, and is past due from it. A
		// read by id states it as PeriodStart, a pull as LastBilledAt.
		opened := remote.PeriodStart
		if opened == nil {
			opened = remote.LastBilledAt
		}
		if opened != nil && !opened.After(now) {
			paid := opened.UTC()
			return Decision{Kind: TransitionPastDue, NewPeriodEnd: &paid, GraceEndsAt: laterOf(paid, now).Add(PeriodGrace), Backfill: subscriptionTransactions(sub, snap),
				RemoteCustomerID: remote.CustomerID, ReadAt: snap.FetchedAt, Reason: "first_read_stripe_retrying"}, true
		}
	}
	if remote == nil {
		return Decision{}, false
	}
	if remote.Paused {
		return Decision{
			Kind:             TransitionNone,
			Backfill:         subscriptionTransactions(sub, snap),
			RemoteCustomerID: remote.CustomerID,
			ReadAt:           snap.FetchedAt,
			Reason:           reasonProviderSchedulePaused,
		}, true
	}
	if remote.Status != SubscriptionStatusActive || remote.NextBillingAt == nil || !remote.NextBillingAt.After(now) {
		return Decision{}, false
	}
	start := remote.PeriodStart
	if start == nil {
		start = remote.LastBilledAt
	}
	if start == nil || !remote.NextBillingAt.After(*start) {
		return Decision{}, false
	}
	from, to := start.UTC(), remote.NextBillingAt.UTC()
	return Decision{Kind: TransitionFirstPeriod, NewPeriodStart: &from, NewPeriodEnd: &to, Backfill: subscriptionTransactions(sub, snap), RemoteCustomerID: remote.CustomerID,
		ReadAt: snap.FetchedAt, Reason: "first_read_current_period"}, true
}

// ccbillFirstPeriod is what a read decides of a CCBill subscription no source
// dated (an import's): CCBill holds a member live with its next rebill ahead
// only while it is paid, so the row is active in the cycle of its price that
// ends at that rebill (TransitionFirstPeriod). Without a cycle, with the
// member not live, or with a cancellation or expiry in the read, it is
// decided as any read is.
func ccbillFirstPeriod(sub SubscriptionState, snap *RemoteSnapshot, now time.Time) (Decision, bool) {
	var remote *RemoteSubscription
	for i := range snap.Subscriptions {
		r := &snap.Subscriptions[i]
		if !rails.SameSubscription(sub.Rail, r.RailSubscriptionID, sub.RailSubscriptionID) {
			continue
		}
		if r.Status != SubscriptionStatusActive {
			return Decision{}, false
		}
		remote = r
	}
	cycle := billingCycle{sub.CycleHours, sub.CycleMonths}
	if remote == nil || remote.Status != SubscriptionStatusActive || remote.Paused || remote.NextBillingAt == nil || !remote.NextBillingAt.After(now) || !cycle.known() {
		return Decision{}, false
	}
	to := remote.NextBillingAt.UTC()
	from := cycle.add(to, -1)
	return Decision{Kind: TransitionFirstPeriod, NewPeriodStart: &from, NewPeriodEnd: &to, Backfill: subscriptionTransactions(sub, snap), RemoteCustomerID: remote.CustomerID,
		ReadAt: snap.FetchedAt, Reason: "first_read_current_period"}, true
}

// subscriptionTransactions are the read's transactions of sub.
func subscriptionTransactions(sub SubscriptionState, snap *RemoteSnapshot) []RemoteTransaction {
	var txns []RemoteTransaction
	for _, t := range snap.Transactions {
		if rails.SameSubscription(sub.Rail, t.SubscriptionID, sub.RailSubscriptionID) {
			txns = append(txns, t)
		}
	}
	return txns
}

// reasonAbsentFromRoster is a subscription an exhaustive roster omits. On NMI,
// whose roster omits a deleted schedule and one it never held alike, only the
// schedule's own deletion record confirms it.
const reasonAbsentFromRoster = "absent_from_exhaustive_roster"

// paidPeriod is the period the verified charges since cutoff paid for: one
// cycle of its price per distinct charge, from the local end. The provider's
// next billing date is adopted when it lands on that many cycles (within half
// a cycle, or on that boundary's day) or falls short of them (a charge in the
// alignment slack paid an earlier period); a date moved on by a later decline
// is not payment. Without its price's cycle only the provider's date can
// bound it.
func paidPeriod(txns []RemoteTransaction, cutoff time.Time, end *time.Time, cycle billingCycle, remote *RemoteSubscription) (*time.Time, *time.Time) {
	next := remoteNextEnd(remote)
	var remoteStart *time.Time
	if remote != nil {
		remoteStart = remote.PeriodStart
	}
	if end == nil || !cycle.known() {
		if next == nil {
			return nil, nil
		}
		if end != nil {
			s := *end
			return &s, next
		}
		return remoteStart, next
	}
	seen := map[string]bool{}
	for _, t := range txns {
		if (t.Type == TransactionTypeSale || t.Type == TransactionTypeSettlement) && t.Success && !t.OccurredAt.Before(cutoff) && !seen[t.TransactionID] {
			seen[t.TransactionID] = true
		}
	}
	from, to := *end, cycle.add(*end, max(len(seen), 1))
	span := to.Sub(cycle.add(to, -1))
	switch {
	case next == nil || next.After(to.Add(span/2)):
		// No date, or one a later decline moved on: the charges bound it.
	case next.After(to.Add(-span/2)) || next.Equal(to.Truncate(24*time.Hour)):
		to = *next // NMI states a date: the boundary's own day counts
	case next.After(from):
		to = *next // a charge in the alignment slack paid an earlier period
	default:
		return nil, nil // the charges were already applied
	}
	// A catch-up can observe several paid periods at once. The current period
	// is the latest one, otherwise its finite access would start at the oldest
	// missed boundary and could already be expired despite the latest charge.
	if remoteStart != nil && !remoteStart.Before(from) && remoteStart.Before(to) {
		from = *remoteStart
	} else if to.Sub(from) > span+span/2 {
		from = cycle.add(to, -1)
	}
	return &from, &to
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// remoteNextEnd is the provider's declared next billing time, or nil.
func remoteNextEnd(s *RemoteSubscription) *time.Time {
	if s == nil || s.Paused {
		return nil
	}
	return s.NextBillingAt
}

// subscriptionBackfill returns the charge events for one subscription at or
// after the lapsed period end: the candidate missing charges, successes and
// declines, for the orchestration to import idempotently by transaction id.
func subscriptionBackfill(txns []RemoteTransaction, since time.Time) []RemoteTransaction {
	var out []RemoteTransaction
	for i := range txns {
		if !txns[i].OccurredAt.Before(since) {
			out = append(out, txns[i])
		}
	}
	return out
}

// LifecycleDecisionApplier applies decider transitions for the pull engine:
// load the row, route through ApplyDecision on the same merchant-scoped handle.
type LifecycleDecisionApplier struct {
	DB    *db.DB
	LC    *subscriptions.SubscriptionLifecycleService
	clock clockwork.Clock
}

// NewDecisionApplier builds the production applier. deferDelete queues the
// provider cancel of a terminal decision.
func NewDecisionApplier(database *db.DB, deferDelete subscriptions.ProviderCancelScheduler, clocks ...clockwork.Clock) *LifecycleDecisionApplier {
	clock := timeutil.FirstClock(clocks...)
	lc := subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clock)
	if deferDelete != nil {
		lc.SetProviderCancelScheduler(deferDelete)
	}
	return &LifecycleDecisionApplier{DB: database, LC: lc, clock: clock}
}

// SetClock keeps the decision instant and every lifecycle side effect on the
// owning reconcile engine's clock.
func (a *LifecycleDecisionApplier) SetClock(clock clockwork.Clock) {
	a.clock = timeutil.FirstClock(clock)
	a.LC.SetClock(a.clock)
}

func (a *LifecycleDecisionApplier) ApplyDecision(ctx context.Context, subscriptionID uuid.UUID, d Decision) (bool, error) {
	sub, err := subscriptions.NewSubscriptionRepo(a.DB).GetByID(ctx, subscriptionID)
	if err != nil {
		return false, fmt.Errorf("apply decision: load subscription %s: %w", subscriptionID, err)
	}
	return ApplyDecision(ctx, a.DB, a.LC, sub, d, a.clock.Now())
}

// stale reports whether the row moved since the decision was made on it.
func (d Decision) stale(sub *models.Subscription) bool {
	if d.DecidedStatus != "" && d.DecidedStatus != string(sub.Status) {
		return true
	}
	if d.DecidedPeriodEnd == nil {
		return false
	}
	return sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(*d.DecidedPeriodEnd)
}
