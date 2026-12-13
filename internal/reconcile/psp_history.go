package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// A PSP's transaction history is read once, after its import's subscriptions
// are read (psp_reads): back from the read's start, a window at a time, on
// the PSP's history marks, until the provider's history ends. Each
// transaction is placed by the rail's attachment rule and recorded through
// the same writers a subscription read uses. Its reads are the bootstrap's,
// yielding to live ones. Transactions changed after the read began are the
// daily read's.

// KindPSPHistory reads one PSP's transaction history back.
const KindPSPHistory = jobargs.KindPSPHistory

// PSPHistoryArgs names the PSP whose history a job reads.
type PSPHistoryArgs = jobargs.PSPHistoryArgs

// queuePSPHistory queues the PSP's history read, in d's transaction.
func queuePSPHistory(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID) error {
	return d.QueueRiverJobNowTx(ctx, d.Tx(), PSPHistoryArgs{MerchantID: merchantID, PSPID: psp}, nil)
}

// ReadHistory reads the PSP's next windows of history back and records them.
// It answers when to read again: zero once its history is read, or its rail
// has no history read.
func (v *Verifier) ReadHistory(ctx context.Context, mid billing.MerchantID, psp uuid.UUID) (time.Duration, error) {
	v.init()
	var wait time.Duration
	err := v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		now := v.Clock.Now().Truncate(time.Second)
		armed, provider, arming := v.Builder.ArmPSP(ctx, mid, psp)
		switch {
		case arming == PSPArmingUnavailable:
			return fmt.Errorf("psp history %s: %w", psp, ErrPSPConfigUnavailable)
		case arming == PSPDisabled:
			return nil
		case arming != PSPArmed:
			wait = time.Hour
			return nil
		}
		hp, ok := rails.As[HistoryProvider](v.Builder.Rails, models.Rail(provider))
		if !ok {
			return nil
		}
		beforeCursor, hadBeforeCursor, _ := HistoryMark(ctx, v.DB.Gen(ctx), mid.UUID(), psp, HistoryCursor)
		beforeRoster, rosterErr := v.DB.Gen(ctx).GetPSPRosterMark(ctx, gen.GetPSPRosterMarkParams{MerchantID: mid.UUID(), PspID: psp})
		hadBeforeRoster := rosterErr == nil
		var err error
		wait, err = hp.StepHistory(ctx, HistoryStepRequest{
			Armed:      armed,
			DB:         v.DB,
			Lifecycle:  v.lifecycle(),
			MerchantID: mid.UUID(),
			PSPID:      psp,
			Now:        now,
		})
		if err != nil {
			if shouldRecordHistoryFailure(err) {
				recordPSPReads(ctx, v.DB, mid.UUID(), psp, now, err)
			}
			return err
		}
		afterCursor, hasAfterCursor, markErr := HistoryMark(ctx, v.DB.Gen(ctx), mid.UUID(), psp, HistoryCursor)
		afterRoster, afterRosterErr := v.DB.Gen(ctx).GetPSPRosterMark(ctx, gen.GetPSPRosterMarkParams{MerchantID: mid.UUID(), PspID: psp})
		rosterProgressed := afterRosterErr == nil && (!hadBeforeRoster || !afterRoster.Equal(beforeRoster))
		if (markErr == nil && historyStepProgressed(beforeCursor, hadBeforeCursor, afterCursor, hasAfterCursor, wait)) || rosterProgressed {
			recordPSPReadProgress(ctx, v.DB, mid.UUID(), psp, now)
		}
		if err := v.finishHistoryStep(ctx, mid, psp, provider, now, wait); err != nil {
			return err
		}
		if err := v.maybeQueueVaultHydration(ctx, mid, psp, provider, now, wait); err != nil {
			return err
		}
		return v.maybeQueueResidualSweep(ctx, mid, psp, provider, now, wait)
	})
	return historyReadOutcome(wait, err, v.Clock.Now())
}

// shouldRecordHistoryFailure reports whether a failed history step should be
// recorded on psp_sync_state (credentials refusals and provider/API errors are
// recorded; pure provider pacing holds and caller cancellations are not).
func shouldRecordHistoryFailure(err error) bool {
	if err == nil {
		return false
	}
	if isCredentialsRefused(err) {
		return true
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if _, ok := BackoffUntil(err); ok {
		return false
	}
	if _, ok := PacedWait(err); ok {
		return false
	}
	return true
}

// historyStepProgressed reports whether StepHistory actually completed a
// history window (cursor moved or history finished) rather than returning early
// on a pacing hold without making a successful provider read.
func historyStepProgressed(before time.Time, hadBefore bool, after time.Time, hasAfter bool, wait time.Duration) bool {
	if wait == 0 {
		return true
	}
	if !hasAfter {
		return false
	}
	return !hadBefore || !after.Equal(before)
}

func historyReadOutcome(wait time.Duration, err error, now time.Time) (time.Duration, error) {
	if isCredentialsRefused(err) {
		return 0, err
	}
	if until, ok := BackoffUntil(err); ok {
		// The provider's pacing holds the account: read again once it may.
		return max(until.Sub(now), time.Second), nil
	}
	if pacedWait, ok := PacedWait(err); ok {
		return max(pacedWait, time.Second), nil
	}
	return wait, err
}

func (v *Verifier) finishHistoryStep(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, provider Provider, now time.Time, wait time.Duration) error {
	cursor, started, err := HistoryMark(ctx, v.DB.Gen(ctx), mid.UUID(), psp, HistoryCursor)
	if err != nil {
		return err
	}
	if started && (!cursor.After(now.Add(-HotHistoryWindow)) || wait == 0) {
		_, hadDeferred, err := v.settleHotWindowSubscriptions(ctx, mid, psp, now)
		if err != nil {
			return err
		}
		return v.tryCompleteHotWindowCatchUp(ctx, mid, psp, provider, now, hadDeferred)
	}
	return nil
}

func (v *Verifier) maybeQueueVaultHydration(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, provider Provider, now time.Time, wait time.Duration) error {
	if _, ok := rails.As[VaultHydrationProvider](v.Builder.Rails, models.Rail(provider)); !ok {
		return nil
	}
	if v.pspArchived(ctx, mid, psp) {
		return nil
	}
	cursor, started, err := HistoryMark(ctx, v.DB.Gen(ctx), mid.UUID(), psp, HistoryCursor)
	if err != nil || !started {
		return err
	}
	if cursor.After(now.Add(-HotHistoryWindow)) && wait != 0 {
		return nil
	}
	return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := v.DB.NewWithPgxTx(tx)
		txq := txdb.Gen(ctx)
		state, err := txq.LockPSPVaultHydrationState(ctx, gen.LockPSPVaultHydrationStateParams{
			MerchantID: mid.UUID(),
			PspID:      psp,
		})
		if err != nil {
			return err
		}
		if state != nil && (*state == jobargs.VaultHydrationQueued || *state == jobargs.VaultHydrationDone) {
			return nil
		}
		if err := queuePSPVaultHydration(ctx, txdb, mid.UUID(), psp); err != nil {
			if errors.Is(err, db.ErrNoRiverProducer) {
				return nil
			}
			return fmt.Errorf("queue background vault hydration: %w", err)
		}
		_, err = txq.SetPSPVaultHydrationState(ctx, gen.SetPSPVaultHydrationStateParams{
			MerchantID: mid.UUID(),
			PspID:      psp,
			State:      jobargs.VaultHydrationQueued,
		})
		return err
	})
}

