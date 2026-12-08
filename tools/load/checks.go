package main

import (
	"bufio"
	"context"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// boundWindow is how far back the bound counts others' admissions: a view
// decides for up to two sync intervals and an admission reaches the server
// by its gate's second sync.
const boundWindow = 4 * allowances.SyncInterval

// Overshoot is how far draining customers went below zero, against the
// gate's bound.
type Overshoot struct {
	Customers   int                 `json:"customers"`
	Drained     int                 `json:"drained"`
	Settled     int                 `json:"settled_exactly"`
	Violations  int                 `json:"violations"`
	Max         int64               `json:"max_overshoot"`
	Median      int64               `json:"median_overshoot_of_drained"`
	MaxBound    int64               `json:"max_bound"`
	MaxRatio    float64             `json:"max_overshoot_to_bound"`
	ServerShare float64             `json:"server_decided_share"`
	PerCustomer []CustomerOvershoot `json:"per_customer"`
}

type CustomerOvershoot struct {
	Merchant  string `json:"merchant"`
	Customer  string `json:"customer"`
	Funding   int64  `json:"funding"`
	Captured  int64  `json:"captured"`
	Available int64  `json:"available"`
	Overshoot int64  `json:"overshoot"`
	Bound     int64  `json:"bound"`
	Gates     int    `json:"gates"`
	Admitted  int    `json:"admitted"`
	Server    int    `json:"server_decided"`
}

// overshootBound is the bound for one customer's admissions: the most any
// one gate's view could miss (what every other gate admitted in the
// boundWindow before the customer's last admission) plus one request per
// gate deciding on a stale view. It leaves out the margin, which only
// tightens the bound, so a breach of it is a breach of the design's.
func overshootBound(adms []admission, window time.Duration, maxCost int64) (bound int64, gates int) {
	if len(adms) == 0 {
		return 0, 0
	}
	last := adms[0].At
	procs := map[int]bool{}
	for _, a := range adms {
		last = max(last, a.At)
		procs[a.Proc] = true
	}
	own := map[int]int64{}
	var total int64
	for _, a := range adms {
		if a.At >= last-window.Nanoseconds() {
			own[a.Proc] += a.Cost
			total += a.Cost
		}
	}
	var others int64
	for p := range procs {
		others = max(others, total-own[p])
	}
	return others + int64(len(procs))*maxCost, len(procs)
}

// wholeUnits is the stored events' quantity in whole units: the store counts
// micro-units, and the harness reports whole ones.
var wholeUnits = inWholeUnits("sum(arraySum(charges.quantity))")

// inWholeUnits is a sum of micro-units in whole units.
func inWholeUnits(sum string) string {
	return "toInt64(intDiv(" + sum + ", " + strconv.FormatInt(catalog.Unit, 10) + "))"
}

// checkWorld compares what the gates captured with what ClickHouse stored,
// the draining customers' balances with the bound, and the balances' audit.
func (e *env) checkWorld(ctx context.Context, w *WorldResult, schema string, seeds map[string]*seeded, admin map[string]*openrails.Client) {
	// The rollups catch up first, within their own limit: how long they
	// take is a result.
	var rolled caughtUp
	rolled.took, rolled.err = e.awaitRollups(ctx, schema)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	bySlug := map[string]string{}
	for slug, s := range seeds {
		bySlug[s.id.String()] = slug
	}
	final := map[string]map[string]storedEvents{}
	// Raw events keep their priced quantities: at a per-unit price, the
	// amount a gate captured is the quantity times it.
	// Refused items are stored too, with their code; no capture is one.
	rows, err := e.ch.Query(ctx, "SELECT toString(merchant_id), toString(customer_id), count(), "+wholeUnits+" FROM `"+schema+"`.usage_events FINAL WHERE outcome != 'refused' GROUP BY merchant_id, customer_id")
	if err != nil {
		w.fail("final counts: %v", err)
	} else {
		for rows.Next() {
			var m, c string
			var n uint64
			var quantity int64
			if err := rows.Scan(&m, &c, &n, &quantity); err != nil {
				w.fail("final counts: %v", err)
				break
			}
			slug := bySlug[m]
			if final[slug] == nil {
				final[slug] = map[string]storedEvents{}
			}
			final[slug][c] = storedEvents{int64(n), quantity, quantity * e.plan.UnitPrice}
		}
		_ = rows.Close()
	}
	raw := map[string]int64{}
	if rows, err := e.ch.Query(ctx, "SELECT toString(merchant_id), count() FROM `"+schema+"`.usage_events WHERE outcome != 'refused' GROUP BY merchant_id"); err == nil {
		for rows.Next() {
			var m string
			var n uint64
			if rows.Scan(&m, &n) == nil {
				raw[bySlug[m]] = int64(n)
			}
		}
		_ = rows.Close()
	}
	for _, slug := range sortedKeys(seeds) {
		if slug == crashSlug {
			continue
		}
		var captured, kept, amountGap, missing, extra int64
		for c, n := range w.captured[slug] {
			captured += n
			got := final[slug][c]
			switch {
			case got.n < n:
				missing += n - got.n
			case got.n > n:
				extra += got.n - n
			}
			amountGap += got.amount - w.amounts[slug][c]
		}
		for c, got := range final[slug] {
			kept += got.n
			if _, ok := w.captured[slug][c]; !ok {
				extra += got.n
				amountGap += got.amount
			}
		}
		// What gates closed holding is named by their Close; anything missing
		// beyond it was lost without a word. Raw events collapse a copy on
		// event_id when merged, so FINAL counts each event once and the rows
		// as stored show a copy only until a merge; the summing rollups keep
		// any copy for good (checkRollups).
		unsent := w.Counters["unsent_at_close|"+slug]
		w.check("stored-once/"+slug, missing == 0 && extra == 0 && raw[slug] == kept && amountGap == 0,
			"captured %d, stored %d under FINAL (%d rows as stored); missing %d, extra %d, amount difference %s; gates closed with %d unsent, %d missing beyond them",
			captured, kept, raw[slug], missing, extra, credits(amountGap), unsent, max(0, missing-unsent))
	}
	e.checkRollups(ctx, w, schema, bySlug, final, rolled)
	e.checkDrains(ctx, w, seeds, admin)
	e.checkLedger(ctx, w, schema, seeds)
	w.Rows = e.rowStats(ctx, w, schema)
	if w.Storage, err = e.storage(ctx, schema); err != nil {
		w.fail("storage: %v", err)
	}
	w.Queries = e.queryStats(ctx, w, schema)
}

// caughtUp is how long the rollups took to roll up the newest raw event's
// window, or why they had not within rollupLimit.
type caughtUp struct {
	took time.Duration
	err  error
}

// storedEvents are a customer's raw events under FINAL: how many, their
// charged quantity and its amount at the plan's unit price.
type storedEvents struct{ n, quantity, amount int64 }

// checkRollups reports how long the rollups took to catch up, then compares
// each merchant's running totals in them, read as stored (no FINAL: they
// sum), with its raw events under FINAL:
// usage_periods and usage_history each count every event once (their
// no-meter rows) and sum the charges' quantities.
func (e *env) checkRollups(ctx context.Context, w *WorldResult, schema string, bySlug map[string]string, final map[string]map[string]storedEvents, rolled caughtUp) {
	w.RollupSeconds = -1
	if rolled.err == nil {
		w.RollupSeconds = rolled.took.Seconds()
		w.check("rollups-caught-up", true, "every rollup rolled up the newest event's window %s after the checks began (limit %s)", rolled.took.Round(time.Second), rollupLimit)
	} else {
		w.check("rollups-caught-up", false, "not within %s: %v", rolled.took.Round(time.Second), rolled.err)
	}
	type sums struct{ requests, quantity int64 }
	want := map[string]sums{}
	for _, slug := range bySlug {
		var s sums
		for _, f := range final[slug] {
			s.requests += f.n
			s.quantity += f.quantity
		}
		want[slug] = s
	}
	for _, table := range []string{"usage_periods", "usage_history"} {
		rows, err := e.ch.Query(ctx, "SELECT toString(merchant_id), toInt64(sumIf(requests, meter = '')), "+inWholeUnits("sumIf(quantity, meter != '')")+" FROM `"+schema+"`."+table+
			" WHERE "+runningTotal+" GROUP BY merchant_id")
		if err != nil {
			w.fail("rollups: %s: %v", table, err)
			continue
		}
		got := map[string]sums{}
		for rows.Next() {
			var m string
			var s sums
			if err := rows.Scan(&m, &s.requests, &s.quantity); err != nil {
				w.fail("rollups: %s: %v", table, err)
				break
			}
			got[bySlug[m]] = s
		}
		_ = rows.Close()
		for _, slug := range slices.Sorted(maps.Values(bySlug)) {
			w.check("rollups-equal-raw/"+table+"/"+slug, got[slug] == want[slug], "%s %d events, quantity %d; raw %d events, quantity %d",
				table, got[slug].requests, got[slug].quantity, want[slug].requests, want[slug].quantity)
		}
	}
}

func (e *env) checkDrains(ctx context.Context, w *WorldResult, seeds map[string]*seeded, admin map[string]*openrails.Client) {
	byCustomer := map[string][]admission{}
	for _, a := range w.admissions {
		byCustomer[a.Customer] = append(byCustomer[a.Customer], a)
	}
	o := &Overshoot{}
	var drained []int64
	var admitted, server int
	for _, slug := range sortedKeys(seeds) {
		s := seeds[slug]
		for _, c := range s.drains {
			b, err := wallet(ctx, admin[slug], c)
			if err != nil {
				w.fail("balance of %s: %v", c, err)
				continue
			}
			adms := byCustomer[c.String()]
			sort.Slice(adms, func(i, j int) bool { return adms[i].At < adms[j].At })
			bound, gates := overshootBound(adms, boundWindow, e.plan.maxCost())
			// What usage took beyond the credit is owed once it posts.
			available, err := usdMicros(b.AvailableAmount)
			if err != nil {
				w.fail("balance %s available %q: %v", c, b.AvailableAmount, err)
				continue
			}
			if b.Receivable != nil {
				due, err := usdMicros(b.Receivable.AmountDue)
				if err != nil {
					w.fail("balance %s due %q: %v", c, b.Receivable.AmountDue, err)
					continue
				}
				available -= due
			}
			co := CustomerOvershoot{Merchant: slug, Customer: c.String(), Funding: e.plan.DrainFunding, Captured: w.amounts[slug][c.String()],
				Available: available, Overshoot: max(0, -available), Bound: bound, Gates: gates, Admitted: len(adms)}
			for _, a := range adms {
				if a.Path == "server" {
					co.Server++
				}
			}
			admitted += co.Admitted
			server += co.Server
			o.Customers++
			if co.Funding-co.Captured == co.Available {
				o.Settled++
			}
			if co.Available <= 0 || co.Funding-co.Captured < e.plan.maxCost() {
				o.Drained++
				drained = append(drained, co.Overshoot)
			}
			if co.Overshoot > co.Bound {
				o.Violations++
			}
			o.Max = max(o.Max, co.Overshoot)
			o.MaxBound = max(o.MaxBound, co.Bound)
			if co.Bound > 0 {
				o.MaxRatio = max(o.MaxRatio, float64(co.Overshoot)/float64(co.Bound))
			}
			o.PerCustomer = append(o.PerCustomer, co)
		}
	}
	if o.Customers == 0 {
		return
	}
	if len(drained) > 0 {
		slices.Sort(drained)
		o.Median = drained[len(drained)/2]
	}
	if admitted > 0 {
		o.ServerShare = float64(server) / float64(admitted)
	}
	w.Overshoot = o
	w.check("overshoot-within-bound", o.Violations == 0, "%d of %d draining customers drained; max overshoot %s, max bound %s, max ratio %.2f, %d over the bound",
		o.Drained, o.Customers, credits(o.Max), credits(o.MaxBound), o.MaxRatio, o.Violations)
	w.check("drain-balances-settled-once", o.Settled == o.Customers, "%d of %d balances equal funding less the captured usage", o.Settled, o.Customers)
}

// checkLedger audits each merchant's balances against their transactions,
// as openrails balance-audit does.
func (e *env) checkLedger(ctx context.Context, w *WorldResult, schema string, seeds map[string]*seeded) {
	database, err := db.NewWithPGXPool(quietLogger(os.Stderr), e.pool, schema)
	if err != nil {
		w.fail("balance audit: %v", err)
		return
	}
	for _, slug := range sortedKeys(seeds) {
		id := seeds[slug].id
		var rep ledger.Report
		err := database.RunInMerchantConn(merchant.WithID(ctx, id), func(ctx context.Context) error {
			var err error
			rep, err = ledger.Audit(ctx, database.Qx(ctx), id.UUID())
			return err
		})
		detail := fmt.Sprintf("grants %d, wallets %d, receivables %d", len(rep.Grants), len(rep.Wallets), len(rep.Receivables))
		if err != nil {
			detail = err.Error()
		}
		w.check("ledger-balances/"+slug, err == nil && rep.OK(), "%s", detail)
	}
}

// RowStats is what the run left in PostgreSQL: wallet transactions grow
// with customers and balance movements, not with requests.
type RowStats struct {
	Customers            int64            `json:"customers_with_transactions"`
	Transactions         int64            `json:"wallet_transactions"`
	ByType               map[string]int64 `json:"wallet_transactions_by_type"`
	UsageInvoices        int64            `json:"usage_invoices"`
	UsageTotals          int64            `json:"usage_totals"`
	Pending              int64            `json:"usage_posts_queued"`
	UsageEvents          int64            `json:"usage_events"`
	PerCustomerMax       int64            `json:"wallet_transactions_per_customer_max"`
	TableBytes           map[string]int64 `json:"table_bytes"`
	TransfersPerCustomer float64          `json:"wallet_transactions_per_customer"`
}

func (e *env) rowStats(ctx context.Context, w *WorldResult, schema string) *RowStats {
	r := &RowStats{ByType: map[string]int64{}, TableBytes: map[string]int64{}}
	q := func(sql string, dst ...any) {
		if err := e.pool.QueryRow(ctx, sql).Scan(dst...); err != nil {
			w.fail("rows: %s: %v", sql, err)
		}
	}
	t := pgx.Identifier{schema}.Sanitize()
	q("SELECT count(*), count(DISTINCT customer_id) FROM "+t+".credit_transactions", &r.Transactions, &r.Customers)
	q("SELECT coalesce(max(n), 0) FROM (SELECT count(*) n FROM "+t+".credit_transactions GROUP BY customer_id) x", &r.PerCustomerMax)
	q("SELECT count(*) FROM "+t+".invoices WHERE origin = 'usage'", &r.UsageInvoices)
	q("SELECT count(*) FROM "+t+".usage_totals", &r.UsageTotals)
	q("SELECT count(*) FROM "+t+".usage_accounts WHERE post_due_at IS NOT NULL", &r.Pending)
	if rows, err := e.pool.Query(ctx, "SELECT type, count(*) FROM "+t+".credit_transactions GROUP BY 1"); err == nil {
		for rows.Next() {
			var k string
			var n int64
			if rows.Scan(&k, &n) == nil {
				r.ByType[k] = n
			}
		}
		rows.Close()
	}
	if rows, err := e.pool.Query(ctx, "SELECT c.relname, pg_total_relation_size(c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relkind IN ('r','p') ORDER BY 2 DESC LIMIT 12", schema); err == nil {
		for rows.Next() {
			var k string
			var n int64
			if rows.Scan(&k, &n) == nil {
				r.TableBytes[k] = n
			}
		}
		rows.Close()
	}
	if n, err := e.countEvents(ctx, schema); err == nil {
		r.UsageEvents = n
	}
	if r.Customers > 0 {
		r.TransfersPerCustomer = float64(r.Transactions) / float64(r.Customers)
	}
	return r
}

// TableStorage is a ClickHouse table's active parts.
type TableStorage struct {
	Table        string `json:"table"`
	Rows         uint64 `json:"rows"`
	Parts        uint64 `json:"parts"`
	Bytes        uint64 `json:"bytes_on_disk"`
	Compressed   uint64 `json:"compressed"`
	Uncompressed uint64 `json:"uncompressed"`
}

func (e *env) storage(ctx context.Context, database string) ([]TableStorage, error) {
	rows, err := e.ch.Query(ctx, `SELECT table, sum(rows), count(), sum(bytes_on_disk), sum(data_compressed_bytes), sum(data_uncompressed_bytes)
FROM system.parts WHERE database = ? AND active GROUP BY table ORDER BY table`, database)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TableStorage
	for rows.Next() {
		var t TableStorage
		if err := rows.Scan(&t.Table, &t.Rows, &t.Parts, &t.Bytes, &t.Compressed, &t.Uncompressed); err != nil {
			return out, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// QueryStats is ClickHouse's own timing of one kind of query, from
// system.query_log.
type QueryStats struct {
	Count      uint64  `json:"count"`
	P50MS      float64 `json:"p50_ms"`
	P99MS      float64 `json:"p99_ms"`
	MaxMS      uint64  `json:"max_ms"`
	AvgRows    float64 `json:"avg_read_rows"`
	MaxRows    uint64  `json:"max_read_rows"`
	MaxMemory  uint64  `json:"max_memory_bytes"`
	TotalMS    uint64  `json:"total_ms"`
	AvgWritten float64 `json:"avg_written_rows"`
}

const queryKinds = `multiIf(
  query_kind = 'Insert' AND match(query, '(?i)^\\s*INSERT INTO \\S*usage_events'), 'insert_usage',
  query_kind = 'Insert', 'insert_rollups',
  query ILIKE '%usage_events%', 'usage_events',
  query ILIKE '%limit_usage%', 'view_limit_usage',
  query ILIKE '%usage_periods%', 'usage_periods',
  query ILIKE '%usage_history%', 'usage_history',
  'other')`

func (e *env) queryStats(ctx context.Context, w *WorldResult, database string) map[string]QueryStats {
	_ = e.ch.Exec(ctx, "SYSTEM FLUSH LOGS")
	rows, err := e.ch.Query(ctx, `SELECT `+queryKinds+` AS kind, count(), quantile(0.5)(query_duration_ms), quantile(0.99)(query_duration_ms), max(query_duration_ms),
  avg(read_rows), max(read_rows), toUInt64(greatest(max(memory_usage), 0)), sum(query_duration_ms), avg(written_rows)
FROM system.query_log WHERE type = 'QueryFinish' AND has(databases, ?) AND event_time > now() - INTERVAL 6 HOUR GROUP BY kind`, database)
	if err != nil {
		w.fail("query log: %v", err)
		return nil
	}
	defer rows.Close()
	out := map[string]QueryStats{}
	for rows.Next() {
		var kind string
		var s QueryStats
		if err := rows.Scan(&kind, &s.Count, &s.P50MS, &s.P99MS, &s.MaxMS, &s.AvgRows, &s.MaxRows, &s.MaxMemory, &s.TotalMS, &s.AvgWritten); err != nil {
			w.fail("query log: %v", err)
			return out
		}
		out[kind] = s
	}
	return out
}

// CrashResult is one crashed process kind: whether every capture it logged
// before or after the crash was stored, once.
type CrashResult struct {
	Kind      string `json:"kind"`
	Captured  int    `json:"captured"`
	Stored    int    `json:"stored_once"`
	Lost      int    `json:"lost"`
	Twice     int    `json:"stored_twice"`
	Unlogged  int    `json:"stored_unlogged"`
	OK        bool   `json:"ok"`
	Expect    string `json:"expect"`
	RawCopies int64  `json:"raw_copies"`
}

func (e *env) checkCrash(ctx context.Context, w *WorldResult, schema string, crash billing.MerchantID, _ []gateSpec) []CrashResult {
	final := map[string]int{}
	rows, err := e.ch.Query(ctx, "SELECT source_id, count() FROM `"+schema+"`.usage_events FINAL WHERE merchant_id = "+uuidLit(crash.UUID())+" GROUP BY source_id")
	if err != nil {
		w.fail("crash counts: %v", err)
		return nil
	}
	for rows.Next() {
		var id string
		var n uint64
		if rows.Scan(&id, &n) == nil {
			final[id] = int(n)
		}
	}
	_ = rows.Close()
	raw, _ := e.countEvents(ctx, schema, crash)
	logged := map[string]map[string]bool{}
	var out []CrashResult
	for _, kind := range []string{"outbox", "plain"} {
		logged[kind] = map[string]bool{}
		f, err := os.Open(e.out + "/crash-" + kind + ".captures")
		if err != nil {
			w.fail("crash log %s: %v", kind, err)
			continue
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if id, _, ok := strings.Cut(sc.Text(), " "); ok {
				logged[kind][id] = true
			}
		}
		_ = f.Close()
		r := CrashResult{Kind: kind, Captured: len(logged[kind]), RawCopies: raw}
		for id := range logged[kind] {
			switch n := final[id]; {
			case n == 0:
				r.Lost++
			case n == 1:
				r.Stored++
			default:
				r.Twice++
			}
		}
		out = append(out, r)
	}
	var stored int
	for id, n := range final {
		stored += n
		if logged["outbox"][id] || logged["plain"][id] {
			continue
		}
		for i := range out {
			if out[i].Kind == kindOfPrefix(id) {
				out[i].Unlogged++
			}
		}
	}
	for i := range out {
		r := &out[i]
		if r.Kind == "outbox" {
			r.Expect = "every capture stored once"
			r.OK = r.Lost == 0 && r.Twice == 0
		} else {
			r.Expect = "captures unsent at the crash lost, none stored twice"
			r.OK = r.Twice == 0
		}
		w.check("crash/"+r.Kind, r.OK, "%d captured, %d stored once, %d lost, %d twice, %d stored but not logged; %d raw rows for %d stored",
			r.Captured, r.Stored, r.Lost, r.Twice, r.Unlogged, r.RawCopies, stored)
	}
	return out
}

// kindOfPrefix is a crash request id's process kind: ids are c<n>-<seq>, and
// processes 0 and 2 have the outbox.
func kindOfPrefix(id string) string {
	p, _, _ := strings.Cut(id, "-")
	n, _ := strconv.Atoi(strings.TrimPrefix(p, "c"))
	if n%2 == 0 {
		return "outbox"
	}
	return "plain"
}

// checkExpiring checks each lapsed grant: it paid for exactly the usage before
// its lapse (it is drawn first, and the customer had no usage before it).
func (e *env) checkExpiring(ctx context.Context, w *WorldResult, schema string, admin map[string]*openrails.Client, seeds map[string]*seeded, grants []billing.CreditGrant) {
	if len(grants) == 0 || len(e.plan.Normal) == 0 {
		return
	}
	slug := e.plan.Normal[0].Slug
	var ok, lapsed, mismatched int
	var worst int64
	for _, g := range grants {
		got, err := walletGrant(ctx, admin[slug], g.ID)
		if err != nil {
			w.fail("grant %s: %v", g.ID, err)
			continue
		}
		var before int64
		if err := e.ch.QueryRow(ctx, "SELECT "+wholeUnits+" * "+strconv.FormatInt(e.plan.UnitPrice, 10)+
			" FROM `"+schema+"`.usage_events FINAL WHERE merchant_id = "+uuidLit(seeds[slug].id.UUID())+
			" AND customer_id = "+uuidLit(g.CustomerID.UUID())+" AND occurred_at < "+timeLit(*g.ExpiresAt)).Scan(&before); err != nil {
			w.fail("usage before lapse: %v", err)
			continue
		}
		amount, err1 := usdMicros(got.Amount)
		spent, err2 := usdMicros(got.SpentAmount)
		expired, err3 := usdMicros(got.ExpiredAmount)
		remaining, err4 := usdMicros(got.RemainingAmount)
		refunded, err5 := usdMicros(got.RefundedAmount)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil {
			w.fail("grant %s amounts: %v %v %v %v %v", g.ID, err1, err2, err3, err4, err5)
			continue
		}
		if expired > 0 || remaining == 0 {
			lapsed++
		}
		want := min(before, amount)
		conserved := spent+expired+remaining+refunded == amount
		if conserved && spent == want && remaining == 0 {
			ok++
		} else {
			mismatched++
			worst = max(worst, abs(spent-want))
		}
	}
	w.check("grant-expiry-charges-usage-before-lapse", ok == len(grants), "%d grants, %d lapsed, %d spent exactly the usage before the lapse, %d did not (worst by %s)",
		len(grants), lapsed, ok, mismatched, credits(worst))
}

// uuidLit and timeLit are ClickHouse literals, so no bind depends on the
// driver's formatting of a type.
func uuidLit(id uuid.UUID) string { return "toUUID('" + id.String() + "')" }

func timeLit(t time.Time) string {
	return "toDateTime64('" + t.UTC().Format("2006-01-02 15:04:05.000000") + "', 6, 'UTC')"
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// The load gate each scale step is held to.
const (
	// writeGrowth is how far Postgres's writes may pass the reference
	// step's: transactions and tuples a second, and WAL per stored event,
	// must not grow with events.
	writeGrowth     = 0.10
	maxLockWaitMS   = 100
	maxPartsInPart  = 300
	maxFlushP99MS   = 1000
	maxWarmP99US    = 100
	backlogSeconds  = 2
	backlogFloorSec = 3
	// maxUnserved is the share of a step's decisions that may answer
	// unavailable or fail: one refused for want of capacity was not served.
	maxUnserved = 0.01
)

// pgWrite is one measure of Postgres's writes; growth under slack is
// housekeeping that runs whatever the event rate, or for WAL a step's
// checkpoint's full-page images spread over its events.
type pgWrite struct {
	name  string
	of    func(*StepLoad) float64
	slack float64
}

var pgWrites = []pgWrite{
	{"write transactions/s", func(l *StepLoad) float64 { return l.PGWriteXacts }, 5},
	{"tuples written/s", (*StepLoad).tuples, 50},
	{"WAL bytes per stored event", walPerEvent, 64},
}

// walPerEvent is a step's WAL over the events every merchant stored in it;
// one that stored none writes infinitely much per event.
func walPerEvent(l *StepLoad) float64 {
	if l.Stored <= 0 {
		return math.Inf(1)
	}
	return l.PGWALBytes / l.Stored
}

// backlogGrew reports a step whose hot backlog grew by more than
// backlogSeconds of its traffic to more than backlogFloorSec of it.
func (st Step) backlogGrew() bool {
	return st.BacklogEnd-st.BacklogStart > backlogSeconds*int64(st.Rate) && st.BacklogEnd > backlogFloorSec*int64(st.Rate)
}

// settles reports a step whose hot backlog was measured and did not grow.
func (st Step) settles() bool { return !st.BacklogUnmeasured && !st.backlogGrew() }

// checkScale holds every step of the scale world's ramp to the load gate;
// stopped is why the ramp ended early, if it did.
func checkScale(w *WorldResult, sp ScalePlan, stopped string) {
	var ref *StepLoad
	for _, st := range w.Steps {
		if st.Rate == sp.Reference {
			ref = st.Load
		}
	}
	ran := map[int]bool{}
	for _, st := range w.Steps {
		ran[st.Rate] = true
		name := func(check string) string { return fmt.Sprintf("step-%d/%s", st.Rate, check) }
		w.check(name("settles"), st.settles(),
			"hot backlog %d → %d events over %.0f s; hot stored %.0f events/s (every merchant %.0f) of %.0f decided", st.BacklogStart, st.BacklogEnd, st.Seconds, st.HotStored, loadOf(st).Stored, st.Achieved)
		w.check(name("warm-p99"), st.Warm > 0 && st.WarmP99US <= maxWarmP99US, "%d warm hot decisions, p99 %s ms (at most %s)", st.Warm, ms(st.WarmP99US), ms(maxWarmP99US))
		ok, detail := st.served()
		w.check(name("available"), ok, "%s", detail)
		l := st.Load
		if l == nil {
			w.check(name("measured"), false, "no load measured")
			continue
		}
		if st.Rate > sp.Reference {
			ok, detail := ref != nil && ref.Stored > 0, "no reference step measured, or it stored nothing"
			if ok {
				var parts []string
				for _, m := range pgWrites {
					got, bound := m.of(l), max(m.of(ref)*(1+writeGrowth), m.of(ref)+m.slack)
					ok = ok && got <= bound
					parts = append(parts, fmt.Sprintf("%s %.0f (bound %.0f)", m.name, got, bound))
				}
				detail = fmt.Sprintf("%s; against the %d step's, within %.0f%%", strings.Join(parts, ", "), sp.Reference, 100*writeGrowth)
			}
			w.check(name("pg-writes-flat"), ok, "%s", detail)
		}
		w.check(name("pg-lock-waits"), l.PGLockWaits == 0, "%s", lockWaitDetail(l))
		w.check(name("ch-parts"), l.CHMaxParts < maxPartsInPart, "at most %d active parts in a partition (under %d)", l.CHMaxParts, maxPartsInPart)
		w.check(name("ch-flush-p99"), l.CHFlushes > 0 && l.CHFlushP99MS < maxFlushP99MS, "%.1f flushes/s, wait p99 %.0f ms (under %d), %d failed", l.CHFlushes, l.CHFlushP99MS, maxFlushP99MS, l.CHFlushErrors)
	}
	var missing []string
	for _, r := range sp.Ramp {
		if !ran[r] {
			missing = append(missing, strconv.Itoa(r))
		}
	}
	detail := fmt.Sprintf("every step of %v ran", sp.Ramp)
	if len(missing) > 0 {
		detail = fmt.Sprintf("steps %s did not run: %s", strings.Join(missing, ", "), stopped)
	}
	w.check("ramp-complete", len(missing) == 0, "%s", detail)
}

// decided is how many decisions the step's unavailable and failed ones are
// of: those that started in it, once the processes reported.
func (st Step) decided() float64 {
	if st.Started > 0 {
		return float64(st.Started)
	}
	return st.Achieved * st.Seconds
}

// served reports whether at most maxUnserved of the decisions that started
// in the step answered unavailable or failed.
func (st Step) served() (bool, string) {
	decided := st.decided()
	unserved := float64(st.Unavailable + st.Errors)
	ok := decided > 0 && unserved <= maxUnserved*decided
	return ok, fmt.Sprintf("%d unavailable and %d failed of %.0f decisions (at most %.0f%%)", st.Unavailable, st.Errors, decided, 100*maxUnserved)
}

func loadOf(st Step) *StepLoad {
	if st.Load == nil {
		return &StepLoad{}
	}
	return st.Load
}

func lockWaitDetail(l *StepLoad) string {
	if l.PGLockWaits < 0 {
		return "not measured: " + strings.Join(l.Errors, "; ")
	}
	return fmt.Sprintf("%d waits past %d ms, longest %.0f ms", l.PGLockWaits, maxLockWaitMS, l.PGLockWaitMaxMS)
}

// failures are the run's failed checks and errors, each named by its world:
// any fails the run.
func (r *Results) failures() []string {
	var out []string
	add := func(world string, checks []Check, errs []string) {
		for _, c := range checks {
			if !c.OK {
				out = append(out, world+": "+c.Name)
			}
		}
		for _, e := range errs {
			out = append(out, world+": "+e)
		}
	}
	add("run", nil, r.Errors)
	for _, name := range sortedKeys(r.Worlds) {
		add(name, r.Worlds[name].Checks, r.Worlds[name].Errors)
	}
	if r.Posting != nil {
		add("posting", r.Posting.Checks, r.Posting.Errors)
	}
	if r.Storage != nil {
		for _, w := range r.Storage.Worlds {
			add("storage/"+w.Name, w.Checks, w.Errors)
		}
	}
	return out
}
