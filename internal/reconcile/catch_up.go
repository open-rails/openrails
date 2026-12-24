package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/rails"
)

// catchUpPage is how many subscriptions a catch-up reads at a time.
const catchUpPage = 200

// maxCatchUpSleep bounds how long CatchUp may sleep inline while holding a
// merchant DB connection; longer backoffs release the connection so the worker
// can snooze instead.
const maxCatchUpSleep = 30 * time.Second

type catchUpBackoffAction int

const (
	catchUpSleep catchUpBackoffAction = iota
	catchUpStopRecorded
	catchUpReturnBackoff
)

// decideCatchUpBackoff classifies a batch error carrying BackoffUntil so
// CatchUp never pins a merchant DB connection or River worker across an auth
// lockout or long cooldown.
func decideCatchUpBackoff(err error, now time.Time) (until time.Time, action catchUpBackoffAction, ok bool) {
	until, ok = BackoffUntil(err)
	if !ok {
		return time.Time{}, 0, false
	}
	if isCredentialsRefused(err) {
		return until, catchUpStopRecorded, true
	}
	if until.Sub(now) > maxCatchUpSleep || time.Until(until) > maxCatchUpSleep {
		return until, catchUpReturnBackoff, true
	}
	return until, catchUpSleep, true
}

// ErrPSPConfigUnavailable is a catch-up that could not read the merchant's
// configuration: a later attempt may arm the PSP.
var ErrPSPConfigUnavailable = errors.New("merchant configuration unavailable")

// CatchUp looks at one PSP. One that cannot be read has its failure recorded:
// its stale episode opens or continues, and its notice is queued once the
// episode matters. A stale one that can be read has its gap read first, every
// subscription the overdue detector skipped and every unverified one, before
// detection resumes; the episode then ends with what the gap hid. Its queued
// reads that are due (an import's) come first: it wakes their job and waits.
// The gap is read by the decision read (PSPReader.Verify), a batch at a time.
// A row whose read fails is deferred with its error and the rest read on; a
// provider that answers no batch records the PSP's failed read and ends the
// run, its episode open for the next catch-up.
func (v *Verifier) CatchUp(ctx context.Context, mid billing.MerchantID, psp uuid.UUID) error {
	v.init()
	return v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		now := v.Clock.Now()
		armed, provider, arming := v.Builder.ArmPSP(ctx, mid, psp)
		switch arming {
		case PSPArmingUnavailable:
			return fmt.Errorf("catch-up PSP %s: %w", psp, ErrPSPConfigUnavailable)
		case PSPDisabled:
			return nil
		case PSPUnarmed:
			return RecordPSPRead(ctx, v.DB, mid.UUID(), psp, now, ErrPSPNotArmed)
		}
		_, rows, err := PSPFreshness(ctx, v.DB.Gen(ctx), mid.UUID(), &psp, now)
		if err != nil || len(rows) != 1 {
			return err
		}
		if rows[0].StaleSince == nil {
			return nil
		}
		lc := v.lifecycle()
		reader := v.pspReader(provider, armed, mid.UUID(), psp, false)
		if reader == nil {
			fetcher := armed.Fetchers[provider]
			if fetcher == nil {
				return nil
			}
			return v.catchUpFetcher(ctx, mid, psp, provider, armed, fetcher, rows[0], now)
		}
		// Live preparatory reads the PSP's queue holds due are its gap's first:
		// they are read now, and their job (a rail with a batch reader) queues
		// history and catch-up once live preparatory reads drain; historical
		// ended rows drain in the background without blocking Phase 2a history
		// or catch-up.
		{
			at, err := v.DB.Gen(ctx).NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{MerchantID: mid.UUID(), PspID: psp})
			if err == nil && !at.After(now) {
				return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					return jobargs.WakePSPReads(ctx, v.DB.NewWithPgxTx(tx).Gen(ctx), mid.UUID(), psp)
				})
			} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("catch-up PSP %s: %w", psp, err)
			}
		}
		// During an initial import whose Phase 1 streaming deferred transaction
		// reads to bulk history scans, let Phase 2a's hot-window history settle
		// those live subscriptions and close the stale episode instead of
		// firing thousands of per-subscription Verify calls here. One left
		// unsettled once that history is past the window is read in full.
		if rows[0].CaughtUpAt == nil {
			if _, ok := rails.As[HistoryProvider](v.Builder.Rails, models.Rail(provider)); ok {
				hasDeferred, err := v.DB.Gen(ctx).HasHotWindowUnsettledSubscriptions(ctx, gen.HasHotWindowUnsettledSubscriptionsParams{MerchantID: mid.UUID(), PspID: psp})
				if err != nil {
					return fmt.Errorf("catch-up PSP %s: %w", psp, err)
				}
				if hasDeferred && !historyCrossedHotWindow(rows[0], now) {
					return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
						return queuePSPHistory(ctx, v.DB.NewWithPgxTx(tx), mid.UUID(), psp)
					})
				}
				if hasDeferred {
					return v.queueHotWindowReads(ctx, mid.UUID(), psp, now)
				}
			}
		}
		episode := *rows[0].StaleSince
		from, _ := latestEvidence(rows[0])
		nmiBefore, otherBefore := now.Add(-NMIRebillDeadline), now.Add(-PeriodGrace)
		afterAt, afterID := time.Time{}, uuid.Nil
		for {
			page, err := v.DB.Gen(ctx).ListCatchUpSubscriptions(ctx, gen.ListCatchUpSubscriptionsParams{
				MerchantID: mid.UUID(), PspID: psp, NmiOverdueBefore: nmiBefore, OverdueBefore: otherBefore,
				AfterDueAt: afterAt, AfterID: afterID, RowLimit: catchUpPage,
			})
			if err != nil {
				return fmt.Errorf("catch-up PSP %s: %w", psp, err)
			}
			if len(page) == 0 {
				break
			}
			due := make([]gen.ListDuePSPReadsRow, 0, len(page))
			for _, row := range page {
				due = append(due, gen.ListDuePSPReadsRow{SubscriptionID: row.ID})
			}
			for len(due) > 0 {
				n := min(reader.Batch(), len(due))
				_, err := v.readBatch(ctx, lc, reader, provider, psp, due[:n], now, readCatchUp)
				if until, action, ok := decideCatchUpBackoff(err, now); ok {
					switch action {
					case catchUpStopRecorded:
						// Credentials refusal was already recorded by readBatch;
						// stop without pinning a DB connection across lockout.
						return nil
					case catchUpReturnBackoff:
						// Long backoff: release the DB connection so the worker snoozes.
						return err
					case catchUpSleep:
						// Short pacing hold: the batch is read once it opens,
						// keeping the pages read so far.
						if err := sleepUntil(ctx, until); err != nil {
							return err
						}
						continue
					}
				}
				if errors.Is(err, ErrProviderUnread) {
					return nil
				}
				if err != nil {
					return err
				}
				due = due[n:]
			}
			last := page[len(page)-1]
			afterID = last.ID
			afterAt = time.Time{}
			if last.CurrentPeriodEndsAt != nil {
				afterAt = *last.CurrentPeriodEndsAt
			}
			if len(page) < catchUpPage {
				break
			}
		}
		start := episode
		if from != nil {
			start = *from
		}
		return v.completeCatchUp(ctx, mid.UUID(), psp, provider, episode, start, now)
	})
}

