package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/integrations/fx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const (
	// KindUsageRating is the River job kind for asynchronous raw usage rating.
	KindUsageRating = "openrails.usage_rating"

	// UsageRatingInterval is how often the periodic pass sweeps newly settled
	// raw_usage_events windows, matching UsageRollupInterval.
	UsageRatingInterval = 10 * time.Second

	usageRatingUnavailableHold = 30 * time.Second
	usageRatingContendedHold   = 2 * time.Second
	usageRatingMerchantPage    = 100
	usageRatingRetryPage       = 500
	usageRatingRetryBackoff    = time.Minute
	usageRatingExpiryMargin    = 24 * time.Hour
)

// UsageRatingArgs runs asynchronous rating of decoupled raw_usage_events into
// usage_events. When MerchantID is zero it runs the periodic pass across every
// merchant with active metered prices or allowances (respecting IngestMargin
// and RecheckAfter). When MerchantID is set it runs an on-demand pass for that
// merchant, optionally overriding [From, UpTo).
type UsageRatingArgs struct {
	MerchantID uuid.UUID  `json:"merchant_id,omitempty"`
	From       *time.Time `json:"from,omitempty"`
	UpTo       *time.Time `json:"up_to,omitempty"`
}

func (UsageRatingArgs) Kind() string { return KindUsageRating }

// InsertOpts coalesces identical pending/running rating jobs so periodic ticks
// never pile up behind a long catch-up.
func (UsageRatingArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       QueueBilling,
		MaxAttempts: 1,
		UniqueOpts:  river.UniqueOpts{ByArgs: true, ByState: outstanding},
	}
}

// UsageRatingWorker reads unrated ClickHouse raw_usage_events windows per
// (merchant_id, event_type) for merchants with active metered prices or
// allowances, stamps billable events into usage_events via PrepareUsageTx +
// QueueUsage, advances billing.usage_rating_watermarks monotonically,
// dead-letters unresolvable events into billing.usage_rating_failures, and
// retries unresolved failures automatically.
//
// It does not block on external provider ReadOnly posture because usage rating
// is strictly local billing state; it only snoozes/skips when ClickHouse is
// unavailable or when another rating pass already holds the merchant lock.
type UsageRatingWorker struct {
	WorkerDefaults[UsageRatingArgs]
	DB     *db.DB
	Ledger *ledger.Service
	FX     *fx.Rates
	Fair   *usagestreams.FairGate
	Clock  clockwork.Clock
	Log    *slog.Logger
}

func (UsageRatingWorker) Kind() string { return KindUsageRating }

func (w *UsageRatingWorker) Work(ctx context.Context, job *river.Job[UsageRatingArgs]) error {
	if w.DB == nil || w.Ledger == nil {
		return fmt.Errorf("usage rating worker is not wired")
	}
	store := w.DB.EventStore()
	if store == nil {
		return nil
	}
	if errors.Is(store.Availability(), eventstore.ErrUnavailable) {
		if job != nil && job.Args.MerchantID != uuid.Nil {
			return river.JobSnooze(usageRatingUnavailableHold)
		}
		return nil
	}

	if job != nil && job.Args.MerchantID != uuid.Nil {
		_, err := w.RateMerchant(ctx, billing.MerchantID(job.Args.MerchantID), job.Args.From, job.Args.UpTo, true)
		if errors.Is(err, eventstore.ErrUnavailable) {
			return river.JobSnooze(usageRatingUnavailableHold)
		}
		if errors.Is(err, usagestreams.ErrUsageRatingContended) {
			return river.JobSnooze(usageRatingContendedHold)
		}
		return err
	}

	return w.Pass(ctx)
}

// Pass runs one periodic rating sweep across all active merchants with at
// least one live metered price or meter-bound catalog allowance.
func (w *UsageRatingWorker) Pass(ctx context.Context) error {
	if w.DB == nil || w.Ledger == nil {
		return fmt.Errorf("usage rating worker is not wired")
	}
	store := w.DB.EventStore()
	if store == nil {
		return nil
	}
	if errors.Is(store.Availability(), eventstore.ErrUnavailable) {
		return nil
	}

	failed := apperr.NewTally("usage rating")
	var after *uuid.UUID
	for {
		mids, err := w.DB.GenDirectory().ListMerchantsWithActiveUsageRating(ctx, gen.ListMerchantsWithActiveUsageRatingParams{
			AfterMerchantID: after,
			PageLimit:       usageRatingMerchantPage,
		})
		if err != nil {
			return errors.Join(failed.Err(), err)
		}
		for _, mid := range mids {
			_, err := w.RateMerchant(ctx, billing.MerchantID(mid), nil, nil, false)
			if errors.Is(err, eventstore.ErrUnavailable) {
				return failed.Err()
			}
			if errors.Is(err, usagestreams.ErrUsageRatingContended) {
				// Another worker is already rating this merchant; skip this tick.
				continue
			}
			failed.Add(mid.String(), err)
			if ctx.Err() != nil {
				return errors.Join(failed.Err(), ctx.Err())
			}
		}
		if len(mids) < usageRatingMerchantPage {
			return failed.Err()
		}
		last := mids[len(mids)-1]
		after = &last
	}
}

