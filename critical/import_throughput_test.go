//go:build integration

package critical_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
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
	"github.com/open-rails/openrails/internal/nmimock"
)

// statementProfile counts the statements the engine sends while on, by sqlc
// name (else their first words), with the time each took.
type statementProfile struct {
	on    atomic.Bool
	mu    sync.Mutex
	stats map[string]*statementStat
}

type statementStat struct {
	n int
	d time.Duration
	// The slowest execution's.
	max  time.Duration
	sql  string
	args []any
}

type profiledStatement struct {
	name, sql string
	args      []any
	at        time.Time
}

type profiledStatementKey struct{}

func newStatementProfile() *statementProfile {
	return &statementProfile{stats: map[string]*statementStat{}}
}

// traced runs the world's engine on a pool whose statements p counts.
func (p *statementProfile) traced(t *testing.T) func(*world) {
	return func(w *world) {
		pc := w.pool.Config().Copy()
		pc.ConnConfig.Tracer = p
		pool, err := pgxpool.NewWithConfig(t.Context(), pc)
		require.NoError(t, err)
		t.Cleanup(pool.Close)
		w.deps.Postgres = pool
	}
}

func statementName(sql string) string {
	if _, rest, ok := strings.Cut(sql, "-- name: "); ok {
		name, _, _ := strings.Cut(rest, " ")
		return name
	}
	words := strings.Fields(strings.ToLower(sql))
	if len(words) > 3 {
		words = words[:3]
	}
	name := strings.Join(words, " ")
	if strings.HasPrefix(name, "savepoint") || strings.HasPrefix(name, "release") || strings.HasPrefix(name, "rollback to") {
		name, _, _ = strings.Cut(name, " sp")
	}
	return name
}

func (p *statementProfile) add(st profiledStatement, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.stats[st.name]
	if s == nil {
		s = &statementStat{}
		p.stats[st.name] = s
	}
	s.n++
	s.d += d
	if d > s.max {
		s.max, s.sql, s.args = d, st.sql, st.args
	}
}

func (p *statementProfile) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !p.on.Load() {
		return ctx
	}
	return context.WithValue(ctx, profiledStatementKey{}, profiledStatement{name: statementName(data.SQL), sql: data.SQL, args: data.Args, at: time.Now()})
}

func (p *statementProfile) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if s, ok := ctx.Value(profiledStatementKey{}).(profiledStatement); ok {
		p.add(s, time.Since(s.at))
	}
}

func (p *statementProfile) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	if !p.on.Load() {
		return ctx
	}
	return context.WithValue(ctx, profiledStatementKey{}, profiledStatement{name: "(batch)", at: time.Now()})
}

func (p *statementProfile) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	if _, ok := ctx.Value(profiledStatementKey{}).(profiledStatement); ok {
		p.add(profiledStatement{name: "(batched) " + statementName(data.SQL)}, 0)
	}
}

func (p *statementProfile) TraceBatchEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchEndData) {
	p.TraceQueryEnd(ctx, conn, pgx.TraceQueryEndData{Err: data.Err})
}

func (p *statementProfile) TraceCopyFromStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceCopyFromStartData) context.Context {
	if !p.on.Load() {
		return ctx
	}
	return context.WithValue(ctx, profiledStatementKey{}, profiledStatement{name: "copy " + data.TableName.Sanitize(), at: time.Now()})
}

func (p *statementProfile) TraceCopyFromEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceCopyFromEndData) {
	p.TraceQueryEnd(ctx, conn, pgx.TraceQueryEndData{Err: data.Err})
}

// measure runs f with the profile on and returns what it counted.
func (p *statementProfile) measure(f func()) (map[string]statementStat, time.Duration) {
	p.mu.Lock()
	p.stats = map[string]*statementStat{}
	p.mu.Unlock()
	p.on.Store(true)
	start := time.Now()
	f()
	wall := time.Since(start)
	p.on.Store(false)
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]statementStat, len(p.stats))
	for name, s := range p.stats {
		out[name] = *s
	}
	return out, wall
}