// maybeQueueResidualSweep queues the Phase 3 post-history residual sweep once
// Phase 2b finishes cleanly (wait == 0 and durable readiness marks hold) and
// atomically stamps ResidualSweepQueued on billing.psp_sync_state.
func (v *Verifier) maybeQueueResidualSweep(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, provider Provider, now time.Time, wait time.Duration) error {
	if wait != 0 {
		return nil
	}
	if _, ok := rails.As[ResidualSweepProvider](v.Builder.Rails, models.Rail(provider)); !ok {
		return nil
	}
	if v.pspArchived(ctx, mid, psp) {
		return nil
	}
	ready, _, _, err := checkResidualSweepReadiness(ctx, v.DB.Gen(ctx), mid.UUID(), psp, now)
	if err != nil || !ready {
		return err
	}
	return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := v.DB.NewWithPgxTx(tx)
		txq := txdb.Gen(ctx)
		state, err := txq.LockPSPResidualSweepState(ctx, gen.LockPSPResidualSweepStateParams{
			MerchantID: mid.UUID(),
			PspID:      psp,
		})
		if err != nil {
			return err
		}
		if state != nil && (*state == jobargs.ResidualSweepQueued || *state == jobargs.ResidualSweepDone) {
			return nil
		}
		if err := queuePSPResidualSweep(ctx, txdb, mid.UUID(), psp); err != nil {
			if errors.Is(err, db.ErrNoRiverProducer) {
				return nil
			}
			return fmt.Errorf("queue post-history residual sweep: %w", err)
		}
		_, err = txq.SetPSPResidualSweepState(ctx, gen.SetPSPResidualSweepStateParams{
			MerchantID: mid.UUID(),
			PspID:      psp,
			State:      jobargs.ResidualSweepQueued,
		})
		return err
	})
}

// HotHistoryWindow is the initial recent transaction window (Phase 2a) after
// which an initial import's stale episode completes so dashboard views go live
// while Phase 2b continues backfilling deeper history in the background.
// 35 days covers one full monthly billing cycle plus a 5-day buffer so paced
// rails (CCBill, 1 day/hr) clear stale_since promptly while deeper history
// backfills asynchronously.
const HotHistoryWindow = 35 * 24 * time.Hour

// deferredHotWindowVerifyWait is how long a Phase-1 deferred row's
// verification-only psp_reads entry waits while Phase 2a hot-window history
// scans run, preventing a per-subscription Verify storm during slow scans.
const deferredHotWindowVerifyWait = 2 * time.Hour

const hotWindowSettlePage = 200

// isInitialImportStaleEpisode reports whether row represents an initial import
// stale episode that has never completed a catch-up, non-stale read, pull, or
// webhook and has no active provider failure. A genuine live outage on an
// already-live PSP always carries CaughtUpAt != nil, ReadAt != nil,
// LastPullAt != nil, LastWebhookAt != nil, or a recorded failure and must go
// through Verifier.CatchUp.
func isInitialImportStaleEpisode(row gen.ListPSPFreshnessRow) bool {
	return row.StaleSince != nil &&
		row.CaughtUpAt == nil &&
		row.ReadAt == nil &&
		row.LastPullAt == nil &&
		row.LastWebhookAt == nil &&
		row.Failure == nil &&
		row.FailingSince == nil &&
		row.FailedAt == nil
}

// shouldDeferInitialImportReads reports whether a HistoryProvider PSP should
// defer per-subscription transaction and card reads to Phase 2a/2b bulk
// history and vault hydration before HotHistoryWindow is crossed.
//
// Allowing imported initial runs whenever caught_up_at IS NULL (even if a prior
// credential/transient failure, webhook, or empty-PSP read touched
// psp_sync_state before the import ran) keeps Phase 1 on the fast streaming
// path instead of falling back to slow per-subscription transaction and card
// reads. Once caught_up_at is set or HotHistoryWindow is crossed, deferral
// turns off permanently.
func shouldDeferInitialImportReads(row gen.ListPSPFreshnessRow, imported bool, now time.Time) bool {
	if row.StaleSince == nil || row.CaughtUpAt != nil || historyCrossedHotWindow(row, now) {
		return false
	}
	return isInitialImportStaleEpisode(row) || imported
}

// historyCrossedHotWindow reports whether the PSP's history cursor has already
// covered the hot window [now - HotHistoryWindow, now].
func historyCrossedHotWindow(row gen.ListPSPFreshnessRow, now time.Time) bool {
	return row.HistoryKnownFrom != nil && !row.HistoryKnownFrom.After(now.Add(-HotHistoryWindow))
}