// catchUpFetcher catches up a rail that arms a RailFetcher without a
// per-subscription PSPReader (such as Solana) by running one reconcile pass
// over the stale window and ending the stale episode once the read succeeds.
func (v *Verifier) catchUpFetcher(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, provider Provider, armed MerchantPullClients, fetcher RailFetcher, row gen.ListPSPFreshnessRow, now time.Time) error {
	episode := *row.StaleSince
	from, _ := latestEvidence(row)
	start := episode
	if from != nil {
		start = *from
	}
	binding := armed.Coverage[provider].Binding
	if binding.ID == uuid.Nil {
		binding = PSPBinding{ID: psp, Rail: string(provider)}
	}
	coverage := map[Provider]PSPCoverage{
		provider: v.Builder.RailCoverage(ctx, mid, binding),
	}
	mutations := &LocalMutationPolicy{Insert: true, Overwrite: true}
	eng := NewEngine(v.DB, v.Builder.Config, nil, map[Provider]RailFetcher{provider: fetcher}, v.DeferDelete)
	eng.Disputes = v.Disputes
	eng.Now = func() time.Time { return now }
	eng.Actor = "psp-catch-up"
	eng.Log = v.Log
	if _, err := eng.Run(ctx, RunParams{
		Mode:        ModeEnforce,
		Mutations:   mutations,
		Providers:   []Provider{provider},
		PSPs:        map[Provider]PSPBinding{provider: binding},
		PSPCoverage: coverage,
		Since:       start,
		Until:       now,
	}); err != nil {
		if recErr := RecordPSPRead(ctx, v.DB, mid.UUID(), psp, now, err); recErr != nil {
			return recErr
		}
		return nil
	}
	return v.completeCatchUp(ctx, mid.UUID(), psp, provider, episode, start, now)
}

// queueHotWindowReads queues a full read of each live subscription the hot
// window's history left unsettled, as an import's read.
func (v *Verifier) queueHotWindowReads(ctx context.Context, mid, psp uuid.UUID, now time.Time) error {
	var ids []uuid.UUID
	for after := uuid.Nil; ; {
		page, err := v.DB.Gen(ctx).ListHotWindowUnsettledSubscriptions(ctx, gen.ListHotWindowUnsettledSubscriptionsParams{MerchantID: mid, PspID: psp, AfterID: after, RowLimit: hotWindowSettlePage})
		if err != nil {
			return err
		}
		for _, r := range page {
			if !r.AlreadyParked {
				ids = append(ids, r.ID)
			}
		}
		if len(page) < hotWindowSettlePage {
			break
		}
		after = page[len(page)-1].ID
	}
	return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return QueuePSPReads(ctx, v.DB.NewWithPgxTx(tx), mid, PSPReadImport, ids, now)
	})
}

