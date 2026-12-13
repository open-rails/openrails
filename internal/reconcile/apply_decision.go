package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// ApplyDecision moves subscription state for one decider transition through
// the lifecycle state machine: the row is locked, re-checked against the row
// the decision was made on, and the event applied with Transition and
// ApplyEffects in one transaction. Only a payment fact renews and only a
// decline fact opens dunning, and every cancel passes the cancel gate.
// Returns whether a transition was attempted. A decision on a read of the
// provider stamps the row as settled by it (subscriptions.StampProviderRead),
// whether or not it moves it.
func ApplyDecision(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, d Decision, now time.Time) (bool, error) {
	if database == nil || lc == nil || sub == nil {
		return false, fmt.Errorf("apply decision: db, lifecycle and subscription are required")
	}
	if d.stale(sub) {
		return false, nil
	}
	id, merchantID := sub.ID, sub.MerchantID
	applied, err := applyDecision(ctx, database, lc, sub, d, now)
	if err != nil || d.ReadAt.IsZero() {
		return applied, err
	}
	// The start the provider states settles an unread or unknown start before
	// the stamp dates it from the evidence, as a queued read's settlement does.
	if ShouldRecoverStart(sub, d.StatedStart, now) {
		if err := database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := FillSubscriptionUnknowns(ctx, database.NewWithPgxTx(tx), id, nil, d.StatedStart, now, nil)
			return err
		}); err != nil {
			return applied, fmt.Errorf("apply decision: the provider's start: %w", err)
		}
	}
	// A queued read settles its row, stamping it, before it is decided:
	// stamping it again at that read would read its import record again and
	// undo what the settlement recorded (a plan no price maps).
	rows, err := database.Gen(ctx).ListSubscriptionsByIDs(ctx, gen.ListSubscriptionsByIDsParams{MerchantID: merchantID, Ids: []uuid.UUID{id}})
	if err != nil {
		return applied, fmt.Errorf("apply decision: read the row's provider read: %w", err)
	}
	if len(rows) == 1 && rows[0].ProviderReadAt != nil && !rows[0].ProviderReadAt.Before(d.ReadAt) {
		return applied, nil
	}
	return applied, subscriptions.StampProviderRead(ctx, database.Gen(ctx), merchantID, id, d.ReadAt)
}