// tryCompleteHotWindowCatchUp completes an initial import's stale episode once
// the hot window is covered, all live subscriptions have been verified and
// settled, and no overdue/dunning/unconfirmed subscriptions remain for
// CatchUp.Verify. When unread live subscriptions have no queued psp_reads row
// (for example rows restored from ended to active cancel_at_period_end), it
// enqueues and wakes their provider reads so they cannot strand catch-up. When
// any remainder still requires CatchUp.Verify (or an already-live PSP had
// deferred rows settled while stale), it queues CatchUpArgs for that remainder
// instead of completing catch-up prematurely or stranding stale_since.
func (v *Verifier) tryCompleteHotWindowCatchUp(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, provider Provider, now time.Time, hadDeferred bool) error {
	q := v.DB.Gen(ctx)
	unreadLive, err := q.HasUnreadLiveSubscriptions(ctx, gen.HasUnreadLiveSubscriptionsParams{MerchantID: mid.UUID(), PspID: psp})
	if err != nil {
		return err
	}
	if unreadLive {
		if _, err := v.enqueueMissingLivePSPReads(ctx, mid.UUID(), psp, now); err != nil {
			return err
		}
	}
	_, rows, err := PSPFreshness(ctx, q, mid.UUID(), &psp, now)
	if err != nil || len(rows) != 1 {
		return err
	}
	row := rows[0]
	if row.StaleSince == nil {
		return nil
	}
	if !isInitialImportStaleEpisode(row) {
		if hadDeferred {
			return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return v.DB.NewWithPgxTx(tx).QueueRiverJobNowTx(ctx, tx, CatchUpArgs{MerchantID: mid.UUID(), PSPID: psp}, nil)
			})
		}
		return nil
	}
	if _, err := q.NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{MerchantID: mid.UUID(), PspID: psp}); !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if unreadLive {
		return nil
	}
	unsettledHot, err := q.HasHotWindowUnsettledSubscriptions(ctx, gen.HasHotWindowUnsettledSubscriptionsParams{MerchantID: mid.UUID(), PspID: psp})
	if err != nil || unsettledHot {
		return err
	}
	nmiBefore, otherBefore := now.Add(-NMIRebillDeadline), now.Add(-PeriodGrace)
	remaining, err := q.ListCatchUpSubscriptions(ctx, gen.ListCatchUpSubscriptionsParams{
		MerchantID: mid.UUID(), PspID: psp, NmiOverdueBefore: nmiBefore, OverdueBefore: otherBefore,
		AfterDueAt: time.Time{}, AfterID: uuid.Nil, RowLimit: 1,
	})
	if err != nil {
		return err
	}
	if len(remaining) > 0 {
		// Overdue, dunning, or unconfirmed rows still require CatchUp.Verify:
		// hand off that small remainder to CatchUpWorker rather than clearing
		// stale_since prematurely.
		if hadDeferred {
			return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return v.DB.NewWithPgxTx(tx).QueueRiverJobNowTx(ctx, tx, CatchUpArgs{MerchantID: mid.UUID(), PSPID: psp}, nil)
			})
		}
		return nil
	}
	episode := *row.StaleSince
	from, _ := latestEvidence(row)
	start := episode
	if from != nil {
		start = *from
	}
	return v.completeCatchUp(ctx, mid.UUID(), psp, provider, episode, start, now)
}

func (v *Verifier) enqueueMissingLivePSPReads(ctx context.Context, mid, psp uuid.UUID, now time.Time) (int64, error) {
	var enqueued int64
	err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txq := v.DB.NewWithPgxTx(tx).Gen(ctx)
		n, err := txq.EnqueueMissingLivePSPReads(ctx, gen.EnqueueMissingLivePSPReadsParams{
			MerchantID: mid,
			PspID:      psp,
			Reason:     PSPReadImport,
			DueAt:      now,
		})
		if err != nil {
			return err
		}
		enqueued = n
		if n == 0 {
			return nil
		}
		if err := jobargs.WakePSPReads(ctx, txq, mid, psp); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
			return err
		}
		return nil
	})
	return enqueued, err
}