// RateMerchant runs raw usage rating for one merchant, tracking watermarks
// independently per (merchant_id, event_type) and retrying unresolved
// dead-lettered usage_rating_failures within the guaranteed dedup horizon.
//
// When onDemand is false (periodic pass), it mirrors eventstore.RollUp's
// cadence: rating newly settled ingest windows up to ClickHouse ServerNow -
// IngestMargin and rechecking older windows up to ServerNow - RecheckAfter.
//
// When onDemand is true, it immediately rates up to upTo (or ClickHouse
// ServerNow when nil) and advances rated_through_at only up to min(upTo,
// ServerNow - IngestMargin) — and never past an unrated gap when fromOverride
// starts after the existing watermark.
func (w *UsageRatingWorker) RateMerchant(
	ctx context.Context,
	mid billing.MerchantID,
	fromOverride, upToOverride *time.Time,
	onDemand bool,
) (usagestreams.RateWindowResult, error) {
	var total usagestreams.RateWindowResult
	if w.DB == nil || w.Ledger == nil {
		return total, fmt.Errorf("usage rating worker is not wired")
	}
	store := w.DB.EventStore()
	if store == nil {
		return total, nil
	}
	if err := store.Availability(); err != nil {
		return total, err
	}

	clock := timeutil.FirstClock(w.Clock)
	syncer := usagestreams.Syncer{
		DB:     w.DB,
		Ledger: w.Ledger,
		FX:     w.FX,
		Fair:   w.Fair,
		Now:    clock.Now,
	}

	err := w.DB.RunInMerchantScope(ctx, mid, "usage rating", func(ctx context.Context) error {
		ctx = merchant.WithID(ctx, mid)
		eventTypes, err := w.DB.Gen(ctx).ListBillableUsageEventTypes(ctx, mid.UUID())
		if err != nil {
			return err
		}
		if len(eventTypes) == 0 {
			return nil
		}

		chNow, err := store.ServerNow(ctx)
		if err != nil {
			return err
		}
		// Never scan older than usage_events_by_id's guaranteed dedup horizon
		// (RawEventsKept - 24h margin) so expired index parts can never cause
		// double-billing.
		dedupHorizon := max(store.RawEventsKept()-usageRatingExpiryMargin, 24*time.Hour)
		dedupFloor := chNow.Add(-dedupHorizon).UTC()
		normalCutoff := chNow.Add(-eventstore.IngestMargin).UTC()
		recheckCutoff := chNow.Add(-eventstore.RecheckAfter).UTC()

		watermarks, err := w.readWatermarks(ctx, mid.UUID())
		if err != nil {
			return err
		}

		targeted := onDemand || fromOverride != nil || upToOverride != nil

		// Retry previously dead-lettered failures FIRST so newly failed events
		// from this pass's event-type sweeps are never double-attempted within
		// the same RateMerchant call, while fixed customers/catalogs recover
		// cleanly on the next pass (even under a frozen test clock).
		retryRes, err := w.retryFailures(ctx, store, syncer, mid.UUID(), eventTypes, dedupFloor, targeted, clock.Now().UTC())
		if err != nil {
			return err
		}
		total.Scanned += retryRes.Scanned
		total.Rated += retryRes.Rated
		total.Skipped += retryRes.Skipped
		total.Failed += retryRes.Failed

		for _, et := range eventTypes {
			wm, wmExists := watermarks[et]
			res, err := w.rateEventType(ctx, store, syncer, mid.UUID(), et, wm, wmExists, dedupFloor, normalCutoff, recheckCutoff, chNow, fromOverride, upToOverride, targeted, clock.Now().UTC())
			if err != nil {
				return err
			}
			total.Scanned += res.Scanned
			total.Rated += res.Rated
			total.Skipped += res.Skipped
			total.Failed += res.Failed
		}
		return nil
	})
	return total, err
}

