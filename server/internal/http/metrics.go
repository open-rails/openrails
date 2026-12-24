package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/logx"
)

// MetricsHandler is the operator's Prometheus GET /metrics, never on the
// public surface.
func (s *Server) MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", s.serveMetrics)
	return mux
}

// UnlockAdminLockout ends admin's ("<issuer>|<subject>") administrative-
// operation lockout and resets its counters; actor is recorded as who
// unlocked it.
func (s *Server) UnlockAdminLockout(ctx context.Context, admin, actor string) error {
	return s.adminLimiter.Unlock(ctx, admin, actor)
}

// serveMetrics serves /metrics: one gauge per dependency Ready reports,
// optional ones included, from the same cached state (no provider calls),
// the abuse state memory took while Redis did not answer, and each
// background job kind's health.
func (s *Server) serveMetrics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	var runtime *app.Runtime
	var abuse *abusestate.Store
	if s != nil && s.runtime != nil {
		runtime = s.runtime
		abuse = s.runtime.AbuseState
	}
	deps, _ := runtime.Ready(ctx)
	var workers []billing.WorkerHealth
	if runtime != nil && runtime.DB != nil {
		var err error
		if workers, err = s.workerHealth.get(ctx, runtime.ListWorkerHealth); err != nil {
			if s.noted.Changed(noteJobHealth, err.Error()) {
				s.Log.WarnContext(ctx, "metrics: job health", logx.Err(err))
			}
		} else {
			s.noted.Clear(noteJobHealth)
		}
	}
	writeMetrics(w, deps, abuse, workers)
	if s == nil || s.collect == nil {
		return
	}
	var rm metricdata.ResourceMetrics
	if err := s.collect(ctx, &rm); err != nil {
		if s.noted.Changed(noteSignals, err.Error()) {
			s.Log.WarnContext(ctx, "metrics: signals and incidents", logx.Err(err))
		}
	} else {
		s.noted.Clear(noteSignals)
	}
	writeInstruments(w, rm)
}

const workerHealthCacheTTL = 5 * time.Second

// workerHealthCache coalesces concurrent /metrics scrapes and serves cached
// worker health for workerHealthCacheTTL so scrape bursts do not hammer River.
type workerHealthCache struct {
	mu      sync.Mutex
	expires time.Time
	workers []billing.WorkerHealth
	wait    chan struct{}
	lastErr error
}

func (c *workerHealthCache) get(ctx context.Context, fetch func(context.Context) ([]billing.WorkerHealth, error)) ([]billing.WorkerHealth, error) {
	now := time.Now()
	c.mu.Lock()
	if c.workers != nil && now.Before(c.expires) {
		out := c.workers
		c.mu.Unlock()
		return out, nil
	}
	if wait := c.wait; wait != nil {
		c.mu.Unlock()
		select {
		case <-wait:
			c.mu.Lock()
			out, err := c.workers, c.lastErr
			c.mu.Unlock()
			return out, err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	wait := make(chan struct{})
	c.wait = wait
	c.mu.Unlock()

	workers, err := fetch(ctx)

	c.mu.Lock()
	c.lastErr = err
	if err == nil {
		c.workers = workers
		c.expires = time.Now().Add(workerHealthCacheTTL)
	}
	c.wait = nil
	close(wait)
	c.mu.Unlock()
	return workers, err
}

// writeInstruments writes what the engine's instruments read (its signals
// and open incidents) in Prometheus' text format: a monotonic sum as a
// counter (_total), any other sum or gauge as a gauge, each attribute a
// label.
func writeInstruments(w io.Writer, rm metricdata.ResourceMetrics) {
	name := strings.NewReplacer(".", "_", "-", "_")
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			metric, kind := name.Replace(m.Name), "gauge"
			var points []metricdata.DataPoint[int64]
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				if data.IsMonotonic {
					metric, kind = metric+"_total", "counter"
				}
				points = data.DataPoints
			case metricdata.Gauge[int64]:
				points = data.DataPoints
			default:
				continue
			}
			_, _ = fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", metric, m.Description, metric, kind)
			for _, p := range points {
				var labels []string
				for _, kv := range p.Attributes.ToSlice() {
					labels = append(labels, fmt.Sprintf("%s=%q", name.Replace(string(kv.Key)), kv.Value.String()))
				}
				_, _ = fmt.Fprintf(w, "%s{%s} %d\n", metric, strings.Join(labels, ","), p.Value)
			}
		}
	}
}

func writeMetrics(w http.ResponseWriter, deps []app.ReadinessDependency, abuse *abusestate.Store, workers []billing.WorkerHealth) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintln(w, "# HELP openrails_dependency_up Whether a dependency is usable (1) or not (0).")
	_, _ = fmt.Fprintln(w, "# TYPE openrails_dependency_up gauge")
	for _, d := range deps {
		class, up := "required", 0
		if d.Optional {
			class = "optional"
		}
		if d.Available {
			up = 1
		}
		_, _ = fmt.Fprintf(w, "openrails_dependency_up{dependency=%q,class=%q} %d\n", d.Name, class, up)
	}
	if abuse.UsesRedis() {
		_, _ = fmt.Fprintln(w, "# HELP openrails_abuse_state_fallbacks_total Rate-limit, lockout and captcha operations kept in this process's memory because Redis did not answer.")
		_, _ = fmt.Fprintln(w, "# TYPE openrails_abuse_state_fallbacks_total counter")
		_, _ = fmt.Fprintf(w, "openrails_abuse_state_fallbacks_total %d\n", abuse.Fallbacks())
	}
	if len(workers) == 0 {
		return
	}
	for _, gauge := range []struct {
		name, help string
		value      func(billing.WorkerHealth) int64
	}{
		{"openrails_job_overrunning", "Jobs of a kind running past their timeout.", func(h billing.WorkerHealth) int64 { return h.Overrunning }},
		{"openrails_job_retryable", "Jobs of a kind waiting to retry after an error.", func(h billing.WorkerHealth) int64 { return h.Retryable }},
		{"openrails_job_discarded", "Jobs of a kind that ran out of attempts (River keeps them a week).", func(h billing.WorkerHealth) int64 { return h.Discarded }},
	} {
		_, _ = fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n", gauge.name, gauge.help, gauge.name)
		for _, h := range workers {
			_, _ = fmt.Fprintf(w, "%s{kind=%q} %d\n", gauge.name, h.Kind, gauge.value(h))
		}
	}
	_, _ = fmt.Fprintln(w, "# HELP openrails_job_last_completed_timestamp_seconds When a periodic job kind last completed (Unix seconds; absent: never).")
	_, _ = fmt.Fprintln(w, "# TYPE openrails_job_last_completed_timestamp_seconds gauge")
	for _, h := range workers {
		if h.LastCompletedAt != nil {
			_, _ = fmt.Fprintf(w, "openrails_job_last_completed_timestamp_seconds{kind=%q} %d\n", h.Kind, h.LastCompletedAt.Unix())
		}
	}
	_, _ = fmt.Fprintln(w, "# HELP openrails_job_terminal_failure_timestamp_seconds When a merchant's latest unrecovered host wake failed (Unix seconds).")
	_, _ = fmt.Fprintln(w, "# TYPE openrails_job_terminal_failure_timestamp_seconds gauge")
	for _, h := range workers {
		for _, failure := range h.TerminalFailures {
			_, _ = fmt.Fprintf(w, "openrails_job_terminal_failure_timestamp_seconds{kind=%q,merchant_id=%q,cause=%q} %d\n",
				h.Kind, failure.MerchantID.String(), failure.Cause, failure.FailedAt.Unix())
		}
	}
}
