package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// ApplyDecision moves subscription state for one decider transition through
// the lifecycle state machine: the row is locked, re-checked against the row
// the decision was made on, and the event applied with Transition and
// ApplyEffects in one transaction. Only a payment fact renews and only a
// decline fact opens dunning, and every cancel passes the cancel gate.
// Returns whether a transition was attempted.
func ApplyDecision(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, d Decision, now time.Time) (bool, error) {
	if database == nil || lc == nil || sub == nil {
		return false, fmt.Errorf("apply decision: db, lifecycle and subscription are required")
	}
	if d.Kind == TransitionNone || d.stale(sub) {
		return false, nil
	}
	// A decision on a read of the provider rests on it; a declared book or
	// first-party evidence on what OpenRails knows of the PSP.
	if !d.ReadAt.IsZero() {
		ctx = subscriptions.WithProviderRead(ctx, sub.PspID, d.ReadAt)
	}
	if sub.PriceID == uuid.Nil && (d.Kind == TransitionPastDue || d.Kind == TransitionResume || d.Kind == TransitionCancel && !d.RemoteGone) {
		// Without its price OpenRails duns nothing: only the provider's own
		// renewal or end moves the row.
		return false, nil
	}
	if sub.Rail == models.RailSolana && (d.Kind == TransitionRenew || d.Kind == TransitionAdoptPeriodEnd) {
		// Only the specialized accepted-intent/positive-receipt settlement may
		// grant or confirm a paid Solana period. A generic account clock or
		// provider snapshot supplies no accepted obligation or capture.
		return false, nil
	}
	// A provider renewal needs a settled renewal bill reaching past the paid
	// period. Its verified bounds outrank a cadence inferred from the previous
	// period, which may have been a shorter or longer introductory period.
	if d.Kind == TransitionRenew && sub.CollectionPolicy != models.CollectionPolicyEngine && !d.Declared {
		var verifiedStart, verifiedEnd time.Time
		for _, receipt := range d.Backfill {
			// Of bills ending together, the latest charge's is the period.
			if bill := receipt.ObservedBill; bill != nil && bill.Kind != "adjustment" && bill.Settled && (bill.PeriodEnd.After(verifiedEnd) || bill.PeriodEnd.Equal(verifiedEnd) && bill.PeriodStart.After(verifiedStart)) {
				verifiedStart, verifiedEnd = bill.PeriodStart, bill.PeriodEnd
			}
		}
		if verifiedEnd.IsZero() || sub.CurrentPeriodEndsAt != nil && !verifiedEnd.After(*sub.CurrentPeriodEndsAt) {
			return false, nil
		}
		d.NewPeriodStart, d.NewPeriodEnd = &verifiedStart, &verifiedEnd
	}
	switch d.Kind {
	case TransitionParkUnknown:
		if sub.Status != models.StatusActive && sub.Status != models.StatusPastDue {
			return false, nil
		}
		return true, lc.ApplyLocalUnknown(ctx, database, sub)

	case TransitionPastDue:
		if sub.Status != models.StatusActive && sub.Status != models.StatusUnverified {
			return false, nil // a recorded decline already dunned the period
		}
		if d.Decline == nil && !d.Declared && subscriptions.OwnerOf(sub) != lifecycle.Provider {
			// A stalled provider date is no decline: the row is verified
			// instead of dunned.
			if sub.Status != models.StatusActive {
				return false, nil
			}
			return true, lc.ApplyLocalUnknown(ctx, database, sub, models.StatusActive)
		}
		if DunsDecline(sub, d) {
			return applyDunnedDecline(ctx, database, lc, sub, d)
		}
		return transition(ctx, database, lc, sub, d, now)

	case TransitionRenew:
		if d.NewPeriodEnd == nil {
			return false, nil
		}
		return transition(ctx, database, lc, sub, d, now)

	case TransitionAdoptPeriodEnd:
		if sub.Status != models.StatusUnverified {
			return false, nil
		}
		// A live schedule confirms no paid-through its source only claimed:
		// the claim's settlement reads the provider's payments.
		if claimed, err := claimedPaidThrough(ctx, database.Gen(ctx), sub); err != nil || claimed {
			return false, err
		}
		return transition(ctx, database, lc, sub, d, now)

	case TransitionAwaitMethod:
		return applyAdvisedCard(ctx, lc, sub, d)

	case TransitionResume:
		if d.ResumeDue == nil || sub.Status != models.StatusActive && sub.Status != models.StatusUnverified {
			return false, nil
		}
		return lc.ResumeCollection(ctx, database, sub, *d.ResumeDue)

	case TransitionCancel:
		if book := declaredBookOf(ctx); book != nil {
			return book.cancel(ctx, database, lc, sub, d, now)
		}
		held, err := cancelHeld(ctx, database, sub, d, now)
		if err != nil {
			return false, err
		}
		if held {
			if sub.Status != models.StatusActive && sub.Status != models.StatusPastDue {
				return false, nil
			}
			// Parked, the row is read again once the gate allows its cancel.
			return true, lc.ApplyLocalUnknown(ctx, database, sub)
		}
		return transition(ctx, database, lc, sub, d, now)
	}
	return false, fmt.Errorf("apply decision: unknown transition %d", d.Kind)
}

