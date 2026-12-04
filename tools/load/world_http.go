package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
)

const crashSlug = "crash"

// runHTTP is the hosted shape: the standalone server, gate processes over
// HTTP, every merchant at its rate, the hot one ramped, then the faults.
func (e *env) runHTTP(ctx context.Context) *WorldResult {
	plan := e.plan
	w := &WorldResult{Name: "http", Mode: "remote"}
	const schema = "load_http"
	if err := e.resetWorld(ctx, schema); err != nil {
		w.fail("reset: %v", err)
		return w
	}
	slugs := []string{crashSlug}
	for _, m := range plan.merchants() {
		slugs = append(slugs, m.Slug)
	}
	srv, err := e.startServer(ctx, w.Name, schema, slugs, 30)
	if err != nil {
		w.fail("%v", err)
		return w
	}
	defer srv.close()
	ready, admin := srv.ready, srv.admin

	logf("[http] seeding")
	sizes := map[string][2]int{crashSlug: {plan.CrashCustomers, 0}}
	for _, m := range plan.merchants() {
		sizes[m.Slug] = [2]int{m.Customers, plan.DrainCustomers}
	}
	seeds, err := srv.seed(ctx, plan, sizes, func(slug string) string { return classOf(plan, slug) })
	if err != nil {
		w.fail("%v", err)
		return w
	}
	// Lots that lapse mid-run, granted before any usage, so the lapse posts
	// all of the customer's usage before it.
	expiring := e.grantExpiring(ctx, w, admin, seeds, 75*time.Second)

	f := newFleet(e, w, plan.merchants())
	defer f.killRunning()
	var specs []gateSpec
	for p := range plan.Processes {
		gs := e.gateSpec(p, "remote", fmt.Sprintf("h%d", p), schema, seeds, plan.merchants())
		gs.URL = ready.URL
		gs.Results = filepath.Join(e.out, fmt.Sprintf("http-gates-%d.result.json", p))
		if err := f.add(gs, fmt.Sprintf("http-gates-%d", p)); err != nil {
			w.fail("gate process %d: %v", p, err)
			return w
		}
		specs = append(specs, gs)
	}
	stopSampling := e.sample(ctx, w, schema, f.currentPhase, srv.withPID(f.pids))

	f.rates(plan.Hot.Rate)
	f.setPhase("warm")
	sleepCtx(ctx, time.Duration(plan.WarmSeconds)*time.Second)

	f.setPhase("steady")
	steadyStart := time.Now()
	f.send(control{Op: "drain", Rate: plan.DrainRate / float64(plan.Processes)})
	topUps := make(chan *Hist, 1)
	go func() { topUps <- e.topUps(ctx, w, admin, seeds, steadyStart.Add(20*time.Second)) }()
	passDone := make(chan *PassResult, 1)
	go func() {
		at := time.Now()
		if len(expiring) > 0 {
			at = expiring[0].ExpiresAt.Add(15 * time.Second)
		}
		sleepCtx(ctx, time.Until(at))
		passDone <- e.lapseLots(ctx, w, schema, admin, seeds, expiring)
	}()
	sleepCtx(ctx, time.Duration(plan.SteadySeconds)*time.Second)
	f.send(control{Op: "drain", Rate: 0})
	w.TopUps = <-topUps

	hotID := seeds[plan.Hot.Slug].id
	for _, rate := range plan.Ramp {
		if ctx.Err() != nil {
			break
		}
		st := e.rampStep(ctx, f, w, schema, hotID, rate)
		w.Steps = append(w.Steps, st)
		if st.Saturated {
			w.Saturation = fmt.Sprintf("saturated at %d events/s: %v", rate, st.Reasons)
			break
		}
	}
	if w.Saturation == "" && len(plan.Ramp) > 0 {
		w.Saturation = fmt.Sprintf("not saturated up to %d events/s", plan.Ramp[len(plan.Ramp)-1])
	}
	var mains []billing.MerchantID
	for _, m := range plan.merchants() {
		mains = append(mains, seeds[m.Slug].id)
	}
	f.rates(plan.Hot.Rate)
	f.setPhase("cooldown")
	w.CooldownSeconds = f.cooldown(ctx, schema, mains, time.Duration(plan.CooldownSeconds)*time.Second)
	f.cooled()

	f.setPhase("lost-replies")
	f.send(control{Op: "drop", Rate: plan.LostReplyShare})
	sleepCtx(ctx, time.Duration(plan.FaultSeconds)*time.Second)
	f.send(control{Op: "drop", Rate: 0})

	f.setPhase("crash")
	crashSpecs := e.crash(ctx, f, w, seeds[crashSlug], ready.URL, schema)

	f.setPhase("ch-outage")
	w.Outage = e.outage(ctx, f, schema, mains)
	f.setPhase("recovery")
	sleepCtx(ctx, time.Duration(plan.RecoverySeconds)*time.Second)
	w.SettleSeconds = f.settle(ctx, schema, mains)
	f.endPhase()

	logf("[http] stopping gate processes")
	f.stopAll()
	stopSampling()
	w.BillingPass = <-passDone
	w.collect(append(specs, crashSpecs...))
	w.Crash = e.checkCrash(ctx, w, schema, seeds[crashSlug].id, crashSpecs)
	e.checkWorld(ctx, w, schema, seeds, admin)
	e.checkExpiring(ctx, w, schema, admin, seeds, expiring)
	return w
}

