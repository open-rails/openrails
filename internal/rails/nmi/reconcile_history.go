package nmi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/retry"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

const (
	// nmiHistoryWindow is the starting history window width: a week of last
	// changes, streamed a thousand transactions per page.
	nmiHistoryWindow = 7 * 24 * time.Hour
	// nmiHistoryHotMaxWindow caps window width inside reconcile.HotHistoryWindow
	// so Phase 2a stays responsive and crosses the hot-window boundary cleanly.
	nmiHistoryHotMaxWindow = 7 * 24 * time.Hour
	// nmiHistoryColdMaxWindow caps adaptive window growth during Phase 2b
	// historical backfill on sparse or empty ranges.
	nmiHistoryColdMaxWindow = 30 * 24 * time.Hour
	// nmiHistoryMinWindow is the floor for density-driven adaptive shrinking.
	nmiHistoryMinWindow = 6 * time.Hour
	// nmiHistoryMinSplitWindow is the minimum sub-window when bisecting after
	// an XML syntax error, per-request timeout, or oversized query response.
	nmiHistoryMinSplitWindow = time.Hour
	// nmiHistoryDensePages and nmiHistoryDenseTxns mark a saturated window
	// that triggers adaptive shrinking.
	nmiHistoryDensePages = 3
	nmiHistoryDenseTxns  = 2 * nmiint.QueryPageLimit
	// nmiHistorySparseTxns is the ceiling below which a full unsplit window
	// grows toward its phase cap.
	nmiHistorySparseTxns = nmiint.QueryPageLimit / 4
	// nmiHistoryRunWindows bounds the completed windows one run reads.
	nmiHistoryRunWindows = 12
	// nmiHistoryMRRBatchSize bounds customer locks held by a coverage update.
	nmiHistoryMRRBatchSize = 50
	// nmiHistoryAdvanceGrace lets a completed stream commit after the run budget expires.
	nmiHistoryAdvanceGrace = 5 * time.Second
	// nmiHistoryRunBudget bounds wall-clock time spent in one StepHistory run
	// so slow sweeps yield cleanly to a fresh River job well before
	// KindPSPHistory's 1h timeout expires.
	nmiHistoryRunBudget = 15 * time.Minute
	// nmiHistoryWindowTimeout bounds any single history window's HTTP/processing
	// duration so one dense or slow window bisects or yields cleanly well before
	// River's 1h timeout rescues the job.
	nmiHistoryWindowTimeout = 10 * time.Minute
	// nmiHistoryMaxSplitsPerRun bounds total bisection splits in a single run
	// so persistently failing windows cannot spin indefinitely.
	nmiHistoryMaxSplitsPerRun = 32
	// nmiDay0SaleSlack is the maximum tolerance past one billing cadence before
	// started_at when matching a Day-0 standalone initial sale to a delayed NMI
	// schedule.
	nmiDay0SaleSlack = 5 * 24 * time.Hour
	// nmiAttributionMetaKey and nmiAttributionDay0Sale mark a payment placed by
	// unique Day-0 standalone initial-sale matching so older chunks never chain
	// onto unrelated prior standalone charges.
	nmiAttributionMetaKey  = "nmi_attribution"
	nmiAttributionDay0Sale = "day0_standalone_sale"
)

type nmiWindowStats struct {
	pages       int
	txns        int
	maxPageSize int
}

type historySegment struct {
	from     time.Time
	to       time.Time
	wasSplit bool
}

// nmiHistoryWallClock reads wall time for StepHistory's yield budget. Overridden in tests.
var nmiHistoryWallClock = func() time.Time { return time.Now() } //openrails:clock wall-clock yield budget before River job timeout

var errHistoryBudgetExceeded = errors.New("nmi history run budget exceeded")
var errHistoryCoverageBusy = errors.New("nmi history coverage lock busy")

type historyBudgetKey struct{}

func withHistoryBudget(ctx context.Context, expired func() bool) context.Context {
	if expired == nil {
		return ctx
	}
	return context.WithValue(ctx, historyBudgetKey{}, expired)
}

func historyBudgetExpired(ctx context.Context) bool {
	fn, ok := ctx.Value(historyBudgetKey{}).(func() bool)
	return ok && fn != nil && fn()
}

// nmiProviderFetchError marks an outbound NMI HTTP error raised while placing
// a streamed page inside recordNMIHistory (filtered report or schedule read)
// so StepHistory classifies it as a provider read failure eligible for window
// bisection rather than an opaque local persistence error.
type nmiProviderFetchError struct {
	err error
}

func (e *nmiProviderFetchError) Error() string { return e.err.Error() }
func (e *nmiProviderFetchError) Unwrap() error { return e.err }

func isProviderFetchError(err error) bool {
	var fe *nmiProviderFetchError
	return errors.As(err, &fe)
}

func isProviderTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// shouldSplitHistoryWindow reports whether a provider read failure over a date
// window should bisect the window in half rather than aborting immediately.
// Caller cancellations, rejected credentials, and pacing backoffs never split.
func shouldSplitHistoryWindow(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if reconcile.IsCredentialsRefused(err) {
		return false
	}
	if _, backoff := reconcile.BackoffUntil(err); backoff {
		return false
	}
	return isXMLSyntaxError(err) ||
		errors.Is(err, nmiint.ErrResponseTooLarge) ||
		isProviderTimeoutError(err)
}

func maxHistoryWindowFor(inCold bool) time.Duration {
	if inCold {
		return nmiHistoryColdMaxWindow
	}
	return nmiHistoryHotMaxWindow
}

// adaptHistoryWindow adjusts the next window width based on observed volume:
// dense/saturated windows halve down to nmiHistoryMinWindow, while sparse
// unsplit full windows double up to nmiHistoryHotMaxWindow (Phase 2a) or
// nmiHistoryColdMaxWindow (Phase 2b).
func adaptHistoryWindow(current, span time.Duration, stats nmiWindowStats, inCold, wasSplit bool) time.Duration {
	maxWindow := maxHistoryWindowFor(inCold)
	if stats.pages >= nmiHistoryDensePages || stats.txns >= nmiHistoryDenseTxns {
		next := (span / 2).Truncate(time.Second)
		if next < nmiHistoryMinWindow {
			next = nmiHistoryMinWindow
		}
		if next < current {
			return next
		}
		return min(current, maxWindow)
	}
	if !wasSplit && span >= current && stats.txns <= nmiHistorySparseTxns {
		next := current * 2
		if next > maxWindow {
			next = maxWindow
		}
		return next
	}
	if current > maxWindow {
		return maxWindow
	}
	return current
}

// streamNMITransactions streams NMI's transaction report for [from, to) page
// by page, processing each page through recordNMIHistory immediately so peak
// memory stays O(QueryPageLimit). recordErr distinguishes local persistence
// errors from provider read errors so callers never bisect local failures.
func streamNMITransactions(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmiint.NMIClient, merchantID, psp uuid.UUID, from, to time.Time, skipRecorded bool, now time.Time) (stats nmiWindowStats, recordErr error, err error) {
	from, to = from.UTC().Truncate(time.Second), to.UTC().Truncate(time.Second)
	if !from.Before(to) {
		return nmiWindowStats{}, nil, nil
	}
	filter := nmiint.QueryFilter{
		StartDate: from.Format(nmiint.QueryTimeFormat),
		EndDate:   to.Add(-time.Second).Format(nmiint.QueryTimeFormat),
	}
	endedToSettle := map[uuid.UUID]struct{}{}
	err = client.PageTransactions(nmiint.Bulk(ctx), filter, time.Time{}, func(page []nmiint.QueryTransaction) error {
		stats.pages++
		stats.txns += len(page)
		if len(page) > stats.maxPageSize {
			stats.maxPageSize = len(page)
		}
		if len(page) == 0 {
			return nil
		}
		if historyBudgetExpired(ctx) {
			return errHistoryBudgetExceeded
		}
		if rerr := recordNMIHistory(ctx, d, lc, client, merchantID, psp, page, skipRecorded, endedToSettle, now); rerr != nil {
			if !isProviderFetchError(rerr) && !errors.Is(rerr, errHistoryBudgetExceeded) {
				recordErr = rerr
			}
			return rerr
		}
		return nil
	})
	if err == nil && len(endedToSettle) > 0 {
		if serr := settleDiscoveryEndedSubscriptions(ctx, d, lc, endedToSettle, now); serr != nil {
			recordErr = serr
			err = serr
		}
	}
	return stats, recordErr, err
}

// StepHistory reads the PSP's next windows of NMI history back from its cursor
// and streams each page through recordNMIHistory; the cursor moves only past a
// window (or newest contiguous split half) whose pages all read and recorded
// cleanly. It reads back until NMI answers nothing for reconcile.HistoryQuiet
// before the earliest window holding a transaction, or to reconcile.HistoryFloor.
func StepHistory(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmiint.NMIClient, merchantID, psp uuid.UUID, now time.Time) (time.Duration, error) {
	q := d.Gen(ctx)
	now = now.Truncate(time.Second)
	setMark := func(domain string, at time.Time) error {
		return q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{MerchantID: merchantID, PspID: psp, EventDomain: domain, WatermarkAt: at})
	}
	cursor, started, err := reconcile.HistoryMark(ctx, q, merchantID, psp, reconcile.HistoryCursor)
	if err != nil {
		return 0, err
	}
	if !started {
		// The read begins now; what changes after is the daily read's, from
		// its transactions mark.
		cursor = now
		if err := setMark(reconcile.HistoryRows, now); err != nil {
			return 0, err
		}
		if _, marked, err := reconcile.TransactionsMarkOf(ctx, q, merchantID, psp); err != nil {
			return 0, err
		} else if !marked {
			if err := q.UpsertPSPTransactionsMark(ctx, gen.UpsertPSPTransactionsMarkParams{MerchantID: merchantID, PspID: psp, WatermarkAt: now}); err != nil {
				return 0, err
			}
		}
	} else {
		cursor = cursor.UTC().Truncate(time.Second)
	}
	hotCutoff := now.Add(-reconcile.HotHistoryWindow)
	window := nmiHistoryWindow
	var pending []historySegment
	runStarted := nmiHistoryWallClock()
	remainingBudget := func() time.Duration {
		return nmiHistoryRunBudget - nmiHistoryWallClock().Sub(runStarted)
	}
	budgetExpired := func() bool {
		return remainingBudget() <= 0
	}
	advance := func(seg historySegment, hasRows bool) (time.Duration, error) {
		timeout := max(nmiHistoryAdvanceGrace, min(nmiHistoryWindowTimeout, remainingBudget()))
		advanceCtx, cancel := context.WithTimeout(withHistoryBudget(ctx, budgetExpired), timeout)
		defer cancel()
		err := advanceNMIHistoryCoverage(advanceCtx, d, merchantID, psp, seg, hasRows, started)
		if err == nil {
			return 0, nil
		}
		if ctx.Err() == nil && (errors.Is(err, errHistoryCoverageBusy) || errors.Is(err, errHistoryBudgetExceeded) || advanceCtx.Err() == context.DeadlineExceeded) {
			return time.Second, nil
		}
		return 0, fmt.Errorf("advance NMI history coverage: %w", err)
	}
	if started {
		// Drain a batch split at the persisted second before reading older transactions.
		if wait, err := advance(historySegment{from: cursor, to: cursor}, false); wait != 0 || err != nil {
			return wait, err
		}
	}
	completed, splits := 0, 0
	for completed < nmiHistoryRunWindows {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var seg historySegment
		if len(pending) > 0 {
			seg = pending[len(pending)-1]
			pending = pending[:len(pending)-1]
		} else {
			answered, _, err := reconcile.HistoryMark(ctx, q, merchantID, psp, reconcile.HistoryRows)
			if err != nil {
				return 0, err
			}
			answered = answered.UTC().Truncate(time.Second)
			floor := maxTime(reconcile.HistoryFloor, answered.Add(-reconcile.HistoryQuiet))
			from := minTime(cursor, maxTime(cursor.Add(-window), floor))
			if cursor.After(hotCutoff) && from.Before(hotCutoff) {
				// Land cleanly on the hot-window boundary so Phase 2a
				// settles live subscriptions without pulling extra cold days.
				from = hotCutoff
			}
			seg = historySegment{from: from, to: cursor}
		}
		if seg.from.Equal(seg.to) {
			return 0, nil
		}
		windowTimeout := min(nmiHistoryWindowTimeout, remainingBudget())
		if windowTimeout <= 0 {
			return time.Second, nil
		}
		winCtx, cancel := context.WithTimeout(withHistoryBudget(ctx, budgetExpired), windowTimeout)
		stats, recordErr, err := streamNMITransactions(winCtx, d, lc, client, merchantID, psp, seg.from, seg.to, true, now)
		winTimedOut := winCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
		cancel()
		if err != nil {
			if errors.Is(err, errHistoryBudgetExceeded) {
				return time.Second, nil
			}
			span := seg.to.Sub(seg.from)
			canSplit := recordErr == nil || (winTimedOut && errors.Is(recordErr, context.DeadlineExceeded))
			if canSplit && shouldSplitHistoryWindow(ctx, err) && span >= 2*nmiHistoryMinSplitWindow && splits < nmiHistoryMaxSplitsPerRun {
				mid := seg.from.Add(span / 2).Truncate(time.Second)
				if mid.After(seg.from) && mid.Before(seg.to) {
					splits++
					// Push older half first so the newest contiguous half
					// [mid, seg.to) runs first and HistoryCursor advances
					// strictly monotonically.
					pending = append(pending,
						historySegment{from: seg.from, to: mid, wasSplit: true},
						historySegment{from: mid, to: seg.to, wasSplit: true},
					)
					shrunk := max(seg.to.Sub(mid), nmiHistoryMinWindow)
					if shrunk < window {
						window = shrunk
					}
					continue
				}
			}
			if winTimedOut && budgetExpired() {
				return time.Second, nil
			}
			return 0, fmt.Errorf("nmi history [%s, %s): %w", seg.from.Format(time.RFC3339), seg.to.Format(time.RFC3339), err)
		}
		if wait, err := advance(seg, stats.txns > 0); wait != 0 || err != nil {
			return wait, err
		}
		started = true
		completed++
		crossedHotWindow := seg.to.After(hotCutoff) && !seg.from.After(hotCutoff)
		window = adaptHistoryWindow(window, seg.to.Sub(seg.from), stats, !seg.from.After(hotCutoff), seg.wasSplit)
		cursor = seg.from
		if crossedHotWindow || budgetExpired() {
			// Yield right after crossing the hot window (so Phase 2a settles
			// live periods and completes initial catch-up immediately while
			// Phase 2b resumes deeper backfill on the next run) or once the
			// wall-clock yield budget is reached so a fresh River job continues
			// cleanly without hitting the 1h job timeout.
			return time.Second, nil
		}
	}
	return time.Second, nil
}