// settleHotWindowSubscriptions settles live imported subscriptions verified
// during Phase 1 streaming bootstrap (status='unverified',
// unverified_reason='awaiting_provider', provider_read_at IS NOT NULL) using
// their hot-window recorded charges/declines and accepted ProviderTerms.
// Returns the number of subscriptions actually transitioned and whether any
// deferred rows were processed.
func (v *Verifier) settleHotWindowSubscriptions(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, now time.Time) (int, bool, error) {
	q := v.DB.Gen(ctx)
	repo := subscriptions.NewSubscriptionRepo(v.DB)
	lc := v.lifecycle()
	hotCutoff := now.Add(-HotHistoryWindow)
	historyCursor, hasHistoryCursor, err := HistoryMark(ctx, q, mid.UUID(), psp, HistoryCursor)
	if err != nil {
		return 0, false, err
	}
	historyCoversResumeCutoff := hasHistoryCursor && !historyCursor.After(now.AddDate(0, -ResumeCutoff, 0))
	evidenceFloor := EvidenceFloorFor(ctx, v.DB, mid.UUID())
	settledCount := 0
	hadDeferred := false
	after := uuid.Nil
	for {
		rows, err := q.ListHotWindowUnsettledSubscriptions(ctx, gen.ListHotWindowUnsettledSubscriptionsParams{
			MerchantID: mid.UUID(), PspID: psp, AfterID: after, RowLimit: hotWindowSettlePage,
		})
		if err != nil {
			return settledCount, hadDeferred, err
		}
		if len(rows) == 0 {
			break
		}
		ids := make([]uuid.UUID, len(rows))
		alreadyParked := make(map[uuid.UUID]bool, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
			if r.AlreadyParked {
				alreadyParked[r.ID] = true
			}
		}
		after = ids[len(ids)-1]
		chargesRows, err := q.ListRecordedSubscriptionCharges(ctx, gen.ListRecordedSubscriptionChargesParams{
			MerchantID: mid.UUID(), SubscriptionIds: ids, Since: HistoryFloor,
		})
		if err != nil {
			return settledCount, hadDeferred, err
		}
		termsRows, err := q.ListSubscriptionTerms(ctx, gen.ListSubscriptionTermsParams{
			MerchantID: mid.UUID(), SubscriptionIds: ids,
		})
		if err != nil {
			return settledCount, hadDeferred, err
		}
		nextDue := make(map[uuid.UUID]time.Time, len(ids))
		for _, tr := range termsRows {
			if !tr.FromDueAt.IsZero() {
				nextDue[tr.SubscriptionID] = tr.FromDueAt.UTC()
			}
		}
		type chargeBounds struct {
			approved *time.Time
			declined *time.Time
		}
		charges := make(map[uuid.UUID]*chargeBounds, len(ids))
		for _, c := range chargesRows {
			if c.SubscriptionID == nil {
				continue
			}
			subID := *c.SubscriptionID
			b := charges[subID]
			if b == nil {
				b = &chargeBounds{}
				charges[subID] = b
			}
			at := c.OccurredAt.UTC()
			if c.Status == "succeeded" {
				if b.approved == nil || at.After(*b.approved) {
					b.approved = &at
				}
			} else {
				if b.declined == nil || at.After(*b.declined) {
					b.declined = &at
				}
			}
		}

		type pendingDecision struct {
			sub      *models.Subscription
			decision Decision
			paidAt   *time.Time
		}
		var decisions []pendingDecision
		var unconfirmed []uuid.UUID
		markUnconfirmed := func(id uuid.UUID) {
			if !alreadyParked[id] {
				unconfirmed = append(unconfirmed, id)
			}
		}
		for _, id := range ids {
			sub, err := repo.GetByID(ctx, id)
			if errors.Is(err, subscriptions.ErrSubscriptionNotFound) || errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return settledCount, hadDeferred, err
			}
			if sub.Status == models.StatusEnded || sub.CurrentPeriodEndsAt != nil || sub.ProviderReadAt == nil {
				continue
			}
			if !alreadyParked[id] {
				hadDeferred = true
			}
			if sub.Rail == models.RailNMI {
				if ps, perr := q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
					MerchantID:         sub.MerchantID,
					PspID:              sub.PspID,
					Rail:               string(sub.Rail),
					RailSubscriptionID: sub.RailSubscriptionID,
				}); perr == nil && ps.Status == string(ProviderSchedulePaused) {
					if sub.CancelAtPeriodEnd || (sub.Status == models.StatusPastDue && sub.DunningState != nil && *sub.DunningState == models.DunningStateAwaitingMethod) {
						continue
					}
					if state, serr := subscriptionStateFor(ctx, v.DB, sub); serr == nil && holdPausedSchedule(state) {
						continue
					}
					if !evidenceFloor.IsZero() && ps.ObservedAt.Before(evidenceFloor) {
						markUnconfirmed(sub.ID)
						continue
					}
					cycle := billingCycle{}
					if ps.IntervalDays != nil && *ps.IntervalDays > 0 {
						cycle.hours = int(*ps.IntervalDays) * 24
					}
					if ps.IntervalMonths != nil && *ps.IntervalMonths > 0 {
						cycle.months = int(*ps.IntervalMonths)
					}
					if !cycle.known() && sub.ProviderTerms != nil {
						cycle = billingCycle{sub.ProviderTerms.Hours, sub.ProviderTerms.Months}
					}
					if !cycle.known() && sub.PriceID != uuid.Nil {
						if h, m, cerr := cycleOf(ctx, v.DB, sub); cerr == nil {
							cycle = billingCycle{h, m}
						}
					}
					var approved *time.Time
					if b := charges[sub.ID]; b != nil {
						approved = b.approved
					}
					base := Decision{
						RemoteGone:       false,
						ProviderReason:   lifecycle.EndProviderEnded,
						Certainty:        collection.CertaintyProviderPaused,
						ReadAt:           sub.ProviderReadAt.UTC(),
						DecidedStatus:    string(sub.Status),
						DecidedPeriodEnd: sub.CurrentPeriodEndsAt,
					}
					switch {
					case approved != nil && cycle.known():
						paidStart := approved.UTC()
						paidThrough := cycle.add(paidStart, 1)
						if paidThrough.After(now) {
							base.Kind = TransitionCancel
							base.KeepsPaidTime = true
							base.NewPeriodStart = &paidStart
							base.PaidThrough = &paidThrough
							base.EvidenceAt = now
							base.Reason = reasonProviderSchedulePausedPeriodEnd
						} else {
							base.Kind = TransitionCancel
							base.KeepsPaidTime = false
							base.PaidThrough = &paidThrough
							base.EvidenceAt = paidThrough
							base.Reason = reasonProviderSchedulePausedExpired
						}
						decisions = append(decisions, pendingDecision{sub: sub, decision: base})
					case approved != nil:
						markUnconfirmed(sub.ID)
					default:
						covered := hasHistoryCursor && ((cycle.known() && !historyCursor.After(cycle.add(now, -1))) ||
							(sub.StartedAt != nil && !historyCursor.After(*sub.StartedAt)) ||
							!historyCursor.After(HistoryFloor))
						if !covered {
							markUnconfirmed(sub.ID)
							continue
						}
						endedAt := sub.ProviderReadAt.UTC()
						if sub.StartedAt != nil && sub.StartedAt.Before(endedAt) {
							endedAt = sub.StartedAt.UTC()
						}
						base.Kind = TransitionCancel
						base.KeepsPaidTime = false
						base.EvidenceAt = endedAt
						base.Reason = reasonProviderSchedulePausedExpired
						decisions = append(decisions, pendingDecision{sub: sub, decision: base})
					}
					continue
				}
			}
			next, hasNext := nextDue[sub.ID]
			if sub.ProviderTerms == nil || !hasNext {
				if sub.Rail == models.RailCCBill && sub.Status == models.StatusActive && !sub.CancelAtPeriodEnd {
					if ps, perr := q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
						MerchantID:         sub.MerchantID,
						PspID:              sub.PspID,
						Rail:               string(sub.Rail),
						RailSubscriptionID: sub.RailSubscriptionID,
					}); perr == nil && ps.Status == "active" && ps.NextBillingAt != nil && ps.NextBillingAt.After(now) {
						cycle := billingCycle{}
						if sub.PriceID != uuid.Nil {
							if h, m, cerr := cycleOf(ctx, v.DB, sub); cerr == nil {
								cycle = billingCycle{h, m}
							}
						}
						if !cycle.known() {
							var h, m int
							if ps.IntervalDays != nil && *ps.IntervalDays > 0 {
								h = int(*ps.IntervalDays) * 24
							}
							if ps.IntervalMonths != nil && *ps.IntervalMonths > 0 {
								m = int(*ps.IntervalMonths)
							}
							cycle = billingCycle{h, m}
						}
						var approved *time.Time
						if b := charges[sub.ID]; b != nil {
							approved = b.approved
						}
						to := ps.NextBillingAt.UTC()
						var fromPtr *time.Time
						if from := ccbillSchedulePeriodStart(sub, cycle, approved, ps.LastBilledAt, to, now); !from.IsZero() {
							fromPtr = &from
						}
						base := Decision{
							Kind:             TransitionFirstPeriod,
							NewPeriodStart:   fromPtr,
							NewPeriodEnd:     &to,
							ReadAt:           sub.ProviderReadAt.UTC(),
							DecidedStatus:    string(sub.Status),
							DecidedPeriodEnd: sub.CurrentPeriodEndsAt,
							Reason:           "hot_window_ccbill_provider_schedule",
						}
						decisions = append(decisions, pendingDecision{sub: sub, decision: base, paidAt: approved})
						continue
					}
				}
				markUnconfirmed(sub.ID)
				continue
			}
			cycle := billingCycle{sub.ProviderTerms.Hours, sub.ProviderTerms.Months}
			if !cycle.known() && sub.PriceID != uuid.Nil {
				if h, m, err := cycleOf(ctx, v.DB, sub); err == nil {
					cycle = billingCycle{h, m}
				}
			}
			b := charges[sub.ID]
			var approved, declined *time.Time
			if b != nil {
				approved, declined = b.approved, b.declined
			}
			base := Decision{
				ReadAt:           sub.ProviderReadAt.UTC(),
				DecidedStatus:    string(sub.Status),
				DecidedPeriodEnd: sub.CurrentPeriodEndsAt,
			}
			if !next.After(now) {
				// Overdue schedule (next_bill_date <= now): settle directly if
				// a hot-window decline proves the unpaid renewal; otherwise
				// mark unconfirmed so CatchUp.Verify probes this small remainder.
				if declined != nil && (approved == nil || declined.After(*approved)) {
					due := next
					last := approved
					if last == nil {
						last = sub.StartedAt
					}
					cutoffAnchor := last
					if cutoffAnchor != nil && cycle.known() {
						shifted := cycle.add(*cutoffAnchor, 1)
						cutoffAnchor = &shifted
					}
					if cutoffAnchor != nil && cutoffAnchor.AddDate(0, ResumeCutoff, 0).Before(now) && (approved != nil || historyCoversResumeCutoff) {
						endedAt, rerr := resolveSubscriptionHistoricalEndedAt(ctx, q, sub, nil, sub.ProviderReadAt.UTC())
						if rerr != nil {
							return settledCount, hadDeferred, rerr
						}
						base.Kind, base.Certainty, base.EvidenceAt, base.Reason = TransitionCancel, collection.CertaintyResumeCutoff, endedAt, reasonResumeCutoff
					} else {
						base.Kind, base.ResumeDue, base.Reason = TransitionResume, &due, "hot_window_overdue_unpaid"
					}
					decisions = append(decisions, pendingDecision{sub: sub, decision: base})
				} else {
					markUnconfirmed(sub.ID)
				}
				continue
			}
			switch {
			case approved != nil && (declined == nil || !declined.After(*approved)):
				paid := approved.UTC()
				base.Kind, base.NewPeriodStart, base.NewPeriodEnd, base.Reason = TransitionFirstPeriod, &paid, &next, "hot_window_first_period"
				decisions = append(decisions, pendingDecision{sub: sub, decision: base, paidAt: &paid})
			case declined != nil:
				if !cycle.known() {
					markUnconfirmed(sub.ID)
					continue
				}
				start := cycle.add(next, -1)
				if approved != nil && approved.After(start) {
					start = approved.UTC()
				}
				due := start
				if due.After(now) {
					due = now
				}
				last := approved
				if last == nil {
					last = sub.StartedAt
				}
				cutoffAnchor := last
				if cutoffAnchor != nil {
					shifted := cycle.add(*cutoffAnchor, 1)
					cutoffAnchor = &shifted
				}
				if cutoffAnchor != nil && cutoffAnchor.AddDate(0, ResumeCutoff, 0).Before(now) && (approved != nil || historyCoversResumeCutoff) {
					endedAt, rerr := resolveSubscriptionHistoricalEndedAt(ctx, q, sub, nil, sub.ProviderReadAt.UTC())
					if rerr != nil {
						return settledCount, hadDeferred, rerr
					}
					base.Kind, base.Certainty, base.EvidenceAt, base.Reason = TransitionCancel, collection.CertaintyResumeCutoff, endedAt, reasonResumeCutoff
				} else {
					base.Kind, base.ResumeDue, base.Reason = TransitionResume, &due, "hot_window_unpaid"
				}
				decisions = append(decisions, pendingDecision{sub: sub, decision: base})
			case cycle.known():
				cycleStart := cycle.add(next, -1)
				if sub.StartedAt != nil && sub.StartedAt.After(cycleStart) && sub.StartedAt.Before(next) {
					cycleStart = sub.StartedAt.UTC()
				}
				if !cycleStart.Before(hotCutoff) || !hasHistoryCursor || historyCursor.After(cycleStart) {
					// Short cycle with no charges in the hot window, or a longer
					// cycle whose start has not yet been covered by the PSP's
					// history cursor: keep unverified until history covers it.
					markUnconfirmed(sub.ID)
					continue
				}
				base.Kind, base.NewPeriodStart, base.NewPeriodEnd, base.Reason = TransitionFirstPeriod, &cycleStart, &next, "hot_window_long_cycle_first_period"
				decisions = append(decisions, pendingDecision{sub: sub, decision: base, paidAt: &cycleStart})
			default:
				markUnconfirmed(sub.ID)
			}
		}

		if len(decisions) > 0 {
			hadDeferred = true
		}

		var settledIDs []uuid.UUID
		var bookIDs []uuid.UUID
		bookCharged := map[uuid.UUID]*time.Time{}
		bookCustomer := map[uuid.UUID]uuid.UUID{}
		applyCtx := mrrhistory.ForRestate(subscriptions.WithProviderRead(ctx, psp, now))
		for _, p := range decisions {
			applied, err := ApplyDecision(applyCtx, v.DB, lc, p.sub, p.decision, now)
			if err != nil {
				v.Log.WarnContext(ctx, "psp history: could not settle hot-window subscription", "subscription_id", p.sub.ID, logx.Err(err))
				continue
			}
			if applied {
				settledIDs = append(settledIDs, p.sub.ID)
				if p.paidAt != nil {
					bookIDs = append(bookIDs, p.sub.ID)
					bookCharged[p.sub.ID] = p.paidAt
					bookCustomer[p.sub.ID] = p.sub.CustomerID
				}
			}
		}
		if len(settledIDs) > 0 {
			settledCount += len(settledIDs)
			if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				txq := v.DB.NewWithPgxTx(tx).Gen(ctx)
				if err := mrrhistory.Restate(ctx, txq, mid.UUID(), settledIDs, now); err != nil {
					return err
				}
				return txq.SettlePSPReads(ctx, gen.SettlePSPReadsParams{MerchantID: mid.UUID(), Ids: settledIDs, FullRead: false})
			}); err != nil {
				return settledCount, hadDeferred, err
			}
		}
		for _, id := range bookIDs {
			if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				txdb := v.DB.NewWithPgxTx(tx)
				if cid := bookCustomer[id]; cid != uuid.Nil {
					if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: cid}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
						return err
					}
				}
				sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, id)
				if err != nil {
					return err
				}
				_, err = subscriptions.SettleEndedBookPeriod(ctx, txdb, sub, bookCharged[id], nil, now)
				return err
			}); err != nil {
				v.Log.WarnContext(ctx, "psp history: could not settle ended book period after hot window", "psp_id", psp, "subscription_id", id, logx.Err(err))
			}
		}
		if len(unconfirmed) > 0 {
			if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				txq := v.DB.NewWithPgxTx(tx).Gen(ctx)
				if err := txq.ParkInconclusivePSPReads(ctx, gen.ParkInconclusivePSPReadsParams{
					MerchantID: mid.UUID(),
					Ids:        unconfirmed,
					ReadAt:     now,
					FullRead:   false,
				}); err != nil {
					return err
				}
				return mrrhistory.RecordUnverifiedRisk(ctx, txq, mid.UUID(), unconfirmed, true, now)
			}); err != nil {
				return settledCount, hadDeferred, err
			}
		}
		if len(ids) < hotWindowSettlePage {
			break
		}
	}
	declinedSettled, err := v.settleDeclinedActiveNMISubscriptions(ctx, mid, psp, now, hotCutoff, historyCoversResumeCutoff)
	if err != nil {
		return settledCount, hadDeferred, err
	}
	if declinedSettled > 0 {
		settledCount += declinedSettled
		hadDeferred = true
	}
	return settledCount, hadDeferred, nil
}