func statementTotals(stats map[string]statementStat) (n int, d time.Duration) {
	for name, s := range stats {
		if strings.HasPrefix(name, "(batched)") {
			continue
		}
		n += s.n
		d += s.d
	}
	return n, d
}

// logProfile logs a measured landing: its rate, its statements per row and
// every statement by the time it took, with the plans of the slow ones.
func logProfile(t *testing.T, pool *pgxpool.Pool, label string, rows, bytes int, stats map[string]statementStat, wall time.Duration) {
	t.Helper()
	n, d := statementTotals(stats)
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d rows, %d request bytes (%d/row), %s wall, %.1f rows/s, %d statements (%.1f/row), %s in the database (%.0f%%)\n",
		label, rows, bytes, bytes/max(rows, 1), wall.Round(time.Millisecond), float64(rows)/wall.Seconds(), n, float64(n)/float64(max(rows, 1)), d.Round(time.Millisecond), 100*d.Seconds()/wall.Seconds())
	names := slices.SortedFunc(maps.Keys(stats), func(a, b string) int {
		if stats[a].d != stats[b].d {
			return cmp.Compare(stats[b].d, stats[a].d)
		}
		return strings.Compare(a, b)
	})
	fmt.Fprintf(&b, "  %7s  %9s  %9s  %8s  %8s  %s\n", "count", "per row", "total", "mean", "max", "statement")
	for _, name := range names {
		s := stats[name]
		fmt.Fprintf(&b, "  %7d  %9.2f  %9s  %8s  %8s  %s\n", s.n, float64(s.n)/float64(max(rows, 1)), s.d.Round(time.Millisecond),
			(s.d / time.Duration(max(s.n, 1))).Round(10*time.Microsecond), s.max.Round(10*time.Microsecond), name)
	}
	for _, name := range names {
		s := stats[name]
		if s.n == 0 || s.d/time.Duration(s.n) < 2*time.Millisecond || !readOnly(s.sql) {
			continue
		}
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			fmt.Fprintf(&b, "plan of %s (%s), slowest %s:\n%s\n", name, mode, s.max.Round(10*time.Microsecond), explainStatement(t, pool, mode, s))
		}
	}
	t.Log(b.String())
}

func readOnly(sql string) bool {
	body := sql
	if i := strings.Index(sql, "\n"); strings.HasPrefix(sql, "-- ") && i > 0 {
		body = sql[i+1:]
	}
	first := strings.ToUpper(strings.Fields(body + " x")[0])
	return (first == "SELECT" || first == "WITH") && !strings.Contains(strings.ToUpper(body), " FOR UPDATE")
}

// explainStatement is the plan the slowest execution runs, under mode.
func explainStatement(t *testing.T, pool *pgxpool.Pool, mode string, s statementStat) string {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "SET LOCAL plan_cache_mode = "+mode)
	require.NoError(t, err)
	rows, err := tx.Query(t.Context(), "EXPLAIN (ANALYZE, BUFFERS) "+s.sql, s.args...)
	if err != nil {
		return err.Error()
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return err.Error()
		}
		plan = append(plan, "    "+line)
	}
	if err := rows.Err(); err != nil {
		return err.Error()
	}
	return strings.Join(plan, "\n")
}

// throughputBook is a host's NMI book in the shape of a large one: each
// member a card, a current schedule (most ended, some for a stated reason),
// and earlier schedules ended on its product, their price unknown.
type throughputBook struct {
	c       *claimWorld
	product billing.ProductID
	next    int
}

type throughputMember struct {
	customer billing.CustomerID
	vault    string
	method   string
	schedule string
	earlier  []string
	start    time.Time
	paid     time.Time
	ended    bool
}

