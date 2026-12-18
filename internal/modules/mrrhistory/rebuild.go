package mrrhistory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// ErrNoTransaction refuses MRR writes outside the transaction of the change
// that caused them.
var ErrNoTransaction = errors.New("mrr: projection rebuilds run inside the transaction of the change")

// TxPool is the minimal pool interface needed by RebuildMerchantMRR.
type TxPool interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

const rebuildChunkSize = 500

type deferredKey struct{}

type deferredCollector struct {
	mu        sync.Mutex
	customers map[uuid.UUID]struct{}
}

// WithDeferredRebuild attaches a per-batch dirty customer collector to ctx.
// While active, RebuildCustomerMRR records the customer ID instead of running
// immediately; calling the returned flush function rebuilds all collected
// customers once in a single sorted batch inside q's transaction.
func WithDeferredRebuild(ctx context.Context) (context.Context, func(context.Context, *gen.Queries, uuid.UUID) error) {
	if existing, ok := ctx.Value(deferredKey{}).(*deferredCollector); ok && existing != nil {
		return ctx, func(context.Context, *gen.Queries, uuid.UUID) error { return nil }
	}
	c := &deferredCollector{customers: map[uuid.UUID]struct{}{}}
	dctx := context.WithValue(ctx, deferredKey{}, c)
	flush := func(fctx context.Context, q *gen.Queries, merchantID uuid.UUID) error {
		c.mu.Lock()
		ids := make([]uuid.UUID, 0, len(c.customers))
		for id := range c.customers {
			ids = append(ids, id)
		}
		clear(c.customers)
		c.mu.Unlock()
		if len(ids) == 0 {
			return nil
		}
		return RebuildCustomersMRR(fctx, q, merchantID, ids)
	}
	return dctx, flush
}

func deferCustomer(ctx context.Context, customerID uuid.UUID) bool {
	c, ok := ctx.Value(deferredKey{}).(*deferredCollector)
	if !ok || c == nil {
		return false
	}
	c.mu.Lock()
	c.customers[customerID] = struct{}{}
	c.mu.Unlock()
	return true
}

// RebuildCustomerMRR rebuilds one customer's MRR projection tables inside q's
// transaction (or defers it to the batch flush when WithDeferredRebuild is
// active on ctx).
func RebuildCustomerMRR(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID) error {
	if deferCustomer(ctx, customerID) {
		return nil
	}
	return RebuildCustomersMRR(ctx, q, merchantID, []uuid.UUID{customerID})
}

