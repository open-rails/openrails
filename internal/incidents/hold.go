package incidents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents/wake"
	"github.com/open-rails/openrails/internal/pspreads"
)

// releaseBatch bounds one release statement and the wakes it inserts.
const releaseBatch = 500

// release wakes the work a holding incident held, in the transaction that
// closed it: its operations are due now, each with its wake, in the order
// they were created, and its PSP reads due now with their PSPs' jobs woken.
// A process with no River producer leaves their wakes to the overdue scan.
func release(ctx context.Context, q *gen.Queries, id uuid.UUID) error {
	opts := wake.Opts(time.Time{})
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
			jobs = append(jobs, river.InsertManyParams{Args: wake.Args{MerchantID: r.MerchantID, IntentID: r.ID, Released: true}, InsertOpts: opts})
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
		if err := pspreads.Wake(ctx, q, r.MerchantID, r.PspID); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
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
