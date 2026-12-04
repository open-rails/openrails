package ccbill

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/reconcile"
)

// historyDay is one DataLink request: the longest range CCBill answers.
const historyDay = 24 * time.Hour

// historyRunDays bounds the days a test-mode account, which DataLink does not
// pace, reads in one run.
const historyRunDays = 31

// StepHistory reads the PSP's next days of DataLink history back from its
// cursor and applies them. It answers when to read again: zero once the
// history is read back to what waits, or nothing waits.
func StepHistory(ctx context.Context, database *db.DB, merchantID, psp uuid.UUID, dl *ccbillint.DataLinkClient, now time.Time) (time.Duration, error) {
	q := database.Gen(ctx)
	now = now.UTC().Truncate(time.Second)
	if dl.Paced() {
		at, err := q.GetPSPRefreshWatermark(ctx, gen.GetPSPRefreshWatermarkParams{MerchantID: merchantID, PspID: psp})
		switch {
		case err == nil && now.Sub(at) > historyDay:
			return ccbillint.DataLinkInterval, nil // current state first
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return 0, err
		}
	}
	mark := func(domain string) (time.Time, bool, error) {
		at, err := q.GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{MerchantID: merchantID, PspID: psp, EventDomain: domain})
		if errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, false, nil
		}
		return at.UTC(), err == nil, err
	}
	setMark := func(domain string, at time.Time) error {
		return q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{MerchantID: merchantID, PspID: psp, EventDomain: domain, WatermarkAt: at})
	}
	for read := 0; ; read++ {
		floor, err := historyFloor(ctx, q, merchantID, psp)
		if err != nil || floor == nil {
			return 0, err
		}
		cursor, started, err := mark(reconcile.HistoryCursor)
		if err != nil {
			return 0, err
		}
		if !started {
			// The read begins now: DataLink's history is answered to here.
			cursor = now
			if err := setMark(reconcile.HistoryRows, now); err != nil {
				return 0, err
			}
		}
		answered, _, err := mark(reconcile.HistoryRows)
		if err != nil {
			return 0, err
		}
		end := answered.Add(-reconcile.HistoryQuiet) // where DataLink's history ends
		if floor.Before(end) {
			*floor = end
		}
		if !cursor.After(*floor) {
			return 0, nil
		}
		if read == historyRunDays {
			return time.Second, nil
		}
		from := cursor.Add(-historyDay)
		if from.Before(*floor) {
			from = *floor
		}
		rows, err := dl.FetchTransactionExport(ctx, from, cursor, HistoryTypes)
		if wait, paced := ccbillint.PacedFor(err); paced {
			return wait, nil
		}
		if err != nil {
			return 0, fmt.Errorf("ccbill history [%s, %s): %w", from.Format(time.RFC3339), cursor.Format(time.RFC3339), err)
		}
		if err := ApplyHistory(ctx, database, merchantID, psp, rows, now); err != nil {
			return 0, err
		}
		if len(rows) > 0 {
			if err := setMark(reconcile.HistoryRows, from); err != nil {
				return 0, err
			}
		}
		if err := setMark(reconcile.HistoryCursor, from); err != nil {
			return 0, err
		}
		if dl.Paced() {
			return ccbillint.DataLinkInterval, nil
		}
	}
}

// historyFloor is how far back the PSP's history is read while something
// waits: a day before the earliest known start still waiting for its price,
// or, while a start is unknown, no bound but the end of DataLink's history
// (the zero time). Nil when nothing waits.
func historyFloor(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID) (*time.Time, error) {
	unknownStart, err := q.CCBillHistoryWaitsForStart(ctx, gen.CCBillHistoryWaitsForStartParams{MerchantID: merchantID, PspID: psp})
	if err != nil {
		return nil, err
	}
	if unknownStart {
		return &time.Time{}, nil
	}
	earliest, err := q.CCBillHistoryFloor(ctx, gen.CCBillHistoryFloorParams{MerchantID: merchantID, PspID: psp})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	floor := earliest.UTC().Add(-historyDay).Truncate(time.Second)
	return &floor, nil
}