// standalone is a world's standalone server, its merchants and an admin
// client for each.
type standalone struct {
	proc   *child
	ready  serveReady
	remote *openrails.Remote
	admin  map[string]*openrails.Client
}

// startServer runs the standalone server on schema with the merchants
// slugs, each provisioned with an API key, and waits until it is ready.
func (e *env) startServer(ctx context.Context, world, schema string, slugs []string, poolConns int32) (*standalone, error) {
	addr, err := freeAddr()
	if err != nil {
		return nil, fmt.Errorf("port: %w", err)
	}
	plan := e.plan
	name := world + "-server"
	readyPath := filepath.Join(e.out, world+"-ready.json")
	spec := serveSpec{DSN: plan.DSN, Schema: schema, RedisURL: plan.RedisURL, ClickHouse: plan.ClickHouse, CHDatabase: schema, Addr: addr, PoolConns: poolConns, Merchants: slugs, Ready: readyPath}
	specPath := filepath.Join(e.out, name+".json")
	if err := writeJSON(specPath, spec); err != nil {
		return nil, fmt.Errorf("server spec: %w", err)
	}
	proc, err := e.start(name, nil, "serve", specPath)
	if err != nil {
		return nil, fmt.Errorf("server: %w", err)
	}
	s := &standalone{proc: proc, admin: map[string]*openrails.Client{}}
	deadline := time.Now().Add(150 * time.Second)
	for readJSON(readyPath, &s.ready) != nil {
		if !proc.running() || time.Now().After(deadline) || ctx.Err() != nil {
			s.close()
			return nil, fmt.Errorf("server did not become ready (see %s.log): %v", name, proc.err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	creds := map[billing.MerchantID]openrails.RemoteCredential{}
	for _, m := range s.ready.Merchants {
		creds[m.ID] = openrails.RemoteCredential{APIKey: m.Key}
	}
	if s.remote, err = openrails.NewRemote(s.ready.URL, openrails.RemoteOptions{Credentials: creds, Timeout: 2 * time.Minute}); err != nil {
		s.close()
		return nil, fmt.Errorf("remote: %w", err)
	}
	for slug, m := range s.ready.Merchants {
		s.admin[slug], _ = s.remote.Merchant(m.ID)
	}
	return s, nil
}

func (s *standalone) close() {
	if s.remote != nil {
		_ = s.remote.Close(context.Background())
	}
	s.proc.terminate(40 * time.Second)
}

// withPID adds the server's process to pids' while it runs.
func (s *standalone) withPID(pids func() map[string]int) func() map[string]int {
	return func() map[string]int {
		out := pids()
		if s.proc.running() {
			out["server"] = s.proc.pid()
		}
		return out
	}
}

// seed seeds each merchant of sizes with its customers and draining
// customers, of the class classOf names.
func (s *standalone) seed(ctx context.Context, plan Plan, sizes map[string][2]int, classOf func(string) string) (map[string]*seeded, error) {
	seeds := map[string]*seeded{}
	for _, slug := range sortedKeys(sizes) {
		m := s.ready.Merchants[slug]
		sd := &seeded{slug: slug, class: classOf(slug), id: m.ID, key: m.Key}
		if err := seed(ctx, s.admin[slug], plan, sd, sizes[slug][0], sizes[slug][1]); err != nil {
			return nil, fmt.Errorf("seed %s: %w", slug, err)
		}
		seeds[slug] = sd
	}
	return seeds, nil
}

func classOf(plan Plan, slug string) string {
	switch slug {
	case plan.Hot.Slug:
		return "hot"
	case crashSlug:
		return "crash"
	}
	return "normal"
}

// gateSpec is one main gate process serving every merchant of ms.
func (e *env) gateSpec(proc int, mode, prefix, schema string, seeds map[string]*seeded, ms []MerchantPlan) gateSpec {
	plan := e.plan
	gs := gateSpec{Proc: proc, Mode: mode, Prefix: prefix, DSN: plan.DSN, Schema: schema, RedisURL: plan.RedisURL, ClickHouse: plan.ClickHouse, CHDatabase: schema,
		Units: plan.Units, UnitPrice: plan.UnitPrice, WorkMeanMS: plan.WorkMeanMS, LongShare: plan.LongShare, ReleaseShare: plan.ReleaseShare}
	if plan.GateRedis {
		gs.SharedView = "load:" + schema + ":"
	}
	for _, m := range ms {
		s := seeds[m.Slug]
		gs.Merchants = append(gs.Merchants, gateMerchant{Slug: s.slug, ID: s.id, Key: s.key, Class: s.class, Customers: s.customers, Drains: s.drains})
	}
	return gs
}

// grantExpiring gives the first Expiring customers of the first normal
// merchant a $5 lot that lapses after lead.
func (e *env) grantExpiring(ctx context.Context, w *WorldResult, admin map[string]*openrails.Client, seeds map[string]*seeded, lead time.Duration) []billing.CreditGrant {
	if e.plan.Expiring == 0 || len(e.plan.Normal) == 0 {
		return nil
	}
	s := seeds[e.plan.Normal[0].Slug]
	at := time.Now().Add(lead).UTC().Truncate(time.Second)
	var grants []billing.CreateCreditGrantParams
	for _, c := range s.customers[:min(e.plan.Expiring, len(s.customers))] {
		grants = append(grants, billing.CreateCreditGrantParams{CustomerID: c, Currency: "USD", Amount: 5_000_000, Source: "load", SourceID: "expiring-" + c.String(), ExpiresAt: &at})
	}
	out, err := admin[s.slug].Customers().Credit(ctx, grants)
	if err != nil {
		w.fail("expiring lots: %v", err)
		return nil
	}
	return out
}

// topUps grants $1 to TopUps customers of the second normal merchant, one at
// a time from at: each posts the customer's usage first.
func (e *env) topUps(ctx context.Context, w *WorldResult, admin map[string]*openrails.Client, seeds map[string]*seeded, at time.Time) *Hist {
	h := newHist()
	if e.plan.TopUps == 0 || len(e.plan.Normal) < 2 {
		return h
	}
	sleepCtx(ctx, time.Until(at))
	s := seeds[e.plan.Normal[1].Slug]
	for i, c := range s.customers[:min(e.plan.TopUps, len(s.customers))] {
		start := time.Now()
		_, err := admin[s.slug].Customers().Credit(ctx, []billing.CreateCreditGrantParams{{CustomerID: c, Currency: "USD", Amount: 1_000_000, Source: "load", SourceID: fmt.Sprintf("top-up-%d", i)}})
		if err != nil {
			w.fail("top-up %s: %v", c, err)
			continue
		}
		h.Add(time.Since(start))
	}
	return h
}

// lapseLots runs billing passes until the expiring lots have lapsed: a pass
// that finds the previous one (the server's own, hourly) still running exits
// at once. It gives up after four passes.
func (e *env) lapseLots(ctx context.Context, w *WorldResult, schema string, admin map[string]*openrails.Client, seeds map[string]*seeded, lots []billing.CreditGrant) *PassResult {
	var out *PassResult
	for try := range 4 {
		out = e.billingPass(ctx, schema)
		out.Attempts = try + 1
		if len(lots) == 0 || len(e.plan.Normal) == 0 {
			return out
		}
		got, err := creditGrant(ctx, admin[e.plan.Normal[0].Slug], lots[0].ID)
		if err == nil && (got.ExpiredAmount > 0 || got.RemainingAmount == 0) {
			return out
		}
		sleepCtx(ctx, 10*time.Second)
	}
	return out
}

type registeredJob struct {
	KindName string `json:"-"`
}

func (j registeredJob) Kind() string { return j.KindName }

// billingPass queues the server's hourly billing pass now (the daily
// posting and lot expiry run in it) and waits for it.
func (e *env) billingPass(ctx context.Context, schema string) *PassResult {
	out := &PassResult{EnqueuedAt: time.Now().UTC()}
	client, err := river.NewClient(riverpgxv5.New(e.pool), &river.Config{Schema: schema + "_river"})
	if err != nil {
		out.Error = err.Error()
		return out
	}
	job, err := client.Insert(ctx, registeredJob{KindName: "openrails.billing_pass"}, &river.InsertOpts{Queue: "billing", MaxAttempts: 1})
	if err != nil {
		out.Error = err.Error()
		return out
	}
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		row, err := client.JobGet(ctx, job.Job.ID)
		if err == nil && row.FinalizedAt != nil {
			out.State = string(row.State)
			out.Seconds = row.FinalizedAt.Sub(job.Job.CreatedAt).Seconds()
			if row.State != rivertype.JobStateCompleted && len(row.Errors) > 0 {
				out.Error = row.Errors[len(row.Errors)-1].Error
			}
			return out
		}
		time.Sleep(time.Second)
	}
	out.State = "unfinished"
	return out
}

// crash runs two processes of the crash merchant, one with a file outbox
// and one without, kills both mid-traffic and restarts them.
func (e *env) crash(ctx context.Context, f *fleet, w *WorldResult, s *seeded, url, schema string) []gateSpec {
	plan := e.plan
	var specs []gateSpec
	mk := func(n int, outbox bool) gateSpec {
		kind := "plain"
		if outbox {
			kind = "outbox"
		}
		gs := e.gateSpec(100+n, "remote", fmt.Sprintf("c%d", n), schema, map[string]*seeded{crashSlug: s}, []MerchantPlan{{Slug: crashSlug}})
		gs.URL = url
		gs.CaptureLog = filepath.Join(e.out, "crash-"+kind+".captures")
		if outbox {
			gs.Outbox = filepath.Join(e.out, "crash-outbox.jsonl")
		}
		gs.Results = filepath.Join(e.out, fmt.Sprintf("crash-%d.result.json", n))
		return gs
	}
	var first []*child
	for i, outbox := range []bool{true, false} {
		gs := mk(i, outbox)
		if err := f.add(gs, fmt.Sprintf("crash-%d", i)); err != nil {
			w.fail("crash process: %v", err)
			return specs
		}
		first = append(first, f.all()[len(f.all())-1])
	}
	for _, c := range first {
		c.send(control{Op: "rates", Rates: map[string]float64{crashSlug: plan.CrashRate}})
	}
	sleepCtx(ctx, 20*time.Second)
	for _, c := range first {
		c.kill()
	}
	logf("[http] killed both crash processes")
	sleepCtx(ctx, 3*time.Second)
	for i, outbox := range []bool{true, false} {
		gs := mk(2+i, outbox)
		if err := f.add(gs, fmt.Sprintf("crash-%d", 2+i)); err != nil {
			w.fail("crash restart: %v", err)
			continue
		}
		f.all()[len(f.all())-1].send(control{Op: "rates", Rates: map[string]float64{crashSlug: plan.CrashRate}})
		specs = append(specs, gs)
	}
	sleepCtx(ctx, 25*time.Second)
	for _, c := range f.all() {
		if c.running() && (c.name == "crash-2" || c.name == "crash-3") {
			if err := c.stop(2 * time.Minute); err != nil {
				w.fail("%s: %v", c.name, err)
			}
		}
	}
	return specs
}

// OutageResult is the ClickHouse outage: how decisions went while it was
// down and how long the backlog took to settle once it was back.
type OutageResult struct {
	Seconds        float64 `json:"seconds"`
	RestartSeconds float64 `json:"restart_seconds"`
	DrainSeconds   float64 `json:"drain_seconds"`
	BacklogPeak    int64   `json:"backlog_peak"`
	Error          string  `json:"error,omitempty"`
}

func (e *env) outage(ctx context.Context, f *fleet, schema string, mains []billing.MerchantID) *OutageResult {
	out := &OutageResult{}
	name := e.plan.ClickHouseContainer
	if name == "" {
		out.Error = "no clickhouse_container: outage skipped"
		return out
	}
	start := time.Now()
	if err := docker(ctx, "kill", name); err != nil {
		out.Error = err.Error()
		return out
	}
	logf("[http] ClickHouse killed")
	sleepCtx(ctx, time.Duration(e.plan.OutageSeconds)*time.Second)
	if err := docker(ctx, "start", name); err != nil {
		out.Error = err.Error()
		return out
	}
	restart := time.Now()
	for time.Since(restart) < 2*time.Minute {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := e.ch.Ping(pctx)
		cancel()
		if err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	out.Seconds = restart.Sub(start).Seconds()
	out.RestartSeconds = time.Since(restart).Seconds()
	logf("[http] ClickHouse back after %.1fs", out.RestartSeconds)
	// Settled once the main merchants' stored events reach what the gates
	// captured before the restart; the crash merchant lost usage by design.
	target := int64(0)
	for slug, v := range f.totals().Captured {
		if slug != crashSlug {
			target += v
		}
	}
	for time.Since(restart) < 2*time.Minute && ctx.Err() == nil {
		stored, err := e.countEvents(ctx, schema, mains...)
		if err == nil {
			out.BacklogPeak = max(out.BacklogPeak, target-stored)
			if stored >= target {
				out.DrainSeconds = time.Since(restart).Seconds()
				return out
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	out.Error = "backlog not drained within 2 minutes"
	return out
}

// countEvents counts a database's raw usage events, of merchants when named.
func (e *env) countEvents(ctx context.Context, schema string, merchants ...billing.MerchantID) (int64, error) {
	q := "SELECT count() FROM `" + schema + "`.usage_events"
	if len(merchants) > 0 {
		ids := make([]string, len(merchants))
		for i, m := range merchants {
			ids[i] = uuidLit(m.UUID())
		}
		q += " WHERE merchant_id IN (" + strings.Join(ids, ",") + ")"
	}
	var n uint64
	err := e.ch.QueryRow(ctx, q).Scan(&n)
	return int64(n), err
}

func hostInfo() map[string]string {
	out := map[string]string{}
	if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		n := 0
		for _, line := range splitLines(string(data)) {
			if len(line) > 10 && line[:10] == "model name" {
				n++
				out["cpu"] = line[13:]
			}
		}
		out["cpus"] = fmt.Sprint(n)
	}
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		out["memory"] = splitLines(string(data))[0]
	}
	out["runner"] = os.Getenv("RUNNER_NAME")
	out["runner_os"] = os.Getenv("ImageOS")
	return out
}
