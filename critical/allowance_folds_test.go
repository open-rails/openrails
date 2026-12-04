//go:build integration

package critical_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
)

// An allowance's balance is derived from the event store: a sync stamps each
// use in its window and writes nothing for it in PostgreSQL; a read burns
// the store's usage over the customer's stored grant; the fold job, or the
// next exact Consume, burns each closed window into the grant once.

// weeklyWork is a weekly allowance of work units every customer holds, and
// a dynamic price that prices work at what it states.
const weeklyWork = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
allowances:
  weekly: {meter: work, unit: units, issue_after_reset: {amount: '100'}, usage_period: {kind: week}}
default_entitlements: [weekly]
products:
  metered:
    display_name: Metered
    prices:
      work: {kind: metered, currency: USD, metered: {meter: work, pricing: {model: dynamic}}}
`

// rolloverWork is weeklyWork's allowance rolling over up to three weeks'.
var rolloverWork = strings.Replace(weeklyWork, "usage_period: {kind: week}}", "usage_period: {kind: week}, rollover: true, max_balance: 300}", 1)

// folds are the fold rows alpha's customer's grants logged.
func folds(t *testing.T, w *world, customer billing.CustomerID) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(w, "allowance_log")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND type = 'fold'", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&n))
	return n
}

func TestAllowanceFolds(t *testing.T) {
	t.Run("OR-J24-S180/a-sync-of-ten-thousand-items-over-five-thousand-customers-on-an-allowance-meter-locks-no-customer-and-adds-at-most-three-reads", func(t *testing.T) {
		counter := &statementCounter{}
		w := newWorld(t, traced(t, counter))
		usageMeter(t, w.alpha, 1)
		customers := make([]billing.CustomerID, billing.MaxSyncUsageItems/2)
		warm := make([]billing.UsageItem, len(customers))
		for i := range customers {
			customers[i] = billing.CustomerID(uuid.New())
			warm[i] = usageInput(customers[i], "first-use", 1)
		}
		warmed := newStream()
		for first := 0; first < len(warm); first += 1000 {
			settleUsage(t, w.alpha, warmed, numbered(int64(first)+1, warm[first:first+1000]...)...)
		}
		marker := "payload-" + uuid.NewString()[:8]
		counter.marker.Store(&marker)
		// Two items a customer, of every customer: the most a sync carries.
		items := func(prefix string, n int) []billing.UsageItem {
			out := make([]billing.UsageItem, n)
			for i := range out {
				out[i] = usageInput(customers[i/2], marker+"-"+prefix+"-"+strconv.Itoa(i), 1)
				out[i].Metadata = map[string]any{"note": marker}
			}
			return out
		}
		plain, carried := syncStatements(t, w, counter, items("plain", billing.MaxSyncUsageItems))
		require.Empty(t, carried)

		// Every customer holds a weekly allowance on the meter.
		_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "compute-weekly", billing.SetAllowanceParams{Meter: "compute",
			IssueAfterReset: catalog.IssueAfterReset{Amount: 1_000_000}, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodWeek}})
		require.NoError(t, err)
		grantDefaultKeys(t, w.alpha, "compute-weekly")
		syncStatements(t, w, counter, items("first", 10))
		many, carried := syncStatements(t, w, counter, items("many", billing.MaxSyncUsageItems))
		require.Empty(t, carried, "no statement carries an item's payload")
		few, _ := syncStatements(t, w, counter, items("few", 10))
		require.Empty(t, statementsDiff(few, many), "ten items of five customers and ten thousand of five thousand run the same statements")
		var added []string
		for name, n := range many {
			for range n - plain[name] {
				added = append(added, name)
			}
		}
		require.LessOrEqual(t, len(added), 3, "the allowance meter adds at most three statements: %v", statementsDiff(plain, many))
		for _, name := range added {
			require.True(t, strings.HasPrefix(name, "List") || strings.HasPrefix(name, "Get"), "%s: the allowance meter adds reads alone", name)
		}
		for _, name := range []string{"LockBalanceCustomers", "ListAllowanceBalances", "SaveAllowanceBalances", "InsertAllowanceLog"} {
			require.NotContains(t, many, name, "a sync neither locks a customer nor reads or writes a grant")
		}

		// A held customer lock does not hold the sync up, and the usage counts.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(t.Context(), "SELECT 1 FROM "+pgx.Identifier{w.schema, "customers"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2 FOR NO KEY UPDATE",
			w.alpha.MerchantID().UUID(), customers[0].UUID())
		require.NoError(t, err)
		started := time.Now()
		settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(customers[0], "while-locked", 1))...)
		require.Less(t, time.Since(started), time.Second, "intake takes no customer's lock")
		require.NoError(t, tx.Rollback(t.Context()))
		require.EqualValues(t, 7, customerAllowance(t, w.alpha, customers[0], "compute-weekly").Used, "two items of each sync since the grant, and the one while locked")
		require.Empty(t, storedBalances(t, w, customers[0]))
	})

	t.Run("OR-J24-S181/a-view-sees-usage-the-grant-has-not-folded-and-the-fold-job-burns-a-closed-week-once", func(t *testing.T) {
		w := newWorld(t)
		start := nextWeekday(w, time.Wednesday)
		w.clock.advanceTo(start)
		applyAllowances(t, w.alpha, weeklyWork)
		customer, idle := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "used", 30))...)

		// A gate's view and the customer's line read the store's usage; the
		// sync stored nothing.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{workView(customer), workView(idle)}})
		require.EqualValues(t, 70, lineOf(t, viewOf(t, out, customer), "weekly").Remaining)
		require.EqualValues(t, 100, lineOf(t, viewOf(t, out, idle), "weekly").Remaining)
		require.EqualValues(t, 30, customerAllowance(t, w.alpha, customer, "weekly").Used)
		require.Empty(t, storedBalances(t, w, customer), "unfolded")

		// The week closes: the fold job burns it into the grant, which the
		// next week starts full, once; the idle customer writes nothing.
		monday := mondayAfter(start)
		w.clock.advanceTo(monday.Add(ledger.AllowanceFoldDelay + time.Minute))
		require.Zero(t, customerAllowance(t, w.alpha, customer, "weekly").Used, "read before the fold, the new week")
		fleet := startFleet(t, w)
		for range 2 {
			runRegistered(t, fleet, "openrails.allowance_folds", 1)
			same(t, map[string]storedBalance{"work": {Key: "weekly", Remaining: 100, WindowStartsAt: monday}}, storedBalances(t, w, customer))
			require.Equal(t, 1, folds(t, w, customer), "folded once")
		}
		require.Empty(t, storedBalances(t, w, idle), "an idle customer writes nothing")
		require.Zero(t, folds(t, w, idle))
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "next-week", 5))...)
		require.EqualValues(t, 5, customerAllowance(t, w.alpha, customer, "weekly").Used)
	})

	t.Run("OR-J24-S182/a-fold-with-rollover-counts-the-usage-before-it-once", func(t *testing.T) {
		w := newWorld(t)
		start := nextWeekday(w, time.Wednesday)
		w.clock.advanceTo(start)
		applyAllowances(t, w.alpha, rolloverWork)
		customer := billing.CustomerID(uuid.New())
		remaining := func() int64 { t.Helper(); return customerAllowance(t, w.alpha, customer, "weekly").Remaining }
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "week-zero", 30))...)
		require.EqualValues(t, 70, remaining())

		// Monday: the seventy left roll over and a hundred is added, read
		// before any fold.
		monday := mondayAfter(start)
		w.clock.advanceTo(monday.Add(time.Hour))
		require.EqualValues(t, 170, remaining())
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "week-one", 20))...)
		require.EqualValues(t, 150, remaining())

		// The fold stores the week's start, 170, and still reads this week's
		// twenty from the store: the week before counts once, however often
		// it runs.
		fleet := startFleet(t, w)
		for range 2 {
			runRegistered(t, fleet, "openrails.allowance_folds", 1)
			same(t, map[string]storedBalance{"work": {Key: "weekly", Remaining: 170, WindowStartsAt: monday}}, storedBalances(t, w, customer))
			require.EqualValues(t, 150, remaining())
		}

		// A week on: 150 rolls over up to 200, plus 100.
		w.clock.advanceTo(monday.AddDate(0, 0, 7).Add(time.Hour))
		require.EqualValues(t, 250, remaining())
		runRegistered(t, fleet, "openrails.allowance_folds", 1)
		same(t, map[string]storedBalance{"work": {Key: "weekly", Remaining: 250, WindowStartsAt: monday.AddDate(0, 0, 7)}}, storedBalances(t, w, customer))
		require.EqualValues(t, 250, remaining())
		require.Equal(t, 2, folds(t, w, customer), "one fold a closed week")
	})

	t.Run("OR-J24-S183/two-concurrent-consumptions-and-a-gates-sync-never-overspend-a-refused-allowance", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, `schema_version: 1