func (w *UsageRatingWorker) rateEventType(
	ctx context.Context,
	store *eventstore.Store,
	syncer usagestreams.Syncer,
	merchantID uuid.UUID,
	eventType string,
	wm gen.BillingUsageRatingWatermark,
	wmExists bool,
	dedupFloor, normalCutoff, recheckCutoff, chNow time.Time,
	fromOverride, upToOverride *time.Time,
	targeted bool,
	now time.Time,
) (usagestreams.RateWindowResult, error) {
	var total usagestreams.RateWindowResult
	types := []string{eventType}

	if targeted {
		winTo := chNow
		if upToOverride != nil {
			winTo = upToOverride.UTC()
		}
		var winFrom time.Time
		switch {
		case fromOverride != nil:
			winFrom = fromOverride.UTC()
		case wmExists && wm.RatedThroughAt.After(dedupFloor):
			winFrom = wm.RatedThroughAt.UTC()
		default:
			earliest, err := store.EarliestRawUsageIngestedAt(ctx, types)
			if err != nil {
				return total, err
			}
			if earliest == nil {
				return total, nil
			}
			winFrom = earliest.UTC()
		}
		if winFrom.Before(dedupFloor) {
			winFrom = dedupFloor
		}
		if !winFrom.Before(winTo) {
			return total, nil
		}
		res, err := syncer.RateRawUsageWindow(ctx, merchantID, winFrom, winTo, types)
		if err != nil {
			return total, err
		}
		total = res

		// Only advance rated_through_at when this on-demand window is
		// contiguous with (or begins before/at) the existing watermark — never
		// skip over an unrated gap — and cap at normalCutoff so late async
		// inserts within IngestMargin are still swept by the periodic pass.
		canAdvance := fromOverride == nil || (wmExists && !winFrom.After(wm.RatedThroughAt.UTC()))
		if canAdvance && (wmExists || res.Scanned > 0) {
			advanceRated := normalCutoff
			if winTo.Before(advanceRated) {
				advanceRated = winTo
			}
			advanceRecheck := wm.RecheckedThroughAt
			if !wmExists {
				advanceRecheck = dedupFloor
			}
			if advanceRecheck.After(advanceRated) {
				advanceRecheck = advanceRated
			}
			if err := w.advanceWatermark(ctx, merchantID, eventType, advanceRated, advanceRecheck, now); err != nil {
				return total, err
			}
		}
		return total, nil
	}

	// Periodic pass: normal settled window [ratedFrom, normalCutoff).
	var ratedFrom time.Time
	if wmExists {
		ratedFrom = wm.RatedThroughAt.UTC()
	} else {
		earliest, err := store.EarliestRawUsageIngestedAt(ctx, types)
		if err != nil {
			return total, err
		}
		if earliest == nil {
			// No raw telemetry for this event_type yet: leave watermark unset so
			// unused merchants stay clean and newly priced event types pick up
			// pre-ingested events from their earliest row.
			return total, nil
		}
		ratedFrom = earliest.UTC()
	}
	if ratedFrom.Before(dedupFloor) {
		ratedFrom = dedupFloor
	}

	newRated := wm.RatedThroughAt
	if !wmExists {
		newRated = ratedFrom
	}
	newRechecked := wm.RecheckedThroughAt
	if !wmExists {
		newRechecked = ratedFrom
	}

	if ratedFrom.Before(normalCutoff) {
		res, err := syncer.RateRawUsageWindow(ctx, merchantID, ratedFrom, normalCutoff, types)
		if err != nil {
			return total, err
		}
		total.Scanned += res.Scanned
		total.Rated += res.Rated
		total.Skipped += res.Skipped
		total.Failed += res.Failed
		newRated = normalCutoff
	}

	// Recheck pass: re-scan [recheckFrom, min(recheckCutoff, newRated)) for
	// delayed async inserts within RecheckAfter.
	recheckFrom := newRechecked.UTC()
	if recheckFrom.Before(dedupFloor) {
		recheckFrom = dedupFloor
	}
	recheckTo := recheckCutoff
	if newRated.Before(recheckTo) {
		recheckTo = newRated
	}
	if recheckFrom.Before(recheckTo) {
		res, err := syncer.RateRawUsageWindow(ctx, merchantID, recheckFrom, recheckTo, types)
		if err != nil {
			return total, err
		}
		total.Scanned += res.Scanned
		total.Rated += res.Rated
		total.Skipped += res.Skipped
		total.Failed += res.Failed
		newRechecked = recheckTo
	}

	if wmExists || total.Scanned > 0 || newRated.After(time.Unix(0, 0).UTC()) {
		if err := w.advanceWatermark(ctx, merchantID, eventType, newRated, newRechecked, now); err != nil {
			return total, err
		}
	}
	return total, nil
}

