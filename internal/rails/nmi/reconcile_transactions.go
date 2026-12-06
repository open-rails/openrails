package nmi

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
)

// ReadNMINewTransactions reads NMI's transactions changed in [mark - overlap,
// now) and records them, advancing the PSP's transactions watermark once all
// are recorded.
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
	from := mark.Add(-reconcile.TransactionsOverlap)
	filter := nmiint.QueryFilter{StartDate: from.Format(nmiint.QueryTimeFormat), EndDate: now.Add(-time.Second).Format(nmiint.QueryTimeFormat)}
	var txns []nmiint.QueryTransaction
	if err := client.PageTransactions(ctx, filter, time.Time{}, func(page []nmiint.QueryTransaction) error {
		txns = append(txns, page...)
		return nil
	}); err != nil {
		return fmt.Errorf("nmi transactions [%s, %s): %w", from.Format(time.RFC3339), now.Format(time.RFC3339), err)
	}
	if err := recordNMIHistory(ctx, d, lc, client, merchantID, psp, txns, false, now); err != nil {
		return err
	}
	d.Log.InfoContext(ctx, "psp transactions: NMI read", "psp_id", psp, "from", from, "through", now, "transactions", len(txns))
	rows := int32(min(len(txns), math.MaxInt32))
	return setMark(now, &rows)
}

// ReadNMITransactionsWindow reads NMI's transactions changed in [from, to) and
// records them without moving the daily watermark.
func ReadTransactionsWindow(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmiint.NMIClient, merchantID, psp uuid.UUID, from, to, now time.Time) error {
	ctx = nmiint.Bulk(ctx)
	filter := nmiint.QueryFilter{StartDate: from.Format(nmiint.QueryTimeFormat), EndDate: to.Add(-time.Second).Format(nmiint.QueryTimeFormat)}
	var txns []nmiint.QueryTransaction
	if err := client.PageTransactions(ctx, filter, time.Time{}, func(page []nmiint.QueryTransaction) error {
		txns = append(txns, page...)
		return nil
	}); err != nil {
		return fmt.Errorf("nmi transactions [%s, %s): %w", from.Format(time.RFC3339), to.Format(time.RFC3339), err)
	}
	if err := recordNMIHistory(ctx, d, lc, client, merchantID, psp, txns, false, now); err != nil {
		return err
	}
	d.Log.InfoContext(ctx, "psp transactions: NMI window read", "psp_id", psp, "from", from, "to", to, "transactions", len(txns))
	return nil
}
