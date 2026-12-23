//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
	"github.com/open-rails/openrails/internal/retention"
)

// Usage is counted in the event store: intake stamps and locks no customer,
// pending usage and postings read the store's totals, and the sync that has
// the store take usage checks the balances it moved once it committed.

// statementCounter counts the statements a pool runs for one request, by
// name, by the X-Request-ID it was sent with: the route gate binds that id
// into the context every statement after it runs with, the checks after its
// commit included. A client's context values never reach the engine (the
// in-process transport drops them), and the engine's background loops (the
// replica heartbeat, the disputes wake loop) share the pool under no
// request. Armed with a marker, it names every statement whose text or
// arguments carry it.
type statementCounter struct {
	request atomic.Pointer[string]
	marker  atomic.Pointer[string]
	mu      sync.Mutex
	ran     map[string]int
	carried map[string]bool
}

func (c *statementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.count(ctx, data.SQL, data.Args)
	return ctx
}

// A statement scoped to a merchant outside a transaction is sent in a batch
// behind the setting that scopes it: the statement is counted, its setting
// is not.
func (c *statementCounter) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (c *statementCounter) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	if !strings.Contains(data.SQL, "set_config(") {
		c.count(ctx, data.SQL, data.Args)
	}
}

func (c *statementCounter) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (c *statementCounter) count(ctx context.Context, sql string, args []any) {
	if want := c.request.Load(); want != nil && history.RequestIDFrom(ctx) == *want {
		name := statementName(sql)
		c.mu.Lock()
		c.ran[name]++
		if marker := c.marker.Load(); marker != nil && (strings.Contains(sql, *marker) || slices.ContainsFunc(args, func(v any) bool { return carries(v, *marker) })) {
			c.carried[name] = true
		}
		c.mu.Unlock()
	}
}

// carries reports a statement argument holding text.
func carries(v any, text string) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return strings.Contains(x, text)
	case []byte:
		return bytes.Contains(x, []byte(text))
	case []string:
		return slices.ContainsFunc(x, func(s string) bool { return strings.Contains(s, text) })
	case [][]byte:
		return slices.ContainsFunc(x, func(b []byte) bool { return bytes.Contains(b, []byte(text)) })
	case fmt.Stringer:
		return strings.Contains(x.String(), text)
	}
	if raw, err := json.Marshal(v); err == nil && bytes.Contains(raw, []byte(text)) {
		return true
	}
	return strings.Contains(fmt.Sprintf("%v", v), text)
}

// statementsDiff lists the statements two counts ran a different number of
// times.
func statementsDiff(a, b map[string]int) []string {
	names := slices.Sorted(maps.Keys(a))
	for name := range b {
		if _, ok := a[name]; !ok {
			names = append(names, name)
		}
	}
	var out []string
	for _, name := range names {
		if a[name] != b[name] {
			out = append(out, fmt.Sprintf("%s: %d against %d", name, a[name], b[name]))
		}
	}
	return out
}

func (c *statementCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// traced has a world's pool count its statements.
func traced(t *testing.T, counter *statementCounter) func(*world) {
	return func(w *world) {
		pc := w.pool.Config().Copy()
		pc.ConnConfig.Tracer = counter
		pool, err := pgxpool.NewWithConfig(t.Context(), pc)
		require.NoError(t, err)
		t.Cleanup(pool.Close)
		w.deps.Postgres = pool
	}
}

// syncStatements syncs items on a stream of their own and answers the
// statements it ran, by name, and those that carried the counter's marker.
// A view of the first item's customer warms the replica first.
func syncStatements(t *testing.T, w *world, counter *statementCounter, items []billing.UsageEvent) (map[string]int, []string) {
	t.Helper()
	first := items[0]
	warmReplica(t, w, billing.ViewParams{CustomerID: first.CustomerID, Invoker: first.Invoker, Currency: first.Currency, EventType: ptr(first.EventType)})
	out, ran, carried := countedSync(t, w, counter, billing.SyncUsageParams{SessionID: newStream(), Events: items})
	require.Empty(t, out.Refused)
	return ran, carried
}

// viewStatements counts the statements one sync asking for views runs,
// by name, the replica warmed by a view of the first customer first.
func viewStatements(t *testing.T, w *world, counter *statementCounter, views []billing.ViewParams) map[string]int {
	t.Helper()
	warmReplica(t, w, views[0])
	out, ran, _ := countedSync(t, w, counter, billing.SyncUsageParams{SessionID: newStream(), Views: views})
	require.Empty(t, out.RefusedViews)
	require.Len(t, out.Views, len(views))
	return ran
}

// warmReplica asks for one customer's view, uncounted: what a replica reads
// once and keeps (the price versions of the customer's usage) is kept before
// a count, whichever count runs first. Every other customer's account stays
// as cold as it was.
func warmReplica(t *testing.T, w *world, view billing.ViewParams) {
	t.Helper()
	out := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(), Views: []billing.ViewParams{view}})
	require.Empty(t, out.RefusedViews)
}

