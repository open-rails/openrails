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

// throughputBook is a host's legacy NMI book in the shape of a large one: each
// member a card, a current schedule (most ended), earlier schedules ended
// with no recorded start, end or price, and charges known by id.
type throughputBook struct {
	c       *claimWorld
	product billing.ProductID
	next    int
	tx      int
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

func throughputEvidence(m throughputMember, schedule string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"legacy_source": "subscriptions", "legacy_id": m.schedule, "schedule": schedule, "status": map[bool]string{true: "cancelled", false: "active"}[m.ended],
		"amount": "9.99", "currency": "USD"})
	return raw
}

// vaults is the members' card book, landed before their subscriptions.
func (l *throughputBook) vaults(ms []throughputMember) billing.DeclaredBilling {
	book := billing.DeclaredBilling{AsOf: l.c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}}
	for _, m := range ms {
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
		book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{Customer: m.customer, Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: m.method,
			CreatedAt: m.start, Card: &billing.CardDetails{Brand: ptr("visa"), Last4: ptr("4242")}})
	}
	return book
}

// subscriptions is the members' subscription book with refs, its rows.
func (l *throughputBook) subscriptions(ms []throughputMember) (billing.DeclaredBilling, int) {
	book := billing.DeclaredBilling{AsOf: l.c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}}
	ref := func(m throughputMember, schedule string) {
		l.tx++
		book.TransactionRefs = append(book.TransactionRefs, billing.DeclaredTransactionRef{SourceID: fmt.Sprintf("charge-%d", l.tx), Customer: m.customer,
			TransactionID: fmt.Sprintf("%d", 4_000_000_000+l.tx), RailSubscriptionID: schedule})
	}
	for _, m := range ms {
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
		paid := m.paid
		s := billing.DeclaredSubscription{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: l.c.price, Rail: "nmi", RailSubscriptionID: m.schedule,
			StartedAt: m.start, PaidThrough: &paid, PaymentMethod: &billing.PaymentMethodRef{Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: m.method},
			Evidence: throughputEvidence(m, m.schedule)}
		if m.ended {
			s.End = &billing.DeclaredEnd{At: paid, Reason: billing.EndUnknown}
			if m.start.Unix()%2 == 0 {
				canceled := paid.Add(-3 * claimDay)
				s.End.Reason, s.End.CanceledAt = billing.EndUserCanceled, &canceled
			}
		}
		book.Subscriptions = append(book.Subscriptions, s)
		for range 3 {
			ref(m, m.schedule)
		}
		for _, e := range m.earlier {
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "legacy-" + m.schedule + ":" + e, Customer: m.customer, Product: l.product,
				Rail: "nmi", RailSubscriptionID: e, End: &billing.DeclaredEnd{Reason: billing.EndUnknown}, Evidence: throughputEvidence(m, e)})
			ref(m, e)
		}
		ref(m, "")
	}
	return book, len(book.Subscriptions)
}

