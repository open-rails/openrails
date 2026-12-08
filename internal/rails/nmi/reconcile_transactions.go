package nmi

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
)

// ReadNewTransactions streams NMI's transactions changed in [mark - overlap,
// now) page by page and records them, advancing the PSP's transactions
// watermark only once every page in the range has succeeded.
func ReadNewTransactions(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmiint.NMIClient, merchantID, psp uuid.UUID, now time.Time) error {
	ctx = nmiint.Bulk(ctx)
	q := d.Gen(ctx)
	setMark := func(at time.Time, rows *int32) error {
		return q.UpsertPSPTransactionsMark(ctx, gen.UpsertPSPTransactionsMarkParams{MerchantID: merchantID, PspID: psp, WatermarkAt: at, RowsRead: rows})
	}
	mark, marked, err := reconcile.TransactionsMarkOf(ctx, q, merchantID, psp)
	if err != nil {
		return err
	}
	if !marked {
		// Never read: what happens from now is read from now.
		return setMark(now, nil)
	}
	if mark.After(now.Add(reconcile.TransactionsFutureTolerance)) {
		return fmt.Errorf("psp %s has future-dated transactions watermark %s", psp, mark.Format(time.RFC3339))
	}
	from := mark.Add(-reconcile.TransactionsOverlap)
	total, err := streamNMITransactionRange(ctx, d, lc, client, merchantID, psp, from, now, false, now)
	if err != nil {
		return err
	}
	d.Log.InfoContext(ctx, "psp transactions: NMI read", "psp_id", psp, "from", from, "through", now, "transactions", total)
	rows := safecast.MustConvert[int32](min(max(total, 0), math.MaxInt32))
	return setMark(now, &rows)
}

// ReadTransactionsWindow streams NMI's transactions changed in [from, to) page
// by page and records them without moving the daily watermark.
func ReadTransactionsWindow(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmiint.NMIClient, merchantID, psp uuid.UUID, from, to, now time.Time) error {
	ctx = nmiint.Bulk(ctx)
	total, err := streamNMITransactionRange(ctx, d, lc, client, merchantID, psp, from, to, false, now)
	if err != nil {
		return err
	}
	d.Log.InfoContext(ctx, "psp transactions: NMI window read", "psp_id", psp, "from", from, "to", to, "transactions", total)
	return nil
}

// streamNMITransactionRange streams [from, to) in bounded chunks (at most
// nmiHistoryWindow per query), bisecting chunks on splittable XML/timeout/size
// failures while processing every page with O(QueryPageLimit) memory.
func streamNMITransactionRange(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmiint.NMIClient, merchantID, psp uuid.UUID, from, to time.Time, skipRecorded bool, now time.Time) (int, error) {
	from, to = from.UTC().Truncate(time.Second), to.UTC().Truncate(time.Second)
	if !from.Before(to) {
		return 0, nil
	}
	// Seed chronological chunks on a stack (earliest chunk on top).
	var chunks []historySegment
	for end := to; end.After(from); {
		start := maxTime(end.Add(-nmiHistoryWindow), from)
		chunks = append(chunks, historySegment{from: start, to: end})
		end = start
	}
	total, splits := 0, 0
	for len(chunks) > 0 {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		seg := chunks[len(chunks)-1]
		chunks = chunks[:len(chunks)-1]
		stats, recordErr, err := streamNMITransactions(ctx, d, lc, client, merchantID, psp, seg.from, seg.to, skipRecorded, now)
		if err != nil {
			span := seg.to.Sub(seg.from)
			if recordErr == nil && shouldSplitHistoryWindow(ctx, err) && span >= 2*nmiHistoryMinSplitWindow && splits < nmiHistoryMaxSplitsPerRun {
				mid := seg.from.Add(span / 2).Truncate(time.Second)
				if mid.After(seg.from) && mid.Before(seg.to) {
					splits++
					// Push later half first so earlier half [seg.from, mid) pops first.
					chunks = append(chunks,
						historySegment{from: mid, to: seg.to, wasSplit: true},
						historySegment{from: seg.from, to: mid, wasSplit: true},
					)
					continue
				}
			}
			return total, fmt.Errorf("nmi transactions [%s, %s): %w", seg.from.Format(time.RFC3339), seg.to.Format(time.RFC3339), err)
		}
		total += stats.txns
	}
	return total, nil
}