// settleDeclinedActiveNMISubscriptions transitions active, non-canceling NMI
// schedule subscriptions whose period end was stamped ahead (e.g. from NMI's
// rolled next_billing_at) and whose latest non-verify attempt declined without
// an active dunning schedule on the open renewal invoice.
func (v *Verifier) settleDeclinedActiveNMISubscriptions(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, now, hotCutoff time.Time, historyCoversResumeCutoff bool) (int, error) {
	q := v.DB.Gen(ctx)
	repo := subscriptions.NewSubscriptionRepo(v.DB)
	lc := v.lifecycle()
	policy := merchantDunningPolicy(ctx, v.DB)
	settledCount := 0
	after := uuid.Nil
	for {
		rows, err := q.ListHotWindowDeclinedActiveNMISubscriptions(ctx, gen.ListHotWindowDeclinedActiveNMISubscriptionsParams{
			MerchantID: mid.UUID(),
			PspID:      psp,
			AfterID:    after,
			RowLimit:   hotWindowSettlePage,
			HotCutoff:  hotCutoff,
		})
		if err != nil {
			return settledCount, err
		}
		if len(rows) == 0 {
			return settledCount, nil
		}
		ids := make([]uuid.UUID, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
		}
		after = ids[len(ids)-1]

		termsRows, err := q.ListSubscriptionTerms(ctx, gen.ListSubscriptionTermsParams{
			MerchantID:      mid.UUID(),
			SubscriptionIds: ids,
		})
		if err != nil {
			return settledCount, err
		}
		termsBySub := make(map[uuid.UUID][]gen.ListSubscriptionTermsRow, len(ids))
		for _, tr := range termsRows {
			termsBySub[tr.SubscriptionID] = append(termsBySub[tr.SubscriptionID], tr)
		}
		for subID := range termsBySub {
			slices.SortStableFunc(termsBySub[subID], func(a, b gen.ListSubscriptionTermsRow) int {
				if a.FromDueAt.Before(b.FromDueAt) {
					return -1
				}
				if a.FromDueAt.After(b.FromDueAt) {
					return 1
				}
				return 0
			})
		}

		type pendingDeclined struct {
			sub       *models.Subscription
			decision  Decision
			checkCase bool
		}
		var decisions []pendingDeclined
		for _, r := range rows {
			sub, err := repo.GetByID(ctx, r.ID)
			if errors.Is(err, subscriptions.ErrSubscriptionNotFound) || errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return settledCount, err
			}
			if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd || sub.CollectionPolicy != models.CollectionPolicyNMISchedule ||
				sub.CurrentPeriodEndsAt == nil || sub.ProviderReadAt == nil || sub.PriceID == uuid.Nil {
				continue
			}
			terms := termsBySub[sub.ID]
			cycle := billingCycle{}
			if sub.ProviderTerms != nil {
				cycle = billingCycle{sub.ProviderTerms.Hours, sub.ProviderTerms.Months}
			}
			if !cycle.known() && len(terms) > 0 {
				cycle = billingCycle{int(terms[0].CadenceHours), int(terms[0].CadenceMonths)}
			}
			if !cycle.known() {
				if h, m, cerr := cycleOf(ctx, v.DB, sub); cerr == nil {
					cycle = billingCycle{h, m}
				}
			}
			due, ok := resolveDeclinedActiveDue(sub, r, terms, cycle, now)
			if !ok {
				continue
			}
			var approved *time.Time
			if r.HasApprovedPayment {
				t := r.LatestApprovedAt.UTC()
				approved = &t
			}
			// Never revoke or dun a cycle already covered by a settled payment.
			if approved != nil {
				if !approved.Before(due.Add(-24 * time.Hour)) {
					continue
				}
				if cycle.known() && !cycle.add(*approved, 1).Before(sub.CurrentPeriodEndsAt.UTC().Add(-24*time.Hour)) {
					continue
				}
			}

			dec := &RemoteTransaction{
				TransactionID: models.DerefStr(r.TransactionID),
				Type:          TransactionTypeDecline,
				Success:       false,
				OccurredAt:    r.AttemptedAt.UTC(),
				DeclineCode:   models.DerefStr(r.ResponseCode),
				DeclineReason: models.DerefStr(r.ResponseText),
				Answer: decline.Evidence{
					Rail:          string(sub.Rail),
					Code:          models.DerefStr(r.ResponseCode),
					Text:          models.DerefStr(r.ResponseText),
					IssuerCode:    models.DerefStr(r.IssuerCode),
					IssuerText:    models.DerefStr(r.IssuerText),
					AVS:           models.DerefStr(r.AvsResult),
					CVV:           models.DerefStr(r.CvvResult),
					Advice:        models.DerefStr(r.AdviceCode),
					NetworkAdvice: models.DerefStr(r.NetworkAdviceCode),
				},
			}
			verdict := decline.ClassifyEvidence(dec.Evidence(string(sub.Rail)))

			var unpaidDue *time.Time
			if due.Before(sub.CurrentPeriodEndsAt.UTC()) && (sub.CurrentPeriodStartsAt == nil || sub.CurrentPeriodStartsAt.Before(due)) {
				d := due
				unpaidDue = &d
			}

			base := Decision{
				ReadAt:           sub.ProviderReadAt.UTC(),
				DecidedStatus:    string(sub.Status),
				DecidedPeriodEnd: sub.CurrentPeriodEndsAt,
			}

			// 1. Non-recoverable decline (fraud / stolen / stop recurring) ends immediately.
			if verdict.Action == decline.NonRecoverable {
				if r.OpenInvoiceID == uuid.Nil && len(terms) == 0 {
					continue
				}
				base.Kind = TransitionPastDue
				base.Decline = dec
				base.UnpaidDue = unpaidDue
				base.GraceEndsAt = laterOf(due, now).Add(PeriodGrace)
				base.Reason = "hot_window_declined_active_non_recoverable"
				decisions = append(decisions, pendingDeclined{sub: sub, decision: base})
				continue
			}

			// 2. Unpaid past ResumeCutoff (6 months since last paid / start once history covers cutoff) ends unpaid.
			last := approved
			if last == nil {
				last = sub.StartedAt
			}
			cutoffAnchor := last
			if cutoffAnchor != nil && cycle.known() {
				shifted := cycle.add(*cutoffAnchor, 1)
				cutoffAnchor = &shifted
			}
			if cutoffAnchor != nil && cutoffAnchor.AddDate(0, ResumeCutoff, 0).Before(now) && (approved != nil || historyCoversResumeCutoff) {
				subForEnd := *sub
				if unpaidDue != nil {
					subForEnd.CurrentPeriodEndsAt = nil
				}
				endedAt, rerr := resolveSubscriptionHistoricalEndedAt(ctx, q, &subForEnd, nil, sub.ProviderReadAt.UTC())
				if rerr != nil {
					return settledCount, rerr
				}
				base.Kind = TransitionCancel
				base.Certainty = collection.CertaintyResumeCutoff
				base.EvidenceAt = endedAt
				base.Reason = reasonResumeCutoff
				decisions = append(decisions, pendingDeclined{sub: sub, decision: base})
				continue
			}

			// 3 & 4. Fix-payment-method (hard decline) or soft retryable decline within 6 months enters past_due.
			if r.OpenInvoiceID == uuid.Nil && len(terms) == 0 {
				continue
			}
			base.Kind = TransitionPastDue
			base.Decline = dec
			base.UnpaidDue = unpaidDue
			base.GraceEndsAt = laterOf(due, now).Add(PeriodGrace)
			base.Reason = "hot_window_declined_active"
			decisions = append(decisions, pendingDeclined{sub: sub, decision: base, checkCase: true})
		}

		var settledIDs []uuid.UUID
		applyCtx := mrrhistory.ForRestate(subscriptions.WithProviderRead(ctx, psp, now))
		for _, p := range decisions {
			applied, err := ApplyDecision(applyCtx, v.DB, lc, p.sub, p.decision, now)
			if err != nil {
				v.Log.WarnContext(ctx, "psp history: could not settle declined active NMI subscription", "subscription_id", p.sub.ID, logx.Err(err))
				continue
			}
			if applied {
				if p.checkCase {
					if err := ensureActiveDunningCaseWindow(ctx, v.DB, p.sub.ID, policy, now); err != nil {
						v.Log.WarnContext(ctx, "psp history: could not anchor backlogged dunning case window", "subscription_id", p.sub.ID, logx.Err(err))
					}
				}
				settledIDs = append(settledIDs, p.sub.ID)
			}
		}
		if len(settledIDs) > 0 {
			settledCount += len(settledIDs)
			if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				txq := v.DB.NewWithPgxTx(tx).Gen(ctx)
				if err := mrrhistory.Restate(ctx, txq, mid.UUID(), settledIDs, now); err != nil {
					return err
				}
				return txq.SettlePSPReads(ctx, gen.SettlePSPReadsParams{MerchantID: mid.UUID(), Ids: settledIDs, FullRead: false})
			}); err != nil {
				return settledCount, err
			}
		}
		if len(ids) < hotWindowSettlePage {
			return settledCount, nil
		}
	}
}

