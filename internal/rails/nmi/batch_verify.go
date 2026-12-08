package nmi

import (
	"context"
	"errors"
	"strings"
	"time"

	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/rails"
)

var _ rails.UnknownBatchReader = (*Rail)(nil)

const (
	nmiUnknownBatchMaxSpan   = 24 * time.Hour
	nmiUnknownBatchSkewSlack = 5 * time.Minute
	nmiUnknownBatchMaxPages  = 10
)

var errNMIBatchPageCap = errors.New("nmi unknown batch page cap reached")

// PrefetchUnknownBatch reads NMI transactions in one bounded window query and
// NMI recurring schedules in one batched recurring report for a PSP's due
// unknown_needs_verify actions, replacing N per-operation polls.
func (r *Rail) PrefetchUnknownBatch(ctx context.Context, target rails.PSPTarget, items []rails.UnknownBatchItem, now time.Time) context.Context {
	cutoff := now.Add(-nmiUnknownBatchMaxSpan)
	var orderItems []rails.UnknownBatchItem
	var scheduleIDs []string
	seenSchedules := map[string]bool{}
	for _, it := range items {
		if ord := strings.TrimSpace(it.OrderReference); ord != "" && !it.Since.IsZero() && !it.Since.Before(cutoff) {
			it.OrderReference = ord
			orderItems = append(orderItems, it)
		}
		if sid := strings.TrimSpace(it.ScheduleID); sid != "" && !seenSchedules[sid] {
			seenSchedules[sid] = true
			scheduleIDs = append(scheduleIDs, sid)
		}
	}
	if len(orderItems) < 2 && len(scheduleIDs) < 2 {
		return ctx
	}
	client, err := r.receiptClient(ctx, target)
	if err != nil {
		return ctx
	}
	batch := &nmiint.OrderBatch{
		MerchantID: target.MerchantID.UUID(),
		PSPID:      target.ID,
	}
	if len(orderItems) >= 2 {
		prefetchNMIOrders(ctx, client, orderItems, batch)
	}
	if len(scheduleIDs) >= 2 {
		prefetchNMISchedules(ctx, client, scheduleIDs, batch)
	}
	return nmiint.WithOrderBatch(ctx, batch)
}

func prefetchNMIOrders(ctx context.Context, client *nmiint.NMIClient, items []rails.UnknownBatchItem, batch *nmiint.OrderBatch) {
	var earliest time.Time
	batch.Orders = make(map[string]bool, len(items))
	for _, it := range items {
		batch.Orders[it.OrderReference] = true
		if earliest.IsZero() || it.Since.Before(earliest) {
			earliest = it.Since
		}
	}
	from := earliest.Add(-nmiUnknownBatchSkewSlack).UTC().Truncate(time.Second)
	filter := nmiint.QueryFilter{StartDate: from.Format(nmiint.QueryTimeFormat)}
	batch.ByOrderID = map[string][]nmiint.QueryTransaction{}
	seenTxn := map[string]map[string]bool{}
	pages := 0
	truncated := false
	err := client.PageTransactions(nmiint.Bulk(ctx), filter, time.Time{}, func(page []nmiint.QueryTransaction) error {
		pages++
		if pages > nmiUnknownBatchMaxPages {
			truncated = true
			return errNMIBatchPageCap
		}
		for _, txn := range page {
			ord := strings.TrimSpace(txn.OrderID)
			if ord == "" || !batch.Orders[ord] {
				continue
			}
			tid := strings.TrimSpace(txn.TransactionID)
			if tid != "" {
				if seenTxn[ord] == nil {
					seenTxn[ord] = map[string]bool{}
				}
				if seenTxn[ord][tid] {
					continue
				}
				seenTxn[ord][tid] = true
			}
			batch.ByOrderID[ord] = append(batch.ByOrderID[ord], txn)
		}
		return nil
	})
	if err != nil && !errors.Is(err, errNMIBatchPageCap) {
		batch.Err = err
		return
	}
	if truncated {
		return
	}
	batch.AllowEmpty = make(map[string]bool, len(items))
	for _, it := range items {
		if it.AllowEmptyFromBatch {
			batch.AllowEmpty[it.OrderReference] = true
		}
	}
}

func prefetchNMISchedules(ctx context.Context, client *nmiint.NMIClient, ids []string, batch *nmiint.OrderBatch) {
	batch.ScheduleIDs = make(map[string]bool, len(ids))
	for _, id := range ids {
		batch.ScheduleIDs[id] = true
	}
	batch.Schedules = make(map[string]bool, len(ids))
	for start := 0; start < len(ids); start += nmiint.MaxQueryIDs {
		chunk := ids[start:min(start+nmiint.MaxQueryIDs, len(ids))]
		records, err := client.ReadSchedules(nmiint.Bulk(ctx), chunk)
		if err != nil {
			batch.SchedulesErr = err
			return
		}
		for id := range records {
			batch.Schedules[id] = true
		}
	}
}