// eventFor is the lifecycle event a decision asserts about the locked row.
// Only a payment renews; a live schedule without one (Adopt) only confirms
// an unverified row whose paid period is still running, and never moves it.
func eventFor(d Decision, cur *models.Subscription, now time.Time) lifecycle.Event {
	switch d.Kind {
	case TransitionPastDue:
		at := now
		if d.Decline != nil && !d.Decline.OccurredAt.IsZero() {
			at = d.Decline.OccurredAt
		}
		return lifecycle.RenewalDeclined{PeriodStart: paidThroughOf(cur), Bucket: lifecycle.Retry, At: at}
	case TransitionRenew:
		// From where the paid period ended, or where the evidence says; with
		// neither, no evidence dates it (zero).
		start := paidThroughOf(cur)
		if d.NewPeriodStart != nil && d.NewPeriodStart.Before(*d.NewPeriodEnd) {
			start = d.NewPeriodStart.UTC()
		}
		return lifecycle.RenewalPaid{PeriodStart: start, PeriodEnd: d.NewPeriodEnd.UTC()}
	case TransitionAdoptPeriodEnd:
		return lifecycle.ProviderConfirmedCurrent{At: now}
	default:
		at := d.EvidenceAt
		if at.IsZero() {
			at = now
		}
		switch {
		case d.RemoteGone && d.Declared:
			// A host's book saying it ended is no provider's word: a lapse,
			// which a later charge restores, of the reason the book recorded.
			ev := lifecycle.ProviderCanceled{At: at, Lapse: true, Kind: d.DeclaredKind}
			if d.KeepsPaidTime && d.PaidThrough != nil {
				ev.PaidThrough = d.PaidThrough.UTC()
			}
			return ev
		case d.RemoteGone && !d.KeepsPaidTime && cur.Rail == models.RailCCBill:
			// CCBill's own end is its member's only where CCBill says so,
			// else of unknown reason, never a failed payment: its
			// reactivation or next rebill restores it.
			kind := d.ProviderKind
			if kind == "" {
				kind = lifecycle.CancelUnknown
			}
			return lifecycle.Cancel{Kind: kind, At: at}
		case d.RemoteGone && !d.KeepsPaidTime && subscriptions.OwnerOf(cur) == lifecycle.Provider:
			// A provider that owns the schedule decides its access: its
			// confirmed end is immediate, of the kind it states (a dispute's
			// is a chargeback), else the provider's.
			kind := d.ProviderKind
			if kind == "" {
				kind = lifecycle.CancelProvider
			}
			return lifecycle.Cancel{Kind: kind, Immediate: true, At: at}
		case d.RemoteGone:
			// The schedule ended (NMI), or only its rebilling (a CCBill
			// cancellation): paid time is kept, through the provider's own
			// paid-through when it states one. A stopped rebill is a lapse
			// unless the provider says whose cancel it was.
			ev := lifecycle.ProviderCanceled{At: at, Lapse: d.KeepsPaidTime, Kind: d.ProviderKind}
			if d.KeepsPaidTime && d.PaidThrough != nil {
				ev.PaidThrough = d.PaidThrough.UTC()
			}
			return ev
		case d.Certainty == collection.CertaintyNonRetryableDecline:
			return lifecycle.RenewalDeclined{PeriodStart: paidThroughOf(cur), Bucket: lifecycle.NonRecoverable, At: at}
		default:
			return lifecycle.DunningExhausted{At: at}
		}
	}
}