// RebuildCustomersMRR atomically derives and replaces billing.mrr_movements and
// billing.mrr_movement_lines for customerIDs inside q's transaction.
func RebuildCustomersMRR(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customerIDs []uuid.UUID) error {
	ids := sortedUnique(customerIDs)
	if len(ids) == 0 {
		return nil
	}
	if _, ok := q.DBTX().(pgx.Tx); !ok {
		return ErrNoTransaction
	}

	if err := q.LockMRRHistoryCoverageShared(ctx, merchantID); err != nil {
		return fmt.Errorf("mrr: lock history coverage: %w", err)
	}

	// Acquire per-customer advisory transaction locks in sorted UUID order
	// (deadlock-free) so concurrent writes to subscriptions of the same
	// customer serialize cleanly.
	for _, cid := range ids {
		if err := q.AcquireMRRCustomerLock(ctx, gen.AcquireMRRCustomerLockParams{
			MerchantID: merchantID.String(),
			CustomerID: cid.String(),
		}); err != nil {
			return fmt.Errorf("mrr: lock customer %s: %w", cid, err)
		}
	}

	// Load primary truth for all customers in 6 set-based queries.
	pspRows, err := q.ListMerchantPSPLiveFlags(ctx, merchantID)
	if err != nil {
		return fmt.Errorf("mrr: read psp live flags: %w", err)
	}
	pspLive := make(map[uuid.UUID]bool, len(pspRows))
	merchantHasLivePSP := false
	for _, p := range pspRows {
		pspLive[p.ID] = p.Live
		if p.Live {
			merchantHasLivePSP = true
		}
	}

	subs, err := q.ListCustomerSubscriptionsForMRR(ctx, gen.ListCustomerSubscriptionsForMRRParams{
		MerchantID:  merchantID,
		CustomerIds: ids,
	})
	if err != nil {
		return fmt.Errorf("mrr: read subscriptions: %w", err)
	}

	var allMovs []Movement
	var allLines []MovementLine

	if len(subs) > 0 {
		subIDs := make([]uuid.UUID, 0, len(subs))
		subsByCust := make(map[uuid.UUID][]gen.BillingSubscription, len(ids))
		pspIDSet := map[uuid.UUID]bool{}
		priceIDSet := map[uuid.UUID]bool{}
		for i := range subs {
			s := &subs[i]
			subIDs = append(subIDs, s.ID)
			subsByCust[s.CustomerID] = append(subsByCust[s.CustomerID], *s)
			pspIDSet[s.PspID] = true
			if s.PriceID != nil {
				priceIDSet[*s.PriceID] = true
			}
		}

		items, err := q.ListCustomerSubscriptionItemsForMRR(ctx, gen.ListCustomerSubscriptionItemsForMRRParams{
			MerchantID:  merchantID,
			CustomerIds: ids,
		})
		if err != nil {
			return fmt.Errorf("mrr: read subscription items: %w", err)
		}
		itemsBySub := make(map[uuid.UUID][]gen.BillingSubscriptionItem, len(subIDs))
		for i := range items {
			it := items[i]
			itemsBySub[it.SubscriptionID] = append(itemsBySub[it.SubscriptionID], it)
			if it.PriceID != nil {
				priceIDSet[*it.PriceID] = true
			}
		}

		changeRows, err := q.ListSubscriptionChangesForMRR(ctx, gen.ListSubscriptionChangesForMRRParams{
			MerchantID:      merchantID,
			SubscriptionIds: subIDs,
		})
		if err != nil {
			return fmt.Errorf("mrr: read subscription changes: %w", err)
		}
		changesBySub := make(map[uuid.UUID][]SubChange, len(subIDs))
		for _, r := range changeRows {
			txXid, _ := strconv.ParseUint(r.TxXid, 10, 64)
			changesBySub[r.SubscriptionID] = append(changesBySub[r.SubscriptionID], SubChange{
				ID:                 r.ID,
				SubscriptionID:     r.SubscriptionID,
				OccurredAt:         r.OccurredAt,
				Kind:               r.Kind,
				Decision:           r.Decision,
				FromStatus:         r.FromStatus,
				ToStatus:           r.ToStatus,
				FromPriceID:        r.FromPriceID,
				ToPriceID:          r.ToPriceID,
				FromQuantity:       r.FromQuantity,
				ToQuantity:         r.ToQuantity,
				EndReason:          r.EndReason,
				CancelAction:       r.CancelAction,
				ToCanceledAt:       r.ToCanceledAt,
				ToEndedAt:          r.ToEndedAt,
				SubscriptionItemID: r.SubscriptionItemID,
				TxXid:              txXid,
			})
			if r.FromPriceID != nil {
				priceIDSet[*r.FromPriceID] = true
			}
			if r.ToPriceID != nil {
				priceIDSet[*r.ToPriceID] = true
			}
		}

		billRows, err := q.ListPaidSubscriptionBills(ctx, gen.ListPaidSubscriptionBillsParams{
			MerchantID:      merchantID,
			SubscriptionIds: subIDs,
		})
		if err != nil {
			return fmt.Errorf("mrr: read paid bills: %w", err)
		}
		for _, b := range billRows {
			priceIDSet[b.PriceID] = true
		}

		termsBySub, err := loadVersions(ctx, q, merchantID, subIDs)
		if err != nil {
			return err
		}
		for _, vs := range termsBySub {
			for _, v := range vs {
				priceIDSet[v.price] = true
			}
		}

		prices, err := loadPrices(ctx, q, merchantID, sortedKeys(priceIDSet))
		if err != nil {
			return err
		}

		billsBySub := make(map[uuid.UUID][]PaidBill, len(subIDs))
		for _, b := range billRows {
			p := prices[b.PriceID]
			if p == nil {
				continue
			}
			qty := int32(1)
			if b.Quantity != nil && *b.Quantity > 0 {
				qty = *b.Quantity
			}
			billsBySub[b.SubscriptionID] = append(billsBySub[b.SubscriptionID], PaidBill{
				SubscriptionID: b.SubscriptionID,
				InvoiceID:      b.ID,
				PeriodStartsAt: b.PeriodStartsAt,
				PeriodEndsAt:   b.PeriodEndsAt,
				PriceID:        b.PriceID,
				Quantity:       qty,
				MRR:            LineMRR(b.Amount, qty, b.BillingIntervalMonths, b.BillingIntervalHours, p),
			})
		}

		var nmiSubs []uuid.UUID
		for _, s := range subs {
			if s.CollectionPolicy == string(models.CollectionPolicyNMISchedule) && len(billsBySub[s.ID]) > 0 {
				nmiSubs = append(nmiSubs, s.ID)
			}
		}
		declinesBySub := make(map[uuid.UUID][]time.Time)
		if len(nmiSubs) > 0 {
			declines, err := q.ListNMIRebillDeclinesForMRR(ctx, gen.ListNMIRebillDeclinesForMRRParams{
				MerchantID: merchantID, SubscriptionIds: nmiSubs,
			})
			if err != nil {
				return fmt.Errorf("mrr: read NMI rebill declines: %w", err)
			}
			for _, decline := range declines {
				declinesBySub[decline.SubscriptionID] = append(declinesBySub[decline.SubscriptionID], decline.AttemptedAt)
			}
		}

		priorRows, err := q.ListPriorPaidSubscriptionsForCustomers(ctx, gen.ListPriorPaidSubscriptionsForCustomersParams{
			MerchantID:  merchantID,
			CustomerIds: ids,
		})
		if err != nil {
			return fmt.Errorf("mrr: read prior paid subscriptions: %w", err)
		}
		priorByCust := make(map[uuid.UUID][]PriorPaidSub, len(ids))
		for _, p := range priorRows {
			priorByCust[p.CustomerID] = append(priorByCust[p.CustomerID], PriorPaidSub{
				SubscriptionID: p.SubscriptionID,
				StartedAt:      p.StartedAt,
			})
		}

		markRows, err := q.ListPSPHistoryMarks(ctx, gen.ListPSPHistoryMarksParams{
			MerchantID: merchantID,
			PspIds:     sortedKeys(pspIDSet),
		})
		if err != nil {
			return fmt.Errorf("mrr: read history watermarks: %w", err)
		}
		historyMarks := make(map[uuid.UUID]*time.Time, len(markRows))
		for _, m := range markRows {
			t := m.WatermarkAt.UTC()
			historyMarks[m.PspID] = &t
		}

		for _, cid := range ids {
			custSubs := subsByCust[cid]
			if len(custSubs) == 0 {
				continue
			}
			proj := DeriveCustomerMRR(CustomerMRRInput{
				MerchantID:         merchantID,
				CustomerID:         cid,
				MerchantHasLivePSP: merchantHasLivePSP,
				PSPLive:            pspLive,
				Subscriptions:      custSubs,
				ItemsBySub:         itemsBySub,
				ChangesBySub:       changesBySub,
				BillsBySub:         billsBySub,
				NMIDeclinesBySub:   declinesBySub,
				TermsBySub:         termsBySub,
				Prices:             prices,
				HistoryMarks:       historyMarks,
				PriorPaid:          priorByCust[cid],
			})
			allMovs = append(allMovs, proj.Movements...)
			allLines = append(allLines, proj.MovementLines...)
		}
	}

	if err := q.DeleteMRRMovementLinesByCustomers(ctx, gen.DeleteMRRMovementLinesByCustomersParams{
		MerchantID:  merchantID,
		CustomerIds: ids,
	}); err != nil {
		return fmt.Errorf("mrr: delete movement lines: %w", err)
	}
	if err := q.DeleteMRRMovementsByCustomers(ctx, gen.DeleteMRRMovementsByCustomersParams{
		MerchantID:  merchantID,
		CustomerIds: ids,
	}); err != nil {
		return fmt.Errorf("mrr: delete movements: %w", err)
	}

	if len(allMovs) > 0 {
		body, err := json.Marshal(allMovs)
		if err != nil {
			return fmt.Errorf("mrr: marshal movements: %w", err)
		}
		if err := q.InsertMRRMovements(ctx, gen.InsertMRRMovementsParams{
			MerchantID: merchantID,
			Rows:       body,
		}); err != nil {
			return fmt.Errorf("mrr: insert movements: %w", err)
		}
	}
	if len(allLines) > 0 {
		body, err := json.Marshal(allLines)
		if err != nil {
			return fmt.Errorf("mrr: marshal movement lines: %w", err)
		}
		if err := q.InsertMRRMovementLines(ctx, gen.InsertMRRMovementLinesParams{
			MerchantID: merchantID,
			Rows:       body,
		}); err != nil {
			return fmt.Errorf("mrr: insert movement lines: %w", err)
		}
	}
	return nil
}