meters:
  translation-votes: {event_type: translation-vote, aggregation: count}
allowances:
  votes-ten: {meter: translation-votes, issue_after_reset: {amount: 10}, usage_period: {kind: week}}
default_entitlements: [votes-ten]
`)
		customer := billing.CustomerID(uuid.New())
		g := newGate(t, a.alpha, openrails.GateDeps{})
		voteRequest := func(id string) billing.AdmitParams {
			return billing.AdmitParams{RequestID: id, CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer,
				Currency: "USD", Usage: &billing.UsageEstimate{EventType: "translation-vote"}}
		}
		// The gate syncs eight votes to the store and holds a ninth.
		for i := range 8 {
			require.NoError(t, gateAdmit(t, g, voteRequest(fmt.Sprintf("synced-%d", i))).Capture(t.Context(), new(billing.CaptureUsage{})))
		}
		gateFlush(t, g)
		held := gateAdmit(t, g, voteRequest("held"))
		holdsReported()
		require.EqualValues(t, 8, voteLine(t, a.alpha, customer).Used, "the synced votes are read from the store")

		// One vote is left: of two consumptions racing for it, one takes it.
		var mu sync.Mutex
		taken, refused := 0, 0
		var wg sync.WaitGroup
		for i := range 2 {
			client := a.alpha
			if i == 1 {
				client = a.alphaRemote
			}
			wg.Go(func() {
				key := fmt.Sprintf("race-%d", i)
				out, err := invoke[*billing.Consumption](t.Context(), client, "Consume", key, strict(customer, key, "translation-vote"))
				if err != nil {
					t.Errorf("consume %d: %v", i, err)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if out.Refusal == nil {
					taken++
				} else if out.Refusal.DenyCode == billing.DenyAllowanceExhausted {
					refused++
				}
			})
		}
		wg.Wait()
		require.Equal(t, [2]int{1, 1}, [2]int{taken, refused}, "the store's eight and the gate's hold leave one")
		require.NoError(t, held.Capture(t.Context(), new(billing.CaptureUsage{})))
		gateFlush(t, g)
		line := voteLine(t, a.alpha, customer)
		require.EqualValues(t, 10, line.Used, "never past the allowance")
		require.Zero(t, line.Remaining)
		require.Equal(t, billing.DenyAllowanceExhausted, vote(t, a.alpha, customer, "after").Refusal.DenyCode)
	})

	t.Run("OR-J24-S184/a-resend-after-a-lost-answer-counts-an-allowance-once", func(t *testing.T) {
		w, _ := exactlyOnceWorld(t)
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		items := numbered(1, usageInput(customer, "used", 5))
		// The first attempt commits and its answer is lost.
		var lost sync.Once
		t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.Committed && site.Kind == usagestreams.FailpointKind {
				var err error
				lost.Do(func() { err = errors.New("the answer is lost after the commit") })
				return err
			}
			return nil
		}))
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Usage: items})
		require.Error(t, err)
		require.EqualValues(t, 5, quotaTaken(t, w))
		require.EqualValues(t, 5, customerAllowance(t, w.alpha, customer, "compute-quota").Used)
		resendUsage(t, w.alpha, stream, items...)
		require.EqualValues(t, 5, quotaTaken(t, w), "the allowance is counted once")
		require.EqualValues(t, 5, customerAllowance(t, w.alpha, customer, "compute-quota").Used)
		require.Empty(t, storedBalances(t, w, customer), "and nothing of it is stored")
	})
}