// declineFailureID is the FailureID of a decline seen at the provider: its
// transaction, else its time.
func declineFailureID(subscription uuid.UUID, decline *RemoteTransaction) uuid.UUID {
	key, at := "decline:"+strings.TrimSpace(decline.TransactionID), uuidutil.TimeOf(subscription)
	if key == "decline:" {
		key, at = "decline_at:"+decline.OccurredAt.UTC().Format(time.RFC3339Nano), decline.OccurredAt
	}
	return uuidutil.DerivedV7(at, subscription, key)
}

// applyDunnedDecline hands a seen decline of an OpenRails-dunned NMI schedule
// to FailMembership, the dunning writer: in one transaction it moves the row
// to dunning, counts and classifies the decline, schedules the next attempt
// (never "now") and tells the customer. A decline already counted, or a row
// that moved since the decision, is ignored.
func applyDunnedDecline(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, d Decision) (bool, error) {
	// The issuer's own code (NMI's Query API) may forbid a retry the rail's
	// catch-all code would allow, and the response text names what that code
	// does not.
	verdict := decline.ClassifyEvidence(d.Decline.dunningAnswer(string(sub.Rail)))
	code, reason, action := normalize.Trim(d.Decline.DeclineCode), string(verdict.Reason), verdict.Action
	certainty := ""
	if action == decline.NonRecoverable {
		// The same certainty leg OpenRails' own rebills use.
		certainty = collection.CertaintyNonRetryableDecline
	}
	// Any decline may end the membership: a non-recoverable one, or one that
	// spends the schedule. Either waits for the destructive switch; in a
	// declared book it is one of the book's admitted cancels.
	blocked := ""
	var hold func() subscriptions.TerminalHold
	book := declaredBookOf(ctx)
	if book != nil {
		ctx, hold = book.terminal(ctx, database, sub)
	} else if gate := destructive.New(database).Check(ctx, sub.MerchantID); !gate.Allowed {
		blocked = gate.Reason
	}
	applied := false
	err := lc.FailMembership(ctx, &subscriptions.FailMembershipParams{
		Rail:              sub.Rail,
		SubscriptionID:    &sub.ID,
		FailureID:         declineFailureID(sub.ID, d.Decline),
		FailureCode:       normalize.OptionalString(code),
		FailureReason:     &reason,
		DeclinedAt:        d.Decline.OccurredAt,
		Decline:           action,
		AttemptRecorded:   true,
		TerminalCertainty: certainty,
		TerminalBlocked:   blocked,
		HoldTerminal:      hold,
		GraceEndsAt:       d.GraceEndsAt,
		Expect: func(cur *models.Subscription) bool {
			applied = (cur.Status == models.StatusActive || cur.Status == models.StatusUnverified) && !d.stale(cur) &&
				cur.NextRetryAt == nil && (cur.LastRetryAt == nil || d.Decline.OccurredAt.After(*cur.LastRetryAt))
			return applied
		},
	})
	if err != nil || !applied || book == nil || !book.admitted {
		return applied && err == nil, err
	}
	after, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, sub.ID)
	if err != nil || after.Status != models.StatusCanceled {
		return true, err
	}
	return true, book.finish(ctx, database, destructive.OutcomeSucceeded)
}

// applyAdvisedCard hands an NMI schedule's renewal its updater paused to
// FailMembership as a fix-card decline of that period: the row waits for
// another card, access kept through the dunning window, and the customer is
// told. Nothing was charged, so nothing is counted.
func applyAdvisedCard(ctx context.Context, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, d Decision) (bool, error) {
	if sub.CurrentPeriodEndsAt == nil || d.CardAdvice == "" {
		return false, nil
	}
	due := sub.CurrentPeriodEndsAt.UTC()
	reason := string(d.CardAdvice)
	applied := false
	err := lc.FailMembership(ctx, &subscriptions.FailMembershipParams{
		Rail:           sub.Rail,
		SubscriptionID: &sub.ID,
		FailureID:      uuidutil.DerivedV7(due, sub.ID, "updater_paused:"+due.Format(time.RFC3339Nano)),
		FailureReason:  &reason,
		DeclinedAt:     due,
		Decline:        decline.FixPaymentMethod,
		Expect: func(cur *models.Subscription) bool {
			applied = (cur.Status == models.StatusActive || cur.Status == models.StatusUnverified) && !d.stale(cur) && cur.NextRetryAt == nil
			return applied
		},
	})
	return applied && err == nil, err
}

