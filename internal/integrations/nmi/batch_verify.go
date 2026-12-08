package nmi

import (
	"context"
	"slices"
	"strings"

	"github.com/google/uuid"
)

type orderBatchContextKey struct{}

// OrderBatch holds prefetched NMI Query API read results for one merchant PSP's
// unknown-outcome verification batch. Only pure OrderID lookups matching the
// batch's exact (MerchantID, PSPID) read from it; a missing order falls back to
// an exact order_id query unless explicitly marked in AllowEmpty.
type OrderBatch struct {
	MerchantID uuid.UUID
	PSPID      uuid.UUID

	ByOrderID  map[string][]QueryTransaction
	AllowEmpty map[string]bool
	Orders     map[string]bool
	Err        error

	Schedules    map[string]bool
	ScheduleIDs  map[string]bool
	SchedulesErr error
}

// WithOrderBatch attaches a prefetched NMI batch read to ctx.
func WithOrderBatch(ctx context.Context, batch *OrderBatch) context.Context {
	if batch == nil || batch.MerchantID == uuid.Nil || batch.PSPID == uuid.Nil {
		return ctx
	}
	return context.WithValue(ctx, orderBatchContextKey{}, batch)
}

// OrderBatchFrom returns the prefetched batch when it matches merchantID and pspID.
func OrderBatchFrom(ctx context.Context, merchantID, pspID uuid.UUID) *OrderBatch {
	if merchantID == uuid.Nil || pspID == uuid.Nil {
		return nil
	}
	batch, _ := ctx.Value(orderBatchContextKey{}).(*OrderBatch)
	if batch == nil || batch.MerchantID != merchantID || batch.PSPID != pspID {
		return nil
	}
	return batch
}

// LookupOrder answers a pure order_id query from the prefetched batch.
// ok=false means the caller must fall back to a live order_id query.
func (b *OrderBatch) LookupOrder(orderID string) ([]QueryTransaction, bool, error) {
	if b == nil {
		return nil, false, nil
	}
	orderID = strings.TrimSpace(orderID)
	if orderID == "" {
		return nil, false, nil
	}
	if txns := b.ByOrderID[orderID]; len(txns) > 0 {
		return slices.Clone(txns), true, nil
	}
	if b.Err != nil && b.Orders[orderID] {
		return nil, true, b.Err
	}
	if b.AllowEmpty[orderID] {
		return nil, true, nil
	}
	return nil, false, nil
}

// SchedulePresent reports whether ReadSchedules confirmed railSubscriptionID live.
func (b *OrderBatch) SchedulePresent(railSubscriptionID string) bool {
	if b == nil {
		return false
	}
	return b.Schedules[strings.TrimSpace(railSubscriptionID)]
}

// ScheduleErr returns the batch ReadSchedules error when railSubscriptionID was
// part of the failed schedule batch read.
func (b *OrderBatch) ScheduleErr(railSubscriptionID string) error {
	if b == nil || b.SchedulesErr == nil {
		return nil
	}
	if b.ScheduleIDs[strings.TrimSpace(railSubscriptionID)] {
		return b.SchedulesErr
	}
	return nil
}

func (c *NMIClient) batchOrderReport(ctx context.Context, filter QueryFilter) (TransactionReport, bool, error) {
	if !isPureOrderLookup(filter) {
		return TransactionReport{}, false, nil
	}
	owner, account := c.AccountIdentity()
	batch := OrderBatchFrom(ctx, owner, account)
	if batch == nil {
		return TransactionReport{}, false, nil
	}
	txns, ok, err := batch.LookupOrder(filter.OrderID)
	if !ok {
		return TransactionReport{}, false, nil
	}
	if err != nil {
		return TransactionReport{}, true, err
	}
	return TransactionReport{Transactions: txns}, true, nil
}

func isPureOrderLookup(f QueryFilter) bool {
	return strings.TrimSpace(f.OrderID) != "" &&
		f.StartDate == "" &&
		f.EndDate == "" &&
		f.Condition == "" &&
		f.ActionType == "" &&
		f.SubscriptionID == "" &&
		f.OrderDescription == "" &&
		f.CustomerVaultID == "" &&
		f.TransactionID == "" &&
		f.PageNumber == 0
}