// readsSettled is the one gate on ending a stale episode: no live
// subscription's read waits on the queue, due or not (a failed one waits on its
// backoff), and, before the PSP was ever caught up, no live subscription the
// hot window's history has yet to settle.
func (v *Verifier) readsSettled(ctx context.Context, q *gen.Queries, mid, psp uuid.UUID, provider Provider, initial bool) (bool, error) {
	if _, err := q.NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{MerchantID: mid, PspID: psp}); !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if !initial {
		return true, nil
	}
	if _, ok := rails.As[HistoryProvider](v.Builder.Rails, models.Rail(provider)); !ok {
		return true, nil
	}
	unsettled, err := q.HasHotWindowUnsettledSubscriptions(ctx, gen.HasHotWindowUnsettledSubscriptionsParams{MerchantID: mid, PspID: psp})
	return !unsettled, err
}

// completeCatchUp ends the stale episode with what its gap hid, and tells the
// merchant it recovered when it was told it went stale. It ends none whose
// reads have not settled (readsSettled).
func (v *Verifier) completeCatchUp(ctx context.Context, mid, psp uuid.UUID, provider Provider, episode, from, through time.Time) error {
	return v.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := v.DB.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		row, err := q.LockPSPFreshness(ctx, gen.LockPSPFreshnessParams{MerchantID: mid, PspID: psp})
		if err != nil {
			return err
		}
		if row.StaleSince == nil || !row.StaleSince.Equal(episode) {
			return nil // another catch-up ended it
		}
		if settled, err := v.readsSettled(ctx, q, mid, psp, provider, row.CaughtUpAt == nil); err != nil || !settled {
			return err
		}
		counts, err := q.PSPCatchUpSummary(ctx, gen.PSPCatchUpSummaryParams{MerchantID: mid, PspID: psp, FromAt: from, Through: through})
		if err != nil {
			return err
		}
		summary := billing.PSPCatchUp{From: from.UTC(), Through: through.UTC(), Renewed: counts.Renewed, Failed: counts.Failed, Canceled: counts.Canceled, Unconfirmed: counts.Unconfirmed}
		data, err := json.Marshal(summary)
		if err != nil {
			return err
		}
		_, rows, err := PSPFreshness(ctx, q, mid, &psp, through)
		if err != nil || len(rows) != 1 {
			return err
		}
		ended := rows[0]
		before := PSPFreshnessOf(ended, through)
		if _, err := q.CompletePSPCatchUp(ctx, gen.CompletePSPCatchUpParams{MerchantID: mid, PspID: psp, StaleSince: episode, Through: through, CatchUp: data}); err != nil {
			return err
		}
		if txdb.RiverProducerBound() {
			if err := controls.QueueDue(ctx, q, mid); err != nil {
				return err
			}
			if _, ok := rails.As[TransactionsProvider](v.Builder.Rails, models.Rail(provider)); ok {
				if _, err := txdb.InsertRiverJob(ctx, PSPTransactionsArgs{MerchantID: mid, PSPID: psp}, nil); err != nil {
					return err
				}
			}
			if _, ok := rails.As[HistoryProvider](v.Builder.Rails, models.Rail(provider)); ok {
				incomplete, err := jobargs.IncompleteHistoryMark(ctx, q, mid, psp)
				if err != nil {
					return err
				}
				if incomplete {
					if models.Rail(provider) == models.RailCCBill {
						if _, err := txdb.InsertRiverJob(ctx, CCBillHistoryArgs{MerchantID: mid, PSPID: psp}, nil); err != nil {
							return err
						}
					} else {
						if _, err := txdb.InsertRiverJob(ctx, PSPHistoryArgs{MerchantID: mid, PSPID: psp}, nil); err != nil {
							return err
						}
					}
				}
			}
			if dueAt, err := q.NextPSPReadDue(ctx, gen.NextPSPReadDueParams{MerchantID: mid, PspID: psp}); err == nil && !dueAt.After(through) {
				if err := jobargs.WakePSPReads(ctx, q, mid, psp); err != nil {
					return err
				}
			} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		v.Log.InfoContext(ctx, "known-through: PSP caught up", "psp_id", psp, "from", from, "through", through,
			"renewed", summary.Renewed, "failed", summary.Failed, "canceled", summary.Canceled, "unconfirmed", summary.Unconfirmed)
		if row.NotifiedAt == nil {
			return nil
		}
		before.CatchUp = &summary
		return queuePSPNotice(ctx, txdb, mid, ended, before, billing.HostEventPSPRecovered, through)
	})
}

// sleepUntil waits until at, on the wall clock, or ctx's end.
func sleepUntil(ctx context.Context, at time.Time) error {
	t := time.NewTimer(max(time.Until(at), 0))
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
