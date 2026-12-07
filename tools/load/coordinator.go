package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// Results is results.json.
type Results struct {
	Started  time.Time               `json:"started"`
	Finished time.Time               `json:"finished"`
	Plan     Plan                    `json:"plan"`
	Host     map[string]string       `json:"host"`
	Postgres map[string]string       `json:"postgres_settings"`
	Worlds   map[string]*WorldResult `json:"worlds"`
	Posting  *PostingResult          `json:"posting,omitempty"`
	Storage  *StorageResult          `json:"storage,omitempty"`
	Errors   []string                `json:"errors"`
}

// WorldResult is one world: the standalone server over HTTP, or embedded
// engines.
type WorldResult struct {
	Name      string           `json:"name"`
	Mode      string           `json:"mode"`
	Phases    []Span           `json:"phases"`
	Decisions map[string]*Hist `json:"decisions"`
	Syncs     map[string]*Hist `json:"syncs"`
	// ReplyBytes, ViewsAsked and ViewsAnswered are each remote sync's reply
	// length and its views, by phase and class.
	ReplyBytes    map[string]*Hist `json:"reply_bytes"`
	ViewsAsked    map[string]*Hist `json:"views_asked"`
	ViewsAnswered map[string]*Hist `json:"views_answered"`
	Counters      map[string]int64 `json:"counters"`
	Steps         []Step           `json:"steps"`
	Saturation    string           `json:"saturation"`
	// CooldownSeconds is how long the settlement backlog took to settle at
	// the base rates after the ramp, within four minutes; SettleSeconds how
	// long, once traffic stopped, every capture took to be stored before the
	// gate processes stopped, within settleBound. Either is -1 past its bound.
	CooldownSeconds float64 `json:"cooldown_seconds"`
	SettleSeconds   float64 `json:"settle_seconds"`
	// RollupSeconds is how long, once the checks began, the rollups took to
	// roll up the newest raw event; -1 past rollupLimit.
	RollupSeconds float64               `json:"rollup_seconds"`
	TopUps        *Hist                 `json:"top_ups,omitempty"`
	BillingPass   *PassResult           `json:"billing_pass,omitempty"`
	Checks        []Check               `json:"checks"`
	Overshoot     *Overshoot            `json:"overshoot,omitempty"`
	Storage       []TableStorage        `json:"clickhouse_storage"`
	Queries       map[string]QueryStats `json:"clickhouse_queries"`
	Rows          *RowStats             `json:"rows,omitempty"`
	Samples       []Sample              `json:"samples"`
	Outage        *OutageResult         `json:"outage,omitempty"`
	Crash         []CrashResult         `json:"crash,omitempty"`
	ProcErrors    []string              `json:"process_errors"`
	Errors        []string              `json:"errors"`
	smu           sync.Mutex
	captured      map[string]map[string]int64 // merged, by merchant slug and customer
	amounts       map[string]map[string]int64
	admissions    []admission
}