func advanceNMIHistoryCoverage(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, seg historySegment, hasRows, started bool) error {
	page := gen.ListSubscriptionsWithNewlyCoveredMRRHistoryParams{
		MerchantID: merchantID, PspID: psp, CoveredFrom: seg.from, PageLimit: nmiHistoryMRRBatchSize + 1,
	}
	// The first mark covers later starts beyond the streamed window too.
	if started {
		// Include the cursor second so a retry can finish a batch split there.
		before := seg.to.Add(time.Second)
		page.BeforeStartedAt = &before
	}
	draining := seg.from.Equal(seg.to)
	if draining {
		// The committed mark already prevents new provisional MRR in this second.
		probe := page
		probe.PageLimit = 1
		subs, err := d.Gen(ctx).ListSubscriptionsWithNewlyCoveredMRRHistory(ctx, probe)
		if err != nil || len(subs) == 0 {
			return err
		}
	}
	errTryLockBusy := errors.New("nmi history coverage try-lock busy")
	for {
		var subs []gen.ListSubscriptionsWithNewlyCoveredMRRHistoryRow
		tryUntil := time.Now().Add(2 * time.Second) //openrails:clock wall-clock lock retry budget
		advanceBatch := func(ctx context.Context, tx pgx.Tx) error {
			q := d.NewWithPgxTx(tx).Gen(ctx)
			locked, err := q.TryLockMRRHistoryCoverage(ctx, merchantID)
			if err != nil {
				return err
			}
			if !locked {
				if time.Until(tryUntil) > 0 {
					return errTryLockBusy
				}
				// Queue once so existing shared holders can drain. The timeout
				// bounds how long arriving writers wait for this acquisition.
				const setting = "lock_timeout"
				previous, err := q.CurrentSetting(ctx, setting)
				if err != nil {
					return err
				}
				if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: setting, Value: "500ms", IsLocal: true}); err != nil {
					return err
				}
				if err := q.LockMRRHistoryCoverage(ctx, merchantID); err != nil {
					var pgErr *pgconn.PgError
					if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
						return errHistoryCoverageBusy
					}
					return err
				}
				if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: setting, Value: previous, IsLocal: true}); err != nil {
					return err
				}
			}
			subs, err = q.ListSubscriptionsWithNewlyCoveredMRRHistory(ctx, page)
			if err != nil || (draining && len(subs) == 0) {
				return err
			}
			next := seg.from
			batch := subs
			if len(subs) > nmiHistoryMRRBatchSize {
				batch = subs[:nmiHistoryMRRBatchSize]
				next = batch[len(batch)-1].StartedAt.Truncate(time.Second)
			}
			mark := gen.UpsertPSPHistoryMarkParams{
				MerchantID: merchantID, PspID: psp, EventDomain: reconcile.HistoryCursor, WatermarkAt: next,
			}
			if err := q.UpsertPSPHistoryMark(ctx, mark); err != nil {
				return err
			}
			if hasRows {
				mark.EventDomain, mark.WatermarkAt = reconcile.HistoryRows, seg.from
				if err := q.UpsertPSPHistoryMark(ctx, mark); err != nil {
					return err
				}
			}
			ids := make([]uuid.UUID, 0, len(batch))
			for _, sub := range batch {
				ids = append(ids, sub.CustomerID)
			}
			return mrrhistory.RebuildCustomersMRR(ctx, q, merchantID, ids)
		}
		if err := reconcile.RetryOnDeadlock(ctx, d, func() error {
			for {
				err := d.MerchantTx(ctx, advanceBatch)
				if err != errTryLockBusy {
					return err
				}
				wait := 25*time.Millisecond + rand.N(75*time.Millisecond) // #nosec G404 -- lock retry jitter
				if !retry.Sleep(ctx, min(wait, time.Until(tryUntil))) {
					return ctx.Err()
				}
			}
		}); err != nil {
			return err
		}
		if len(subs) <= nmiHistoryMRRBatchSize {
			return nil
		}
		if historyBudgetExpired(ctx) {
			return errHistoryBudgetExceeded
		}
		last := subs[nmiHistoryMRRBatchSize-1]
		page.BeforeStartedAt, page.BeforeID = &last.StartedAt, last.ID
		hasRows = false
	}
}

// nmiCharge is one transaction of the history and where it belongs.
type nmiCharge struct {
	raw                  nmiint.QueryTransaction
	txns                 []reconcile.RemoteTransaction
	customer             uuid.UUID
	sub                  uuid.UUID
	vaultConflict        bool
	attachmentUnresolved bool
	emailMatch           uuid.UUID
	// candidates are the customer's subscriptions checked for placement.
	candidates []gen.ListCustomerPSPSubscriptionsRow
	// preStart are the customer's NMI schedules starting after the charge,
	// eligible for unique Day-0 standalone sale fallback if no filtered report
	// ties the charge.
	preStart []gen.ListCustomerPSPSubscriptionsRow
}