func (l *throughputBook) members(n int) []throughputMember {
	out := make([]throughputMember, n)
	for i := range out {
		k := l.next
		l.next++
		m := throughputMember{customer: billing.CustomerID(uuid.New()), vault: fmt.Sprintf("%d", 700_000_000+k), method: fmt.Sprintf("%d", 800_000_000+k),
			schedule: fmt.Sprintf("%d", 900_000_000+k), start: l.c.now.Add(-time.Duration(60+k%300) * claimDay)}
		for e := range 1 + k%7/6 {
			m.earlier = append(m.earlier, fmt.Sprintf("%d%d", 600_000_000+k, e))
		}
		m.ended = k%5 < 3
		m.paid = l.c.now.Add(time.Duration(1+k%6) * claimDay)
		if m.ended {
			m.paid = l.c.now.Add(-time.Duration(1+k%40) * claimDay)
		}
		out[i] = m
	}
	return out
}

// vaults is the members' card book, landed before their subscriptions.
func (l *throughputBook) vaults(ms []throughputMember) billing.DeclaredBilling {
	book := billing.DeclaredBilling{AsOf: l.c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}}
	for _, m := range ms {
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
		book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{SourceID: "card-" + m.vault, Customer: m.customer, Rail: "nmi",
			RailCustomerRef: m.vault, RailMethodRef: m.method})
	}
	return book
}

// subscriptions is the members' subscription book and its rows.
func (l *throughputBook) subscriptions(ms []throughputMember) (billing.DeclaredBilling, int) {
	book := billing.DeclaredBilling{AsOf: l.c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}}
	for _, m := range ms {
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
		s := billing.DeclaredSubscription{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: l.c.price, Rail: "nmi", RailSubscriptionID: m.schedule}
		if m.ended {
			s.End = &billing.DeclaredEnd{At: m.paid}
			if m.start.Unix()%2 == 0 {
				canceled := m.paid.Add(-3 * claimDay)
				s.End.CancelType, s.End.CanceledAt = billing.CancelTypeUser, &canceled
			}
		}
		book.Subscriptions = append(book.Subscriptions, s)
		for _, e := range m.earlier {
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "legacy-" + m.schedule + ":" + e, Customer: m.customer, Product: l.product,
				Rail: "nmi", RailSubscriptionID: e, End: &billing.DeclaredEnd{}})
		}
	}
	return book, len(book.Subscriptions)
}

func bookBytes(t *testing.T, book billing.DeclaredBilling) int {
	t.Helper()
	raw, err := json.Marshal(book)
	require.NoError(t, err)
	return len(raw)
}

// throughputWorld is a merchant importing an NMI book of weekly schedules,
// its statements counted.
func throughputWorld(t *testing.T) (*throughputBook, *statementProfile) {
	t.Helper()
	profile := newStatementProfile()
	a, p := newNMIWorld(t, profile.traced(t))
	p.core.AddPlan(nmimock.Plan{ID: "weekly", Name: "Weekly", Amount: "10.00", Days: 7})
	product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "nmi-membership", DisplayName: "NMI membership", Entitlements: []string{"nmi:member"}})
	require.NoError(t, err)
	price, err := a.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-weekly", PSP: "nmi", PlanID: "weekly", Currency: "USD"})
	require.NoError(t, err)
	require.NoError(t, p.persist(t.Context()))
	return &throughputBook{c: &claimWorld{a: a, p: p, price: price.ID, now: a.clock.Now()}, product: product.ID}, profile
}

// land imports book, every row landing, and returns its statements and
// statements per row.
func (l *throughputBook) land(t *testing.T, profile *statementProfile, label string, book billing.DeclaredBilling, rows int) (map[string]statementStat, float64) {
	t.Helper()
	var res *billing.BillingImportResult
	var err error
	stats, wall := profile.measure(func() { res, err = l.c.a.alpha.ImportBilling(t.Context(), book) })
	require.NoError(t, err)
	require.Empty(t, res.Blocked, "%v", res.Reasons)
	logProfile(t, l.c.a.pool, label, rows, bookBytes(t, book), stats, wall)
	n, _ := statementTotals(stats)
	return stats, float64(n) / float64(rows)
}

// maxStatementsPerRow bounds a book's statements per subscription row.
const maxStatementsPerRow = 15

