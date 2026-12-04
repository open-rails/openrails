package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

// limit is how long a top-level test may run before the watchdog stops it:
// three times its measured seconds, at least two minutes; ten minutes
// without a measurement.
func limit(seconds map[string]float64, test string) time.Duration {
	v, ok := seconds[test]
	if !ok {
		return 10 * time.Minute
	}
	return max(time.Duration(3*v*float64(time.Second)).Round(time.Second), 2*time.Minute)
}

// watch runs go test (or a test binary through test2json) in dir, its events
// to report and out, and stops a
// top-level test that outlives its limit, saying so on log.
type watch struct {
	dir              string
	report, out, log io.Writer
	limit            func(test string) time.Duration

	mu          sync.Mutex
	partial     []byte
	started     map[string]time.Time     // running top-level tests, since they last ran
	ran         map[string]time.Duration // their time before a pause
	ended       map[string]bool          // top-level tests that ended or were stopped
	interrupted bool
}

// run runs the command args gives until no test is stopped: after a stop it runs
// the rest, skipping every test that ended. Each run's -timeout is what is
// left until deadline.
func (w *watch) run(args func(timeout time.Duration, done map[string]bool) []string, deadline time.Time) (stopped []string, err error) {
	w.ended = map[string]bool{}
	for {
		test, ran := w.attempt(args(max(time.Until(deadline), time.Minute).Round(time.Second), maps.Clone(w.ended)))
		err = errors.Join(err, ran)
		if test == "" {
			return stopped, err
		}
		stopped = append(stopped, test)
		if w.interrupted || time.Now().After(deadline) {
			return stopped, err
		}
	}
}

// attempt runs the command once in its own process group. When a running
// top-level test outlives its limit, the group gets SIGQUIT: the test binary
// prints every goroutine's stack and exits (go test and test2json ignore the
// signal and report it), and the test is recorded as failed and returned.
func (w *watch) attempt(args []string) (stopped string, err error) {
	w.started, w.ran = map[string]time.Time{}, map[string]time.Duration{}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = w.dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	cmd.Stdout, cmd.Stderr = w, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Minute
	// The group is not the terminal's: pass an interrupt on.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	if err := cmd.Start(); err != nil {
		return "", err
	}
	group := -cmd.Process.Pid
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var kill <-chan time.Time
	var why string
	for {
		select {
		case err = <-exited:
			w.flush()
			if stopped != "" {
				_ = syscall.Kill(group, syscall.SIGKILL) // whatever the group left running
				w.fail(stopped, why)
			}
			return stopped, err
		case sig := <-signals:
			w.interrupted = true
			_ = syscall.Kill(group, sig.(syscall.Signal))
		case <-kill:
			_ = syscall.Kill(group, syscall.SIGKILL)
		case <-tick.C:
			if stopped != "" {
				continue
			}
			test, ran, allowed := w.overdue()
			if test == "" {
				continue
			}
			stopped, kill = test, time.After(time.Minute)
			why = fmt.Sprintf("critical: the watchdog stopped %s after %s, past its limit of %s (three times its measured seconds in critical/durations.json, at least 2m; 10m unmeasured); its goroutine dump is above", test, ran.Round(time.Second), allowed)
			fmt.Fprintf(w.log, "::error title=%s stopped::%s ran %s, past its limit of %s; the goroutine dump follows, then the rest of the tests\n", test, test, ran.Round(time.Second), allowed)
			_ = syscall.Kill(group, syscall.SIGQUIT)
		}
	}
}

// overdue is a running top-level test past its limit, with its time and limit.
func (w *watch) overdue() (string, time.Duration, time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, test := range sortedKeys(w.started) {
		ran := w.ran[test] + time.Since(w.started[test])
		if l := w.limit(test); ran > l {
			return test, ran, l
		}
	}
	return "", 0, 0
}

// Write takes go test's output: each line to out and the report, and each
// top-level test's events to the watch.
func (w *watch) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.partial = append(w.partial, p...)
	for {
		i := bytes.IndexByte(w.partial, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := w.partial[:i+1]
		if err := w.emit(line); err != nil {
			return 0, err
		}
		w.partial = w.partial[i+1:]
	}
}

func (w *watch) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.partial) > 0 {
		_ = w.emit(append(w.partial, '\n'))
		w.partial = nil
	}
}

func (w *watch) emit(line []byte) error {
	_, _ = w.out.Write(line)
	if _, err := w.report.Write(line); err != nil {
		return err
	}
	var e event
	if json.Unmarshal(line, &e) != nil || e.Package != pkg || e.Test == "" || strings.Contains(e.Test, "/") {
		return nil
	}
	now := time.Now()
	switch e.Action {
	case "run", "cont":
		w.started[e.Test] = now
	case "pause":
		if since, ok := w.started[e.Test]; ok {
			w.ran[e.Test] += now.Sub(since)
			delete(w.started, e.Test)
		}
	case "pass", "fail", "skip":
		delete(w.started, e.Test)
		delete(w.ran, e.Test)
		w.ended[e.Test] = true
	}
	return nil
}

// fail records a stopped test's failure, as go test would have, unless
// test2json already reported it.
func (w *watch) fail(test, why string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	events := []map[string]string{{"Time": now, "Action": "output", "Package": pkg, "Test": test, "Output": why + "\n"}}
	if !w.ended[test] {
		events = append(events, map[string]string{"Time": now, "Action": "fail", "Package": pkg, "Test": test})
	}
	for _, e := range events {
		line, _ := json.Marshal(e)
		_ = w.emit(append(line, '\n'))
	}
}