// recordNMIHistory places transactions by schedule, vault, or email
// corroborated by a subscription. It parks receipts it cannot place and
// reprojects live subscriptions whose renewal charges it records.
func recordNMIHistory(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmiint.NMIClient, merchantID, psp uuid.UUID, raw []nmiint.QueryTransaction, skipRecorded bool, endedCollector map[uuid.UUID]struct{}, now time.Time) error {
	q := d.Gen(ctx)
	byID := map[string]*nmiCharge{}
	var order []string
	for i, t := range raw {
		id := strings.TrimSpace(t.TransactionID)
		if qerr := qualifyNMITransaction(t); qerr != nil {
			itemKey := "transaction:" + id
			if id == "" {
				itemKey = fmt.Sprintf("unreadable:%d:%s", i, strings.TrimSpace(t.OrderID))
			}
			ev := map[string]any{
				"transaction_id": id,
				"error":          qerr.Error(),
			}
			if cur := strings.TrimSpace(t.Currency); cur != "" {
				ev["currency"] = cur
			}
			if cond := strings.TrimSpace(t.Condition); cond != "" {
				ev["condition"] = cond
			}
			if v := t.Vault(); v != "" {
				ev["vault"] = v
			}
			if s := t.RecurringScheduleID(); s != "" {
				ev["rail_subscription_id"] = s
			}
			if ord := strings.TrimSpace(t.OrderID); ord != "" {
				ev["order_id"] = ord
			}
			if err := noteHistory(ctx, q, merchantID, psp, incidents.High, "history_unreadable", itemKey, ev,
				"NMI returned a transaction that failed qualification ("+qerr.Error()+"): inspect it at NMI so no money fact is missed."); err != nil {
				return fmt.Errorf("record unreadable NMI transaction %q: %w", id, err)
			}
			continue
		}
		txns := normalizeNMITransaction(t)
		if len(txns) == 0 {
			continue
		}
		if _, seen := byID[id]; !seen {
			order = append(order, id)
		}
		byID[id] = &nmiCharge{raw: t, txns: txns}
	}
	if err := deferOperationCharges(ctx, d, merchantID, psp, byID, now); err != nil {
		return err
	}
	order = slices.DeleteFunc(order, func(id string) bool { return byID[id] == nil })
	// The history skips charges already recorded unless the transaction carries
	// an inline reversal (refund, void, or chargeback) not yet recorded;
	// recording is idempotent.
	if skipRecorded && len(order) > 0 {
		queryIDs := make([]string, 0, len(order))
		for _, id := range order {
			queryIDs = append(queryIDs, id)
			if c := byID[id]; c != nil && hasInlineReversal(c.txns) {
				queryIDs = append(queryIDs, payments.ReversalRefund+":"+id, payments.ReversalChargeback+":"+id)
			}
		}
		recordedSet := make(map[string]bool, len(queryIDs))
		for start := 0; start < len(queryIDs); start += 1000 {
			ids := queryIDs[start:min(start+1000, len(queryIDs))]
			recorded, err := q.ListRecordedPSPTransactions(ctx, gen.ListRecordedPSPTransactionsParams{MerchantID: merchantID, PspID: psp, TransactionIds: ids})
			if err != nil {
				return err
			}
			for _, id := range recorded {
				recordedSet[id] = true
			}
		}
		for _, id := range order {
			if !recordedSet[id] {
				continue
			}
			if c := byID[id]; c != nil && hasUnrecordedInlineReversal(id, c.txns, recordedSet) {
				continue
			}
			delete(byID, id)
		}
	}
	if len(byID) == 0 {
		return nil
	}
	if historyBudgetExpired(ctx) {
		return errHistoryBudgetExceeded
	}
	unknown, unknownCustomer, err := placeNMICharges(ctx, q, client, merchantID, psp, byID, order)
	if err != nil {
		return err
	}
	type subHistoryCharges struct {
		txns     []reconcile.RemoteTransaction
		moneyRaw []nmiint.QueryTransaction
	}
	bySub := map[uuid.UUID]*subHistoryCharges{}
	addSubCharge := func(subID uuid.UUID, txns []reconcile.RemoteTransaction, rawTxn nmiint.QueryTransaction) {
		entry := bySub[subID]
		if entry == nil {
			entry = &subHistoryCharges{}
			bySub[subID] = entry
		}
		entry.txns = append(entry.txns, txns...)
		if hasMoneyMovement(txns) {
			entry.moneyRaw = append(entry.moneyRaw, rawTxn)
		}
	}
	repo := subscriptions.NewSubscriptionRepo(d)
	for _, id := range order {
		c := byID[id]
		if c == nil || (c.customer != uuid.Nil && unknown[c.raw.RecurringScheduleID()] != nil) {
			continue
		}
		switch {
		case c.sub != uuid.Nil:
			addSubCharge(c.sub, c.txns, c.raw)
		case c.customer != uuid.Nil:
			if c.attachmentUnresolved && hasMoneyMovement(c.txns) {
				receipt := c.raw
				receipt.Email, receipt.OrderDescription = "", ""
				receipt.MerchantDefinedFields = nil
				if err := noteHistory(ctx, q, merchantID, psp, incidents.High, reconcile.HistoryUnplaced, "attachment:"+id,
					map[string]any{"transaction_id": id, "customer_id": billing.CustomerID(c.customer).String(), "transaction": receipt},
					"Verify which NMI schedule charged this transaction and replay the receipt."); err != nil {
					return err
				}
			}
			if err := recordUnplacedCharge(ctx, d, merchantID, psp, c, now); err != nil {
				return err
			}
		case c.raw.Vault() != "" && !c.vaultConflict:
			if !hasMoneyMovement(c.txns) {
				// Declined/failed attempts and authorizations on an unlinked
				// vault moved no money and have no subscription to record on.
				continue
			}
			// No customer holds its vault: it is placed once one does.
			if err := keepCharge(ctx, d, merchantID, blocks.CustomerUnlinked(psp, c.raw.Vault()), c.raw); err != nil {
				return err
			}
		default:
			if !hasMoneyMovement(c.txns) {
				continue
			}
			ev := map[string]any{"transaction_id": id}
			if c.vaultConflict {
				ev["vault"] = c.raw.Vault()
			} else if c.emailMatch != uuid.Nil {
				ev["email_match_customer_id"] = billing.CustomerID(c.emailMatch).String()
			}
			// The orphan store retains every receipt, even when the finding
			// reaches its item limit.
			if err := keepCharge(ctx, d, merchantID, blocks.ChargeUnknown(psp, id), c.raw); err != nil {
				return err
			}
			chargeCount, totalAmount, currency := summarizeNMICharges(c.txns)
			ev["charge_count"] = chargeCount
			if currency != "" {
				ev["currency"] = currency
				ev["amount"] = strconv.FormatInt(totalAmount, 10)
			}
			if err := noteHistory(ctx, q, merchantID, psp, incidents.High, reconcile.HistoryUnplaced, "transaction:"+id, ev,
				"Verify the owner of each charge using NMI records and correct any conflicting vault links before applying it."); err != nil {
				return err
			}
		}
	}
	// A schedule NMI charged on a known customer's vault that OpenRails
	// holds no subscription of lands from NMI's own record, its charges
	// with it; one whose plan is unmapped keeps its charges until it is
	// mapped; one NMI's record cannot land otherwise is a finding naming them.
	for schedule, ids := range unknown {
		if historyBudgetExpired(ctx) {
			return errHistoryBudgetExceeded
		}
		var charges []reconcile.RemoteTransaction
		for _, id := range ids {
			charges = append(charges, byID[id].txns...)
		}
		sub, why, plan, err := landNMISchedule(ctx, d, client, merchantID, psp, unknownCustomer[schedule], schedule, charges, now)
		if errors.Is(err, errNMIHistoryImportHeld) {
			for _, id := range ids {
				kept, err := keepChargeStrict(ctx, d, merchantID, blocks.SubscriptionUnknown(psp, schedule), byID[id].raw)
				if err != nil {
					return err
				}
				if !kept {
					return blocks.ErrCauseFixed
				}
			}
			continue
		}
		if err != nil {
			return err
		}
		if sub != uuid.Nil {
			for _, id := range ids {
				addSubCharge(sub, byID[id].txns, byID[id].raw)
			}
			continue
		}
		if plan != "" {
			for _, id := range ids {
				if err := keepCharge(ctx, d, merchantID, blocks.PriceUnmapped(psp, plan), byID[id].raw); err != nil {
					return err
				}
			}
			continue
		}
		ev := map[string]any{
			"rail_subscription_id": schedule,
			"customer_id":          billing.CustomerID(unknownCustomer[schedule]).String(),
			"transaction_ids":      ids,
			"provider":             why,
		}
		chargeCount, totalAmount, currency := summarizeNMICharges(charges)
		ev["charge_count"] = chargeCount
		if currency != "" {
			ev["currency"] = currency
			ev["amount"] = strconv.FormatInt(totalAmount, 10)
		}
		if err := noteHistory(ctx, q, merchantID, psp, incidents.High, reconcile.HistoryUnknownSchedule, "nmi_schedule:"+schedule,
			ev,
			"NMI charged schedule "+schedule+" on this customer's vault, and OpenRails holds no subscription of it ("+why+"): its charges are not recorded."); err != nil {
			return err
		}
	}
	var settled []uuid.UUID
	var localEnded map[uuid.UUID]struct{}
	for sub, entry := range bySub {
		txns := entry.txns
		if historyBudgetExpired(ctx) {
			return errHistoryBudgetExceeded
		}
		current, err := repo.GetByID(ctx, sub)
		if err != nil {
			return err
		}
		if current.PriceID == uuid.Nil {
			hydrated, herr := adoptObservedNMIPrice(ctx, d, repo, merchantID, psp, current, now)
			if herr != nil {
				return fmt.Errorf("adopt observed price for %s: %w", billing.SubscriptionID(sub), herr)
			}
			current = hydrated
		}
		if current.PriceID == uuid.Nil {
			if err := parkUnpricedSubscriptionCharges(ctx, d, merchantID, psp, current, txns, entry.moneyRaw); err != nil {
				return fmt.Errorf("park unpriced subscription %s charges: %w", billing.SubscriptionID(sub), err)
			}
			continue
		}
		var unresolved *reconcile.UnresolvedReceiptError
		_, backfillErr := reconcile.BackfillSubscriptionPayments(ctx, d, current, txns, now, reconcile.HistoryLookback)
		if backfillErr != nil && !errors.As(backfillErr, &unresolved) {
			return fmt.Errorf("record history of %s: %w", billing.SubscriptionID(sub), backfillErr)
		}
		if err := pullSubscriptionStartBack(ctx, d, client, current, txns, unresolved, now); err != nil {
			return fmt.Errorf("pull start back for %s: %w", billing.SubscriptionID(sub), err)
		}
		if current.Status.Live() && current.CollectionPolicy != models.CollectionPolicyEngine && current.CurrentPeriodEndsAt != nil {
			if _, err := lc.ReprojectAndSync(ctx, d, sub, now, subscriptions.ReprojectOptions{}); err != nil {
				if errors.Is(err, observed.ErrNoTerms) || errors.Is(err, observed.ErrConflict) || errors.Is(err, subscriptions.ErrNoCaseInvoice) {
					d.Log.WarnContext(ctx, "psp history: could not reproject subscription from its charges", "subscription_id", sub, logx.Err(err))
				} else {
					return fmt.Errorf("reproject %s from its charges: %w", billing.SubscriptionID(sub), err)
				}
			}
		}
		if err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return reconcile.ReadRecurringAgreement(ctx, d.NewWithPgxTx(tx), sub, txns, now)
		}); err != nil {
			d.Log.WarnContext(ctx, "psp history: the schedule's recurring agreement was not recorded", "subscription_id", sub, logx.Err(err))
		}
		if isDiscoveryEndedSubscription(current) {
			if endedCollector != nil {
				endedCollector[sub] = struct{}{}
			} else {
				if localEnded == nil {
					localEnded = map[uuid.UUID]struct{}{}
				}
				localEnded[sub] = struct{}{}
			}
		}
		settled = append(settled, sub)
	}
	if len(localEnded) > 0 {
		if err := settleDiscoveryEndedSubscriptions(ctx, d, lc, localEnded, now); err != nil {
			return err
		}
	}
	if len(settled) == 0 {
		return nil
	}
	// The charges it recorded are paid periods: their MRR history is written.
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return mrrhistory.RebuildSubscriptionsMRR(ctx, d.NewWithPgxTx(tx).Gen(ctx), merchantID, settled, now)
	})
}

func isDiscoveryEndedSubscription(sub *models.Subscription) bool {
	if sub == nil || sub.Status != models.StatusEnded || sub.EndedAt == nil || sub.EndReason == nil {
		return false
	}
	return *sub.EndReason == models.EndReasonProviderEnded || *sub.EndReason == models.EndReasonUnpaidCutoff
}

// settleDiscoveryEndedSubscriptions backdates ended_at (and discovery-stamped
// canceled_at) on provider_ended/unpaid_cutoff subscriptions once historical
// charges are recorded, amending their cancel change row and rebuilding MRR.
func settleDiscoveryEndedSubscriptions(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, subIDs map[uuid.UUID]struct{}, now time.Time) error {
	ids := slices.Collect(maps.Keys(subIDs))
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	for _, id := range ids {
		if _, err := lc.ReprojectAndSync(ctx, d, id, now, subscriptions.ReprojectOptions{
			SuppressEndedNotice:    true,
			SuppressCanceledNotice: true,
		}); err != nil && !errors.Is(err, subscriptions.ErrSubscriptionNotFound) && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("settle discovery-ended subscription %s: %w", billing.SubscriptionID(id), err)
		}
	}
	return nil
}