// charged is the members' book with each live schedule's charges stated
// with their amounts, as a host that kept them declares it.
func (l *throughputBook) charged(ms []throughputMember, charges int) (billing.DeclaredBilling, int) {
	book := billing.DeclaredBilling{AsOf: l.c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}}
	for i, m := range ms {
		paid := l.c.now.Add(time.Duration(1+i%6) * claimDay)
		start := paid.Add(-time.Duration(charges*7) * claimDay)
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
		book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "charged-" + m.schedule, Customer: m.customer, Price: l.c.price, Rail: "nmi",
			RailSubscriptionID: m.schedule, StartedAt: start, PaidThrough: &paid,
			PaymentMethod: &billing.PaymentMethodRef{Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: m.method}, Evidence: throughputEvidence(m, m.schedule)})
		for k := range charges {
			at := start.Add(time.Duration(k*7) * claimDay)
			next := at.Add(7 * claimDay)
			l.tx++
			book.Transactions = append(book.Transactions, billing.DeclaredTransaction{SourceID: fmt.Sprintf("charge-%d", l.tx), RailSubscriptionID: m.schedule,
				TransactionID: fmt.Sprintf("%d", 4_000_000_000+l.tx), Type: "sale", Success: true, Amount: 10_000_000, Currency: "USD", OccurredAt: at, NextBillingAt: &next})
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

// throughputWorld is a merchant importing a legacy NMI book of weekly
// schedules, its statements counted.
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

// maxStatementsPerRow bounds a legacy book's statements per subscription
// row, its charges known by id included.
const maxStatementsPerRow = 15

func TestImportThroughput(t *testing.T) {
	t.Run("OR-J55-S25/a-legacy-book-lands-at-a-statement-cost-per-row-its-batch-size-does-not-change", func(t *testing.T) {
		l, profile := throughputWorld(t)
		var rows, refs int
		var perRow []float64
		for _, size := range []int{250, 500} {
			ms := l.members(size)
			l.land(t, profile, fmt.Sprintf("cards of %d members", size), l.vaults(ms), size)
			book, n := l.subscriptions(ms)
			_, cost := l.land(t, profile, fmt.Sprintf("subscriptions of %d members (%d refs)", size, len(book.TransactionRefs)), book, n)
			require.LessOrEqual(t, cost, float64(maxStatementsPerRow), "a book of %d members costs %.1f statements a row", size, cost)
			rows, refs, perRow = rows+n, refs+len(book.TransactionRefs), append(perRow, cost)
		}
		require.InDelta(t, perRow[0], perRow[1], 0.1*perRow[0], "a batch twice the size costs the same per row: %v", perRow)

		c := l.c
		require.Equal(t, rows, c.count(t, "subscriptions", "true"), "every row landed")
		require.Equal(t, refs, c.count(t, "provider_charge_attributions", "status = 'pending'"), "every charge known by id waits for NMI's record")
		earlier := c.count(t, "subscriptions", "price_id IS NULL AND status = 'canceled' AND started_at IS NULL AND ended_at IS NULL AND last_seen_at IS NOT NULL")
		require.Positive(t, earlier)
		for _, kind := range []string{"life.import.price_unknown", "life.import.start_unknown", "life.import.end_unknown"} {
			require.Equal(t, earlier, c.count(t, "reconciliation_findings", "finding_type = $2", kind), "each earlier schedule keeps what its source did not record: %s", kind)
		}
		require.Equal(t, c.count(t, "subscriptions", "status = 'canceled' AND price_id IS NOT NULL AND cancel_type = 'unknown'"),
			c.count(t, "subscription_end_claims", "kind = 'unknown'"), "each current end of unknown reason is the source's claim")
		require.Equal(t, c.count(t, "subscriptions", "status = 'unverified'"), c.count(t, "subscription_paid_through_claims", "true"),
			"each live paid-through no payment covers is the source's claim")
	})

	t.Run("OR-J40-S63/recording-a-payment-reads-its-ledger-legs-without-a-scan-of-the-merchants-legs-per-leg", func(t *testing.T) {
		l, profile := throughputWorld(t)
		ms := l.members(100)
		l.land(t, profile, "cards of 100 charged members", l.vaults(ms), 100)
		book, n := l.charged(ms, 4)
		stats, _ := l.land(t, profile, fmt.Sprintf("subscriptions of 100 members with %d charges", len(book.Transactions)), book, n)
		payments := l.c.count(t, "payments", "status = 'succeeded'")
		require.Equal(t, 400, payments)
		legs := stats["ListPaymentBooksLegs"]
		require.NotEmpty(t, legs.sql, "recording a payment reads its ledger legs")
		// A merchant's tables an import is filling are not yet analyzed: the
		// read stays within one pass over its payments' legs, never one per leg.
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			require.Less(t, sharedBlocks(t, l.c.a.pool, mode, legs), payments,
				"a payment's legs, among %d payments', in fewer buffers than payments (%s):\n%s", payments, mode, explainStatement(t, l.c.a.pool, mode, legs))
		}
	})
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