// RebuildSubscriptionsMRR resolves the distinct customers owning subscriptionIDs,
// rebuilds their MRR projection tables, and keeps price_mismatch incidents in
// sync at asOf inside q's transaction.
func RebuildSubscriptionsMRR(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, subscriptionIDs []uuid.UUID, asOf time.Time) error {
	ids := sortedUnique(subscriptionIDs)
	if len(ids) == 0 {
		return nil
	}
	if _, ok := q.DBTX().(pgx.Tx); !ok {
		return ErrNoTransaction
	}
	asOf = truncate(asOf)
	subs, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{
		MerchantID: merchantID,
		Ids:        ids,
	})
	if err != nil {
		return fmt.Errorf("mrr history: lock subscriptions: %w", err)
	}
	customerIDs := make([]uuid.UUID, 0, len(subs))
	for i := range subs {
		customerIDs = append(customerIDs, subs[i].CustomerID)
	}
	if err := RebuildCustomersMRR(ctx, q, merchantID, customerIDs); err != nil {
		return fmt.Errorf("mrr history: %w", err)
	}
	if err := syncMismatches(ctx, q, merchantID, subs, asOf); err != nil {
		return fmt.Errorf("mrr history: price mismatch: %w", err)
	}
	return nil
}

// RebuildTestPSPCustomersMRR rebuilds MRR projections for all customers holding
// subscriptions or projected MRR lines on non-live PSPs (called when a merchant
// registers a live PSP so test-PSP MRR leaves the projection atomically).
func RebuildTestPSPCustomersMRR(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) error {
	customerIDs, err := q.ListTestPSPCustomerIDs(ctx, merchantID)
	if err != nil {
		return fmt.Errorf("mrr: list test psp customers: %w", err)
	}
	return RebuildCustomersMRR(ctx, q, merchantID, customerIDs)
}