// deferOperationCharges drops from byID each charge whose order id names an
// unresolved operation of the merchant (ListUnresolvedOperationOrders): that
// operation's completion books it, and a read booking it first as another
// payment would leave the completion colliding with it. Any matching open
// unknown_needs_verify operation on this PSP is verified directly from the
// already-fetched batch transactions (or woken immediately when no runner is
// wired on ctx).
func deferOperationCharges(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, byID map[string]*nmiCharge, now time.Time) error {
	q := d.Gen(ctx)
	refs := map[uuid.UUID][]string{}
	for id, c := range byID {
		if ref, ok := operationOrderRef(c.raw.OrderID); ok {
			refs[ref] = append(refs[ref], id)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	live, err := q.ListUnresolvedOperationOrders(ctx, gen.ListUnresolvedOperationOrdersParams{MerchantID: merchantID, Refs: slices.Collect(maps.Keys(refs))})
	if err != nil {
		return fmt.Errorf("read the operations NMI orders name: %w", err)
	}
	matchedByOrder := map[string][]nmiint.QueryTransaction{}
	liveTexts := make([]string, 0, len(live))
	for _, ref := range live {
		liveTexts = append(liveTexts, ref.String())
		for _, id := range refs[ref] {
			if c := byID[id]; c != nil {
				ord := strings.TrimSpace(c.raw.OrderID)
				if ord != "" {
					matchedByOrder[ord] = append(matchedByOrder[ord], c.raw)
				}
			}
			delete(byID, id)
		}
	}
	if len(live) == 0 || psp == uuid.Nil {
		return nil
	}
	unknownIDs, err := q.ListUnknownActionsByOrderRefs(ctx, gen.ListUnknownActionsByOrderRefsParams{
		MerchantID: merchantID,
		PspID:      psp,
		Refs:       live,
		RefTexts:   liveTexts,
	})
	if err != nil {
		d.Log.WarnContext(ctx, "psp transactions: list unknown operations for observed orders failed", "psp_id", psp, logx.Err(err))
		return nil
	}
	if len(unknownIDs) == 0 {
		return nil
	}
	if verify := reconcile.UnknownBatchVerifierFrom(ctx); verify != nil {
		batch := &nmiint.OrderBatch{
			MerchantID: merchantID,
			PSPID:      psp,
			ByOrderID:  matchedByOrder,
		}
		if verr := verify(nmiint.WithOrderBatch(ctx, batch), billing.MerchantID(merchantID), unknownIDs); verr != nil {
			d.Log.WarnContext(ctx, "psp transactions: batch verify observed unknown operations failed", "psp_id", psp, "operations", len(unknownIDs), logx.Err(verr))
		}
		return nil
	}
	store := intents.NewStore(d)
	for _, id := range unknownIDs {
		if werr := store.WakeOperation(ctx, id, now); werr != nil {
			d.Log.WarnContext(ctx, "psp transactions: wake observed unknown operation failed", "psp_id", psp, "intent_id", id, logx.Err(werr))
		}
	}
	return nil
}

// operationOrderRef is the operation reference an NMI order id carries: an
// operation's id, an enrollment's ("upgs-" id), a test run's (id_e2e_…) or a
// renewal's obligation reference.
func operationOrderRef(order string) (uuid.UUID, bool) {
	order = strings.TrimPrefix(strings.TrimSpace(order), "upgs-")
	if len(order) < 36 {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(order[:36])
	return id, err == nil
}

// placeNMICharges identifies a charge by schedule or vault, or by a unique
// email match corroborated by subscription timing. Callers decide what to record.
func placeNMICharges(ctx context.Context, q *gen.Queries, client *nmiint.NMIClient, merchantID, psp uuid.UUID, byID map[string]*nmiCharge, order []string) (map[string][]string, map[string]uuid.UUID, error) {
	var named, vaults []string
	var hasUnnamedRecurring bool
	for _, c := range byID {
		if s := c.raw.RecurringScheduleID(); s != "" {
			named = append(named, s)
		}
		if v := c.raw.Vault(); v != "" {
			vaults = append(vaults, v)
			hasUnnamedRecurring = hasUnnamedRecurring || isUnnamedRecurring(c.raw)
		}
	}
	// Capture parked schedules first. If one lands before the held read,
	// its parked reference still participates in this page's decision.
	var parked []gen.ListParkedNMISchedulesByVaultRow
	if hasUnnamedRecurring {
		var err error
		parked, err = q.ListParkedNMISchedulesByVault(ctx, gen.ListParkedNMISchedulesByVaultParams{MerchantID: merchantID, PspID: psp, Vaults: vaults})
		if err != nil {
			return nil, nil, err
		}
	}
	subOf := map[string]uuid.UUID{}
	if len(named) > 0 {
		rows, err := q.ListPSPSubscriptionsByRailID(ctx, gen.ListPSPSubscriptionsByRailIDParams{MerchantID: merchantID, PspID: psp, RailIds: named})
		if err != nil {
			return nil, nil, err
		}
		for _, r := range rows {
			subOf[r.RailSubscriptionID] = r.ID
		}
	}
	customerOf := map[string]uuid.UUID{}
	if len(vaults) > 0 {
		rows, err := q.ListPSPVaultCustomers(ctx, gen.ListPSPVaultCustomersParams{MerchantID: merchantID, PspID: psp, Vaults: vaults})
		if err != nil {
			return nil, nil, err
		}
		for _, r := range rows {
			owner, seen := customerOf[r.Vault]
			if seen && owner != r.CustomerID {
				// Keep the vault in the map so later rows cannot restore an owner.
				customerOf[r.Vault] = uuid.Nil
			} else if !seen {
				customerOf[r.Vault] = r.CustomerID
			}
		}
	}
	owners := map[uuid.UUID]struct{}{}
	for _, owner := range customerOf {
		if owner != uuid.Nil {
			owners[owner] = struct{}{}
		}
	}
	emailCustomerOf := map[string]uuid.UUID{}
	for _, id := range order {
		c := byID[id]
		if c == nil || c.raw.Vault() != "" || subOf[c.raw.RecurringScheduleID()] != uuid.Nil {
			continue
		}
		email := strings.ToLower(strings.TrimSpace(c.raw.Email))
		if email == "" {
			continue
		}
		owner, checked := emailCustomerOf[email]
		if !checked {
			matched, err := q.ListCustomersByEmail(ctx, gen.ListCustomersByEmailParams{MerchantID: merchantID, Email: email})
			if err != nil {
				return nil, nil, err
			}
			if len(matched) == 1 {
				owner = matched[0]
			}
			emailCustomerOf[email] = owner
		}
		c.emailMatch = owner
		if owner != uuid.Nil && c.raw.RecurringScheduleID() == "" {
			owners[owner] = struct{}{}
		}
	}
	customers := slices.Collect(maps.Keys(owners))
	subsOf := map[uuid.UUID][]gen.ListCustomerPSPSubscriptionsRow{}
	if len(customers) > 0 {
		rows, err := q.ListCustomerPSPSubscriptions(ctx, gen.ListCustomerPSPSubscriptionsParams{MerchantID: merchantID, PspID: psp, CustomerIds: customers})
		if err != nil {
			return nil, nil, err
		}
		for _, r := range rows {
			subsOf[r.CustomerID] = append(subsOf[r.CustomerID], r)
		}
	}
	unknown := map[string][]string{} // schedule -> its charges, on a known customer's vault
	unknownCustomer := map[string]uuid.UUID{}
	extra := map[uuid.UUID][]string{}
	for _, candidate := range parked {
		if owner := customerOf[candidate.Vault]; owner != uuid.Nil {
			extra[owner] = append(extra[owner], candidate.ScheduleID)
		}
	}
	for _, id := range order {
		if c := byID[id]; c != nil {
			if schedule, owner := c.raw.RecurringScheduleID(), customerOf[c.raw.Vault()]; schedule != "" && owner != uuid.Nil && subOf[schedule] == uuid.Nil {
				extra[owner] = append(extra[owner], schedule)
			}
		}
	}
	for _, subs := range subsOf {
		for _, sub := range subs {
			if sub.RailSubscriptionID != nil {
				subOf[*sub.RailSubscriptionID] = sub.ID
			}
		}
	}
	var ambiguous []*nmiCharge
	var preStartCharges []*nmiCharge
	for _, id := range order {
		c := byID[id]
		if c == nil {
			continue
		}
		owner, found := customerOf[c.raw.Vault()]
		c.customer = owner
		c.vaultConflict = found && owner == uuid.Nil
		schedule := c.raw.RecurringScheduleID()
		switch {
		case schedule != "" && subOf[schedule] != uuid.Nil:
			c.sub = subOf[schedule]
		case schedule != "" && c.customer != uuid.Nil:
			unknown[schedule], unknownCustomer[schedule] = append(unknown[schedule], id), c.customer
		case c.customer != uuid.Nil || (schedule == "" && c.emailMatch != uuid.Nil):
			candidateCustomer := c.customer
			if candidateCustomer == uuid.Nil {
				candidateCustomer = c.emailMatch
			}
			action, _ := c.raw.Authorization()
			chargedAt, hasChargedAt := action.At()
			if !hasChargedAt && len(c.txns) > 0 && !c.txns[0].OccurredAt.IsZero() {
				chargedAt, hasChargedAt = c.txns[0].OccurredAt, true
			}
			var postEndNonTerminal []gen.ListCustomerPSPSubscriptionsRow
			var preStart []gen.ListCustomerPSPSubscriptionsRow
			for _, s := range subsOf[candidateCustomer] {
				if (c.customer != uuid.Nil || hasChargedAt) && spans(s, chargedAt) {
					c.candidates = append(c.candidates, s)
				} else if c.customer != uuid.Nil && mayStillBillAfterEnd(s, chargedAt) {
					postEndNonTerminal = append(postEndNonTerminal, s)
				} else if hasChargedAt && isPreStart(s, chargedAt) {
					preStart = append(preStart, s)
				}
			}
			switch {
			case len(postEndNonTerminal) > 0:
				// A non-terminal canceled schedule may still be billing at NMI
				// past ended_at: verify the exact schedule via NMI's filtered
				// transaction report rather than mis-attaching to a live peer
				// or dropping the charge as unplaced.
				spanning := len(c.candidates)
				c.candidates = append(c.candidates, postEndNonTerminal...)
				if spanning == 0 && len(preStart) > 0 {
					c.candidates = append(c.candidates, preStart...)
					c.preStart = preStart
					preStartCharges = append(preStartCharges, c)
				}
				ambiguous = append(ambiguous, c)
			case len(c.candidates) == 1:
				if isUnnamedRecurring(c.raw) && slices.ContainsFunc(extra[c.customer], func(schedule string) bool {
					return subOf[schedule] != c.candidates[0].ID
				}) {
					ambiguous = append(ambiguous, c)
				} else {
					c.sub = c.candidates[0].ID
				}
			case len(c.candidates) == 0:
				if len(preStart) > 0 {
					c.candidates = append(c.candidates, preStart...)
					c.preStart = preStart
					if c.customer != uuid.Nil {
						ambiguous = append(ambiguous, c)
					}
					preStartCharges = append(preStartCharges, c)
				}
			default:
				ambiguous = append(ambiguous, c)
			}
		}
	}
	candidates := map[string][]string{}
	for _, c := range ambiguous {
		id := strings.TrimSpace(c.raw.TransactionID)
		for _, sub := range c.candidates {
			if sub.RailSubscriptionID != nil && *sub.RailSubscriptionID != "" {
				candidates[id] = append(candidates[id], *sub.RailSubscriptionID)
			}
		}
	}
	for _, id := range order {
		c := byID[id]
		if c == nil || c.customer == uuid.Nil || c.sub != uuid.Nil || !isUnnamedRecurring(c.raw) {
			continue
		}
		candidates[id] = append(candidates[id], extra[c.customer]...)
		c.attachmentUnresolved = len(extra[c.customer]) > 0 || len(c.candidates) > 1
	}
	ties, err := tieCharges(ctx, client, candidates)
	if err != nil {
		return nil, nil, err
	}
	for id, schedule := range ties {
		c := byID[id]
		c.raw.SubscriptionID = schedule
		for i := range c.txns {
			c.txns[i].SubscriptionID = schedule
		}
		if c.sub = subOf[schedule]; c.sub == uuid.Nil {
			unknown[schedule], unknownCustomer[schedule] = append(unknown[schedule], id), c.customer
		}
	}
	placeDay0StandaloneSales(byID, order, preStartCharges)
	for _, id := range order {
		c := byID[id]
		if c != nil && c.sub != uuid.Nil && c.customer == uuid.Nil {
			c.customer = c.emailMatch
		}
	}

	return unknown, unknownCustomer, nil
}

var errNMIHistoryImportHeld = errors.New("NMI history schedule is held by an import")

// landNMISchedule lands a schedule NMI charged on a known customer's vault
// from NMI's own record, read by id: NMI lists no deleted schedule. One it
// cannot land answers why, and its plan when that is unmapped.
func landNMISchedule(ctx context.Context, d *db.DB, client *nmiint.NMIClient, merchantID, psp, customer uuid.UUID, schedule string, charges []reconcile.RemoteTransaction, now time.Time) (uuid.UUID, string, string, error) {
	rec, live, err := client.GetSubscription(nmiint.Bulk(ctx), schedule)
	if err != nil {
		return uuid.Nil, "", "", &nmiProviderFetchError{err: fmt.Errorf("nmi schedule %s: %w", schedule, err)}
	}
	proven, err := readStandaloneScheduleSales(ctx, d, client, merchantID, psp, customer, strings.TrimSpace(rec.ID))
	if err != nil {
		return uuid.Nil, "", "", err
	}
	var sub uuid.UUID
	var why string
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		held, err := blocks.ImportHolds(ctx, txdb.Gen(ctx), merchantID, psp, schedule)
		if err != nil {
			return err
		}
		if held {
			return errNMIHistoryImportHeld
		}
		if strings.TrimSpace(rec.ID) == "" {
			why = "NMI holds no schedule " + schedule + " under this key"
			return nil
		}
		sub, why, err = landNMIRecordWithHistory(ctx, txdb, merchantID, psp, customer, rec, live, charges, proven, now)
		return err
	})
	if plan := strings.TrimSpace(nmiTerms(rec, live, now).PlanID); err == nil && sub == uuid.Nil && plan != "" && why == reconcile.UnmappedPlanReason(plan, psp) {
		return sub, why, plan, nil
	}
	return sub, why, "", err
}

// hasInlineReversal reports whether txns carries a succeeded reversal action
// (refund, void, or chargeback).
func hasInlineReversal(txns []reconcile.RemoteTransaction) bool {
	for _, t := range txns {
		if !t.Success {
			continue
		}
		switch t.Type {
		case reconcile.TransactionTypeRefund, reconcile.TransactionTypeVoid, reconcile.TransactionTypeChargeback:
			return true
		}
	}
	return false
}

// hasUnrecordedInlineReversal reports whether an already-recorded NMI
// transaction id still carries an inline refund, chargeback, or void that is
// not yet recorded in billing.payments.
func hasUnrecordedInlineReversal(id string, txns []reconcile.RemoteTransaction, recorded map[string]bool) bool {
	for _, t := range txns {
		if !t.Success {
			continue
		}
		switch t.Type {
		case reconcile.TransactionTypeVoid:
			return true
		case reconcile.TransactionTypeRefund:
			if strings.TrimSpace(t.OriginalTransactionID) == id && !recorded[payments.ReversalRefund+":"+id] {
				return true
			}
		case reconcile.TransactionTypeChargeback:
			if strings.TrimSpace(t.OriginalTransactionID) == id && !recorded[payments.ReversalChargeback+":"+id] {
				return true
			}
		}
	}
	return false
}

// hasMoneyMovement reports whether any normalized action of a transaction
// moved or reversed money (a succeeded sale, settlement, refund, void, or
// chargeback). Pure declines and authorizations moved no money.
func hasMoneyMovement(txns []reconcile.RemoteTransaction) bool {
	for _, t := range txns {
		if !t.Success {
			continue
		}
		switch t.Type {
		case reconcile.TransactionTypeSale, reconcile.TransactionTypeSettlement,
			reconcile.TransactionTypeRefund, reconcile.TransactionTypeVoid, reconcile.TransactionTypeChargeback:
			return true
		}
	}
	return false
}

// keepCharge keeps an NMI charge the history cannot place as an orphan of
// cause, whose release places it again (PlaceTransactions). A cause fixed
// meanwhile leaves it to the next read.
func keepCharge(ctx context.Context, d *db.DB, merchantID uuid.UUID, cause blocks.Cause, raw nmiint.QueryTransaction) error {
	kept, err := keepChargeStrict(ctx, d, merchantID, cause, raw)
	if err != nil {
		return err
	}
	if !kept {
		d.Log.InfoContext(ctx, "psp history: a charge's cause was fixed as it was read; the next read places it", "transaction_id", raw.TransactionID, "cause", cause)
	}
	return nil
}

// keepChargeStrict keeps raw as an orphan of cause and reports kept=false when
// blocks.Keep answers blocks.ErrCauseFixed.
func keepChargeStrict(ctx context.Context, d *db.DB, merchantID uuid.UUID, cause blocks.Cause, raw nmiint.QueryTransaction) (bool, error) {
	// Kept as its ids, amounts and actions: no cardholder's email.
	raw.Email = ""
	o := blocks.Orphan{
		Cause: cause,
		Kind:  blocks.OrphanTransaction,
		Ref:   strings.TrimSpace(raw.TransactionID),
		Rail:  string(models.RailNMI),
		Facts: map[string]any{"transaction": raw, "vault": raw.Vault()},
	}
	if cause.Kind() == blocks.KindCustomerUnlinked || cause.Kind() == blocks.KindChargeUnknown {
		// A live schedule escalates an unlinked vault. Unproven ownership
		// is raised separately by the history recorder.
		o.Passive = true
		o.Severity = string(incidents.Low)
	}
	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return blocks.Keep(ctx, d.NewWithPgxTx(tx).Gen(ctx), merchantID, o)
	})
	if errors.Is(err, blocks.ErrCauseFixed) {
		return false, nil
	}
	return err == nil, err
}