// resolveDeclinedActiveDue resolves the unpaid cycle due instant for an active
// NMI schedule whose latest attempt declined.
func resolveDeclinedActiveDue(sub *models.Subscription, r gen.ListHotWindowDeclinedActiveNMISubscriptionsRow, terms []gen.ListSubscriptionTermsRow, cycle billingCycle, now time.Time) (time.Time, bool) {
	periodEnd := sub.CurrentPeriodEndsAt.UTC()
	if r.OpenInvoiceID != uuid.Nil && r.OpenInvoicePeriodStartsAt != nil {
		cand := r.OpenInvoicePeriodStartsAt.UTC()
		if !cand.After(now) && !cand.After(periodEnd) {
			return cand, true
		}
	}
	if len(terms) > 0 {
		first := terms[0]
		if r.AttemptedAt.Before(first.FromDueAt) {
			tCycle := billingCycle{int(first.CadenceHours), int(first.CadenceMonths)}
			if tCycle.known() {
				cand := tCycle.add(first.FromDueAt.UTC(), -1)
				if !cand.After(now) && !cand.After(periodEnd) {
					return cand, true
				}
			}
		} else {
			tv := first
			for _, candidate := range terms[1:] {
				if !candidate.FromDueAt.After(r.AttemptedAt) {
					tv = candidate
				}
			}
			if tv.CadenceHours > 0 || tv.CadenceMonths > 0 {
				cand := cycleDueForAttempt(tv.FromDueAt.UTC(), r.AttemptedAt.UTC(), int(tv.CadenceHours), int(tv.CadenceMonths))
				if !cand.After(now) && !cand.After(periodEnd) {
					return cand, true
				}
			}
		}
	}
	if r.RenewalDueAt != nil {
		cand := r.RenewalDueAt.UTC()
		if !cand.After(now) && !cand.After(periodEnd) {
			return cand, true
		}
	}
	if cycle.known() {
		cand := cycle.add(periodEnd, -1)
		if !cand.After(now) && !cand.After(periodEnd) {
			return cand, true
		}
	}
	return time.Time{}, false
}

