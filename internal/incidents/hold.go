package incidents

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/open-rails/openrails/internal/jobargs"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// releaseBatch bounds one release statement and the wakes it inserts.
const releaseBatch = 500

// DefaultDrainRatePerMin is the default per-merchant bulk wave drain rate
// when a holding incident closes: 30 actions/minute = 1 every 2 seconds.
const DefaultDrainRatePerMin = 30

// DefaultDrainInterval is the base slot spacing between released actions for
// one merchant during a bulk wave drain.
const DefaultDrainInterval = time.Minute / DefaultDrainRatePerMin

var drainIntervalNs atomic.Int64

func init() {
	drainIntervalNs.Store(int64(DefaultDrainInterval))
}

// DrainInterval returns the configured base spacing between bulk-released
// actions for one merchant.
func DrainInterval() time.Duration {
	return time.Duration(drainIntervalNs.Load())
}

// SetDrainInterval overrides the bulk wave drain spacing (0 disables wave
// pacing) and returns a restore callback.
func SetDrainInterval(d time.Duration) func() {
	if d < 0 {
		d = 0
	}
	prev := drainIntervalNs.Swap(int64(d))
	return func() { drainIntervalNs.Store(prev) }
}

// WaveDelay returns the paced release delay for the index-th action of one
// merchant in a bulk hold release: index 0 runs immediately, and subsequent
// slots are spaced by interval with deterministic ±20% FNV-1a jitter keyed on
// actionID to prevent thundering herds across replicas and merchants.
func WaveDelay(index int, actionID uuid.UUID, interval time.Duration) time.Duration {
	if index <= 0 || interval <= 0 {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write(actionID[:])
	// Map uniformly into [-2000, +2000] basis points = [-20%, +20%] of interval.
	bps := int64(h.Sum64()%4001) - 2000
	jitter := (interval * time.Duration(bps)) / 10000
	delay := time.Duration(index)*interval + jitter
	if delay < 0 {
		return 0
	}
	return delay
}

// release wakes the work a holding incident held, in the transaction that
// closed it: its actions are unblocked in creation order and paced per
// merchant at DrainInterval() with ±20% jitter so releasing a held book drains
// smoothly without a thundering herd; its PSP reads are due now with their
// PSPs' jobs woken. A process with no River producer leaves their wakes to the
// overdue scan.
func release(ctx context.Context, q *gen.Queries, id uuid.UUID) error {
	interval := DrainInterval()
	merchantIdx := map[uuid.UUID]int{}
	for {
		rows, err := q.ReleaseHeldOperations(ctx, gen.ReleaseHeldOperationsParams{IncidentID: id, RowLimit: releaseBatch})
		if err != nil {
			return fmt.Errorf("release incident %s: %w", id, err)
		}
		// uuidv7: id order is creation order.
		slices.SortFunc(rows, func(a, b gen.ReleaseHeldOperationsRow) int {
			if c := strings.Compare(a.MerchantID.String(), b.MerchantID.String()); c != 0 {
				return c
			}
			return strings.Compare(a.ID.String(), b.ID.String())
		})
		jobs := make([]river.InsertManyParams, 0, len(rows))
		for _, r := range rows {
			idx := merchantIdx[r.MerchantID]
			merchantIdx[r.MerchantID] = idx + 1
			// Pace drain via River ScheduledAt on wall clock (released_at + offset)
			// while keeping actions.next_attempt_at on business clock (LEAST with
			// now() in ReleaseHeldOperations) so frozen-clock tests never stall.
			// Pin idx=0 to r.ReleasedAt too (not zero) so idx=0 stays <= idx>=1
			// even when River's clock is ahead of Postgres now().
			var scheduledAt time.Time
			if !r.ReleasedAt.IsZero() {
				scheduledAt = r.ReleasedAt.UTC().Add(WaveDelay(idx, r.ID, interval))
			}
			jobs = append(jobs, river.InsertManyParams{
				Args:       jobargs.ProviderOperationArgs{MerchantID: r.MerchantID, IntentID: r.ID, Released: true},
				InsertOpts: jobargs.ProviderOperationOpts(scheduledAt),
			})
		}
		if _, err := db.InsertManyRiverJobsWith(ctx, q, jobs); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
			return fmt.Errorf("release incident %s: wake its operations: %w", id, err)
		}
		if len(rows) < releaseBatch {
			break
		}
	}
	reads, err := q.ReleaseHeldReads(ctx, id)
	if err != nil {
		return fmt.Errorf("release incident %s: reads: %w", id, err)
	}
	for _, r := range reads {
		if err := jobargs.WakePSPReads(ctx, q, r.MerchantID, r.PspID); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
			return fmt.Errorf("release incident %s: wake the reads of %s: %w", id, r.PspID, err)
		}
	}
	return nil
}

// Waiting is what waits on a holding incident: operations by type, and PSP
// reads.
type Waiting struct {
	Operations int64            `json:"operations"`
	ByType     map[string]int64 `json:"by_type"`
	Reads      int64            `json:"reads"`
}

// Held counts what waits on the holding incident id.
func Held(ctx context.Context, q *gen.Queries, id uuid.UUID) (Waiting, error) {
	rows, err := q.CountHeldOperations(ctx, id)
	if err != nil {
		return Waiting{}, fmt.Errorf("count what waits on incident %s: %w", id, err)
	}
	out := Waiting{ByType: map[string]int64{}}
	for _, r := range rows {
		out.Operations += r.Operations
		out.ByType[r.IntentType] = r.Operations
	}
	if out.Reads, err = q.CountHeldReads(ctx, id); err != nil {
		return Waiting{}, fmt.Errorf("count the reads waiting on incident %s: %w", id, err)
	}
	return out, nil
}