// summarizeNMICharges counts money-moving transactions and sums their native
// amounts in the first observed currency.
func summarizeNMICharges(txns []reconcile.RemoteTransaction) (count int, totalNative int64, currency string) {
	for i := range txns {
		t := &txns[i]
		if !t.Success {
			continue
		}
		switch t.Type {
		case reconcile.TransactionTypeSale, reconcile.TransactionTypeSettlement,
			reconcile.TransactionTypeRefund, reconcile.TransactionTypeVoid, reconcile.TransactionTypeChargeback:
		default:
			continue
		}
		count++
		cur := moneyutil.NormalizeCurrency(t.Currency)
		if cur == "" {
			continue
		}
		minor, err := t.MinorIn(cur)
		if err != nil {
			continue
		}
		native, err := moneyutil.RailMinorToNative(cur, minor)
		if err != nil {
			continue
		}
		if native < 0 {
			native = -native
		}
		if currency == "" {
			currency = cur
		}
		if cur == currency {
			totalNative += native
		}
	}
	return count, totalNative, currency
}

// adoptObservedNMIPrice hydrates PriceID on an imported unpriced subscription
// from its already-observed provider schedule when its remote plan is mapped,
// so history backfill records its payments immediately instead of parking them
// in history_price_unknown while ended psp_reads are still draining.
func adoptObservedNMIPrice(ctx context.Context, d *db.DB, repo *subscriptions.SubscriptionRepo, merchantID, psp uuid.UUID, current *models.Subscription, now time.Time) (*models.Subscription, error) {
	if current == nil || current.PriceID != uuid.Nil || current.RailSubscriptionID == "" {
		return current, nil
	}
	ps, err := d.Gen(ctx).GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID:         merchantID,
		PspID:              psp,
		Rail:               string(current.Rail),
		RailSubscriptionID: current.RailSubscriptionID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return current, nil
	}
	if err != nil {
		return nil, err
	}
	plan := strings.TrimSpace(models.DerefStr(ps.RemotePlanID))
	if plan == "" {
		return current, nil
	}
	remote := &reconcile.RemoteSubscription{
		PlanID:   plan,
		Amount:   strings.TrimSpace(models.DerefStr(ps.RawAmount)),
		Currency: strings.TrimSpace(models.DerefStr(ps.Currency)),
	}
	if ps.Amount != nil && *ps.Amount > 0 && remote.Currency != "" {
		if minor, merr := moneyutil.NativeToRailMinor(remote.Currency, *ps.Amount); merr == nil {
			remote.AmountCents = int64(minor)
		}
	}
	price, _, err := reconcile.ProviderPrice(ctx, d.Gen(ctx), current, remote)
	if err != nil || price == nil {
		return current, err
	}
	var start *time.Time
	if ps.StartedAt != nil && !ps.StartedAt.IsZero() {
		t := ps.StartedAt.UTC()
		start = &t
	}
	var refused string
	if err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var ferr error
		refused, ferr = reconcile.FillSubscriptionUnknowns(ctx, d.NewWithPgxTx(tx), current.ID, price, start, now, nil)
		return ferr
	}); err != nil {
		return nil, err
	}
	if refused != "" {
		return current, nil
	}
	return repo.GetByID(ctx, current.ID)
}

// parkUnpricedSubscriptionCharges preserves money-moving charges belonging to a
// subscription whose PriceID is still uuid.Nil so they never vanish past the
// history watermark: if the subscription's provider schedule names an unmapped
// plan, each charge parks under blocks.PriceUnmapped (auto-replayed once the
// plan is mapped); otherwise a High provider.unapplied incident surfaces them.
func parkUnpricedSubscriptionCharges(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, sub *models.Subscription, txns []reconcile.RemoteTransaction, moneyRaw []nmiint.QueryTransaction) error {
	if !hasMoneyMovement(txns) {
		return nil
	}
	q := d.Gen(ctx)
	var plan string
	if sub.RailSubscriptionID != "" {
		ps, err := q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
			MerchantID:         merchantID,
			PspID:              psp,
			Rail:               string(sub.Rail),
			RailSubscriptionID: sub.RailSubscriptionID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && ps.RemotePlanID != nil {
			plan = strings.TrimSpace(*ps.RemotePlanID)
		}
	}
	if plan != "" && len(moneyRaw) > 0 {
		cause := blocks.PriceUnmapped(psp, plan)
		allKept := true
		for _, raw := range moneyRaw {
			kept, err := keepChargeStrict(ctx, d, merchantID, cause, raw)
			if err != nil {
				return err
			}
			if !kept {
				allKept = false
				break
			}
		}
		if allKept {
			return nil
		}
	}
	txnIDs := make([]string, 0, len(moneyRaw))
	for _, raw := range moneyRaw {
		if id := strings.TrimSpace(raw.TransactionID); id != "" {
			txnIDs = append(txnIDs, id)
		}
	}
	chargeCount, totalAmount, currency := summarizeNMICharges(txns)
	ev := map[string]any{
		"subscription_id": billing.SubscriptionID(sub.ID).String(),
		"customer_id":     billing.CustomerID(sub.CustomerID).String(),
		"transaction_ids": txnIDs,
		"charge_count":    chargeCount,
	}
	if sub.RailSubscriptionID != "" {
		ev["rail_subscription_id"] = sub.RailSubscriptionID
	}
	if plan != "" {
		ev["plan_id"] = plan
	}
	if currency != "" {
		ev["currency"] = currency
		ev["amount"] = strconv.FormatInt(totalAmount, 10)
	}
	return noteHistory(ctx, q, merchantID, psp, incidents.High, "history_price_unknown", "subscription:"+sub.ID.String(), ev,
		"NMI recorded charges for subscription "+billing.SubscriptionID(sub.ID).String()+" whose local price is still unset: assign or map its price and replay its transactions so no money fact is dropped.")
}

// landNMIRecordWithHistory repairs standalone charges when history or the roster lands their schedule.
func landNMIRecordWithHistory(ctx context.Context, d *db.DB, merchantID, psp, customer uuid.UUID, rec nmiint.V5Subscription, live bool, charges []reconcile.RemoteTransaction, proven map[string]bool, now time.Time) (uuid.UUID, string, error) {
	var id uuid.UUID
	var why string
	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: customer}); err != nil {
			return err
		}
		var err error
		id, why, err = landNMIRecord(ctx, txdb, merchantID, psp, customer, rec, live, charges, now)
		if err != nil || id == uuid.Nil || len(proven) == 0 {
			return err
		}
		sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByID(ctx, id)
		if err != nil || sub.CustomerID != customer {
			return err
		}
		return attachStandaloneScheduleSales(ctx, txdb, sub, proven, now)
	})
	return id, why, err
}

// readStandaloneScheduleSales fetches proof before the customer is locked.
func readStandaloneScheduleSales(ctx context.Context, d *db.DB, client *nmiint.NMIClient, merchantID, psp, customer uuid.UUID, schedule string) (map[string]bool, error) {
	if schedule == "" {
		return nil, nil
	}
	charges, err := d.Gen(ctx).ListStandaloneImportedCharges(ctx, gen.ListStandaloneImportedChargesParams{
		MerchantID: merchantID, PspID: psp, CustomerID: customer,
	})
	if err != nil || len(charges) == 0 {
		return nil, err
	}
	report, err := client.ScheduleTransactions(nmiint.Bulk(ctx), []string{schedule}, charges[0].OccurredAt)
	if err != nil {
		return nil, &nmiProviderFetchError{err: fmt.Errorf("read standalone charges of NMI schedule %s: %w", schedule, err)}
	}
	reported := make(map[string]bool, len(report))
	for _, t := range report {
		if named := t.RecurringScheduleID(); named == "" || named == schedule {
			reported[strings.TrimSpace(t.TransactionID)] = true
		}
	}
	proven := make(map[string]bool)
	for _, charge := range charges {
		if reported[charge.TransactionID] {
			proven[charge.TransactionID] = true
		}
	}
	return proven, nil
}

