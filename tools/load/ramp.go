package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
)

// Step is one rate of the hot merchant's ramp, measured over its last three
// quarters, From to To.
type Step struct {
	Rate           int       `json:"rate"`
	Customers      int       `json:"hot_customers"`
	From           time.Time `json:"from"`
	To             time.Time `json:"to"`
	Seconds        float64   `json:"seconds"`
	Offered        float64   `json:"offered"`
	Achieved       float64   `json:"achieved"`
	HotP50US       int64     `json:"hot_p50_us_median"`
	HotP99US       int64     `json:"hot_p99_us_median"`
	MissP50US      int64     `json:"miss_p50_us_median"`
	MissP99US      int64     `json:"miss_p99_us_median"`
	MissRate       float64   `json:"miss_rate"`
	SyncP99US      int64     `json:"sync_p99_us_median"`
	SyncsPerSecond float64   `json:"syncs_per_second"`
	// BacklogStart and BacklogEnd are the hot merchant's captured events
	// not yet stored. One may read below zero: a process reports its
	// captures once a second, and some are stored before it does.
	BacklogStart      int64 `json:"backlog_start"`
	BacklogEnd        int64 `json:"backlog_end"`
	BacklogUnmeasured bool  `json:"backlog_unmeasured,omitempty"`
	Shed              int64 `json:"shed"`
	Lagged            int64 `json:"lagged"`
	// Started counts the decisions that started in the step, Unavailable
	// and Errors those of them that answered unavailable or failed, from the
	// processes' final results; while the step runs they are the ones that
	// ended in its measured window.
	Started     int64              `json:"started"`
	Unavailable int64              `json:"unavailable"`
	Errors      int64              `json:"errors"`
	MachineBusy float64            `json:"machine_busy"`
	Cores       map[string]float64 `json:"cores"`
	Saturated   bool               `json:"saturated"`
	Reasons     []string           `json:"reasons"`
	// HotStored is the hot merchant's events stored a second.
	HotStored float64 `json:"hot_stored"`
	// WarmP99US is the p99 of the hot merchant's decisions made on a view
	// without waiting over the whole step, from the processes' final
	// results; Warm is their count.
	WarmP99US int64  `json:"warm_p99_us"`
	Warm      uint64 `json:"warm"`
	// DecisionP99US is the p99 of every hot decision of the step, whatever
	// its path and outcome.
	DecisionP99US int64 `json:"decision_p99_us"`
	// Load is what Postgres and ClickHouse did, when the world meters it.
	Load *StepLoad `json:"load,omitempty"`
}