type Span struct {
	Name  string    `json:"name"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

type PassResult struct {
	Attempts   int       `json:"attempts"`
	EnqueuedAt time.Time `json:"enqueued_at"`
	Seconds    float64   `json:"seconds"`
	State      string    `json:"state"`
	Error      string    `json:"error,omitempty"`
}

func (w *WorldResult) fail(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	fmt.Fprintf(os.Stderr, "[%s] %s\n", w.Name, msg)
	w.Errors = append(w.Errors, msg)
}

func (w *WorldResult) check(name string, ok bool, format string, args ...any) {
	w.Checks = append(w.Checks, Check{Name: name, OK: ok, Detail: fmt.Sprintf(format, args...)})
	fmt.Fprintf(os.Stderr, "[%s] check %s ok=%v %s\n", w.Name, name, ok, fmt.Sprintf(format, args...))
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().UTC().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// env is what every world shares: the services and the run's directory.
type env struct {
	plan Plan
	out  string
	pool *pgxpool.Pool
	ch   driver.Conn
	// rdb is the services' Redis, when the plan names one.
	rdb  redis.UniversalClient
	self string
}

func coordinate(ctx context.Context, plan Plan, out string) error {
	res := &Results{Started: time.Now().UTC(), Plan: plan, Host: hostInfo(), Worlds: map[string]*WorldResult{}}
	defer func() {
		res.Finished = time.Now().UTC()
		if err := writeJSON(filepath.Join(out, "results.json"), res); err != nil {
			logf("write results: %v", err)
		}
		if err := os.WriteFile(filepath.Join(out, "summary.md"), []byte(summarize(res)), 0o644); err != nil {
			logf("write summary: %v", err)
		}
	}()
	self, err := os.Executable()
	if err != nil {
		return err
	}
	pool, err := openPool(ctx, plan.DSN, 16, nil)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()
	ch, err := openClickHouse(plan.ClickHouse)
	if err != nil {
		return fmt.Errorf("clickhouse: %w", err)
	}
	defer ch.Close()
	rdb, err := openRedis(plan.RedisURL)
	if err != nil {
		return fmt.Errorf("redis: %w", err)
	}
	if rdb != nil {
		defer rdb.Close()
	}
	res.Postgres = postgresSettings(ctx, pool)
	e := &env{plan: plan, out: out, pool: pool, ch: ch, rdb: rdb, self: self}
	for _, name := range plan.Worlds {
		if ctx.Err() != nil {
			break
		}
		start := time.Now()
		logf("world %s: start", name)
		func() {
			// A world that panics leaves the others to run.
			defer func() {
				if p := recover(); p != nil {
					res.Errors = append(res.Errors, fmt.Sprintf("world %s panicked: %v", name, p))
				}
			}()
			switch name {
			case "http":
				res.Worlds[name] = e.runHTTP(ctx)
			case "embedded":
				res.Worlds[name] = e.runEmbedded(ctx)
			case "posting":
				res.Posting = e.runPosting(ctx)
			case "storage":
				res.Storage = e.runStorage(ctx)
			case "scale":
				res.Worlds[name] = e.runScale(ctx)
			default:
				res.Errors = append(res.Errors, "unknown world "+name)
			}
		}()
		logf("world %s: done in %s", name, time.Since(start).Round(time.Second))
		_ = writeJSON(filepath.Join(out, "results.json"), res)
	}
	if failed := res.failures(); len(failed) > 0 {
		return fmt.Errorf("%d checks or errors failed: %s", len(failed), strings.Join(failed[:min(len(failed), 20)], "; "))
	}
	return nil
}

// resetWorld drops and recreates nothing but the world's own schemas and
// ClickHouse database: OpenRails creates them.
func (e *env) resetWorld(ctx context.Context, schema string) error {
	for _, s := range []string{schema, schema + "_river", schema + "_auth"} {
		if _, err := e.pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{s}.Sanitize()+" CASCADE"); err != nil {
			return err
		}
	}
	return e.ch.Exec(ctx, "DROP DATABASE IF EXISTS `"+schema+"` SYNC")
}

// child is a process of this binary: a server or a gate process.
type child struct {
	name   string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	mu     sync.Mutex
	last   live
	exited chan struct{}
	err    error
}

// start runs this binary with args, adding env to the environment.
func (e *env) start(name string, env []string, args ...string) (*child, error) {
	// A child's lifetime is its own: stop, kill or the parent's death ends it.
	cmd := exec.CommandContext(context.Background(), e.self, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	logFile, err := os.OpenFile(filepath.Join(e.out, name+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	cmd.Stderr = logFile
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &child{name: name, cmd: cmd, stdin: stdin, exited: make(chan struct{})}
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var l live
			if json.Unmarshal(sc.Bytes(), &l) == nil {
				c.mu.Lock()
				c.last = l
				c.mu.Unlock()
			}
		}
		c.err = cmd.Wait()
		_ = logFile.Close()
		close(c.exited)
	}()
	return c, nil
}

func (c *child) send(ctl control) {
	line, _ := json.Marshal(ctl)
	_, _ = c.stdin.Write(append(line, '\n'))
}

func (c *child) live() live {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

func (c *child) pid() int { return c.cmd.Process.Pid }

func (c *child) running() bool {
	select {
	case <-c.exited:
		return false
	default:
		return true
	}
}

// stop asks the child to finish and waits for it; past timeout it is killed.
func (c *child) stop(timeout time.Duration) error {
	c.send(control{Op: "stop"})
	_ = c.stdin.Close()
	select {
	case <-c.exited:
		return c.err
	case <-time.After(timeout):
		_ = c.cmd.Process.Kill()
		<-c.exited
		return fmt.Errorf("%s did not stop within %s", c.name, timeout)
	}
}

func (c *child) kill() {
	_ = c.cmd.Process.Signal(syscall.SIGKILL)
	<-c.exited
}

func (c *child) terminate(timeout time.Duration) {
	_ = c.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-c.exited:
	case <-time.After(timeout):
		c.kill()
	}
}

// fleet is a world's gate processes.
type fleet struct {
	e     *env
	world *WorldResult
	ms    []MerchantPlan // the main processes' merchants, the hot one first
	// procs is how many main processes serve each merchant: its rate is
	// split evenly over them. The hot merchant's customers make
	// customerRate requests a second each; a ramp step lasts stepSeconds.
	procs        map[string]int
	customerRate float64
	stepSeconds  int
	// env is added to every gate process's environment; meter, when set,
	// measures the services' work at each ramp step.
	env      []string
	meter    *meter
	children []*child
	specs    []gateSpec
	mu       sync.Mutex
	phase    string
}

// newFleet is a fleet whose every main process serves every merchant of
// ms, as the plan's hot merchant ramps.
func newFleet(e *env, w *WorldResult, ms []MerchantPlan) *fleet {
	f := &fleet{e: e, world: w, ms: ms, procs: map[string]int{}, customerRate: e.plan.CustomerRate, stepSeconds: e.plan.StepSeconds}
	for _, m := range ms {
		f.procs[m.Slug] = e.plan.Processes
	}
	return f
}

// active is how many of m's customers its rate keeps busy.
func (f *fleet) active(m MerchantPlan, rate float64) int {
	if m.Slug != f.ms[0].Slug {
		return m.Customers
	}
	return activeCustomers(m.Customers, f.customerRate, rate)
}

func (f *fleet) add(spec gateSpec, name string) error {
	path := filepath.Join(f.e.out, name+".json")
	if err := writeJSON(path, spec); err != nil {
		return err
	}
	c, err := f.e.start(name, f.env, "gates", path)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.children = append(f.children, c)
	f.specs = append(f.specs, spec)
	phase := f.phase
	f.mu.Unlock()
	if phase != "" {
		c.send(control{Op: "phase", Phase: phase})
	}
	return nil
}

func (f *fleet) all() []*child {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.children)
}

func (f *fleet) send(ctl control) {
	for _, c := range f.all() {
		if c.running() {
			c.send(ctl)
		}
	}
}

func (f *fleet) setPhase(name string) {
	now := time.Now().UTC()
	if n := len(f.world.Phases); n > 0 && f.world.Phases[n-1].End.IsZero() {
		f.world.Phases[n-1].End = now
	}
	f.world.Phases = append(f.world.Phases, Span{Name: name, Start: now})
	f.mu.Lock()
	f.phase = name
	f.mu.Unlock()
	f.send(control{Op: "phase", Phase: name})
	logf("[%s] phase %s", f.world.Name, name)
}

func (f *fleet) endPhase() {
	if n := len(f.world.Phases); n > 0 && f.world.Phases[n-1].End.IsZero() {
		f.world.Phases[n-1].End = time.Now().UTC()
	}
}

// rates sets every main merchant's rate, the hot one's to hot, split
// evenly over the processes serving it.
func (f *fleet) rates(hot float64) {
	r, active := map[string]float64{}, map[string]int{}
	for i, m := range f.ms {
		rate := m.Rate
		if i == 0 {
			rate = hot
		}
		r[m.Slug] = rate / float64(max(f.procs[m.Slug], 1))
		active[m.Slug] = f.active(m, rate)
	}
	f.send(control{Op: "rates", Rates: r, Active: active})
}

// cooldown holds the base rates for least, then until the main
// merchants' settlement backlog is under two seconds of their traffic, at
// most four minutes in all; it returns how long the backlog took to settle.
func (f *fleet) cooldown(ctx context.Context, schema string, ids []billing.MerchantID, least time.Duration) float64 {
	start := time.Now()
	sleepCtx(ctx, least)
	limit := int64(2 * f.offered(f.ms[0].Rate))
	for time.Since(start) < 4*time.Minute && ctx.Err() == nil {
		var captured int64
		for _, m := range f.ms {
			captured += f.totals().Captured[m.Slug]
		}
		stored, err := f.e.countEvents(ctx, schema, ids...)
		if err == nil && captured-stored <= limit {
			return time.Since(start).Seconds()
		}
		sleepCtx(ctx, 2*time.Second)
	}
	return -1
}

// settleBound is how long settle waits.
const settleBound = 5 * time.Minute

// settle stops the main merchants' traffic and waits, up to settleBound,
// for the requests in flight to end and every capture to be stored: a gate
// stopped holding usage loses it without an outbox. It returns how long
// that took, or -1.
func (f *fleet) settle(ctx context.Context, schema string, ids []billing.MerchantID) float64 {
	f.setPhase("settle")
	zero := map[string]float64{}
	for _, m := range f.ms {
		zero[m.Slug] = 0
	}
	f.send(control{Op: "rates", Rates: zero})
	f.send(control{Op: "drain", Rate: 0})
	start := time.Now()
	for time.Since(start) < settleBound && ctx.Err() == nil {
		sleepCtx(ctx, 2*time.Second)
		var captured, inflight int64
		for _, c := range f.all() {
			if !c.running() {
				continue
			}
			l := c.live()
			inflight += l.Inflight
			for _, m := range f.ms {
				captured += l.Captured[m.Slug]
			}
		}
		stored, err := f.e.countEvents(ctx, schema, ids...)
		if err == nil && inflight == 0 && stored >= captured {
			logf("[%s] every capture stored %.0fs after traffic stopped", f.world.Name, time.Since(start).Seconds())
			return time.Since(start).Seconds()
		}
	}
	logf("[%s] captures still unstored %s after traffic stopped", f.world.Name, settleBound)
	return -1
}

// cooled logs how the backlog settled after the ramp.
func (f *fleet) cooled() {
	if f.world.CooldownSeconds < 0 {
		logf("[%s] backlog did not settle within four minutes of the ramp at the base rates", f.world.Name)
		return
	}
	logf("[%s] backlog settled %.0fs after the ramp", f.world.Name, f.world.CooldownSeconds)
}

// offered is every main merchant's rate with the hot one's at hot.
func (f *fleet) offered(hot float64) float64 {
	for _, m := range f.ms[1:] {
		hot += m.Rate
	}
	return hot
}

// totals sums the processes' latest live reports.
func (f *fleet) totals() live {
	var t live
	t.Captured = map[string]int64{}
	for _, c := range f.all() {
		l := c.live()
		t.Decisions += l.Decisions
		t.Unavailable += l.Unavailable
		t.Errors += l.Errors
		t.Inflight += l.Inflight
		t.Shed += l.Shed
		t.Lagged += l.Lagged
		t.Syncs += l.Syncs
		t.HotP99 = max(t.HotP99, l.HotP99)
		t.MissP99 = max(t.MissP99, l.MissP99)
		t.Hot += l.Hot
		t.Missed += l.Missed
		t.SyncP99 = max(t.SyncP99, l.SyncP99)
		for k, v := range l.Captured {
			t.Captured[k] += v
		}
	}
	return t
}

// killRunning kills what is still running: a world that returns early
// leaves no process behind.
func (f *fleet) killRunning() {
	for _, c := range f.all() {
		if c.running() {
			c.kill()
		}
	}
}

func (f *fleet) pids() map[string]int {
	out := map[string]int{}
	for _, c := range f.all() {
		if c.running() {
			out[c.name] = c.pid()
		}
	}
	return out
}

// stopAll stops every process and merges what they report.
func (f *fleet) stopAll() {
	children := f.all()
	var wg sync.WaitGroup
	for _, c := range children {
		if !c.running() {
			continue
		}
		wg.Go(func() {
			if err := c.stop(6 * time.Minute); err != nil {
				f.world.fail("%s: %v", c.name, err)
			}
		})
	}
	wg.Wait()
}

// collect merges the results files of specs.
func (w *WorldResult) collect(specs []gateSpec) {
	if w.Decisions == nil {
		w.Decisions, w.Syncs, w.Counters = map[string]*Hist{}, map[string]*Hist{}, map[string]int64{}
		w.ReplyBytes, w.ViewsAsked, w.ViewsAnswered = map[string]*Hist{}, map[string]*Hist{}, map[string]*Hist{}
		w.captured, w.amounts = map[string]map[string]int64{}, map[string]map[string]int64{}
	}
	merge := func(dst map[string]*Hist, src map[string]*Hist) {
		for k, h := range src {
			if dst[k] == nil {
				dst[k] = newHist()
			}
			dst[k].Merge(h)
		}
	}
	for _, s := range specs {
		var r procResult
		if err := readJSON(s.Results, &r); err != nil {
			w.fail("results of process %d (%s): %v", s.Proc, s.Results, err)
			continue
		}
		merge(w.Decisions, r.Decisions)
		merge(w.Syncs, r.Syncs)
		merge(w.ReplyBytes, r.ReplyBytes)
		merge(w.ViewsAsked, r.ViewsAsked)
		merge(w.ViewsAnswered, r.ViewsAnswered)
		for k, v := range r.Counters {
			w.Counters[k] += v
		}
		for _, into := range []struct{ dst, src map[string]map[string]int64 }{{w.captured, r.Captured}, {w.amounts, r.Amounts}} {
			for m, cs := range into.src {
				if into.dst[m] == nil {
					into.dst[m] = map[string]int64{}
				}
				for c, n := range cs {
					into.dst[m][c] += n
				}
			}
		}
		w.admissions = append(w.admissions, r.Admissions...)
		for _, e := range append(r.Errors, r.FlushErrors...) {
			if len(w.ProcErrors) < 100 {
				w.ProcErrors = append(w.ProcErrors, fmt.Sprintf("p%d: %s", s.Proc, e))
			}
		}
	}
	for i := range w.Steps {
		st := &w.Steps[i]
		st.Started, st.Unavailable, st.Errors = w.startedIn(stepPhase(st.Rate))
	}
}

// startedIn counts the decisions that started in phase, of every merchant,
// and those of them that answered unavailable or failed, whenever they
// ended: one that waited past its step counts in it.
func (w *WorldResult) startedIn(phase string) (started, unavailable, failed int64) {
	for k, h := range w.Decisions {
		parts := strings.SplitN(k, "|", 4)
		if len(parts) != 4 || parts[0] != phase {
			continue
		}
		started += int64(h.N)
		switch parts[3] {
		case "unavailable":
			unavailable += int64(h.N)
		case "error":
			failed += int64(h.N)
		}
	}
	return started, unavailable, failed
}

func freeAddr() (string, error) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer ln.Close()
	return ln.Addr().String(), nil
}

// seeded is a merchant's customers once funded.
type seeded struct {
	slug, class string
	id          billing.MerchantID
	key         string
	customers   []billing.CustomerID
	drains      []billing.CustomerID
}

// loadCurrency is what every load merchant prices usage in and funds its
// customers' credit in. Its registry scale counts millionths, as a catalog
// declaration does, so the plan's amounts serve both unchanged.
const loadCurrency catalog.Currency = "USD"

// usdDecimal writes native units of loadCurrency as the wire's decimal;
// usdMicros reads one back.
func usdDecimal(micros int64) catalog.Decimal {
	return catalog.FormatDecimal(micros, catalog.UnitScale)
}

func usdMicros(d catalog.Decimal) (int64, error) {
	if d == "" {
		return 0, nil
	}
	return d.ParseInt64(catalog.UnitScale)
}

// merchantDocument is a load merchant's configuration, as a file declares it.
func merchantDocument(slug string) billing.MerchantDocument {
	return billing.MerchantDocument{Slug: slug, DisplayName: strings.ToUpper(slug)}
}

// credits writes an amount of loadCurrency as a person reads it.
func credits(native int64) string {
	if native < 0 {
		return "-" + credits(-native)
	}
	return catalog.Amount{Value: native, Currency: loadCurrency}.String()
}

const steadyFunding = 10_000_000_000 // 10,000 USD: never runs out

// meteredCatalog prices each unit of compute at UnitPrice of loadCurrency.
func meteredCatalog(plan Plan) *catalog.Application {
	return &catalog.Application{SchemaVersion: catalog.ApplicationSchemaVersion,
		Meters: map[string]catalog.ApplyMeter{"compute": {EventType: catalog.Value("compute"), ValueProperty: catalog.Value("units"), Aggregation: catalog.Value(catalog.AggregationSum)}},
		Products: map[string]catalog.ApplyProduct{"usage-compute": {DisplayName: catalog.Value("Usage compute"), Prices: map[string]catalog.ApplyPrice{"compute": {
			Kind: catalog.PriceMetered, Currency: catalog.Value(loadCurrency),
			Metered: &catalog.MeteredPrice{Meter: "compute", MeteredTerms: catalog.MeteredTerms{
				Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: usdDecimal(plan.UnitPrice), DivideBy: 1}},
			}},
		}}}},
	}
}

// grant is a wallet grant of amount loadCurrency.
func grant(customer billing.CustomerID, amount int64, sourceID string, expiresAt *time.Time) billing.CreateCreditGrantParams {
	return billing.CreateCreditGrantParams{CustomerID: customer, Currency: loadCurrency, Amount: usdDecimal(amount), Source: "load", SourceID: sourceID, ExpiresAt: expiresAt}
}

// seed gives a merchant its meter (UnitPrice per unit) and funds its
// customers: steady ones generously, draining ones with DrainFunding.
func seed(ctx context.Context, c *openrails.Client, plan Plan, s *seeded, customers, drains int) error {
	if _, err := c.Catalog().Apply(ctx, meteredCatalog(plan)); err != nil {
		return fmt.Errorf("catalog: %w", err)
	}
	var grants []billing.CreateCreditGrantParams
	for i := range customers + drains {
		id := billing.CustomerID(uuid.New())
		amount := int64(steadyFunding)
		if i < customers {
			s.customers = append(s.customers, id)
		} else {
			s.drains = append(s.drains, id)
			amount = plan.DrainFunding
		}
		grants = append(grants, grant(id, amount, "fund-"+id.String(), nil))
	}
	return grantAll(ctx, c, grants)
}

// grantAll makes grants in batches, a few at a time.
func grantAll(ctx context.Context, c *openrails.Client, grants []billing.CreateCreditGrantParams) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for batch := range slices.Chunk(grants, billing.MaxBatchItems) {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			if _, err := c.Customers().Credit(ctx, batch); err != nil {
				cancel(fmt.Errorf("grants: %w", err))
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// docker runs a docker command, for the ClickHouse outage.
func docker(ctx context.Context, args ...string) error {
	_, err := dockerOutput(ctx, args...)
	return err
}

// dockerOutput is a docker command's output, stdout and stderr together.
func dockerOutput(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