func attachStandaloneScheduleSales(ctx context.Context, txdb *db.DB, sub *models.Subscription, proven map[string]bool, now time.Time) error {
	if len(proven) == 0 {
		return nil
	}
	// Recheck eligibility under the customer lock after the report returns.
	q := txdb.Gen(ctx)
	charges, err := q.ListStandaloneImportedCharges(ctx, gen.ListStandaloneImportedChargesParams{
		MerchantID: sub.MerchantID, PspID: sub.PspID, CustomerID: sub.CustomerID,
	})
	if err != nil {
		return err
	}
	var sales []reconcile.RemoteTransaction
	for _, charge := range charges {
		if !proven[charge.TransactionID] {
			continue
		}
		amount, err := moneyutil.FormatMoney(charge.Amount, charge.Currency)
		if err != nil {
			return err
		}
		sales = append(sales, reconcile.RemoteTransaction{
			TransactionID: charge.TransactionID, SubscriptionID: sub.RailSubscriptionID,
			ScheduleProven: true, Type: reconcile.TransactionTypeSale, Success: true,
			Amount: amount.String(), Currency: charge.Currency, OccurredAt: charge.OccurredAt,
		})
	}
	if len(sales) == 0 {
		return nil
	}
	if _, err := reconcile.BackfillSubscriptionPayments(ctx, txdb, sub, sales, now, now.Sub(sales[0].OccurredAt)); err != nil {
		return err
	}
	// A sale with no available cycle can stay standalone with its finding.
	for _, sale := range sales {
		rail := string(sub.Rail)
		p, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{
			MerchantID: sub.MerchantID, PspID: &sub.PspID, Rail: &rail,
			Channel: string(models.ChannelRail), TransactionID: sale.TransactionID,
		})
		if err != nil {
			return err
		}
		if models.DerefUUID(p.SubscriptionID) != sub.ID {
			continue
		}
		items, err := q.ListOrphanRecords(ctx, gen.ListOrphanRecordsParams{
			MerchantID: sub.MerchantID, PspID: sub.PspID, Types: []string{incidents.ProviderUnapplied},
			Key: "attachment:" + sale.TransactionID,
		})
		if err != nil {
			return err
		}
		if _, err := incidents.ClearItems(ctx, q, sub.MerchantID, items); err != nil {
			return err
		}
	}
	return nil
}

// landNMIRecord lands NMI's record of a schedule on customer: its start, the
// PSP's price mapping its plan, its terms and state. A live one is
// materialized with its access; a deleted one lands ended at its last
// approved charge, why unknown. Without a mapped price it lands nowhere: the
// reason is answered.
func landNMIRecord(ctx context.Context, d *db.DB, merchantID, psp, customer uuid.UUID, rec nmiint.V5Subscription, live bool, charges []reconcile.RemoteTransaction, now time.Time) (uuid.UUID, string, error) {
	schedule := strings.TrimSpace(rec.ID)
	terms := nmiTerms(rec, live, now)
	price, why, err := reconcile.ProviderPrice(ctx, d.Gen(ctx), &models.Subscription{MerchantID: merchantID, PspID: psp, Rail: models.RailNMI}, terms)
	if err != nil || price == nil {
		return uuid.Nil, why, err
	}
	var first, last *time.Time
	for _, t := range charges {
		if t.Success && t.Type == reconcile.TransactionTypeSale {
			at := t.OccurredAt.UTC()
			if first == nil || at.Before(*first) {
				first = &at
			}
			if last == nil || at.After(*last) {
				last = &at
			}
		}
	}
	// Without NMI's start, its earliest approved charge dates it.
	start := terms.StartedAt
	startStated := terms.StartedAt != nil
	if start == nil {
		if first == nil {
			return uuid.Nil, "NMI's record states no start and no approved charge dates it", nil
		}
		start = first
	}
	if start.After(now) {
		// NMI Recurring v5 start_date is the first scheduled recurring billing
		// date, not subscription signup. For a delayed-start schedule whose
		// start_date is still in the future, derive started_at from the
		// earliest approved charge, else one billing cycle before start_date
		// clamped to <= now.
		startStated = false
		if first != nil && !first.After(now) {
			start = first
		} else {
			derived := delayedStartOrigin(*start, terms.IntervalDays, terms.IntervalMonths, price, now)
			start = &derived
		}
	}
	var id uuid.UUID
	var createErr error
	if live {
		status := models.StatusActive
		if terms.Status == reconcile.SubscriptionStatusPastDue {
			status = models.StatusPastDue
		}
		periodStart := deriveNMIPeriodStart(terms.NextBillingAt, last, start, terms.IntervalDays, terms.IntervalMonths, price, now)
		res, err := (&reconcile.PGLocalWriter{DB: d, Now: func() time.Time { return now }}).MaterializeSubscription(ctx, reconcile.MaterializeSubscriptionAction{Provider: reconcile.ProviderNMI, PspID: psp,
			Rail: string(models.RailNMI), RailSubscriptionID: schedule, CustomerID: customer, PriceID: price.ID, ProductID: price.ProductID, Status: status,
			PeriodStartsAt: periodStart, PeriodEndsAt: terms.NextBillingAt, StartedAt: *start, StartStated: startStated})
		if err != nil {
			if isRailSubscriptionUniqueViolation(err) {
				createErr = err
			} else {
				return uuid.Nil, "", fmt.Errorf("land NMI schedule %s: %w", schedule, err)
			}
		} else {
			id = res.SubscriptionID
		}
	} else {
		// NMI states no end of a deleted schedule: it ends at its last
		// approved charge, else its start, why unknown.
		end := start
		if last != nil && last.After(*start) {
			end = last
		}
		unknownEnd := models.EndReasonUnknown
		sub := &models.Subscription{ID: uuidutil.NewV7(), CustomerID: customer, ProductID: price.ProductID, PriceID: price.ID, PspID: psp, Rail: models.RailNMI,
			RailSubscriptionID: schedule, Status: models.StatusEnded, CollectionPolicy: models.CollectionPolicyNMISchedule,
			StartedAt: start, EndedAt: end, EndReason: &unknownEnd, CreatedAt: now, UpdatedAt: now}
		if err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return subscriptions.NewSubscriptionRepo(d.NewWithPgxTx(tx)).Create(ctx, sub)
		}); err != nil {
			if isRailSubscriptionUniqueViolation(err) {
				createErr = err
			} else {
				return uuid.Nil, "", fmt.Errorf("land NMI schedule %s: %w", schedule, err)
			}
		} else {
			id = sub.ID
		}
	}
	alreadyLanded := false
	if id == uuid.Nil {
		// Another reader or import landed this schedule between placeNMICharges
		// and MaterializeSubscription/Create; resolve its subscription id so
		// recordNMIHistory still records every payment in charges.
		existing, err := d.Gen(ctx).GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{
			MerchantID:         merchantID,
			PspID:              psp,
			Rail:               string(models.RailNMI),
			RailSubscriptionID: schedule,
		})
		if err != nil {
			if db.IsNotFound(err) {
				if createErr != nil {
					return uuid.Nil, "", fmt.Errorf("land NMI schedule %s: %w", schedule, createErr)
				}
				return uuid.Nil, "it is already landed", nil
			}
			return uuid.Nil, "", fmt.Errorf("lookup NMI schedule %s: %w", schedule, err)
		}
		id = existing.ID
		alreadyLanded = true
	}
	if live {
		// Its terms are NMI's, accepted as the read accepts them.
		landed, err := subscriptions.NewSubscriptionRepo(d).GetByID(ctx, id)
		if err != nil {
			return uuid.Nil, "", fmt.Errorf("load NMI schedule %s: %w", schedule, err)
		}
		if !alreadyLanded || landed.ProviderReadAt == nil {
			if err := (&reconcile.PGLocalWriter{DB: d, Now: func() time.Time { return now }}).AcceptReadSchedule(ctx, landed, terms); err != nil {
				return uuid.Nil, "", fmt.Errorf("provider terms: %w", err)
			}
		}
		if err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return reconcile.ReadRecurringAgreement(ctx, d.NewWithPgxTx(tx), id, charges, now)
		}); err != nil {
			d.Log.WarnContext(ctx, "psp history: the schedule's recurring agreement was not recorded", "subscription_id", id, logx.Err(err))
		}
	}
	return id, "", nil
}

func isRailSubscriptionUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "subscriptions_psp_id_rail_subscription_key_key"
}

// deriveNMIPeriodStart derives a live NMI schedule's current_period_starts_at
// from its latest approved charge (< nextBillingAt and within one billing
// cycle + boundary slack), else nextBillingAt minus the known billing cycle
// clamped to [startedAt, now]. Never fabricates now when cadence and charges
// are unknown.
func deriveNMIPeriodStart(nextBillingAt, lastCharge, startedAt *time.Time, intervalDays, intervalMonths int, price *models.Price, now time.Time) *time.Time {
	if nextBillingAt == nil || nextBillingAt.IsZero() {
		return nil
	}
	end := nextBillingAt.UTC()
	hours, months := intervalDays*24, intervalMonths
	if hours <= 0 && months <= 0 && price != nil {
		if m := price.ProviderBillingMonths(); m != nil && *m > 0 {
			months = *m
		} else if h := price.ProviderBillingInterval(); h != nil && *h > 0 {
			hours = *h
		}
	}
	var cycleStart time.Time
	hasCycle := false
	switch {
	case months > 0:
		cycleStart = calendarutil.AddMonths(end, -months).UTC()
		hasCycle = true
	case hours > 0:
		cycleStart = end.Add(-time.Duration(hours) * time.Hour).UTC()
		hasCycle = true
	}
	if lastCharge != nil && !lastCharge.IsZero() {
		cand := lastCharge.UTC()
		if cand.Before(end) && (now.IsZero() || !cand.After(now.UTC())) {
			if !hasCycle || !cand.Before(cycleStart.Add(-reconcile.BoundarySlack)) {
				return &cand
			}
		}
	}
	if !hasCycle {
		return nil
	}
	cand := cycleStart
	if startedAt != nil && !startedAt.IsZero() && startedAt.UTC().After(cand) && startedAt.UTC().Before(end) {
		cand = startedAt.UTC()
	}
	if !now.IsZero() && cand.After(now.UTC()) {
		cand = now.UTC()
	}
	if !cand.Before(end) {
		return nil
	}
	return &cand
}

// delayedStartOrigin derives a past-or-present started_at for an active NMI
// delayed-start schedule whose declared start_date is still in the future: one
// billing cycle before start_date when that falls at or before now, else now.
func delayedStartOrigin(startDate time.Time, intervalDays, intervalMonths int, price *models.Price, now time.Time) time.Time {
	hours, months := intervalDays*24, intervalMonths
	if hours <= 0 && months <= 0 && price != nil {
		if h := price.ProviderBillingInterval(); h != nil && *h > 0 {
			hours = *h
		}
		if m := price.ProviderBillingMonths(); m != nil && *m > 0 {
			months = *m
		}
	}
	var origin time.Time
	switch {
	case months > 0:
		origin = calendarutil.AddMonths(startDate.UTC(), -months)
	case hours > 0:
		origin = startDate.UTC().Add(-time.Duration(hours) * time.Hour)
	default:
		return now.UTC()
	}
	if origin.After(now) {
		return now.UTC()
	}
	return origin.UTC()
}

// spans reports whether the subscription's life spans at: from its start to
// its end; an unknown bound spans.
func spans(s gen.ListCustomerPSPSubscriptionsRow, at time.Time) bool {
	if begin := s.StartedAt; begin != nil && at.Before(begin.Add(-reconcile.BoundarySlack)) {
		return false
	}
	return s.EndedAt == nil || !at.After(s.EndedAt.Add(reconcile.BoundarySlack))
}

// mayStillBillAfterEnd reports whether s is a non-terminal canceled schedule
// that began before at (with boundary slack) and ended before at: NMI may still
// be billing it past ended_at, so it must be checked via a filtered report.
func mayStillBillAfterEnd(s gen.ListCustomerPSPSubscriptionsRow, at time.Time) bool {
	if s.Status != string(models.StatusEnded) || s.RailSubscriptionID == nil || strings.TrimSpace(*s.RailSubscriptionID) == "" {
		return false
	}
	if s.EndedAt == nil || !at.After(s.EndedAt.Add(reconcile.BoundarySlack)) {
		return false
	}
	if begin := s.StartedAt; begin != nil && at.Before(begin.Add(-reconcile.BoundarySlack)) {
		return false
	}
	if s.EndReason == nil {
		return true
	}
	er := models.EndReason(*s.EndReason)
	return er.IsPaymentLapse() || er == models.EndReasonUnknown
}

// isPreStart reports whether s is an NMI schedule subscription whose recorded
// start is later than at beyond boundary slack: an earlier recurring bill or a
// Day-0 standalone initial sale before add_subscription may belong to s.
func isPreStart(s gen.ListCustomerPSPSubscriptionsRow, at time.Time) bool {
	if at.IsZero() || s.StartedAt == nil || s.RailSubscriptionID == nil || strings.TrimSpace(*s.RailSubscriptionID) == "" {
		return false
	}
	return at.Before(s.StartedAt.Add(-reconcile.BoundarySlack))
}