// RebuildMerchantMRR keyset-paginates every customer of merchantID in chunks of
// 500 and rebuilds billing.mrr_movements and billing.mrr_movement_lines from
// primary truth, returning the number of customers rebuilt.
func RebuildMerchantMRR(ctx context.Context, pool TxPool, merchantID uuid.UUID) (int, error) {
	var cursor *uuid.UUID
	total := 0
	for {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return total, fmt.Errorf("mrr: begin rebuild chunk: %w", err)
		}
		q := gen.New(tx)
		page, err := q.ListMRRRebuildCustomerPage(ctx, gen.ListMRRRebuildCustomerPageParams{
			MerchantID:      merchantID,
			AfterCustomerID: cursor,
			PageLimit:       rebuildChunkSize,
		})
		if err != nil {
			_ = tx.Rollback(ctx)
			return total, fmt.Errorf("mrr: list rebuild customers: %w", err)
		}
		if len(page) == 0 {
			_ = tx.Rollback(ctx)
			return total, nil
		}
		if err := RebuildCustomersMRR(ctx, q, merchantID, page); err != nil {
			_ = tx.Rollback(ctx)
			return total, err
		}
		if err := tx.Commit(ctx); err != nil {
			return total, fmt.Errorf("mrr: commit rebuild chunk: %w", err)
		}
		total += len(page)
		last := page[len(page)-1]
		cursor = &last
		if len(page) < rebuildChunkSize {
			return total, nil
		}
	}
}

// RebuildMerchantMRRInTx rebuilds all customers of merchantID inside an existing
// transaction (for example, at the end of a merchant archive restore).
func RebuildMerchantMRRInTx(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) (int, error) {
	var cursor *uuid.UUID
	total := 0
	for {
		page, err := q.ListMRRRebuildCustomerPage(ctx, gen.ListMRRRebuildCustomerPageParams{
			MerchantID:      merchantID,
			AfterCustomerID: cursor,
			PageLimit:       rebuildChunkSize,
		})
		if err != nil {
			return total, fmt.Errorf("mrr: list rebuild customers: %w", err)
		}
		if len(page) == 0 {
			return total, nil
		}
		if err := RebuildCustomersMRR(ctx, q, merchantID, page); err != nil {
			return total, err
		}
		total += len(page)
		last := page[len(page)-1]
		cursor = &last
		if len(page) < rebuildChunkSize {
			return total, nil
		}
	}
}