// ensureActiveDunningCaseWindow anchors a backlogged dunning case onto now when
// a history-discovered decline predates its policy window so DunningWorker
// neither parks a retryable case stale immediately nor ends an awaiting_method
// subscriber before they have a window to replace their card.
func ensureActiveDunningCaseWindow(ctx context.Context, database *db.DB, subID uuid.UUID, policy collection.Policy, now time.Time) error {
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subID)
		if errors.Is(err, subscriptions.ErrSubscriptionNotFound) || errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil || sub.Status != models.StatusPastDue || sub.CollectionPolicy != models.CollectionPolicyNMISchedule {
			return err
		}
		c, ok, err := subscriptions.LockCase(ctx, txdb, sub)
		if err != nil || !ok {
			return err
		}
		nowUTC := now.UTC()
		switch {
		case c.Wait == collection.WaitPaymentMethod && c.EndsAt != nil && !c.EndsAt.After(nowUTC):
			window, werr := policy.Window(c.CycleHours())
			if werr != nil {
				return nil
			}
			end := nowUTC.Add(window)
			c.ResumedAt = &nowUTC
			c.EndsAt = &end
			return subscriptions.SaveCase(ctx, txdb, sub.MerchantID, c, nowUTC)
		case c.Wait == collection.WaitNone && c.NextAttemptAt != nil && c.PeriodEnd.After(nowUTC):
			caseEnd, cerr := c.End(policy)
			if cerr != nil {
				return nil
			}
			// Anchor onto now when the original window already elapsed or has
			// less than 24h left while the next retry is already overdue
			// (e.g. a 9-10d old historical decline settled hours before its
			// original window expires).
			if caseEnd.After(nowUTC.Add(24*time.Hour)) || (caseEnd.After(nowUTC) && !c.NextAttemptAt.Before(nowUTC)) {
				return nil
			}
			fromDunning := collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, true)
			c.ResumedAt = &nowUTC
			if c.NextAttemptAt.Before(nowUTC) {
				c.NextAttemptAt = &nowUTC
			}
			if err := subscriptions.SaveCase(ctx, txdb, sub.MerchantID, c, nowUTC); err != nil {
				return err
			}
			toDunning := collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, true)
			return subscriptions.RecordCasePhaseChange(ctx, txdb, sub, fromDunning, toDunning, nowUTC, subscriptionlog.By(ctx, "dunning_window_resumed"))
		default:
			return nil
		}
	})
}