func applyDecision(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, d Decision, now time.Time) (bool, error) {
	if d.Kind == TransitionNone {
		return false, nil
	}
	// A decision on a read of the provider rests on it; first-party evidence
	// on what OpenRails knows of the PSP.
	if !d.ReadAt.IsZero() {
		ctx = subscriptions.WithProviderRead(ctx, sub.PspID, d.ReadAt)
	}
	if sub.PriceID == uuid.Nil && (d.Kind == TransitionPastDue || d.Kind == TransitionResume || d.Kind == TransitionCancel && !d.RemoteGone && d.Certainty != collection.CertaintyProviderPaused) {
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
	if d.Kind == TransitionRenew && sub.CollectionPolicy != models.CollectionPolicyEngine {
		var verifiedStart, verifiedEnd time.Time
		for _, receipt := range d.Backfill {
			// Of bills ending together, the latest charge's is the period.
			if bill := receipt.ObservedBill; bill != nil && bill.Kind != "adjustment" && bill.Settled && (bill.PeriodEnd.After(verifiedEnd) || bill.PeriodEnd.Equal(verifiedEnd) && bill.PeriodStart.After(verifiedStart)) {
				verifiedStart, verifiedEnd = bill.PeriodStart, bill.PeriodEnd
				d.RenewalBill = bill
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
		if sub.Status != models.StatusActive {
			return false, nil // a recorded decline already dunned the period
		}
		if d.Decline == nil && subscriptions.OwnerOf(sub) != lifecycle.Provider {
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
		if sub.CurrentPeriodEndsAt == nil && d.NewPeriodEnd == nil {
			return false, nil // no paid period for a decline to follow
		}
		return transition(ctx, database, lc, sub, d, now)

	case TransitionRenew:
		if d.NewPeriodEnd == nil {
			return false, nil
		}
		return transition(ctx, database, lc, sub, d, now)

	case TransitionAdoptPeriodEnd:
		return transition(ctx, database, lc, sub, d, now)

	case TransitionFirstPeriod:
		if d.NewPeriodEnd == nil || sub.CurrentPeriodEndsAt != nil ||
			sub.Status != models.StatusActive {
			return false, nil
		}
		return transition(ctx, database, lc, sub, d, now)

	case TransitionAwaitMethod:
		return applyAdvisedCard(ctx, lc, sub, d)

	case TransitionResume:
		if d.ResumeDue == nil || sub.Status != models.StatusActive {
			return false, nil
		}
		return applyResume(ctx, database, lc, sub, d, now)

	case TransitionCancel:
		if sub.Rail == models.RailNMI && sub.CollectionPolicy == models.CollectionPolicyNMISchedule {
			takeoverActive, terr := database.Gen(ctx).HasActiveNMIScheduleTakeover(ctx, gen.HasActiveNMIScheduleTakeoverParams{
				MerchantID: sub.MerchantID, SubscriptionID: sub.ID,
			})
			if terr != nil {
				return false, terr
			}
			if takeoverActive {
				// Intentional schedule deletion for engine takeover: never
				// end the subscription as provider_ended while takeover runs.
				return false, nil
			}
		}
		held, err := cancelHeld(ctx, database, sub, d, now)
		if err != nil {
			return false, err
		}
		if held {
			// Held by stale PSP record: park live rows unverified so access
			// stays intact until a fresh read clears the guard.
			if sub.Status == models.StatusActive || sub.Status == models.StatusPastDue {
				if err := lc.ApplyLocalUnknown(ctx, database, sub); err != nil {
					return false, err
				}
				return true, nil
			}
			return false, nil
		}
		return transition(ctx, database, lc, sub, d, now)
	}
	return false, fmt.Errorf("apply decision: unknown transition %d", d.Kind)
}

// eventFor is the lifecycle event a decision asserts about the locked row.
// Only a payment renews; a live schedule without one (Adopt) only confirms
// an unverified row whose paid period is still running, and never moves it.
// A row no source dated takes the period its provider's read states (FirstPeriod).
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
	case TransitionFirstPeriod:
		var start time.Time
		if d.NewPeriodStart != nil {
			start = d.NewPeriodStart.UTC()
		}
		return lifecycle.PeriodStated{PeriodStart: start, PeriodEnd: d.NewPeriodEnd.UTC()}
	default:
		at := d.EvidenceAt
		if at.IsZero() {
			at = now
		}
		switch {
		case d.RemoteGone && !d.KeepsPaidTime && cur.Rail == models.RailCCBill:
			// CCBill's own end is its member's only where CCBill says so,
			// else of unknown reason, never a failed payment: its
			// reactivation or next rebill restores it.
			reason := d.ProviderReason
			if reason == "" {
				reason = lifecycle.EndUnknown
			}
			return lifecycle.ProviderCanceled{At: at, Reason: reason}
		case d.RemoteGone && !d.KeepsPaidTime && subscriptions.OwnerOf(cur) == lifecycle.Provider:
			// A provider that owns the schedule decides its access: its
			// confirmed end is immediate, of the reason it states (a dispute's
			// is a chargeback), else provider_ended.
			reason := d.ProviderReason
			if reason == "" {
				reason = lifecycle.EndProviderEnded
			}
			return lifecycle.Cancel{Reason: reason, Immediate: true, At: at}
		case d.RemoteGone:
			// The schedule ended (NMI), or only its rebilling (a CCBill
			// cancellation): paid time is kept, through the provider's own
			// paid-through when it states one. A stopped rebill is a lapse
			// unless the provider says whose cancel it was.
			ev := lifecycle.ProviderCanceled{At: at, Lapse: d.KeepsPaidTime, Reason: d.ProviderReason}
			if d.KeepsPaidTime && d.PaidThrough != nil {
				ev.PaidThrough = d.PaidThrough.UTC()
			}
			return ev
		case d.Certainty == collection.CertaintyProviderPaused:
			if d.KeepsPaidTime && d.PaidThrough != nil && d.PaidThrough.After(now) {
				return lifecycle.Cancel{Reason: lifecycle.EndProviderEnded, Immediate: false, At: now}
			}
			if cur.CancelAtPeriodEnd && cur.CurrentPeriodEndsAt != nil && !cur.CurrentPeriodEndsAt.After(now) {
				return lifecycle.PeriodEnded{At: now}
			}
			return lifecycle.Cancel{Reason: lifecycle.EndProviderEnded, Immediate: false, At: at}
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
	// Classify with the full attempt evidence (including issuer code, AVS/CVV,
	// and network advice) so dunning state matches payment_attempts.action.
	verdict := decline.ClassifyEvidence(d.Decline.Evidence(string(sub.Rail)))
	code, reason, action := normalize.Trim(d.Decline.DeclineCode), string(verdict.Reason), verdict.Action
	certainty := ""
	if action == decline.NonRecoverable {
		// The same certainty leg OpenRails' own rebills use.
		certainty = collection.CertaintyNonRetryableDecline
	}
	applied := false
	err := lc.FailMembership(ctx, &subscriptions.FailMembershipParams{
		Rail:              sub.Rail,
		SubscriptionID:    &sub.ID,
		FailureID:         declineFailureID(sub.ID, d.Decline),
		FailureCode:       normalize.OptionalString(code),
		FailureReason:     &reason,
		DeclinedAt:        d.Decline.OccurredAt,
		UnpaidDue:         d.UnpaidDue,
		Decline:           action,
		Classified:        &verdict,
		AttemptRecorded:   true,
		TerminalCertainty: certainty,
		GraceEndsAt:       d.GraceEndsAt,
		Expect: func(cur *models.Subscription, c collection.Case) bool {
			applied = cur.Status == models.StatusActive && !d.stale(cur) &&
				c.NextAttemptAt == nil && (c.DeclinedAt == nil || d.Decline.OccurredAt.After(*c.DeclinedAt))
			return applied
		},
	})
	return applied && err == nil, err
}

// applyResume opens resumed dunning on sub, and when the latest unpaid
// non-verify attempt on the subscription requires a new payment method or is
// non-recoverable, immediately applies that decline verdict so the case moves
// to awaiting_method (+ nmi_schedule_pause) or ended (+ provider_cancel)
// instead of staying in resumed_backlog for an automatic manual_rebill retry.
func applyResume(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, d Decision, now time.Time) (bool, error) {
	blocking, err := latestBlockingUnpaidAttempt(ctx, database, sub, d.NewPeriodStart)
	if err != nil {
		return false, err
	}
	applied, err := lc.ResumeCollection(ctx, database, sub, *d.ResumeDue, d.NewPeriodStart)
	if err != nil || !applied || blocking == nil {
		return applied, err
	}
	certainty := ""
	if blocking.action == decline.NonRecoverable {
		certainty = collection.CertaintyNonRetryableDecline
	}
	reason := string(blocking.verdict.Reason)
	tx := &RemoteTransaction{
		TransactionID: models.DerefStr(blocking.attempt.TransactionID),
		OccurredAt:    blocking.attempt.AttemptedAt.UTC(),
	}
	if err := lc.FailMembership(ctx, &subscriptions.FailMembershipParams{
		Rail:              sub.Rail,
		SubscriptionID:    &sub.ID,
		FailureID:         declineFailureID(sub.ID, tx),
		FailureCode:       normalize.OptionalString(models.DerefStr(blocking.attempt.ResponseCode)),
		FailureReason:     &reason,
		DeclinedAt:        blocking.attempt.AttemptedAt.UTC(),
		Decline:           blocking.action,
		Classified:        &blocking.verdict,
		AttemptRecorded:   true,
		TerminalCertainty: certainty,
		Expect: func(cur *models.Subscription, c collection.Case) bool {
			return collection.DeriveDunningState(cur.Status, cur.CollectionPolicy, c, c.InvoiceID != uuid.Nil) == models.DunningStateResumedBacklog
		},
	}); err != nil {
		return applied, err
	}
	if updated, rerr := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, sub.ID); rerr == nil && updated != nil {
		*sub = *updated
	}
	return applied, nil
}

type blockingUnpaidAttempt struct {
	attempt gen.BillingPaymentAttempt
	verdict decline.Result
	action  decline.Action
}

func latestBlockingUnpaidAttempt(ctx context.Context, database *db.DB, sub *models.Subscription, lastPaid *time.Time) (*blockingUnpaidAttempt, error) {
	q := database.Gen(ctx)
	attempts, err := q.ListPaymentAttempts(ctx, gen.ListPaymentAttemptsParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: &sub.ID,
		RowLimit:       10,
	})
	if err != nil {
		return nil, fmt.Errorf("apply resume: load attempts of %s: %w", sub.ID, err)
	}
	var latest *gen.BillingPaymentAttempt
	for i := range attempts {
		if attempts[i].Kind == "verify" {
			continue
		}
		latest = &attempts[i]
		break
	}
	if latest == nil || latest.Outcome == "approved" {
		return nil, nil
	}
	at := latest.AttemptedAt.UTC()
	if lastPaid != nil && !at.After(lastPaid.UTC()) {
		return nil, nil
	}
	if sub.CurrentPeriodEndsAt != nil && at.Before(sub.CurrentPeriodEndsAt.UTC().Add(-24*time.Hour)) {
		return nil, nil
	}
	charges, err := q.ListRecordedSubscriptionCharges(ctx, gen.ListRecordedSubscriptionChargesParams{
		MerchantID:      sub.MerchantID,
		SubscriptionIds: []uuid.UUID{sub.ID},
		Since:           at,
	})
	if err != nil {
		return nil, fmt.Errorf("apply resume: check payments after %s: %w", sub.ID, err)
	}
	for _, ch := range charges {
		if ch.Status == "succeeded" && !ch.OccurredAt.UTC().Before(at) {
			return nil, nil
		}
	}
	ev := decline.Evidence{
		Rail:          string(sub.Rail),
		Code:          models.DerefStr(latest.ResponseCode),
		Text:          models.DerefStr(latest.ResponseText),
		IssuerCode:    models.DerefStr(latest.IssuerCode),
		IssuerText:    models.DerefStr(latest.IssuerText),
		AVS:           models.DerefStr(latest.AvsResult),
		CVV:           models.DerefStr(latest.CvvResult),
		Advice:        models.DerefStr(latest.AdviceCode),
		NetworkAdvice: models.DerefStr(latest.NetworkAdviceCode),
	}
	verdict := decline.ClassifyEvidence(ev)
	action := verdict.Action
	if latest.Action != nil {
		stored := decline.Action(*latest.Action)
		if stored == decline.NonRecoverable || (stored == decline.FixPaymentMethod && action != decline.NonRecoverable) {
			action = stored
		}
	}
	if action != decline.FixPaymentMethod && action != decline.NonRecoverable {
		return nil, nil
	}
	return &blockingUnpaidAttempt{attempt: *latest, verdict: verdict, action: action}, nil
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
		Expect: func(cur *models.Subscription, c collection.Case) bool {
			applied = cur.Status == models.StatusActive && !d.stale(cur) && c.NextAttemptAt == nil
			return applied
		},
	})
	return applied && err == nil, err
}