// approvedSaleOf returns the native amount, currency, and timestamp of the
// approved sale in txns, if any.
func approvedSaleOf(txns []reconcile.RemoteTransaction) (amount int64, currency string, at time.Time, ok bool) {
	for i := range txns {
		t := &txns[i]
		if !t.Success || t.Type != reconcile.TransactionTypeSale || t.OccurredAt.IsZero() {
			continue
		}
		cur := moneyutil.NormalizeCurrency(t.Currency)
		if cur == "" {
			continue
		}
		minor, err := t.MinorIn(cur)
		if err != nil {
			continue
		}
		native, err := moneyutil.RailMinorToNative(cur, minor)
		if err != nil || native <= 0 {
			continue
		}
		return native, cur, t.OccurredAt.UTC(), true
	}
	return 0, "", time.Time{}, false
}

func subscriptionRecurringAmount(s gen.ListCustomerPSPSubscriptionsRow) (int64, string, bool) {
	if s.TermsAmount != nil && *s.TermsAmount > 0 && s.TermsCurrency != nil {
		if cur := moneyutil.NormalizeCurrency(*s.TermsCurrency); cur != "" {
			return *s.TermsAmount, cur, true
		}
	}
	if s.PriceAmount != nil && *s.PriceAmount > 0 && s.PriceCurrency != nil {
		if cur := moneyutil.NormalizeCurrency(*s.PriceCurrency); cur != "" {
			return *s.PriceAmount, cur, true
		}
	}
	return 0, "", false
}

func subscriptionRecurringCadence(s gen.ListCustomerPSPSubscriptionsRow) (hours, months int, ok bool) {
	switch {
	case s.TermsCadenceMonths != nil && *s.TermsCadenceMonths > 0:
		return 0, int(*s.TermsCadenceMonths), true
	case s.TermsCadenceHours != nil && *s.TermsCadenceHours > 0:
		return int(*s.TermsCadenceHours), 0, true
	case s.PriceCadenceMonths != nil && *s.PriceCadenceMonths > 0:
		return 0, int(*s.PriceCadenceMonths), true
	case s.PriceCadenceHours != nil && *s.PriceCadenceHours > 0:
		return int(*s.PriceCadenceHours), 0, true
	default:
		return 0, 0, false
	}
}

// matchesDay0Sale reports whether an untied approved standalone sale fits as
// the Day-0 initial sale immediately preceding s's delayed NMI schedule start.
func matchesDay0Sale(s gen.ListCustomerPSPSubscriptionsRow, amount int64, currency string, at time.Time) bool {
	if at.IsZero() || s.StartedAt == nil || s.RailSubscriptionID == nil || strings.TrimSpace(*s.RailSubscriptionID) == "" {
		return false
	}
	if s.HasDay0Sale {
		return false
	}
	start := s.StartedAt.UTC()
	if !at.Before(start.Add(-reconcile.BoundarySlack)) {
		return false
	}
	if !s.EarliestPaymentAt.IsZero() && !s.EarliestPaymentAt.UTC().After(start.Add(-reconcile.BoundarySlack)) {
		return false
	}
	subAmount, subCurrency, ok := subscriptionRecurringAmount(s)
	if !ok || amount != subAmount || !strings.EqualFold(currency, subCurrency) {
		return false
	}
	hours, months, ok := subscriptionRecurringCadence(s)
	if !ok {
		return false
	}
	var oneCycleBefore time.Time
	if months > 0 {
		oneCycleBefore = calendarutil.AddMonths(start, -months)
	} else {
		oneCycleBefore = start.Add(-time.Duration(hours) * time.Hour)
	}
	slack := min(nmiDay0SaleSlack, max(reconcile.BoundarySlack, start.Sub(oneCycleBefore)/2))
	return !at.Before(oneCycleBefore.Add(-slack))
}

// placeDay0StandaloneSales attributes still-unplaced pre-start approved sales
// when a unique NMI schedule on the customer starts within one billing cadence
// at the exact recurring amount and currency, and no other unplaced standalone
// sale in the batch competes for that subscription's Day-0 slot.
func placeDay0StandaloneSales(byID map[string]*nmiCharge, order []string, preStartCharges []*nmiCharge) {
	if len(preStartCharges) == 0 {
		return
	}
	batchEarliestSale := map[uuid.UUID]time.Time{}
	for _, id := range order {
		c := byID[id]
		if c == nil || c.sub == uuid.Nil {
			continue
		}
		if _, _, at, ok := approvedSaleOf(c.txns); ok {
			if prev, seen := batchEarliestSale[c.sub]; !seen || at.Before(prev) {
				batchEarliestSale[c.sub] = at
			}
		}
	}
	day0Claim := map[uuid.UUID][]*nmiCharge{}
	for _, c := range preStartCharges {
		if c.sub != uuid.Nil || isUnnamedRecurring(c.raw) || c.raw.RecurringScheduleID() != "" {
			continue
		}
		amount, currency, saleAt, ok := approvedSaleOf(c.txns)
		if !ok {
			continue
		}
		var matched uuid.UUID
		matches := 0
		for _, s := range c.preStart {
			eff := s
			if earlier, seen := batchEarliestSale[s.ID]; seen && (eff.StartedAt == nil || earlier.Before(*eff.StartedAt)) {
				t := earlier
				eff.StartedAt = &t
			}
			if matchesDay0Sale(eff, amount, currency, saleAt) {
				matched = s.ID
				matches++
			}
		}
		if matches == 1 {
			day0Claim[matched] = append(day0Claim[matched], c)
		}
	}
	for subID, claimed := range day0Claim {
		if len(claimed) != 1 {
			continue
		}
		claimed[0].sub = subID
		markDay0Attribution(claimed[0].txns)
	}
}

func markDay0Attribution(txns []reconcile.RemoteTransaction) {
	for i := range txns {
		if txns[i].Success && txns[i].Type == reconcile.TransactionTypeSale {
			if txns[i].PaymentMetadata == nil {
				txns[i].PaymentMetadata = map[string]any{}
			}
			txns[i].PaymentMetadata[nmiAttributionMetaKey] = nmiAttributionDay0Sale
		}
	}
}

// earliestRecordedApprovedSaleAt returns the earliest approved sale in txns
// that BackfillSubscriptionPayments processed (stopping before unresolved if
// one failed), matching its oldest-first sort order and lookback bound.
func earliestRecordedApprovedSaleAt(txns []reconcile.RemoteTransaction, unresolved *reconcile.UnresolvedReceiptError, now time.Time, lookbackCap time.Duration) (time.Time, bool) {
	if len(txns) == 0 {
		return time.Time{}, false
	}
	order := make([]int, len(txns))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		x, y := txns[a], txns[b]
		if !x.OccurredAt.Equal(y.OccurredAt) {
			if x.OccurredAt.Before(y.OccurredAt) {
				return -1
			}
			return 1
		}
		return cmp.Compare(x.TransactionID, y.TransactionID)
	})
	cutoff := now.Add(-lookbackCap)
	for _, i := range order {
		t := txns[i]
		if unresolved != nil && t.TransactionID == unresolved.TransactionID {
			break
		}
		if t.TransactionID == "" || t.OccurredAt.IsZero() || t.OccurredAt.Before(cutoff) {
			continue
		}
		if t.Success && t.Type == reconcile.TransactionTypeSale {
			return t.OccurredAt.UTC().Truncate(time.Microsecond), true
		}
	}
	return time.Time{}, false
}

// pullSubscriptionStartBack monotonically pulls sub.StartedAt earlier to the
// earliest approved sale recorded in txns so subsequent older history chunks
// see the updated start and unwind prior cycles cleanly. Whenever StartedAt
// moves earlier, any previously unplaced standalone customer payment within one
// cycle before the new start is re-checked and uniquely attached as the
// subscription's Day-0 sale so oldest-to-newest and newest-to-oldest sweeps
// converge to identical attribution.
func pullSubscriptionStartBack(ctx context.Context, d *db.DB, client *nmiint.NMIClient, sub *models.Subscription, txns []reconcile.RemoteTransaction, unresolved *reconcile.UnresolvedReceiptError, now time.Time) error {
	earliest, ok := earliestRecordedApprovedSaleAt(txns, unresolved, now, reconcile.HistoryLookback)
	if !ok {
		return nil
	}
	if sub.StartedAt != nil && !earliest.Before(*sub.StartedAt) {
		return nil
	}
	var proven map[string]bool
	if sub.StartedAt == nil {
		var err error
		proven, err = readStandaloneScheduleSales(ctx, d, client, sub.MerchantID, sub.PspID, sub.CustomerID, sub.RailSubscriptionID)
		if err != nil {
			return err
		}
	}
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		if sub.StartedAt == nil {
			if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: sub.MerchantID, ID: sub.CustomerID}); err != nil {
				return err
			}
		}
		locked, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return err
		}
		if locked.StartedAt != nil && !earliest.Before(*locked.StartedAt) {
			return nil
		}
		if _, err := subscriptionlog.RecoverStart(ctx, txdb.Gen(ctx), subscriptionlog.By(ctx, ""), gen.RecoverSubscriptionStartParams{
			MerchantID: locked.MerchantID,
			ID:         locked.ID,
			StartedAt:  earliest,
			Now:        now,
		}); err != nil {
			return err
		}
		if locked.StartedAt == nil {
			locked.StartedAt = &earliest
			if err := attachStandaloneScheduleSales(ctx, txdb, locked, proven, now); err != nil {
				return err
			}
		}
		return attachStandaloneDay0Sale(ctx, txdb, locked, earliest, now)
	})
}

type standaloneCustomerPayment struct {
	id            uuid.UUID
	transactionID string
	amount        int64
	currency      string
	occurredAt    time.Time
}