type usageRatingRetryReader interface {
	ReadRawUsageByEventIDs(ctx context.Context, eventIDs []uuid.UUID, since time.Time) ([]eventstore.RawUsageEvent, error)
	StoredUsageEventIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error)
}

type usageRatingRetrySyncer interface {
	ResolveAlreadyRatedFailures(ctx context.Context, merchantID uuid.UUID, eventIDs []uuid.UUID) error
	ExpireUnrateableFailures(ctx context.Context, merchantID uuid.UUID, eventIDs []uuid.UUID) error
	RateRawUsageBatch(ctx context.Context, merchantID uuid.UUID, batch []eventstore.RawUsageEvent) (usagestreams.RateWindowResult, error)
}

func (w *UsageRatingWorker) retryFailures(
	ctx context.Context,
	store *eventstore.Store,
	syncer usagestreams.Syncer,
	merchantID uuid.UUID,
	eventTypes []string,
	dedupFloor time.Time,
	immediate bool,
	now time.Time,
) (usagestreams.RateWindowResult, error) {
	var retryBefore *time.Time
	if !immediate {
		t := now.Add(-usageRatingRetryBackoff).UTC()
		retryBefore = &t
	}
	rows, err := w.DB.Gen(ctx).ListRetryableUsageRatingFailures(ctx, gen.ListRetryableUsageRatingFailuresParams{
		MerchantID:  merchantID,
		EventTypes:  eventTypes,
		RetryBefore: retryBefore,
		PageLimit:   usageRatingRetryPage,
	})
	if err != nil || len(rows) == 0 {
		return usagestreams.RateWindowResult{}, err
	}
	return retryFailureRows(ctx, store, syncer, merchantID, rows, dedupFloor)
}

func retryFailureRows(
	ctx context.Context,
	store usageRatingRetryReader,
	syncer usageRatingRetrySyncer,
	merchantID uuid.UUID,
	rows []gen.ListRetryableUsageRatingFailuresRow,
	dedupFloor time.Time,
) (usagestreams.RateWindowResult, error) {
	var total usagestreams.RateWindowResult
	if len(rows) == 0 {
		return total, nil
	}

	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = r.EventID
	}
	raws, err := store.ReadRawUsageByEventIDs(ctx, ids, dedupFloor)
	if err != nil {
		return total, err
	}
	foundRaw := make(map[uuid.UUID]bool, len(raws))
	for _, r := range raws {
		foundRaw[r.EventID] = true
	}

	// Missing raw rows have either already been rated via another path, or are
	// no longer available within the dedup horizon (aged out or customer erased).
	// ClickHouse read errors return above/below so transient outages never expire
	// unresolved failures.
	var missingRawIDs []uuid.UUID
	for _, id := range ids {
		if !foundRaw[id] {
			missingRawIDs = append(missingRawIDs, id)
		}
	}
	if len(missingRawIDs) > 0 {
		already, err := store.StoredUsageEventIDs(ctx, missingRawIDs)
		if err != nil {
			return total, err
		}
		var resolveIDs, expireIDs []uuid.UUID
		for _, id := range missingRawIDs {
			if already[id] {
				resolveIDs = append(resolveIDs, id)
			} else {
				expireIDs = append(expireIDs, id)
			}
		}
		if len(resolveIDs) > 0 {
			if err := syncer.ResolveAlreadyRatedFailures(ctx, merchantID, resolveIDs); err != nil {
				return total, err
			}
		}
		if len(expireIDs) > 0 {
			if err := syncer.ExpireUnrateableFailures(ctx, merchantID, expireIDs); err != nil {
				return total, err
			}
		}
	}

	if len(raws) == 0 {
		return total, nil
	}
	return syncer.RateRawUsageBatch(ctx, merchantID, raws)
}

func (w *UsageRatingWorker) readWatermarks(ctx context.Context, merchantID uuid.UUID) (map[string]gen.BillingUsageRatingWatermark, error) {
	rows, err := w.DB.Gen(ctx).ListUsageRatingWatermarks(ctx, merchantID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]gen.BillingUsageRatingWatermark, len(rows))
	for _, r := range rows {
		out[r.EventType] = r
	}
	return out, nil
}

func (w *UsageRatingWorker) advanceWatermark(ctx context.Context, merchantID uuid.UUID, eventType string, ratedThrough, recheckedThrough, now time.Time) error {
	return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := gen.New(tx).UpsertUsageRatingWatermark(ctx, gen.UpsertUsageRatingWatermarkParams{
			MerchantID:         merchantID,
			EventType:          eventType,
			RatedThroughAt:     ratedThrough.UTC(),
			RecheckedThroughAt: recheckedThrough.UTC(),
			Now:                now.UTC(),
		})
		return err
	})
}