func (e *env) rampStep(ctx context.Context, f *fleet, w *WorldResult, schema string, hot billing.MerchantID, rate int) Step {
	hotSlug := f.ms[0].Slug
	f.setPhase(stepPhase(rate))
	f.rates(float64(rate))
	st := Step{Rate: rate, Customers: f.active(f.ms[0], float64(rate)), Offered: f.offered(float64(rate))}
	secs := max(f.stepSeconds, 8)
	settled := time.Now().Add(time.Duration(secs/4) * time.Second)
	if f.meter != nil {
		f.meter.checkpoint(ctx)
	}
	sleepCtx(ctx, time.Until(settled))
	// hotStored is the hot merchant's stored events and its backlog.
	hotStored := func() (int64, int64, bool) {
		stored, err := e.countEvents(ctx, schema, hot)
		if err != nil {
			return 0, 0, false
		}
		return stored, f.totals().Captured[hotSlug] - stored, true
	}
	t0, start := f.totals(), time.Now()
	s0, b0, ok0 := hotStored()
	st.From = start.UTC()
	if f.meter != nil {
		f.meter.begin(ctx)
	}
	var p50s, p99s, c50s, c99s, s99s []int64
	for range secs - secs/4 {
		sleepCtx(ctx, time.Second)
		if f.meter != nil {
			f.meter.tick(ctx)
		}
		var p50, c50 int64
		for _, c := range f.all() {
			p50, c50 = max(p50, c.live().HotP50), max(c50, c.live().MissP50)
		}
		l := f.totals()
		p50s, p99s, s99s = append(p50s, p50), append(p99s, l.HotP99), append(s99s, l.SyncP99)
		if l.MissP99 > 0 {
			c50s, c99s = append(c50s, c50), append(c99s, l.MissP99)
		}
	}
	t1 := f.totals()
	s1, b1, ok1 := hotStored()
	el := time.Since(start).Seconds()
	if ok0 && ok1 {
		st.HotStored = float64(s1-s0) / el
	}
	st.To, st.Seconds = time.Now().UTC(), el
	if f.meter != nil {
		st.Load = f.meter.end(ctx, el)
	}
	st.Achieved = float64(t1.Decisions-t0.Decisions) / el
	st.SyncsPerSecond = float64(t1.Syncs-t0.Syncs) / el
	st.HotP50US, st.HotP99US, st.SyncP99US = median(p50s), median(p99s), median(s99s)
	st.MissP50US, st.MissP99US = median(c50s), median(c99s)
	st.MissRate = float64(t1.Missed-t0.Missed) / float64(max(t1.Hot-t0.Hot, 1))
	st.BacklogStart, st.BacklogEnd, st.BacklogUnmeasured = b0, b1, !ok0 || !ok1
	st.Shed, st.Lagged = t1.Shed-t0.Shed, t1.Lagged-t0.Lagged
	st.Unavailable, st.Errors = t1.Unavailable-t0.Unavailable, t1.Errors-t0.Errors
	st.MachineBusy, st.Cores = w.cpuBetween(start, time.Now())
	decided := float64(t1.Decisions - t0.Decisions)
	if st.Achieved < 0.9*st.Offered {
		st.Reasons = append(st.Reasons, fmt.Sprintf("decided %.0f/s of %.0f/s offered", st.Achieved, st.Offered))
	}
	if !st.settles() && !st.BacklogUnmeasured {
		st.Reasons = append(st.Reasons, fmt.Sprintf("settlement backlog grew from %d to %d events", b0, b1))
	}
	// A warm decision, made on a view without waiting, is the one a limit's
	// latency is judged on; a miss waits one sync and is reported apart.
	if st.HotP99US > 100_000 {
		st.Reasons = append(st.Reasons, fmt.Sprintf("warm hot decision p99 %.1f ms", float64(st.HotP99US)/1000))
	}
	if st.MachineBusy >= 0.9 {
		st.Reasons = append(st.Reasons, fmt.Sprintf("machine CPU at %.0f%%", 100*st.MachineBusy))
	}
	if r := st.unoffered(); r != "" {
		st.Reasons = append(st.Reasons, r)
	}
	if decided > 0 && float64(st.Unavailable+st.Errors) > 0.01*decided {
		st.Reasons = append(st.Reasons, fmt.Sprintf("%d unavailable and %d errors", st.Unavailable, st.Errors))
	}
	st.Saturated = len(st.Reasons) > 0
	logf("[%s] step %d/s from %d customers: decided %.0f/s, warm hot p99 %.2f ms, miss %.1f%% p99 %.1f ms, sync p99 %.1f ms, backlog %d→%d, machine %.0f%% %v",
		w.Name, rate, st.Customers, st.Achieved, float64(st.HotP99US)/1000, 100*st.MissRate, float64(st.MissP99US)/1000, float64(st.SyncP99US)/1000, b0, b1, 100*st.MachineBusy, st.Reasons)
	return st
}

// unoffered is why the step's rate was not offered in full: requests shed
// at maxInflight in a process, which happens when decisions wait long, or
// the driver falling behind its schedule, which happens when it lacks CPU.
func (st Step) unoffered() string {
	if float64(st.Shed+st.Lagged) <= 0.005*st.Offered*st.Seconds {
		return ""
	}
	var why []string
	if st.Shed > 0 {
		why = append(why, fmt.Sprintf("%d requests shed with %d in flight in a process (decisions waiting)", st.Shed, maxInflight))
	}
	if st.Lagged > 0 {
		why = append(why, fmt.Sprintf("the driver fell over a second behind %d times", st.Lagged))
	}
	return fmt.Sprintf("%.0f/s not offered in full: %s", st.Offered, strings.Join(why, "; "))
}

func stepPhase(rate int) string { return fmt.Sprintf("ramp-%d", rate) }

// warmDecisions merges the hot merchant's decisions made on a view without
// waiting in phase, whatever their outcome.
func warmDecisions(w *WorldResult, phase string) *Hist { return hotDecisions(w, phase, "local") }

// hotDecisions merges the hot merchant's decisions in phase on path, or on
// every path when path is empty, whatever their outcome.
func hotDecisions(w *WorldResult, phase, path string) *Hist {
	h := newHist()
	for k, d := range w.Decisions {
		if parts := strings.SplitN(k, "|", 4); len(parts) == 4 && parts[0] == phase && parts[1] == "hot" && (path == "" || parts[2] == path) {
			h.Merge(d)
		}
	}
	return h
}

func median(v []int64) int64 {
	if len(v) == 0 {
		return 0
	}
	s := slices.Clone(v)
	slices.Sort(s)
	return s[len(s)/2]
}