// ccbillSchedulePeriodStart picks a truthful period start (< next and <= now)
// for an active CCBill subscription whose provider schedule states a future
// next_billing_at (> now). Returns zero when no deterministic start exists, so
// callers leave current_period_starts_at NULL rather than fabricating now.
func ccbillSchedulePeriodStart(sub *models.Subscription, cycle billingCycle, approved, lastBilled *time.Time, next, now time.Time) time.Time {
	if approved != nil && approved.Before(next) && !approved.After(now) {
		return approved.UTC()
	}
	if cycle.known() {
		from := cycle.add(next, -1)
		if sub != nil && sub.StartedAt != nil && sub.StartedAt.After(from) && sub.StartedAt.Before(next) {
			from = sub.StartedAt.UTC()
		}
		if from.Before(next) && !from.After(now) {
			return from.UTC()
		}
	}
	if lastBilled != nil && lastBilled.Before(next) && !lastBilled.After(now) {
		return lastBilled.UTC()
	}
	if sub != nil && sub.StartedAt != nil && sub.StartedAt.Before(next) && !sub.StartedAt.After(now) && next.Sub(*sub.StartedAt) <= 366*24*time.Hour {
		return sub.StartedAt.UTC()
	}
	return time.Time{}
}

// History marks (psp_sync_state watermark domains) and bounds shared by
// rail history readers.
const (
	HistoryCursor = "history"
	HistoryRows   = "history_rows"
	// HistoryQuiet is how long a provider answers nothing before its history is
	// taken to end: longer than a yearly cycle.
	HistoryQuiet = 400 * 24 * time.Hour

	// HistoryUnplaced is a provider charge the history read placed on
	// no subscription of its vault's customer: recorded as the customer's
	// payment. One on a vault no customer holds is an orphan of the vault
	// (blocks.CustomerUnlinked).
	HistoryUnplaced = "history_unplaced"
	// HistoryUnknownSchedule is a schedule the provider charged on a
	// known customer's vault that OpenRails holds no subscription of and the
	// provider's record cannot land.
	HistoryUnknownSchedule = "history_unknown_schedule"
)

// KindCCBillHistory reads a CCBill PSP's DataLink history back for what its
// subscriptions did not record.
const KindCCBillHistory = jobargs.KindCCBillHistory

// CCBillHistoryArgs names the PSP; one is outstanding per PSP.
type CCBillHistoryArgs = jobargs.CCBillHistoryArgs

// QueueCCBillHistory queues each PSP's history read, in d's transaction; one
// already outstanding stands.
func QueueCCBillHistory(ctx context.Context, d *db.DB, psps []uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	for _, psp := range psps {
		args := CCBillHistoryArgs{MerchantID: mid.UUID(), PSPID: psp}
		opts := args.InsertOpts()
		if _, err := d.InsertRiverJob(ctx, args, &opts); err != nil {
			return fmt.Errorf("queue the ccbill history read: %w", err)
		}
	}
	return nil
}

// PlaceTransactions places provider charges kept as orphans
// (blocks.OrphanTransaction) again once their blocking cause is released.
func (v *Verifier) PlaceTransactions(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, raw []json.RawMessage) error {
	v.init()
	return v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		armed, provider, arming := v.Builder.ArmPSP(ctx, mid, psp)
		switch {
		case arming == PSPArmingUnavailable:
			return fmt.Errorf("place charges of %s: %w", psp, ErrPSPConfigUnavailable)
		case arming != PSPArmed:
			return fmt.Errorf("place charges of %s: the PSP is not armed", psp)
		}
		tp, ok := rails.As[TransactionPlacer](v.Builder.Rails, models.Rail(provider))
		if !ok {
			return fmt.Errorf("place charges of %s: the PSP is not armed", psp)
		}
		return tp.PlaceTransactions(ctx, PlaceTransactionsRequest{
			Armed:      armed,
			DB:         v.DB,
			Lifecycle:  v.lifecycle(),
			MerchantID: mid.UUID(),
			PSPID:      psp,
			Raw:        raw,
			Now:        v.Clock.Now().Truncate(time.Second),
		})
	})
}

// HistoryMark reads one of the PSP's history marks.
func HistoryMark(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, domain string) (time.Time, bool, error) {
	at, err := q.GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{MerchantID: merchantID, PspID: psp, EventDomain: domain})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return at.UTC(), err == nil, err
}