// countedSync sends one sync through its route under the counter: its answer,
// the statements it ran by name and those that carried the marker. River
// wakes a queue's workers on an insert at most once per fetch cooldown:
// whether a job's insert sends that NOTIFY depends on the time since the last
// one, not on the sync, so it is not counted.
func countedSync(t *testing.T, w *world, counter *statementCounter, params billing.SyncUsageParams) (billing.SyncUsageResult, map[string]int, []string) {
	t.Helper()
	id := uuid.NewString()
	counter.mu.Lock()
	counter.ran, counter.carried = map[string]int{}, map[string]bool{}
	counter.mu.Unlock()
	counter.request.Store(&id)
	defer counter.request.Store(nil)
	route, path, in := routeRequest("SyncUsage", []any{params})
	body, err := json.Marshal(in)
	require.NoError(t, err)
	var out billing.SyncUsageResult
	header := http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {id}}
	require.NoError(t, internalengine.Stream(t.Context(), w.alpha, route.Method, path, bytes.NewReader(body), header, func(resp *http.Response) error {
		return json.NewDecoder(resp.Body).Decode(&out)
	}))
	counter.mu.Lock()
	defer counter.mu.Unlock()
	require.NotEmpty(t, counter.ran, "the sync's statements are counted")
	ran := maps.Clone(counter.ran)
	delete(ran, "PGNotifyMany")
	return out, ran, slices.Sorted(maps.Keys(counter.carried))
}

// weeklyCompute is an allowance of compute units a week at plan's level, a
// balance in each customer's own week; compute is not priced.
const weeklyCompute = `schema_version: 1
meters:
  compute: {event_type: compute, value_property: units, aggregation: sum}
allowances:
  weekly: {meter: compute, amount: "0", levels: [{entitlement: plan, amount: "1000000"}], usage_period: {interval: "1 week"}}
products:
  plan: {display_name: Plan, entitlements: [plan]}
`