// heldNotice is the provider cancel notice an unverified row holds for this
// read (lifecycle.NoticeDisputed), when the read ends it: the kind and
// reason it stated, which the provider's end keeps where the read states
// none. Nil otherwise.
func heldNotice(ctx context.Context, txdb *db.DB, cur *models.Subscription, d Decision) (*gen.LatestStatusChangeRow, error) {
	if d.Kind != TransitionCancel || !d.RemoteGone {
		return nil, nil
	}
	row, err := txdb.Gen(ctx).LatestStatusChange(ctx, gen.LatestStatusChangeParams{MerchantID: cur.MerchantID, SubscriptionID: cur.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("apply decision: held notice of %s: %w", cur.ID, err)
	}
	if row.Decision == nil || *row.Decision != lifecycle.Name(lifecycle.NoticeDisputed{}) {
		return nil, nil
	}
	return &row, nil
}

// transition applies one event to the locked row and carries out its
// effects in the same transaction; notifications go out after commit.
func transition(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, d Decision, now time.Time) (bool, error) {

	applied := false
	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		repo := subscriptions.NewSubscriptionRepo(txdb)
		if sub.MerchantID != uuid.Nil && sub.CustomerID != uuid.Nil {
			if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: sub.MerchantID, ID: sub.CustomerID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("apply decision: lock customer %s: %w", sub.CustomerID, err)
			}
		}
		cur, err := repo.GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return fmt.Errorf("apply decision: lock %s: %w", sub.ID, err)
		}
		if d.stale(cur) {
			return nil
		}
		before := subscriptions.SnapshotOf(cur)
		hadCanceledAt := cur.CanceledAt != nil
		held, err := heldNotice(ctx, txdb, cur, d)
		if err != nil {
			return err
		}
		if held != nil && held.EndReason != nil && (d.ProviderReason == "" || d.ProviderReason == lifecycle.EndUnknown) {
			d.ProviderReason = lifecycle.EndReason(*held.EndReason)
		}
		if d.Kind == TransitionPastDue && cur.CurrentPeriodEndsAt == nil && d.NewPeriodEnd != nil {
			// A first read states the paid-through its decline follows.
			paid := d.NewPeriodEnd.UTC()
			cur.CurrentPeriodEndsAt = &paid
		}
		var grantEffects []lifecycle.Effect
		if d.Kind == TransitionCancel && d.Certainty == collection.CertaintyProviderPaused && d.KeepsPaidTime && d.PaidThrough != nil && d.PaidThrough.After(now) {
			end := d.PaidThrough.UTC()
			if cur.CurrentPeriodEndsAt == nil || end.After(*cur.CurrentPeriodEndsAt) {
				start := now.UTC()
				if d.NewPeriodStart != nil && d.NewPeriodStart.Before(end) {
					start = d.NewPeriodStart.UTC()
				} else if cur.CurrentPeriodEndsAt != nil && cur.CurrentPeriodEndsAt.Before(end) {
					start = cur.CurrentPeriodEndsAt.UTC()
				}
				cur.CurrentPeriodStartsAt = &start
				cur.CurrentPeriodEndsAt = &end
				grantEffects = []lifecycle.Effect{lifecycle.GrantPeriod{Start: start, End: end}}
			} else if cur.CurrentPeriodStartsAt == nil && d.NewPeriodStart != nil && d.NewPeriodStart.Before(end) {
				start := d.NewPeriodStart.UTC()
				cur.CurrentPeriodStartsAt = &start
			}
			if cur.Status == models.StatusPastDue {
				cur.Status = models.StatusActive
				cur.DunningState = nil
			}
		}
		ev := eventFor(d, cur, now)
		effects, err := subscriptions.Transition(cur, ev, now)
		if err != nil {
			if errors.Is(err, lifecycle.ErrIllegal) || errors.Is(err, lifecycle.ErrInvalid) || errors.Is(err, lifecycle.ErrTerminal) {
				database.Log.WarnContext(ctx, "apply decision: the lifecycle refused the event; the row is unchanged", logx.Err(err), "subscription_id", cur.ID, "reason", d.Reason)
				return nil
			}
			return err
		}
		if len(grantEffects) > 0 {
			effects = append(grantEffects, effects...)
		}
		if len(effects) == 0 && subscriptions.SnapshotOf(cur) == before {
			return nil
		}
		hadLiveAccess := false
		if before.Status != lifecycle.Ended && cur.Status == models.StatusEnded && cur.ProductID != uuid.Nil {
			policy, perr := entitlements.LoadDunningAccessPolicy(ctx, txdb)
			if perr != nil {
				return fmt.Errorf("apply decision: load dunning policy %s: %w", cur.ID, perr)
			}
			hadLiveAccess, err = txdb.Gen(ctx).HasLiveProductAccess(ctx, gen.HasLiveProductAccessParams{
				MerchantID:           cur.MerchantID,
				CustomerID:           cur.CustomerID,
				ProductID:            cur.ProductID,
				AtTime:               now,
				SuspendDuringDunning: policy.SuspendDuringDunning,
				SuspendWhenHeld:      policy.SuspendWhenHeld,
			})
			if err != nil {
				return fmt.Errorf("apply decision: check prior access %s: %w", cur.ID, err)
			}
		}
		var from, to *models.Product
		if _, renewed := ev.(lifecycle.RenewalPaid); renewed {
			if from, to, err = lc.ApplyScheduledTier(ctx, txdb, cur); err != nil {
				return err
			}
		}
		notices, opts := customerNotices(effects, d.RemoteGone, d.Certainty == collection.CertaintyProviderPaused), subscriptions.EffectOptions{}
		if d.Kind == TransitionRenew && d.RenewalBill != nil && d.RenewalBill.Total > 0 {
			opts.Notice.Amount, opts.Notice.Currency = &d.RenewalBill.Total, catalog.Currency(d.RenewalBill.Currency)
		}
		if to != nil {
			opts.Notice.DowngradeApplied, opts.Notice.NewProduct = true, to.DisplayName
			opts.Notice.FromProductID, opts.Notice.FromProductName = billing.ProductID(from.ID), from.DisplayName
			opts.Notice.ToProductID, opts.Notice.ToProductName = billing.ProductID(to.ID), to.DisplayName
			at := *cur.CurrentPeriodStartsAt
			opts.Notice.EffectiveAt = &at
		}
		if d.Certainty == collection.CertaintyResumeCutoff {
			// An end for failure to pay, told as one, naming the renewal.
			notices, opts = effects, subscriptions.UnpaidEndOptions(ctx, txdb, cur)
		}
		if _, err = lc.ApplyEffects(ctx, txdb, cur, notices, now, opts); err != nil {
			return err
		}
		if cur.CancelAtPeriodEnd && !before.CancelAtPeriodEnd && d.Certainty == collection.CertaintyProviderPaused {
			cur.SetCancelReason(models.ProviderConfirmedNote + d.Reason)
		}
		if cur.Status == models.StatusEnded && before.Status != lifecycle.Ended {
			reason := models.ProviderConfirmedNote + d.Reason
			if d.Certainty == collection.CertaintyResumeCutoff {
				reason = subscriptions.CancelResumeCutoff
				er := models.EndReasonUnpaidCutoff
				cur.EndReason = &er
			} else if held != nil && held.Reason != nil {
				reason = *held.Reason
			}
			cur.SetCancelReason(reason)
		}
		// The cancel was decided when the provider says, not when it was read.
		if (cur.Status == models.StatusEnded || cur.CancelAtPeriodEnd) && d.ProviderCanceledAt != nil && !d.ProviderCanceledAt.IsZero() {
			decided := d.ProviderCanceledAt.UTC()
			if cur.EndedAt != nil && decided.After(*cur.EndedAt) {
				decided = cur.EndedAt.UTC()
			}
			if cur.CanceledAt == nil || !hadCanceledAt || decided.Before(*cur.CanceledAt) {
				cur.CanceledAt = &decided
			}
		}
		if err := repo.UpdateAt(ctx, cur, now); err != nil {
			if errors.Is(err, subscriptions.ErrSubscriptionMoved) {
				return errDecisionMoved // the next read decides afresh
			}
			return fmt.Errorf("apply decision: update %s: %w", cur.ID, err)
		}
		if err := lc.EnsureRenewalGrace(ctx, txdb, cur); err != nil {
			return fmt.Errorf("apply decision: recompute access %s: %w", cur.ID, err)
		}
		if hadLiveAccess && before.Status != lifecycle.Ended && cur.Status == models.StatusEnded && cur.ProductID != uuid.Nil {
			if err := recordDecisionAccessEnded(ctx, txdb, cur, d, now); err != nil {
				return fmt.Errorf("apply decision: record access ended %s: %w", cur.ID, err)
			}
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

// recordDecisionAccessEnded records an ongoing subscription_ended notice
// (AccessEnded: true) when a decision ends the customer's last live access to
// cur.ProductID. Deduplicated per product via SubscriptionEndedNotificationExistsSince
// so ApplyEffects and converge's NOTIFY pass never double-emit.
func recordDecisionAccessEnded(ctx context.Context, txdb *db.DB, cur *models.Subscription, d Decision, now time.Time) error {
	q := txdb.Gen(ctx)
	policy, err := entitlements.LoadDunningAccessPolicy(ctx, txdb)
	if err != nil {
		return err
	}
	stillLive, err := q.HasLiveProductAccess(ctx, gen.HasLiveProductAccessParams{
		MerchantID:           cur.MerchantID,
		CustomerID:           cur.CustomerID,
		ProductID:            cur.ProductID,
		AtTime:               now,
		SuspendDuringDunning: policy.SuspendDuringDunning,
		SuspendWhenHeld:      policy.SuspendWhenHeld,
	})
	if err != nil || stillLive {
		return err
	}
	productID := billing.ProductID(cur.ProductID)
	endedAt := now.UTC()
	already, err := q.SubscriptionEndedNotificationExistsSince(ctx, gen.SubscriptionEndedNotificationExistsSinceParams{
		MerchantID: cur.MerchantID,
		CustomerID: cur.CustomerID,
		ProductID:  productID.String(),
		Since:      endedAt,
	})
	if err != nil || already {
		return err
	}
	reason := decisionAccessEndedReason(cur, d)
	return subscriptions.CreateNotificationIfAbsent(ctx, txdb, &models.NotificationEvent{
		ID:         uuidutil.DerivedV7(endedAt, cur.CustomerID, "access-ended:"+productID.String()+":"+endedAt.Format(time.RFC3339Nano)),
		CustomerID: cur.CustomerID,
		EventType:  models.NotificationSubscriptionEnded,
		CreatedAt:  now,
		Data: models.NotificationData{
			Reason:             string(reason),
			EndedAt:            &endedAt,
			AccessEnded:        true,
			ProductID:          productID,
			Source:             "reconcile_decision",
			SubscriptionID:     billing.SubscriptionID(cur.ID),
			Rail:               billing.Rail(cur.Rail),
			RailSubscriptionID: cur.RailSubscriptionID,
		},
	})
}

func decisionAccessEndedReason(cur *models.Subscription, d Decision) subscriptions.SubscriptionEndReason {
	switch {
	case d.Certainty == collection.CertaintyResumeCutoff:
		return subscriptions.SubscriptionEndReasonExpired
	case d.Certainty == collection.CertaintyNonRetryableDecline:
		return subscriptions.SubscriptionEndReasonNonRecoverable
	case cur.EndReason != nil:
		switch *cur.EndReason {
		case models.EndReasonDunningExhausted, models.EndReasonUnpaidCutoff:
			return subscriptions.SubscriptionEndReasonExpired
		case models.EndReasonChargeback:
			return subscriptions.SubscriptionEndReasonChargeback
		case models.EndReasonRefund:
			return subscriptions.SubscriptionEndReasonRefund
		}
	}
	return subscriptions.SubscriptionEndReasonAccessEnded
}

func paidThroughOf(sub *models.Subscription) time.Time {
	if sub.CurrentPeriodEndsAt == nil {
		return time.Time{}
	}
	return sub.CurrentPeriodEndsAt.UTC()
}

// customerNotices keeps a mirrored transition's effects, except: the end of
// access notice, which the converge NOTIFY pass sends once for every ending;
// a provider cancel for a schedule the provider already ended; and a mirrored
// external pause's cancel notice (access continues through paid_through and
// ends cleanly at period end).
func customerNotices(effects []lifecycle.Effect, gone, mirroredPause bool) []lifecycle.Effect {
	out := effects[:0:0]
	for _, e := range effects {
		if n, ok := e.(lifecycle.Notify); ok && (n.Kind == lifecycle.NoticeEnded || (mirroredPause && n.Kind == lifecycle.NoticeCanceled)) {
			continue
		}
		if _, ok := e.(lifecycle.QueueProviderCancel); ok && gone {
			continue // nothing left to cancel at the provider
		}
		out = append(out, e)
	}
	return out
}

// cancelHeld guards ApplyDecision against ending a subscription whose PSP
// sync record has not yet reached it. Verified local endings never wait on
// writes=readonly or destructive_armed=false; external provider stops are
// enqueued separately in billing.actions and gated there.
func cancelHeld(ctx context.Context, database *db.DB, sub *models.Subscription, d Decision, now time.Time) (bool, error) {
	hold, err := subscriptions.StaleRecord(ctx, database.Gen(ctx), sub, now)
	if err != nil {
		return false, err
	}
	if hold.Reason != "" {
		database.Log.Log(ctx, heldLevel(sub.MerchantID, "convergence", hold.Reason), "convergence cancel held; the subscription keeps its access", "subscription_id", sub.ID, "rail", sub.Rail, "reason", d.Reason, "held_by", hold.Reason)
		return true, nil
	}
	heldNoted.Clear(heldNote{sub.MerchantID, "convergence"})
	return false, nil
}

// heldNoted deduplicates repeated convergence stale-record warnings per merchant.
var heldNoted logx.States

type heldNote struct {
	merchant uuid.UUID
	gate     string
}

func heldLevel(merchant uuid.UUID, gate, by string) slog.Level {
	if heldNoted.Changed(heldNote{merchant, gate}, by) {
		return slog.LevelWarn
	}
	return slog.LevelDebug
}
