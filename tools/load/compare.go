package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

// compareCmd renders two runs of one world side by side, old against new,
// from their results.json: each ramp step's numbers and the criteria it
// failed, then the world's checks and the step that stopped each side.
func compareCmd(args []string) error {
	fs := flag.NewFlagSet("compare", flag.ExitOnError)
	world := fs.String("world", "", "the world's name in the table's title")
	oldPath := fs.String("old", "", "the old system's results.json")
	newPath := fs.String("new", "", "the new system's results.json")
	oldLabel := fs.String("old-label", "old", "the old system's name, such as its commit")
	newLabel := fs.String("new-label", "new", "the new system's name")
	_ = fs.Parse(args)
	if *oldPath == "" || *newPath == "" {
		return fmt.Errorf("-old and -new are required")
	}
	var sides []side
	for _, s := range []struct{ label, path string }{{*oldLabel, *oldPath}, {*newLabel, *newPath}} {
		var r Results
		if err := readJSON(s.path, &r); err != nil {
			return fmt.Errorf("%s: %w", s.path, err)
		}
		w := r.Worlds["scale"]
		if w == nil {
			return fmt.Errorf("%s: no ramped world (the scale runner's) in it", s.path)
		}
		sides = append(sides, side{label: s.label, w: w})
	}
	compare(os.Stdout, *world, sides)
	return nil
}

type side struct {
	label string
	w     *WorldResult
}

func compare(out io.Writer, world string, sides []side) {
	p := func(format string, args ...any) { fmt.Fprintf(out, format+"\n", args...) }
	var labels []string
	var rates []int
	for _, s := range sides {
		labels = append(labels, s.label)
		for _, st := range s.w.Steps {
			if !slices.Contains(rates, st.Rate) {
				rates = append(rates, st.Rate)
			}
		}
	}
	slices.Sort(rates)
	p("### World %s: %s", world, strings.Join(labels, " against "))
	p("")
	p("Per step, over its measured window; rates a second. Decided and unavailable count every merchant's decisions, hot stored the hot merchant's events. Decision p99 is every hot decision's, whatever its path; warm is one made without waiting. Postgres counts the whole database, ClickHouse the world's database, Redis every client. Settles and available are judged here from each step's counts, alike for both harnesses.")
	p("")
	p("| hot events/s | system | hot customers | decided | hot stored | decision p99 ms | warm p99 ms | unavailable | write xacts | commits | tuples written | WAL MB | lock waits > 100 ms (longest ms) | ClickHouse parts in a partition | flush p99 ms | Redis commands | machine CPU | failed criteria |")
	p("|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|")
	for _, rate := range rates {
		for _, s := range sides {
			i := slices.IndexFunc(s.w.Steps, func(st Step) bool { return st.Rate == rate })
			if i < 0 {
				p("| %d | %s | did not run |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |", rate, s.label)
				continue
			}
			st := s.w.Steps[i]
			l := loadOf(st)
			unavailable := "-"
			if n := st.Achieved * st.Seconds; n > 0 {
				unavailable = fmt.Sprintf("%.1f%%", 100*float64(st.Unavailable)/n)
			}
			waits := "not measured"
			if st.Load != nil && l.PGLockWaits >= 0 {
				waits = fmt.Sprintf("%d (%.0f)", l.PGLockWaits, l.PGLockWaitMaxMS)
			}
			failed := "none"
			if cs := failedAt(s.w, rate); len(cs) > 0 {
				var names []string
				for _, c := range cs {
					names = append(names, c.Name)
				}
				failed = strings.Join(names, ", ")
			}
			p("| %d | %s | %d | %.0f | %.0f | %s | %s | %s | %.1f | %.1f | %.0f | %.2f | %s | %d | %.0f | %.0f | %.0f%% | %s |", rate, s.label, st.Customers, st.Achieved, st.HotStored,
				ms(hotDecisions(s.w, stepPhase(rate), "").Q(0.99)), ms(st.WarmP99US), unavailable, l.PGWriteXacts, l.PGCommits, l.tuples(), l.PGWALBytes/(1<<20),
				waits, l.CHMaxParts, l.CHFlushP99MS, l.RedisCommands, 100*st.MachineBusy, failed)
		}
	}
	p("")
	p("| | %s |", strings.Join(labels, " | "))
	p("|---|%s", strings.Repeat("---|", len(sides)))
	row := func(name string, f func(*WorldResult) string) {
		var cells []string
		for _, s := range sides {
			cells = append(cells, f(s.w))
		}
		p("| %s | %s |", name, strings.Join(cells, " | "))
	}
	row("sustained: hot stored at the highest step meeting every step criterion", sustained)
	row("stopped by: the first step failing a criterion", stoppedBy)
	for _, g := range []struct{ name, prefix string }{
		{"every capture stored once", "stored-once/"},
		{"rollups equal raw", "rollups-equal-raw/"},
		{"overshoot within the bound", "overshoot-within-bound"},
		{"draining balances settled once", "drain-balances-settled-once"},
		{"ledgers balance", "ledger-balances/"},
		{"every step ran", "ramp-complete"},
	} {
		row(g.name, func(w *WorldResult) string { return checkGroup(w, g.prefix) })
	}
	row("settled after the ramp (s; -1 not within the bound)", func(w *WorldResult) string {
		return fmt.Sprintf("cooldown %.0f, settle %.0f", w.CooldownSeconds, w.SettleSeconds)
	})
}