func TestUsageCounting(t *testing.T) {
	t.Run("OR-J24-S126/syncs-of-a-new-customers-first-usage-do-not-wait-on-each-others-transactions", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		held, other := newStream(), newStream()
		// One sync of the customer's first usage is held inside its
		// transaction, once the store took its usage.
		entered, release := make(chan struct{}), make(chan struct{})
		var hold, released sync.Once
		let := func() { released.Do(func() { close(release) }) }
		t.Cleanup(let)
		t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.AfterStore && site.Kind == usagestreams.FailpointKind && site.Operation == held.UUID() {
				hold.Do(func() {
					close(entered)
					<-release
				})
			}
			return nil
		}))
		done := make(chan error, 1)
		go func() {
			_, err := invoke[*billing.SyncUsageResult](context.Background(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: held, Events: unitItems(customer, 1, 2)})
			done <- err
		}()
		<-entered
		// Another stream's sync of the same new customer opens nothing the
		// held one is still opening: it settles at once.
		started := time.Now()
		settleUsage(t, w.alpha, other, unitItems(customer, 3, 1)...)
		require.Less(t, time.Since(started), time.Second, "the second sync waited on the first one's transaction")
		let()
		require.NoError(t, <-done)
		require.Equal(t, billedUsage{Requests: 3, Quantity: qty("3"), PeriodQuantity: qty("3")}, readUsage(t, w, w.alpha.MerchantID()), "both syncs' usage counts once")
	})

	t.Run("OR-J24-S150/a-sync-opens-accounts-only-for-the-usage-it-takes", func(t *testing.T) {
		var conn *downConn
		w := newWorld(t, func(w *world) {
			conn = &downConn{Conn: w.deps.ClickHouse}
			w.deps.ClickHouse = conn
		})
		usageMeter(t, w.alpha, 1)
		accounts := func(customer billing.CustomerID) (n int) {
			t.Helper()
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "usage_accounts"}.Sanitize()+
				" WHERE merchant_id = $1 AND customer_id = $2", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&n))
			return n
		}
		// A stream older than the replay horizon, which no stream row keeps:
		// the sync takes nothing.
		forgotten := billing.CustomerID(uuid.New())
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{
			SessionID: streamMintedAt(w.clock.Now().Add(-retention.UsageStreams - time.Hour)), Events: unitItems(forgotten, 1, 1)})
		require.Error(t, err)
		require.Zero(t, accounts(forgotten), "a forgotten stream's customer")

		// An event it refuses: dated outside the ingest window.
		taken, dated := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		old := usageInput(dated, "too-old", 1)
		old.Timestamp = w.clock.Now().Add(-retention.UsageIngestWindow - time.Hour)
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(), Events: []billing.UsageEvent{usageInput(taken, "taken", 1), old}})
		require.Len(t, out.Refused, 1)
		require.Equal(t, 1, accounts(taken), "the taken event's customer")
		require.Zero(t, accounts(dated), "an event dated outside the ingest window")

		// While the event store is known to be down, a sync settles nothing.
		conn.down.Store(true)
		now := w.clock.Now()
		_, err = invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", taken, billing.GetUsageParams{Currency: "USD", From: now.Add(-time.Hour), To: now.Add(time.Hour)})
		require.Error(t, err)
		store, _ := usageStore(t, w)
		require.Error(t, store.Availability(), "the failed read marked the store down")
		down := billing.CustomerID(uuid.New())
		_, err = invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: newStream(), Events: unitItems(down, 1, 1)})
		requireUnavailable(t, err)
		require.Zero(t, accounts(down), "a sync the store could not take")
		conn.down.Store(false)
	})

	t.Run("OR-J24-S261/a-first-usage-sync-whose-account-opening-times-out-answers-retryable", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 1)
		table := pgx.Identifier{w.schema, "usage_accounts"}.Sanitize()
		fn := pgx.Identifier{w.schema, "timeout_usage_account"}.Sanitize()
		_, err := w.pool.Exec(t.Context(), fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE SQLSTATE '25P04' USING MESSAGE = 'critical transaction timeout'; END $$;
CREATE TRIGGER timeout_usage_account BEFORE INSERT ON %s FOR EACH STATEMENT EXECUTE FUNCTION %s()`, fn, table, fn))
		require.NoError(t, err)

		customer := billing.CustomerID(uuid.New())
		params := billing.SyncUsageParams{SessionID: newStream(), Events: []billing.UsageEvent{usageInput(customer, "first-use", 1)}}
		_, err = invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", params)
		requireUnavailable(t, err)
		const events = "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"
		require.Zero(t, storeCount(t, w, events), "the timed-out sync took no events")

		_, err = w.pool.Exec(t.Context(), "DROP TRIGGER timeout_usage_account ON "+table)
		require.NoError(t, err)
		resendUsage(t, w.alpha, params.SessionID, params.Events...)
		require.EqualValues(t, 1, storeCount(t, w, events), "the retry took the event once")
	})

	t.Run("OR-J24-S151/a-returning-customers-syncs-after-a-posting-do-not-wait-on-each-other", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		walletMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "last-month", 1))
		// The period ends and its posting takes the account off the queue.
		fleet := quietFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 900, 0, 900)

		// One sync of the customer's next usage is held inside its
		// transaction, once the store took its usage.
		held, other := newStream(), newStream()
		entered, release := make(chan struct{}), make(chan struct{})
		var hold, released sync.Once
		let := func() { released.Do(func() { close(release) }) }
		t.Cleanup(let)
		t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.AfterStore && site.Kind == usagestreams.FailpointKind && site.Operation == held.UUID() {
				hold.Do(func() {
					close(entered)
					<-release
				})
			}
			return nil
		}))
		done := make(chan error, 1)
		go func() {
			_, err := invoke[*billing.SyncUsageResult](context.Background(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: held, Events: []billing.UsageEvent{walletInput(customer, "held", 1)}})
			done <- err
		}()
		<-entered
		// The account queues again in a short transaction of its own: the
		// other stream's sync holds it only by key share.
		started := time.Now()
		settleUsage(t, w.alpha, other, walletInput(customer, "other", 1))
		require.Less(t, time.Since(started), time.Second, "the second sync waited on the first one's queueing")
		let()
		require.NoError(t, <-done)
		walletBalance(t, w.alpha, customer, 700, 200, 900)
	})

	t.Run("OR-J24-S105/a-warm-syncs-statements-do-not-grow-with-its-items-or-customers-carry-none-of-its-usage-and-lock-no-customer", func(t *testing.T) {
		counter := &statementCounter{}
		w := newWorld(t, traced(t, counter))
		usageMeter(t, w.alpha, 1)
		customers := make([]billing.CustomerID, billing.MaxUsageEvents/2)
		warm := make([]billing.UsageEvent, len(customers))
		for i := range customers {
			customers[i] = billing.CustomerID(uuid.New())
			warm[i] = usageInput(customers[i], "first-use", 1)
		}
		// Every customer's first usage makes its rows and queues its posting.
		warmed := newStream()
		for first := 0; first < len(warm); first += 1000 {
			settleUsage(t, w.alpha, warmed, warm[first:first+1000]...)
		}
		// Each event carries the marker in its id and properties: no
		// statement may.
		marker := "payload-" + uuid.NewString()[:8]
		counter.marker.Store(&marker)
		count := func(items []billing.UsageEvent) map[string]int {
			t.Helper()
			ran, carried := syncStatements(t, w, counter, items)
			require.Empty(t, carried, "no statement carries an item's payload")
			return ran
		}
		// Two items a customer: ten of five customers, and the most a sync
		// carries, of all of them.
		few, many := make([]billing.UsageEvent, 10), make([]billing.UsageEvent, billing.MaxUsageEvents)
		for i := range many {
			many[i] = usageInput(customers[i/2], marker+"-"+strconv.Itoa(i), 1)
			many[i].Properties["note"] = marker
		}
		copy(few, many)
		ranFew, ranMany := count(few), count(many)
		total := func(ran map[string]int) (n int) {
			for _, c := range ran {
				n += c
			}
			return n
		}
		t.Logf("a warm sync runs %d statements of %d kinds for %d items and %d of %d kinds for %d", total(ranFew), len(ranFew), len(few), total(ranMany), len(ranMany), len(many))
		require.Empty(t, statementsDiff(ranFew, ranMany), "ten items of five customers and ten thousand of five thousand run the same statements")

		// A posting or a spend holds the customer's lock: its usage settles
		// without waiting for it.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(t.Context(), "SELECT 1 FROM "+pgx.Identifier{w.schema, "customers"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2 FOR NO KEY UPDATE",
			w.alpha.MerchantID().UUID(), customers[0].UUID())
		require.NoError(t, err)
		started := time.Now()
		settleUsage(t, w.alpha, newStream(), usageInput(customers[0], "while-locked", 1))
		require.Less(t, time.Since(started), time.Second, "intake takes no customer's lock")
		require.NoError(t, tx.Rollback(t.Context()))
	})

	t.Run("OR-J24-S231/a-syncs-views-in-dollars-with-a-dollar-credit-allowance-run-the-same-statements-for-ten-customers-as-for-a-thousand", func(t *testing.T) {
		w, counter, views := creditViews(t, false)
		// A replica reads a price version once and keeps it: the first view
		// reads compute's, so neither count below is the one that does.
		viewStatements(t, w, counter, views[billing.MaxSyncViews:])
		// The settings, receivables, collection agreements, unposted usage,
		// overdue invoices and credit allowances' grants and levels the
		// lines read are read once for every customer.
		require.Empty(t, statementsDiff(viewStatements(t, w, counter, views[:10]), viewStatements(t, w, counter, views[:billing.MaxSyncViews])),
			"views of ten customers and of a thousand run the same statements")
	})

	t.Run("OR-J24-S238/views-just-after-a-credit-week-ends-run-the-same-statements-for-ten-customers-as-for-a-thousand", func(t *testing.T) {
		w, counter, views := creditViews(t, true)
		// A posting backlog keeps six days of hourly resets unposted. The
		// small batch reads ten distinct ended weeks, the large batch reads
		// hundreds of ended weeks across several cutoff query chunks.
		w.clock.advanceTo(nextReset(t, w, views[0].CustomerID, "1 week").Add(time.Minute))
		viewStatements(t, w, counter, views[billing.MaxSyncViews:])
		require.Empty(t, statementsDiff(viewStatements(t, w, counter, views[:10]), viewStatements(t, w, counter, views[:billing.MaxSyncViews])),
			"views of ten customers and of a thousand run the same statements")
	})

	t.Run("OR-J24-S124/with-allowances-a-syncs-statements-do-not-grow-with-its-customers", func(t *testing.T) {
		counter := &statementCounter{}
		w := newWorld(t, traced(t, counter))
		applyAllowances(t, w.alpha, weeklyCompute)
		customers := make([]billing.CustomerID, 20)
		for i := range customers {
			customers[i] = clearCustomer(t, w.clock.Now(), time.Hour, "1 week")
			grantAllowanceProduct(t, w.alpha, customers[i], "plan", 24)
			settleUsage(t, w.alpha, newStream(), usageInput(customers[i], "first-use", 1))
		}
		// Two items a customer, of one customer and of twenty: the
		// customers' grants and balances are read once.
		few, many := make([]billing.UsageEvent, 2), make([]billing.UsageEvent, 2*len(customers))
		for i := range many {
			many[i] = usageInput(customers[i/2], "use-"+strconv.Itoa(i), 1)
		}
		copy(few, many)
		ranFew, _ := syncStatements(t, w, counter, few)
		ranMany, _ := syncStatements(t, w, counter, many)
		require.Empty(t, statementsDiff(ranFew, ranMany), "a sync of one customer and of twenty run the same statements")
	})

	t.Run("OR-J24-S245/views-on-an-allowance-with-levels-run-the-same-statements-for-two-customers-as-for-twenty", func(t *testing.T) {
		counter := &statementCounter{}
		w := newWorld(t, traced(t, counter))
		applyAllowances(t, w.alpha, weeklyCompute)
		customers := make([]billing.CustomerID, 21)
		views := make([]billing.ViewParams, len(customers))
		for i := range customers {
			customers[i] = clearCustomer(t, w.clock.Now(), time.Hour, "1 week")
			grantAllowanceProduct(t, w.alpha, customers[i], "plan", 24)
			settleUsage(t, w.alpha, newStream(), usageInput(customers[i], "first-use", 1))
			views[i] = billing.ViewParams{CustomerID: customers[i], Invoker: customers[i].String(), Currency: "USD", EventType: ptr("compute")}
		}
		// The levels, grants and unfolded usage each line reads are read
		// once for every customer.
		viewStatements(t, w, counter, views[20:])
		ranFew := viewStatements(t, w, counter, views[:2])
		warmReplica(t, w, views[0])
		out, ranMany, _ := countedSync(t, w, counter, billing.SyncUsageParams{SessionID: newStream(), Views: views[:20]})
		require.Empty(t, out.RefusedViews)
		require.Len(t, out.Views, 20)
		require.Equal(t, 1, ranFew["ListCustomersLevelEntitlements"], "the levels of two customers are read once")
		require.Equal(t, 1, ranMany["ListCustomersLevelEntitlements"], "the levels of twenty customers are read once")
		require.Empty(t, statementsDiff(ranFew, ranMany), "views of two customers and of twenty run the same statements")
		// Each line has the amount the customer's level gives, not the base.
		for _, customer := range customers[:20] {
			require.Equal(t, decQty(1_000_000*catalog.Unit), lineOf(t, viewOf(t, &out, customer), "weekly").Capacity, "the line has the level's amount")
		}
	})

	t.Run("OR-J24-S240/syncs-of-calls-a-credit-allowance-with-levels-stamps-run-the-same-statements-for-one-customer-as-for-twenty", func(t *testing.T) {
		counter := &statementCounter{}
		w := newWorld(t, calendarMonths, traced(t, counter))
		applyAllowances(t, w.alpha, apiCredits)
		customers := make([]billing.CustomerID, 20)
		for i := range customers {
			customers[i] = billing.CustomerID(uuid.New())
			grantAllowanceProduct(t, w.alpha, customers[i], "pro", 24)
			settleUsage(t, w.alpha, newStream(), callUse(customers[i], "first-use", 1))
		}
		// Each call is stamped in its customer's week of a credit allowance
		// only Pro gives: whether the week issues a grant, which sets when
		// its posting falls due, is read once for every customer.
		few, many := make([]billing.UsageEvent, 2), make([]billing.UsageEvent, 2*len(customers))
		for i := range many {
			many[i] = callUse(customers[i/2], "call-"+strconv.Itoa(i), 1)
		}
		copy(few, many)
		ranFew, _ := syncStatements(t, w, counter, few)
		ranMany, _ := syncStatements(t, w, counter, many)
		require.Contains(t, ranMany, "ListCustomersProductEntitlementIntervals", "the levels are read")
		require.Empty(t, statementsDiff(ranFew, ranMany), "a sync of one customer and of twenty run the same statements")
	})

	t.Run("OR-J25-S302/a-balance-alert-is-recorded-within-ten-seconds-of-the-usage-that-crossed", func(t *testing.T) {
		w := newWorld(t, lowAt600)
		walletMeter(t, w.alpha, 100)
		customer, _ := fundForBalance(t, w, 1000, nil)
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "above-the-line", 3))
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
		require.Zero(t, lowNotices(t, w, customer))
		// The store's total takes the available balance to the line.
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "crossing", 1))
		eventually(t, func() bool { return lowNotices(t, w, customer) == 1 }, 10*time.Second, 50*time.Millisecond, "the crossing is told")
		checkLowActions(t, w, customer, 1)
		walletBalance(t, w.alpha, customer, 600, 400, 1000)
	})

	t.Run("OR-J26-S84/a-collection-threshold-crossing-is-recorded-within-ten-seconds-of-the-usage-that-crossed", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, false)
		oneUsage(t, a.alpha, usageInput(customer, "under-the-threshold", 2))
		bill := usageDueAt(t, a.world, customer)
		require.NotNil(t, bill)
		require.True(t, bill.After(a.clock.Now()), "due at its bill date: %s", bill)
		// $30 of pending usage reaches the $30 credit line: the account is due
		// at once.
		oneUsage(t, a.alpha, usageInput(customer, "crossing", 1))
		now := a.clock.Now()
		eventually(t, func() bool {
			due := usageDueAt(t, a.world, customer)
			return due != nil && !due.After(now)
		}, 10*time.Second, 50*time.Millisecond, "the crossing pulls the account's check to now")
	})

	t.Run("OR-J24-S106/usage-dated-in-a-period-that-arrives-in-its-grace-hour-is-on-its-invoice", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		walletMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		day := w.clock.Now().UTC()
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "on-time", 2))
		fleet := quietFleet(t, w)
		_, end := monthOf(day)
		// Half an hour after the period's end its invoice is still a draft.
		w.clock.advanceTo(end.Add(30 * time.Minute))
		postDays(t, fleet)
		require.Empty(t, usageDeductions(t, w.alpha, customer), "the period waits out its grace")
		late := walletInput(customer, "in-the-grace", 1)
		late.Timestamp = end.Add(-time.Minute)
		settleUsage(t, w.alpha, newStream(), late)
		// An hour after it the period posts, the late usage on its invoice.
		w.clock.advanceTo(end.Add(UsageGrace + time.Minute))
		postDays(t, fleet)
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1)
		require.Equal(t, decCredits(-300), deductions[0].Amount)
		invoice := postedOn(t, w.alpha, deductions[0])
		require.True(t, invoice.Usage.PeriodEndsAt.Equal(end), "the period's own invoice: %s", invoice.Usage.PeriodEndsAt)
		same(t, []meteredLine{{meter: "compute", quantity: qty("3"), amount: 300}}, periodless(t, day, invoice))
		walletBalance(t, w.alpha, customer, 700, 0, 700)
	})

	t.Run("OR-J24-S107/an-anchor-moved-mid-period-bills-the-periods-usage-once", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true)
		bill := billDate(a.clock.Now())
		anchor := dayOfMonth(bill, 5)
		fleet := quietFleet(t, a.world)
		// $30 reaches the credit line: the period so far is billed at once.
		oneUsage(t, a.alpha, usageInput(customer, "before-the-move", 3))
		runUsageDue(t, fleet)
		require.Len(t, usageInvoices(t, a.alpha, customer), 1)
		// The anchor moves the period's end from the 25th to the 5th: later
		// usage of the period is stamped with the new end, the same start.
		_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{UsageBilling: []billing.UsageBillingAccountUpdate{
			{Currency: "USD", BillingAnchor: catalog.Value(anchor)}}})
		require.NoError(t, err)
		oneUsage(t, a.alpha, usageInput(customer, "after-the-move", 1))
		a.clock.advanceTo(anchor.Add(time.Hour))
		runUsageDue(t, fleet)
		require.Len(t, usageInvoices(t, a.alpha, customer), 2)
		// A month on, past the moved period's old end and the read window
		// after it, the next period bills only its own usage.
		oneUsage(t, a.alpha, usageInput(customer, "next-period", 1))
		next := dayOfMonth(anchor.Add(24*time.Hour), 5)
		a.clock.advanceTo(next.Add(time.Hour))
		runUsageDue(t, fleet)
		invoices := usageInvoices(t, a.alpha, customer)
		require.Len(t, invoices, 3)
		require.Equal(t, decUSD(10_000_000), invoices[0].Total, "the next period's unit, and nothing of the moved period again")
		var billed int64
		for _, inv := range invoices {
			billed += parseUSD(t, inv.Total)
		}
		require.EqualValues(t, 50_000_000, billed, "five units, each once")
	})

	t.Run("OR-J24-S111/posted-positions-outlive-their-periods-read-window-by-a-margin-and-nothing-bills-it-again", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		walletMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "posted", 3))
		fleet := quietFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 700, 0, 700)
		positions := func() (n int, start time.Time) {
			t.Helper()
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*), coalesce(min(period_starts_at), 'epoch') FROM "+pgx.Identifier{w.schema, "usage_totals"}.Sanitize()+
				" WHERE merchant_id = $1", w.alpha.MerchantID().UUID()).Scan(&n, &start))
			return n, start
		}
		n, start := positions()
		require.Equal(t, 1, n)
		// Past the period's read window its total, still in the store, is
		// read by nothing, and its positions stay the margin longer: a read
		// on a clock behind the cleanup's never finds the total alone.
		w.clock.advanceTo(start.Add(retention.UsageReadWindow + time.Hour))
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)
		n, _ = positions()
		require.Equal(t, 1, n, "kept through the margin")
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 700, 0, 700)
		w.clock.advanceTo(start.Add(retention.UsageTotals + time.Hour))
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)
		n, _ = positions()
		require.Zero(t, n, "deleted past the margin")
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 700, 0, 700)
		require.Len(t, usageDeductions(t, w.alpha, customer), 1, "the period posted once")
	})

	t.Run("OR-J24-S112/usage-under-two-price-versions-in-one-bucket-is-priced-each-at-its-own", func(t *testing.T) {
		w := newWorld(t, earlyInMonth, calendarMonths)
		_, params := walletMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		old := walletInput(customer, "old-card", 2)
		old.Invoker = "old"
		settleUsage(t, w.alpha, stream, old)
		params.Metered.Pricing.PerUnit.UnitAmount = decCredits(300)
		price, err := invoke[*billing.Price](t.Context(), w.alpha, "CreatePrice", params)
		require.NoError(t, err)
		w.clock.advanceTo(*price.EffectiveFrom)
		next := walletInput(customer, "new-card", 1)
		next.Invoker = "new"
		settleUsage(t, w.alpha, stream, next)
		now := w.clock.Now()
		report, err := invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", customer, billing.GetUsageParams{Currency: walletUnit, GroupBy: billing.UsageByInvoker,
			From: now.Add(-time.Hour), To: now.Add(time.Hour)})
		require.NoError(t, err)
		amounts := map[string]int64{}
		for _, r := range report.Data {
			amounts[r.Key] = parseCredits(t, r.Amount)
		}
		require.Equal(t, map[string]int64{"old": 200, "new": 300}, amounts, "each invoker's usage at its own version's price")
	})

	t.Run("OR-J26-S85/an-anchor-moved-again-and-again-ends-its-period-within-62-days-of-its-start", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true)
		oneUsage(t, a.alpha, usageInput(customer, "opens-the-period", 1))
		var start time.Time
		require.NoError(t, a.world.pool.QueryRow(t.Context(), "SELECT usage_period_starts_at FROM "+pgx.Identifier{a.world.schema, "receivables"}.Sanitize()+
			" WHERE customer_id = $1 AND currency = 'USD'", customer.UUID()).Scan(&start))
		limit := start.Add(62 * 24 * time.Hour)
		for i := range 3 {
			bill := nextUsageBill(t, a.alpha, customer)
			require.NotNil(t, bill)
			// Just before each bill date the anchor moves twenty days on.
			a.clock.advanceTo(bill.Add(-time.Hour))
			_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{UsageBilling: []billing.UsageBillingAccountUpdate{
				{Currency: "USD", BillingAnchor: catalog.Value(a.clock.Now().Add(20 * 24 * time.Hour))}}})
			require.NoError(t, err)
			next := nextUsageBill(t, a.alpha, customer)
			require.NotNil(t, next)
			require.False(t, next.After(limit), "move %d: the bill date %s is past %s", i, next, limit)
		}
		sameInstant(t, limit, nextUsageBill(t, a.alpha, customer).UTC(), "the period ends 62 days after its start, however often its anchor moved")
	})
}

// UsageGrace is how long after a period's end its posting waits.
const UsageGrace = time.Hour

// creditViews is a world counting its statements where a thousand customers
// and one more each used dollars this week, which a credit allowance gives
// every customer beside its dollar line; and a view of each customer's, the
// extra one last. For a backlog, spread resets over the 168 hourly phases,
// starting with the reset six days out.
func creditViews(t *testing.T, backlog bool) (*world, *statementCounter, []billing.ViewParams) {
	t.Helper()
	counter := &statementCounter{}
	w := newWorld(t, traced(t, counter), func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.UsageBilling = &billing.UsageBillingSettings{BillingDay: 25, Currencies: []billing.UsageBillingCurrency{{Currency: "USD", CreditLimit: money("10 USD"), MinimumInvoiceAmount: money("1 USD")}}}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	priceMeter(t, w.alpha, "compute", "compute", "units", "USD", catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(100)}})
	// Every customer holds a credit allowance's week in dollars, which its
	// view counts unissued beside its dollar line.
	_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "weekly-credit", billing.SetAllowanceParams{Amount: "1 USD", UsagePeriod: &catalog.UsagePeriod{Interval: "1 week"}})
	require.NoError(t, err)
	// A thousand customers, and one more whose view comes first.
	customers := make([]billing.CustomerID, billing.MaxSyncViews+1)
	used := make([]billing.UsageEvent, len(customers))
	at := w.clock.Now()
	for i := range customers {
		customers[i] = billing.CustomerID(uuid.New())
		if backlog {
			const weekHours = 7 * 24
			end := at.Truncate(time.Hour).Add(time.Duration(6*24-i%weekHours) * time.Hour)
			if !end.After(at) {
				end = end.Add(weekHours * time.Hour)
			}
			for {
				if _, reset := customerWindow(t, customers[i], "1 week", at); reset.Equal(end) {
					break
				}
				customers[i] = billing.CustomerID(uuid.New())
			}
		}
		used[i] = usageInput(customers[i], "first-use-"+strconv.Itoa(i), 1)
	}
	// Seed in smaller transactions so opening every fresh account at once
	// does not consume a sync's budget before the view counts begin.
	stream := newStream()
	for batch := range slices.Chunk(used, 250) {
		settleUsage(t, w.alpha, stream, batch...)
	}
	balancesChecked(t, w)
	views := make([]billing.ViewParams, len(customers))
	for i, c := range customers {
		views[i] = billing.ViewParams{CustomerID: c, Invoker: c.String(), Currency: "USD", EventType: ptr("compute")}
	}
	return w, counter, views
}
