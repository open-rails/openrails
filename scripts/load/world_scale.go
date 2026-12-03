package main

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/open-rails/openrails/billing"
)

// runScale is one merchant's tens of thousands of customers over HTTP on as
// many gate processes as keep each at most ProcessRate events/s, beside
// ordinary merchants on processes of their own. The hot merchant ramps
// through every step, whatever saturates, while Postgres's and ClickHouse's
// work is measured; checkScale holds each step to the load gate.
func (e *env) runScale(ctx context.Context) *WorldResult {
	plan, sp := e.plan, e.plan.Scale
	w := &WorldResult{Name: "scale", Mode: "remote"}
	const schema = "load_scale"
	if err := e.resetWorld(ctx, schema); err != nil {
		w.fail("reset: %v", err)
		return w
	}
	// Before the server opens its sessions, so they log long lock waits.
	undo, err := e.lockLogging(ctx)
	if err != nil {
		w.fail("lock wait logging: %v", err)
	}
	lockWaits := err == nil
	defer undo()
	ms := sp.merchants()
	var slugs []string
	for _, m := range ms {
		slugs = append(slugs, m.Slug)
	}
	srv, err := e.startServer(ctx, w.Name, schema, slugs, sp.PoolConns)
	if err != nil {
		w.fail("%v", err)
		return w
	}
	defer srv.close()

	logf("[scale] seeding %d customers", sp.Hot.Customers)
	sizes := map[string][2]int{sp.Hot.Slug: {sp.Hot.Customers, sp.DrainCustomers}}
	for _, m := range sp.Normal {
		sizes[m.Slug] = [2]int{m.Customers, 0}
	}
	seeds, err := srv.seed(ctx, plan, sizes, func(slug string) string {
		if slug == sp.Hot.Slug {
			return "hot"
		}
		return "normal"
	})
	if err != nil {
		w.fail("%v", err)
		return w
	}

	hotProcs := sp.hotProcesses()
	f := newFleet(e, w, ms)
	f.customerRate, f.stepSeconds = sp.CustomerRate, sp.StepSeconds
	f.procs[sp.Hot.Slug] = hotProcs
	for _, m := range sp.Normal {
		f.procs[m.Slug] = sp.NormalProcesses
	}
	if sp.GateMaxProcs > 0 {
		f.env = []string{fmt.Sprintf("GOMAXPROCS=%d", sp.GateMaxProcs)}
	}
	f.meter = &meter{e: e, database: schema}
	defer f.killRunning()
	var specs []gateSpec
	add := func(p int, merchants []MerchantPlan) bool {
		gs := e.gateSpec(p, "remote", fmt.Sprintf("s%d", p), schema, seeds, merchants)
		gs.URL = srv.ready.URL
		gs.Results = filepath.Join(e.out, fmt.Sprintf("scale-gates-%d.result.json", p))
		if err := f.add(gs, fmt.Sprintf("scale-gates-%d", p)); err != nil {
			w.fail("gate process %d: %v", p, err)
			return false
		}
		specs = append(specs, gs)
		return true
	}
	for p := range hotProcs {
		if !add(p, ms[:1]) {
			return w
		}
	}
	for p := range sp.NormalProcesses {
		if !add(hotProcs+p, sp.Normal) {
			return w
		}
	}
	logf("[scale] %d hot gate processes, %d for %d other merchants", hotProcs, sp.NormalProcesses, len(sp.Normal))
	stopSampling := e.sample(ctx, w, schema, f.currentPhase, srv.withPID(f.pids))

	f.rates(sp.Hot.Rate)
	f.setPhase("warm")
	sleepCtx(ctx, time.Duration(plan.WarmSeconds)*time.Second)
	f.setPhase("drain")
	f.send(control{Op: "drain", Rate: plan.DrainRate / float64(hotProcs)})
	sleepCtx(ctx, time.Duration(sp.DrainSeconds)*time.Second)
	f.send(control{Op: "drain", Rate: 0})

	hotID := seeds[sp.Hot.Slug].id
	stopped := ""
	for i, rate := range sp.Ramp {
		if ctx.Err() != nil {
			stopped = "the run was interrupted"
			break
		}
		st := e.rampStep(ctx, f, w, schema, hotID, rate)
		w.Steps = append(w.Steps, st)
		if st.Saturated && w.Saturation == "" {
			w.Saturation = fmt.Sprintf("saturated at %d events/s: %v", rate, st.Reasons)
		}
		if i+1 < len(sp.Ramp) {
			if stopped = rampStop(st, sp, sp.Ramp[i+1]); stopped != "" {
				logf("[scale] ramp stopped after %d events/s: %s", rate, stopped)
				break
			}
		}
	}
	if w.Saturation == "" && len(w.Steps) > 0 {
		w.Saturation = fmt.Sprintf("not saturated up to %d events/s", w.Steps[len(w.Steps)-1].Rate)
	}
	var ids []billing.MerchantID
	for _, m := range ms {
		ids = append(ids, seeds[m.Slug].id)
	}
	f.rates(sp.Hot.Rate)
	f.setPhase("cooldown")
	w.CooldownSeconds = f.cooldown(ctx, schema, ids, time.Duration(plan.CooldownSeconds)*time.Second)
	logf("[scale] backlog settled %.0fs after the ramp", w.CooldownSeconds)
	f.endPhase()

	logf("[scale] stopping gate processes")
	f.stopAll()
	stopSampling()
	w.collect(specs)
	for i := range w.Steps {
		h := warmDecisions(w, stepPhase(w.Steps[i].Rate))
		w.Steps[i].WarmP99US, w.Steps[i].Warm = h.Q(0.99), h.N
	}
	e.stepLogs(ctx, w, schema, lockWaits)
	e.checkWorld(ctx, w, schema, seeds, srv.admin)
	checkScale(w, sp, stopped)
	return w
}

// rampStop is why the ramp should not go on to next after st: the driver
// could not offer st's rate, or the hot merchant's unsettled events, which
// its gates hold in memory, could pass MaxBacklog.
func rampStop(st Step, sp ScalePlan, next int) string {
	if float64(st.Shed+st.Lagged) > 0.005*st.Offered*st.Seconds {
		return fmt.Sprintf("the driver could not offer %d events/s: %d shed, %d late", st.Rate, st.Shed, st.Lagged)
	}
	if projected := st.BacklogEnd + int64(next*sp.StepSeconds); sp.MaxBacklog > 0 && projected > sp.MaxBacklog {
		return fmt.Sprintf("%d unsettled events after it, up to %d after the next step, past the %d the gates may hold", st.BacklogEnd, projected, sp.MaxBacklog)
	}
	return ""
}