func TestImportThroughput(t *testing.T) {
	t.Run("OR-J55-S25/a-legacy-book-lands-at-a-statement-cost-per-row-its-batch-size-does-not-change", func(t *testing.T) {
		l, profile := throughputWorld(t)
		var rows, live int
		var perRow []float64
		for _, size := range []int{250, 500} {
			ms := l.members(size)
			l.land(t, profile, fmt.Sprintf("cards of %d members", size), l.vaults(ms), size)
			book, n := l.subscriptions(ms)
			_, cost := l.land(t, profile, fmt.Sprintf("subscriptions of %d members", size), book, n)
			require.LessOrEqual(t, cost, float64(maxStatementsPerRow), "a book of %d members costs %.1f statements a row", size, cost)
			rows, perRow = rows+n, append(perRow, cost)
			for _, m := range ms {
				if !m.ended {
					live++
				}
			}
		}
		require.InDelta(t, perRow[0], perRow[1], 0.1*perRow[0], "a batch twice the size costs the same per row: %v", perRow)

		c := l.c
		require.Equal(t, rows, c.count(t, "subscriptions", "true"), "every row landed")
		require.Equal(t, rows, c.count(t, "psp_reads", "reason = 'import'"), "each waits for NMI's read")
		require.Equal(t, live, c.count(t, "subscriptions", "status = 'unverified' AND unverified_reason = 'awaiting_provider' AND started_at IS NULL AND current_period_ends_at IS NULL"),
			"a live schedule awaits its read, no start or period invented")
		require.Positive(t, c.count(t, "subscriptions", "price_id IS NULL AND status = 'canceled' AND cancel_type = 'unknown' AND ended_at IS NULL"),
			"an earlier schedule keeps what its source did not record unknown")
		require.Positive(t, c.count(t, "subscriptions", "status = 'canceled' AND cancel_type = 'user' AND canceled_at IS NOT NULL"))
		c.noMoney(t)
	})

	t.Run("OR-J40-S63/recording-a-payment-reads-its-ledger-legs-without-a-scan-of-the-merchants-legs-per-leg", func(t *testing.T) {
		l, profile := throughputWorld(t)
		c := l.c
		// A hundred ended schedules NMI charged four times each.
		var ms []claimed
		book := billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}}
		for i := range 100 {
			start := c.now.Add(-time.Duration(30+i%6) * claimDay)
			m := c.schedule(t, start, start.Add(28*claimDay))
			for k := range 4 {
				c.p.core.AddScheduleSale(m.schedule, start.Add(time.Duration(k*7)*claimDay))
			}
			c.p.core.DeleteSchedule(m.schedule)
			ms = append(ms, m)
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
			book.Subscriptions = append(book.Subscriptions, c.subscription(m, "charged-"+m.schedule, &billing.DeclaredEnd{}))
		}
		require.NoError(t, c.p.persist(t.Context()))
		l.land(t, profile, "100 ended members", book, len(ms))
		var payments int
		stats, wall := profile.measure(func() {
			c.readAll(t, ms...)
			require.Eventually(t, func() bool {
				payments = c.count(t, "payments", "status = 'succeeded'")
				return payments == 400
			}, time.Minute, 100*time.Millisecond, "NMI's charges are recorded")
		})
		logProfile(t, c.a.pool, "reads of 100 members' 400 charges", len(ms), 0, stats, wall)
		legs := stats["ListPaymentBooksLegs"]
		require.NotEmpty(t, legs.sql, "recording a payment reads its ledger legs")
		// A merchant's tables a read is filling are not yet analyzed: the
		// read stays within one pass over its payments' legs, never one per leg.
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			require.Less(t, sharedBlocks(t, c.a.pool, mode, legs), payments,
				"a payment's legs, among %d payments', in fewer buffers than payments (%s):\n%s", payments, mode, explainStatement(t, c.a.pool, mode, legs))
		}
	})

	t.Run("OR-J55-S26/a-fresh-merchants-first-thousand-landed-rows-analyze-the-tables-books-fill", func(t *testing.T) {
		l, profile := throughputWorld(t)
		c := l.c
		never := map[string]int64{}
		once := map[string]int64{}
		for _, table := range bookTables {
			never[table], once[table] = 0, 1
		}
		// Six hundred members' cards: under a thousand rows, nothing analyzed.
		ms := l.members(600)
		l.land(t, profile, "cards of 600 members", l.vaults(ms), len(ms))
		require.Equal(t, never, analyzes(t, c, bookTables), "a book under a thousand rows analyzes nothing")

		// Their subscriptions bring the rows landed past a thousand: the
		// book's commit analyzes every table books fill, once.
		book, subs := l.subscriptions(ms)
		l.land(t, profile, "subscriptions of 600 members", book, subs)
		require.Equal(t, once, analyzes(t, c, bookTables), "the book that passes a thousand rows analyzes the tables books fill")
		var tuples float64
		var held int
		table := pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT reltuples, (SELECT count(*) FROM "+table+") FROM pg_class WHERE oid = $1::regclass", table).Scan(&tuples, &held))
		require.GreaterOrEqual(t, held, subs)
		require.InDelta(t, float64(held), tuples, float64(held)/100, "the planner counts the subscriptions landed")

		// The next book finds its PSP's subscriptions by their provider ids,
		// not by a pass over the PSP's rows; it brings no analyze due, since
		// as many rows again have not landed.
		more := l.members(10)
		l.land(t, profile, "cards of 10 members", l.vaults(more), len(more))
		book, n := l.subscriptions(more)
		stats, _ := l.land(t, profile, "subscriptions of 10 members", book, n)
		lookup := stats["ListSubscriptionsByPSPSubIDs"]
		require.NotEmpty(t, lookup.sql, "a book looks up its PSP's subscriptions by provider id")
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			require.Less(t, sharedBlocks(t, c.a.pool, mode, lookup), subs,
				"%d subscriptions' lookup among the PSP's %d in fewer buffers than the PSP has rows (%s):\n%s", n, subs+n, mode, explainStatement(t, c.a.pool, mode, lookup))
		}
		require.Equal(t, once, analyzes(t, c, bookTables), "rows short of doubling what landed bring no analyze")
	})
}

