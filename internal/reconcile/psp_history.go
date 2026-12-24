package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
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
	if unreadLive {
		return nil
	}
	if settled, err := v.readsSettled(ctx, q, mid.UUID(), psp, provider, true); err != nil || !settled {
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
// during Phase 1 streaming bootstrap (current_period_ends_at IS NULL,
// provider_read_at IS NOT NULL) and active NMI schedule subscriptions with
// hot-window declines via causal reprojection.
// Returns the number of subscriptions actually transitioned and whether any
// deferred rows were processed.
func (v *Verifier) settleHotWindowSubscriptions(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, now time.Time) (int, bool, error) {
	q := v.DB.Gen(ctx)
	lc := v.lifecycle()
	policy := merchantDunningPolicy(ctx, v.DB)
	hotCutoff := now.Add(-HotHistoryWindow)
	applyCtx := subscriptions.WithProviderRead(ctx, psp, now)
	reprojectOpts := subscriptions.ReprojectOptions{
		IgnorePSPStale:         true,
		SuppressEndedNotice:    true,
		SuppressCanceledNotice: true,
	}
	settledCount := 0
	hadDeferred := false
	failed := map[uuid.UUID]error{}

	// 1. Settle unbounded Phase-1 deferred subscriptions (current_period_ends_at IS NULL).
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
		after = rows[len(rows)-1].ID

		var settledIDs []uuid.UUID
		var unconfirmed []uuid.UUID
		for _, r := range rows {
			if !r.AlreadyParked {
				hadDeferred = true
			}
			out, err := lc.ReprojectAndSync(applyCtx, v.DB, r.ID, now, reprojectOpts)
			if errors.Is(err, subscriptions.ErrSubscriptionNotFound) || errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err == nil {
				out, err = anchorHotWindowDunningWindow(applyCtx, v.DB, lc, mid, policy, out, reprojectOpts, now, false)
			}
			if err != nil {
				failed[r.ID] = err
				continue
			}
			if out.Conclusive {
				settledIDs = append(settledIDs, r.ID)
				if out.Changed {
					settledCount++
					hadDeferred = true
				}
			} else if !r.AlreadyParked {
				unconfirmed = append(unconfirmed, r.ID)
			}
		}
		if len(settledIDs) > 0 {
			if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				txq := v.DB.NewWithPgxTx(tx).Gen(ctx)
				if err := mrrhistory.RebuildSubscriptionsMRR(ctx, txq, mid.UUID(), settledIDs, now); err != nil {
					return err
				}
				return txq.SettlePSPReads(ctx, gen.SettlePSPReadsParams{MerchantID: mid.UUID(), Ids: settledIDs, FullRead: false})
			}); err != nil {
				return settledCount, hadDeferred, err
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
		if len(rows) < hotWindowSettlePage {
			break
		}
	}

	// 2. Settle active, non-canceling NMI schedules with hot-window declines.
	after = uuid.Nil
	for {
		rows, err := q.ListHotWindowDeclinedActiveNMISubscriptions(ctx, gen.ListHotWindowDeclinedActiveNMISubscriptionsParams{
			MerchantID: mid.UUID(),
			PspID:      psp,
			AfterID:    after,
			RowLimit:   hotWindowSettlePage,
			HotCutoff:  hotCutoff,
		})
		if err != nil {
			return settledCount, hadDeferred, err
		}
		if len(rows) == 0 {
			break
		}
		after = rows[len(rows)-1].ID

		var settledIDs []uuid.UUID
		for _, r := range rows {
			out, err := lc.ReprojectAndSync(applyCtx, v.DB, r.ID, now, reprojectOpts)
			if errors.Is(err, subscriptions.ErrSubscriptionNotFound) || errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err == nil {
				out, err = anchorHotWindowDunningWindow(applyCtx, v.DB, lc, mid, policy, out, reprojectOpts, now, true)
			}
			if err != nil {
				failed[r.ID] = err
				continue
			}
			if out.Changed {
				settledIDs = append(settledIDs, r.ID)
				if out.Before == nil || out.After == nil || out.After.Status != out.Before.Status {
					settledCount++
					hadDeferred = true
				}
			}
		}
		if len(settledIDs) > 0 {
			if err := v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				txq := v.DB.NewWithPgxTx(tx).Gen(ctx)
				if err := mrrhistory.RebuildSubscriptionsMRR(ctx, txq, mid.UUID(), settledIDs, now); err != nil {
					return err
				}
				return txq.SettlePSPReads(ctx, gen.SettlePSPReadsParams{MerchantID: mid.UUID(), Ids: settledIDs, FullRead: false})
			}); err != nil {
				return settledCount, hadDeferred, err
			}
		}
		if len(rows) < hotWindowSettlePage {
			break
		}
	}

	return settledCount, hadDeferred, v.keepUnsettled(ctx, mid.UUID(), psp, failed, now)
}