// failedAt is the step criteria w failed at rate. Two are judged here from
// the step's counts, alike for both harnesses: whether the backlog settled
// (the P0 harness read a backlog below zero, which a process's once-a-second
// report of its captures makes, as unmeasured) and whether decisions were
// served (it did not check that).
func failedAt(w *WorldResult, rate int) []Check {
	i := slices.IndexFunc(w.Steps, func(st Step) bool { return st.Rate == rate })
	if i < 0 {
		return nil
	}
	st := w.Steps[i]
	if st.BacklogStart == -1 && st.BacklogEnd == -1 {
		st.BacklogUnmeasured = true
	}
	prefix := fmt.Sprintf("step-%d/", rate)
	var out []Check
	for _, c := range w.Checks {
		name, ok := strings.CutPrefix(c.Name, prefix)
		if ok && !c.OK && name != "settles" && name != "available" {
			out = append(out, Check{Name: name, Detail: c.Detail})
		}
	}
	if !st.settles() {
		out = append(out, Check{Name: "settles", Detail: fmt.Sprintf("hot backlog %d → %d events over %.0f s (unmeasured %v)", st.BacklogStart, st.BacklogEnd, st.Seconds, st.BacklogUnmeasured)})
	}
	if ok, detail := st.served(); !ok {
		out = append(out, Check{Name: "available", Detail: detail})
	}
	return out
}

func sustained(w *WorldResult) string {
	best := -1
	for i, st := range w.Steps {
		if len(failedAt(w, st.Rate)) > 0 {
			break
		}
		best = i
	}
	if best < 0 {
		return "no step"
	}
	st := w.Steps[best]
	return fmt.Sprintf("%d events/s step: %.0f/s", st.Rate, st.HotStored)
}

func stoppedBy(w *WorldResult) string {
	for _, st := range w.Steps {
		if failed := failedAt(w, st.Rate); len(failed) > 0 {
			var details []string
			for _, c := range failed {
				details = append(details, c.Name+": "+c.Detail)
			}
			return fmt.Sprintf("%d events/s: %s", st.Rate, strings.Join(details, "; "))
		}
	}
	for _, c := range w.Checks {
		if c.Name == "ramp-complete" && !c.OK {
			return "ramp ended early: " + c.Detail
		}
	}
	return "none"
}

// checkGroup is whether every check named with prefix held, naming those
// that did not.
func checkGroup(w *WorldResult, prefix string) string {
	var seen int
	var failed []string
	for _, c := range w.Checks {
		if !strings.HasPrefix(c.Name, prefix) {
			continue
		}
		seen++
		if !c.OK {
			failed = append(failed, c.Name+": "+c.Detail)
		}
	}
	switch {
	case seen == 0:
		return "not checked"
	case len(failed) == 0:
		return "yes"
	}
	return "no: " + strings.Join(failed, "; ")
}