// bookTables are the tables a book fills in bulk.
var bookTables = []string{"customers", "customer_contacts", "psp_customers", "payment_methods", "payment_method_versions", "subscriptions",
	"subscription_changes", "subscription_cancellations", "subscription_mrr", "psp_reads", "product_access", "import_records"}

// analyzes is how many times an ANALYZE command (not autovacuum) analyzed
// each of the world's tables.
func analyzes(t *testing.T, c *claimWorld, tables []string) map[string]int64 {
	t.Helper()
	counts := make(map[string]int64, len(tables))
	for _, table := range tables {
		counts[table] = 0
	}
	rows, err := c.a.pool.Query(t.Context(), "SELECT relname, analyze_count FROM pg_stat_user_tables WHERE schemaname = $1 AND relname = ANY($2)", c.a.schema, tables)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var table string
		var n int64
		require.NoError(t, rows.Scan(&table, &n))
		counts[table] = n
	}
	require.NoError(t, rows.Err())
	return counts
}

// sharedBlocks is the shared buffers s's slowest execution touches under mode.
func sharedBlocks(t *testing.T, pool *pgxpool.Pool, mode string, s statementStat) int {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "SET LOCAL plan_cache_mode = "+mode)
	require.NoError(t, err)
	var raw []byte
	require.NoError(t, tx.QueryRow(t.Context(), "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+s.sql, s.args...).Scan(&raw))
	var plans []struct {
		Plan map[string]any `json:"Plan"`
	}
	require.NoError(t, json.Unmarshal(raw, &plans))
	require.Len(t, plans, 1)
	hit, _ := plans[0].Plan["Shared Hit Blocks"].(float64)
	read, _ := plans[0].Plan["Shared Read Blocks"].(float64)
	return int(hit + read)
}