// transition applies one event to the locked row and carries out its
// effects in the same transaction; notifications go out after commit.
func transition(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, d Decision, now time.Time) (bool, error) {

	applied := false
	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		repo := subscriptions.NewSubscriptionRepo(txdb)
		cur, err := repo.GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return fmt.Errorf("apply decision: lock %s: %w", sub.ID, err)
		}
		if d.stale(cur) {
			return nil
		}
		before := subscriptions.SnapshotOf(cur)
		ev := eventFor(d, cur, now)
		effects, err := subscriptions.Transition(cur, ev, now)
		if err != nil {
			if errors.Is(err, lifecycle.ErrIllegal) || errors.Is(err, lifecycle.ErrInvalid) || errors.Is(err, lifecycle.ErrTerminal) {
				database.Log.WarnContext(ctx, "apply decision: the lifecycle refused the event; the row is unchanged", logx.Err(err), "subscription_id", cur.ID, "reason", d.Reason)
				return nil
			}
			return err
		}
		if len(effects) == 0 && subscriptions.SnapshotOf(cur) == before {
			return nil
		}
		if _, renewed := ev.(lifecycle.RenewalPaid); renewed {
			if err := lc.ApplyScheduledTier(ctx, txdb, cur); err != nil {
				return err
			}
		}
		notices, opts := customerNotices(effects, d.Declared, d.RemoteGone), subscriptions.EffectOptions{}
		if d.Certainty == collection.CertaintyResumeCutoff {
			// An end for failure to pay, told as one, naming the renewal.
			notices, opts = effects, subscriptions.UnpaidEndOptions(ctx, txdb, cur)
		}
		if _, err = lc.ApplyEffects(ctx, txdb, cur, notices, now, opts); err != nil {
			return err
		}
		if cur.Status == models.StatusPastDue && cur.GraceEndsAt == nil && !d.GraceEndsAt.IsZero() {
			grace := d.GraceEndsAt // dunning's pacing marker
			cur.GraceEndsAt = &grace
		}
		if cur.Status == models.StatusCanceled && before.Status != lifecycle.Canceled {
			feedback := "provider-confirmed: " + d.Reason
			if d.Certainty == collection.CertaintyResumeCutoff {
				feedback = subscriptions.CancelResumeCutoff
			}
			cur.CancelFeedback = &feedback
			// The cancel was decided when the provider says, not when it was read.
			if at := d.ProviderCanceledAt; at != nil && cur.CanceledAt != nil && at.Before(*cur.CanceledAt) {
				decided := at.UTC()
				cur.CanceledAt = &decided
			}
		}
		if err := repo.UpdateAt(ctx, cur, now); err != nil {
			if errors.Is(err, subscriptions.ErrSubscriptionMoved) {
				return errDecisionMoved // the next read decides afresh
			}
			return fmt.Errorf("apply decision: update %s: %w", cur.ID, err)
		}
		*sub, applied = *cur, true
		return nil
	})
	if errors.Is(err, errDecisionMoved) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return applied, nil
}

// errDecisionMoved rolls back a decision whose row another writer moved.
var errDecisionMoved = errors.New("apply decision: the subscription moved")

func paidThroughOf(sub *models.Subscription) time.Time {
	if sub.CurrentPeriodEndsAt == nil {
		return time.Time{}
	}
	return sub.CurrentPeriodEndsAt.UTC()
}

// customerNotices keeps a mirrored transition's effects, except: the end of
// access notice, which the converge NOTIFY pass sends once for every ending;
// every notice when the decision replays declared history; and a provider
// cancel for a schedule the provider already ended.
func customerNotices(effects []lifecycle.Effect, silent, gone bool) []lifecycle.Effect {
	out := effects[:0:0]
	for _, e := range effects {
		if n, ok := e.(lifecycle.Notify); ok && (silent || n.Kind == lifecycle.NoticeEnded) {
			continue
		}
		if _, ok := e.(lifecycle.QueueProviderCancel); ok && gone {
			continue // nothing left to cancel at the provider
		}
		out = append(out, e)
	}
	return out
}