// attachStandaloneDay0Sale re-evaluates existing standalone customer payments
// (subscription_id IS NULL) on locked's PSP once locked.StartedAt moves back to
// newStart. If exactly one standalone payment uniquely matches locked as its
// Day-0 initial sale and competes with no other subscription of the customer,
// it attaches that payment (and its attempt), clears its HistoryUnplaced
// finding, and pulls StartedAt back to the Day-0 sale's timestamp.
func attachStandaloneDay0Sale(ctx context.Context, txdb *db.DB, locked *models.Subscription, newStart, now time.Time) error {
	if locked == nil || locked.RailSubscriptionID == "" {
		return nil
	}
	txq := txdb.Gen(ctx)
	subs, err := txq.ListCustomerPSPSubscriptions(ctx, gen.ListCustomerPSPSubscriptionsParams{
		MerchantID:  locked.MerchantID,
		PspID:       locked.PspID,
		CustomerIds: []uuid.UUID{locked.CustomerID},
	})
	if err != nil {
		return err
	}
	var target gen.ListCustomerPSPSubscriptionsRow
	found := false
	for _, s := range subs {
		if s.ID == locked.ID {
			target = s
			found = true
			break
		}
	}
	if !found || target.HasDay0Sale {
		return nil
	}
	t := newStart.UTC()
	target.StartedAt = &t

	rows, err := txdb.Qx(ctx).Query(ctx,
		`SELECT id, transaction_id, amount, currency, occurred_at
		 FROM billing.payments
		 WHERE merchant_id = $1
		   AND psp_id = $2
		   AND customer_id = $3
		   AND subscription_id IS NULL
		   AND reversal_kind IS NULL
		   AND metadata->>'nmi_attribution' IS DISTINCT FROM 'unnamed_recurring'
		   AND amount > 0
		   AND deleted_at IS NULL
		 ORDER BY occurred_at ASC, id ASC`,
		locked.MerchantID, locked.PspID, locked.CustomerID,
	)
	if err != nil {
		return err
	}
	var standalone []standaloneCustomerPayment
	for rows.Next() {
		var p standaloneCustomerPayment
		if err := rows.Scan(&p.id, &p.transactionID, &p.amount, &p.currency, &p.occurredAt); err != nil {
			rows.Close()
			return err
		}
		standalone = append(standalone, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	var matched []standaloneCustomerPayment
	for _, p := range standalone {
		at := p.occurredAt.UTC()
		if !matchesDay0Sale(target, p.amount, p.currency, at) {
			continue
		}
		competes := false
		for _, other := range subs {
			if other.ID == locked.ID {
				continue
			}
			if spans(other, at) || matchesDay0Sale(other, p.amount, p.currency, at) {
				competes = true
				break
			}
		}
		if competes {
			continue
		}
		matched = append(matched, p)
	}
	if len(matched) != 1 {
		return nil
	}
	day0 := matched[0]
	if _, err := txdb.Qx(ctx).Exec(ctx,
		`UPDATE billing.payments
		 SET subscription_id = $1,
		     metadata = COALESCE(metadata, '{}'::jsonb) || jsonb_build_object($4::text, $5::text)
		 WHERE merchant_id = $2 AND id = $3 AND subscription_id IS NULL`,
		locked.ID, locked.MerchantID, day0.id, nmiAttributionMetaKey, nmiAttributionDay0Sale,
	); err != nil {
		return err
	}
	if _, err := txdb.Qx(ctx).Exec(ctx,
		`UPDATE billing.payment_attempts
		 SET subscription_id = $1
		 WHERE merchant_id = $2 AND payment_id = $3 AND subscription_id IS NULL`,
		locked.ID, locked.MerchantID, day0.id,
	); err != nil {
		return err
	}
	if _, err := incidents.ClearSubject(ctx, txq, locked.MerchantID, incidents.ProviderUnapplied, reconcile.HistoryUnplaced, "transaction:"+day0.transactionID); err != nil {
		return err
	}
	day0At := day0.occurredAt.UTC().Truncate(time.Microsecond)
	if day0At.Before(newStart) {
		if _, err := subscriptionlog.RecoverStart(ctx, txq, subscriptionlog.By(ctx, ""), gen.RecoverSubscriptionStartParams{
			MerchantID: locked.MerchantID,
			ID:         locked.ID,
			StartedAt:  day0At,
			Now:        now,
		}); err != nil {
			return err
		}
	}
	return nil
}

func isUnnamedRecurring(t nmiint.QueryTransaction) bool {
	action, _ := t.Authorization()
	return t.RecurringScheduleID() == "" && strings.EqualFold(strings.TrimSpace(action.Source), "recurring")
}

// tieCharges is NMI's attachment rule for a charge that names no schedule
// among candidate schedules (by charge): the one whose transaction report
// filtered by it returns the charge. One report per candidate schedule,
// nmiint.MaxQueryIDs charges at a time; a charge no report returns is absent.
func tieCharges(ctx context.Context, client *nmiint.NMIClient, candidates map[string][]string) (map[string]string, error) {
	bySchedule := map[string][]string{}
	for charge, schedules := range candidates {
		for _, s := range slices.Compact(slices.Sorted(slices.Values(schedules))) {
			bySchedule[s] = append(bySchedule[s], charge)
		}
	}
	ties := map[string]string{}
	conflicts := map[string]bool{}
	for schedule, charges := range bySchedule {
		for len(charges) > 0 {
			if historyBudgetExpired(ctx) {
				return ties, errHistoryBudgetExceeded
			}
			n := min(len(charges), nmiint.MaxQueryIDs)
			report, err := client.TransactionReport(nmiint.Bulk(ctx), nmiint.QueryFilter{TransactionID: strings.Join(charges[:n], ","), SubscriptionID: schedule})
			if err != nil {
				return ties, &nmiProviderFetchError{err: fmt.Errorf("nmi filtered report of %s: %w", schedule, err)}
			}
			for _, t := range report.Transactions {
				id := strings.TrimSpace(t.TransactionID)
				if !slices.Contains(charges[:n], id) || (t.RecurringScheduleID() != "" && t.RecurringScheduleID() != schedule) {
					continue
				}
				if previous := ties[id]; previous != "" && previous != schedule {
					conflicts[id] = true
				}
				ties[id] = schedule
			}
			charges = charges[n:]
		}
	}
	for id := range conflicts {
		delete(ties, id)
	}
	return ties, nil
}

// recordUnplacedCharge records an approved standalone sale no subscription
// holds as its customer's payment, records recent declines as customer
// attempts without raising a history_unplaced incident, and links or escalates
// customer-vault reversals (refund, chargeback, void).
func recordUnplacedCharge(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, c *nmiCharge, now time.Time) error {
	id := strings.TrimSpace(c.raw.TransactionID)
	return reconcile.RetryOnDeadlock(ctx, d, func() error {
		return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := d.NewWithPgxTx(tx)
			// Pass 1: record standalone sales and recent declines so any inline
			// reversal in the same transaction finds its settled sale.
			for i := range c.txns {
				t := &c.txns[i]
				switch {
				case t.Success && t.Type == reconcile.TransactionTypeSale:
					if isUnnamedRecurring(c.raw) {
						t.PaymentMetadata = map[string]any{nmiAttributionMetaKey: "unnamed_recurring"}
					}
					if err := reconcile.RecordCustomerPayment(ctx, txdb, merchantID, psp, c.customer, id, t, nil, now); err != nil {
						return fmt.Errorf("record %s as a customer payment: %w", id, err)
					}
				case !t.Success && t.Type == reconcile.TransactionTypeDecline && !t.OccurredAt.Before(now.Add(-retention.PaymentAttempts)):
					if err := reconcile.RecordCustomerDeclineAttempt(payments.ObservedVia(ctx, "pull"), txdb.Gen(ctx), merchantID, psp, c.customer, id, t); err != nil {
						return fmt.Errorf("record %s as a customer decline attempt: %w", id, err)
					}
				}
			}
			if !hasMoneyMovement(c.txns) {
				return nil
			}
			// Pass 2: link or escalate customer-vault reversals (refund,
			// chargeback, void). Standalone sales that succeeded above are
			// already recorded and never raise history_unplaced.
			// Refunds can lock the orphan before the reversal finding.
			// Process them before voids regardless of the report's order.
			voidLast := func(t reconcile.RemoteTransaction) int {
				if t.Type == reconcile.TransactionTypeVoid {
					return 1
				}
				return 0
			}
			reversals := slices.SortedStableFunc(slices.Values(c.txns), func(a, b reconcile.RemoteTransaction) int {
				return cmp.Compare(voidLast(a), voidLast(b))
			})
			for i := range reversals {
				t := &reversals[i]
				if !t.Success {
					continue
				}
				switch t.Type {
				case reconcile.TransactionTypeRefund, reconcile.TransactionTypeChargeback:
					_, linked, reason, err := reconcile.RecordCustomerReversal(ctx, txdb, merchantID, psp, c.customer, models.RailNMI, *t, now)
					if err != nil {
						return fmt.Errorf("record unplaced customer %s %s: %w", t.Type, id, err)
					}
					if linked {
						if _, err := blocks.ClearOrphan(ctx, txdb.Gen(ctx), merchantID, psp, blocks.OrphanSubject(blocks.OrphanTransaction, id), uuid.Nil); err != nil {
							return err
						}
						if _, err := incidents.Clear(ctx, txdb.Gen(ctx), merchantID, incidents.PullReversalUnlinked, string(models.RailNMI)+":"+t.TransactionID); err != nil {
							return err
						}
						continue
					}
					if reason == "original_sale_not_found" {
						origRef := strings.TrimSpace(t.OriginalTransactionID)
						if origRef == "" {
							origRef = id
						}
						rawCopy := c.raw
						rawCopy.Email = ""
						keepErr := blocks.Keep(ctx, txdb.Gen(ctx), merchantID, blocks.Orphan{
							Cause:    blocks.ChargeUnknown(psp, origRef),
							Kind:     blocks.OrphanTransaction,
							Ref:      id,
							Rail:     string(models.RailNMI),
							Passive:  true,
							Severity: string(incidents.Low),
							Facts:    map[string]any{"transaction": rawCopy, "vault": rawCopy.Vault()},
						})
						if errors.Is(keepErr, blocks.ErrCauseFixed) {
							_, retryLinked, retryReason, rerr := reconcile.RecordCustomerReversal(ctx, txdb, merchantID, psp, c.customer, models.RailNMI, *t, now)
							if rerr != nil {
								return fmt.Errorf("retry unplaced customer %s %s: %w", t.Type, id, rerr)
							}
							if retryLinked {
								if _, err := incidents.Clear(ctx, txdb.Gen(ctx), merchantID, incidents.PullReversalUnlinked, string(models.RailNMI)+":"+t.TransactionID); err != nil {
									return err
								}
								continue
							}
							reason = retryReason
						} else if keepErr != nil {
							return fmt.Errorf("park unplaced customer reversal %s: %w", id, keepErr)
						}
					}
					if err := raiseUnplacedCustomerReversal(ctx, txdb.Gen(ctx), merchantID, psp, c.customer, c.raw.Vault(), *t, reason, nil); err != nil {
						return fmt.Errorf("escalate unplaced customer %s %s: %w", t.Type, id, err)
					}
				case reconcile.TransactionTypeVoid:
					var localPayID *uuid.UUID
					rail := string(models.RailNMI)
					if existing, err := txdb.Gen(ctx).GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{
						MerchantID: merchantID, PspID: &psp, Channel: string(models.ChannelRail), Rail: &rail, TransactionID: id,
					}); err == nil {
						pid := existing.ID
						localPayID = &pid
					} else if !errors.Is(err, pgx.ErrNoRows) {
						return err
					}
					if err := raiseUnplacedCustomerReversal(ctx, txdb.Gen(ctx), merchantID, psp, c.customer, c.raw.Vault(), *t, "voided_unplaced_charge", localPayID); err != nil {
						return fmt.Errorf("escalate unplaced customer void %s: %w", id, err)
					}
				}
			}
			return nil
		})
	})
}

func raiseUnplacedCustomerReversal(ctx context.Context, q *gen.Queries, merchantID, psp, customer uuid.UUID, vault string, t reconcile.RemoteTransaction, reason string, localPaymentID *uuid.UUID) error {
	ev := map[string]any{
		"rail":           string(models.RailNMI),
		"psp_id":         billing.PSPID(psp).String(),
		"customer_id":    billing.CustomerID(customer).String(),
		"transaction_id": t.TransactionID,
		"reversal_type":  string(t.Type),
		"reason":         reason,
	}
	if vault != "" {
		ev["vault"] = vault
	}
	if orig := strings.TrimSpace(t.OriginalTransactionID); orig != "" {
		ev["original_transaction_id"] = orig
	}
	if !t.OccurredAt.IsZero() {
		ev["occurred_at"] = t.OccurredAt.UTC().Format(time.RFC3339Nano)
	}
	if cur := moneyutil.NormalizeCurrency(t.Currency); cur != "" {
		ev["currency"] = cur
		if minor, err := t.MinorIn(cur); err == nil {
			if native, err := moneyutil.RailMinorToNative(cur, minor); err == nil {
				if native < 0 {
					native = -native
				}
				ev["amount"] = strconv.FormatInt(native, 10)
			}
		}
	}
	if localPaymentID != nil {
		ev["payment_id"] = billing.PaymentID(*localPaymentID).String()
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	var pspPtr *uuid.UUID
	if psp != uuid.Nil {
		p := psp
		pspPtr = &p
	}
	action := fmt.Sprintf("NMI reported an unplaced customer %s (transaction %s) for customer %s (%s): inspect the original charge and reconcile it.", t.Type, t.TransactionID, billing.CustomerID(customer).String(), reason)
	_, err = incidents.Raise(ctx, q, incidents.Incident{
		Merchant: merchantID,
		PSP:      pspPtr,
		Type:     incidents.PullReversalUnlinked,
		Subject:  string(models.RailNMI) + ":" + t.TransactionID,
		Severity: incidents.High,
		Action:   action,
		Evidence: raw,
	})
	return err
}

func noteHistory(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, severity incidents.Severity, kind, subject string, evidence map[string]any, action string) error {
	evidence["psp_id"] = billing.PSPID(psp).String()
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	var pspPtr *uuid.UUID
	if psp != uuid.Nil {
		p := psp
		pspPtr = &p
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{
		Merchant: merchantID,
		PSP:      pspPtr,
		Type:     incidents.ProviderUnapplied,
		Subject:  kind,
		Severity: severity,
		Action:   action,
		Evidence: raw,
	}, incidents.Item{Key: subject, Body: raw})
	return err
}