// keepUnsettled leaves each subscription history could not settle on the
// read queue with its error: its full read retries it, and the PSP's stale
// episode waits for it (readsSettled).
func (v *Verifier) keepUnsettled(ctx context.Context, mid, psp uuid.UUID, failed map[uuid.UUID]error, now time.Time) error {
	if len(failed) == 0 {
		return nil
	}
	return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := v.DB.NewWithPgxTx(tx).Gen(ctx)
		ids := slices.Collect(maps.Keys(failed))
		if _, err := q.QueuePSPReads(ctx, gen.QueuePSPReadsParams{MerchantID: mid, Ids: ids, Reason: PSPReadImport, DueAt: now}); err != nil {
			return err
		}
		for id, cause := range failed {
			reason := truncate(cause.Error(), 400)
			if err := q.DeferPSPReads(ctx, gen.DeferPSPReadsParams{
				MerchantID: mid, Ids: []uuid.UUID{id}, DueAt: now.Add(pspReadBackoff(0)), ReadAt: now, LastError: &reason, FullRead: true,
			}); err != nil {
				return err
			}
		}
		if err := jobargs.WakePSPReads(ctx, q, mid, psp); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
			return err
		}
		return nil
	})
}

// anchorHotWindowDunningWindow appends FactCollectionResumed and reprojects
// when a newly settled historical NMI decline case has an expired or <24h
// remaining policy window so DunningWorker neither parks a retryable case stale
// nor ends an awaiting_method subscriber before they have a card-update window.
func anchorHotWindowDunningWindow(
	ctx context.Context,
	d *db.DB,
	lc *subscriptions.SubscriptionLifecycleService,
	mid billing.MerchantID,
	policy collection.Policy,
	out subscriptions.ReprojectOutcome,
	opts subscriptions.ReprojectOptions,
	now time.Time,
	hasDecline bool,
) (subscriptions.ReprojectOutcome, error) {
	if out.After == nil || out.After.CollectionPolicy != models.CollectionPolicyNMISchedule {
		return out, nil
	}
	nowUTC := now.UTC()
	needsAnchor := false
	var anchorDue time.Time
	switch {
	case out.After.Status == models.StatusPastDue && out.Derived.Dunning != nil && out.Derived.Dunning.Open:
		dc := out.Derived.Dunning
		anchorDue = dc.Due.UTC()
		switch {
		case dc.Wait == collection.WaitPaymentMethod && dc.EndsAt != nil && !dc.EndsAt.After(nowUTC):
			needsAnchor = true
		case dc.Wait == collection.WaitNone && dc.NextAttemptAt != nil && dc.PeriodEnd.After(nowUTC):
			c := collection.Case{
				Due:         dc.Due,
				PeriodStart: dc.PeriodStart,
				PeriodEnd:   dc.PeriodEnd,
				ResumedAt:   dc.ResumedAt,
				DeclinedAt:  dc.DeclinedAt,
			}
			caseEnd, cerr := c.End(policy)
			if cerr == nil && !caseEnd.After(nowUTC.Add(24*time.Hour)) && (!caseEnd.After(nowUTC) || dc.NextAttemptAt.Before(nowUTC)) {
				needsAnchor = true
			}
		}
	case hasDecline && out.After.Status == models.StatusActive && !out.After.CancelAtPeriodEnd &&
		out.Derived.Dunning == nil && out.Derived.UnpaidCycleDue != nil && out.Derived.ProviderTerms != nil:
		// History can renew the dunning window within this cycle. Once the
		// cycle elapses, a live schedule read must establish the current due.
		due := out.Derived.UnpaidCycleDue.UTC()
		terms := out.Derived.ProviderTerms
		periodEnd := due.Add(time.Duration(terms.Hours) * time.Hour)
		if terms.Months > 0 {
			periodEnd = calendarutil.AddMonths(due, terms.Months)
		}
		if w, err := policy.Window(collection.CycleHoursBetween(due, periodEnd)); err == nil && nowUTC.Sub(due) > w && periodEnd.After(nowUTC) {
			needsAnchor = true
			anchorDue = due
		}
	}
	if !needsAnchor {
		return out, nil
	}
	due := anchorDue
	if err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return subscriptionlog.AppendFact(ctx, d.NewWithPgxTx(tx).Gen(ctx), subscriptionlog.FactParams{
			MerchantID:     mid.UUID(),
			SubscriptionID: out.After.ID,
			FactType:       subscriptionlog.FactCollectionResumed,
			EffectiveAt:    nowUTC,
			ObservedAt:     nowUTC,
			DedupeKey:      fmt.Sprintf("hot_window_resumed:%s:%s", due.Format(time.RFC3339), nowUTC.Format("2006-01-02")),
			Source:         "system",
			Payload: map[string]any{
				"due":        due.Format(time.RFC3339Nano),
				"resumed_at": nowUTC.Format(time.RFC3339Nano),
			},
		})
	}); err != nil {
		return out, err
	}
	reprojected, err := lc.ReprojectAndSync(ctx, d, out.After.ID, now, opts)
	if err != nil {
		return out, err
	}
	reprojected.Before = out.Before
	reprojected.Changed = out.Changed || reprojected.Changed
	return reprojected, nil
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

	// HistoryUnplaced flags a charge that history parked for lack of verified ownership.
	// A unique email match may be included as a lead.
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