// RecordUnverifiedRisk enters or exits the 'unverified' risk case in
// billing.subscription_changes for subscriptions whose provider read parked as
// inconclusive (enter=true) or settled conclusively (enter=false). A
// subscription already carrying a status risk reason (past_due /
// needs_payment_method) keeps it; ended, period-end canceled, or deleted rows
// are skipped.
func RecordUnverifiedRisk(ctx context.Context, q *gen.Queries, merchant uuid.UUID, ids []uuid.UUID, enter bool, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	if _, ok := q.DBTX().(pgx.Tx); !ok {
		return ErrNoTransaction
	}
	subs, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{
		MerchantID: merchant,
		Ids:        sortedUnique(ids),
	})
	if err != nil {
		return fmt.Errorf("mrr: lock subscriptions for unverified risk: %w", err)
	}
	at = truncate(at)
	for i := range subs {
		s := &subs[i]
		if s.DeletedAt != nil || s.Status == "ended" || s.CancelAtPeriodEnd || s.Status == "past_due" {
			continue
		}
		var currentReason *string
		var lastAt time.Time
		latest, err := q.LatestSubscriptionRiskState(ctx, gen.LatestSubscriptionRiskStateParams{
			MerchantID:     merchant,
			SubscriptionID: s.ID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("mrr: read %s's risk state: %w", s.ID, err)
		}
		if err == nil {
			lastAt = latest.OccurredAt
			switch {
			case latest.Kind == "risk":
				currentReason = latest.RiskReason
			case latest.ToStatus != nil && *latest.ToStatus == "past_due":
				if latest.ToDunningState != nil && *latest.ToDunningState == "awaiting_method" {
					r := "needs_payment_method"
					currentReason = &r
				} else {
					r := "past_due"
					currentReason = &r
				}
			}
		}
		var want *string
		if enter {
			r := "unverified"
			want = &r
		}
		if sameString(want, currentReason) {
			continue
		}
		occurredAt := at
		if occurredAt.Before(lastAt) {
			occurredAt = truncate(lastAt)
		}
		if err := q.InsertSubscriptionChange(ctx, gen.InsertSubscriptionChangeParams{
			MerchantID:     merchant,
			SubscriptionID: s.ID,
			Kind:           "risk",
			OccurredAt:     occurredAt,
			RiskReason:     want,
		}); err != nil {
			return fmt.Errorf("mrr: write %s's unverified risk: %w", s.ID, err)
		}
	}
	return nil
}

// CancelReason is the staff or system reason of the subscription's open cancel
// decision; nil without one.
func CancelReason(ctx context.Context, q *gen.Queries, merchant, subscription uuid.UUID) (*string, error) {
	row, err := q.GetLatestCancelReason(ctx, gen.GetLatestCancelReasonParams{
		MerchantID:     merchant,
		SubscriptionID: subscription,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if row.CancelAction != nil && *row.CancelAction != "reversed" {
		return row.Reason, nil
	}
	return nil, nil
}

func loadPrices(ctx context.Context, q *gen.Queries, merchant uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]*gen.BillingPrice, error) {
	if len(ids) == 0 {
		return map[uuid.UUID]*gen.BillingPrice{}, nil
	}
	rows, err := q.ListMRRPrices(ctx, gen.ListMRRPricesParams{MerchantID: merchant, Ids: sortedUnique(ids)})
	if err != nil {
		return nil, fmt.Errorf("mrr: read prices: %w", err)
	}
	out := make(map[uuid.UUID]*gen.BillingPrice, len(rows))
	for i := range rows {
		out[rows[i].ID] = &rows[i]
	}
	return out, nil
}

func loadVersions(ctx context.Context, q *gen.Queries, merchant uuid.UUID, ids []uuid.UUID) (map[uuid.UUID][]version, error) {
	if len(ids) == 0 {
		return map[uuid.UUID][]version{}, nil
	}
	rows, err := q.ListSubscriptionTerms(ctx, gen.ListSubscriptionTermsParams{MerchantID: merchant, SubscriptionIds: sortedUnique(ids)})
	if err != nil {
		return nil, fmt.Errorf("mrr: read provider terms: %w", err)
	}
	out := map[uuid.UUID][]version{}
	for _, v := range rows {
		out[v.SubscriptionID] = append(out[v.SubscriptionID], version{
			from:  v.FromDueAt,
			price: v.PriceID,
			terms: termsOf(v.Amount, v.Currency, v.CadenceMonths, v.CadenceHours),
		})
	}
	return out, nil
}
