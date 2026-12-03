package logx

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// riverErrorLimit bounds the error a River job record carries; the job row
// keeps it whole.
const riverErrorLimit = 2000

// River is l for a River client OpenRails runs: River's routine INFO records
// (producer counts, maintenance runs, a periodic job its lease skipped) at
// Debug, a job's failure at Info as River logs it, with its error cut to
// riverErrorLimit bytes. Connection errors share one outage warning across
// the client's queues. SQL and job failures keep their own records.
func River(l *slog.Logger) *slog.Logger {
	return slog.New(riverHandler{Handler: Or(l).Handler(), outages: &riverOutages{}})
}

type riverHandler struct {
	slog.Handler
	outages *riverOutages
}

type riverOutages struct {
	mu   sync.Mutex
	next time.Time
}

func (o *riverOutages) warn(now time.Time) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if now.Before(o.next) {
		return false
	}
	o.next = now.Add(30 * time.Second)
	return true
}

func (h riverHandler) Handle(ctx context.Context, r slog.Record) error {
	level := r.Level
	message := r.Message
	if level == slog.LevelInfo && !riverJobOutcome(r.Message) {
		level = slog.LevelDebug
	}
	if level >= slog.LevelWarn && !riverJobOutcome(r.Message) && riverConnectionError(r) {
		if !h.outages.warn(r.Time) {
			return nil
		}
		level, message = slog.LevelWarn, "PostgreSQL unavailable. River will retry"
	}
	if !h.Handler.Enabled(ctx, level) {
		return nil
	}
	out := slog.NewRecord(r.Time, level, message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		if (a.Key == "error" || a.Key == "err") && a.Value.Kind() == slog.KindString && len(a.Value.String()) > riverErrorLimit {
			a = slog.String(a.Key, a.Value.String()[:riverErrorLimit]+"…")
		}
		out.AddAttrs(a)
		return true
	})
	return h.Handler.Handle(ctx, out)
}

// River flattens PostgreSQL errors before handing them to slog. Match the
// driver's connection failures, keeping SQL, credentials and job errors.
func riverConnectionError(r slog.Record) bool {
	var found bool
	r.Attrs(func(a slog.Attr) bool {
		if a.Key != "err" && a.Key != "error" {
			return true
		}
		err := a.Value.String()
		found = err == "EOF" || err == "unexpected EOF" ||
			(strings.Contains(err, "failed to receive message") && strings.HasSuffix(err, "EOF")) ||
			strings.Contains(err, "dial error") ||
			strings.Contains(err, "connection reset by peer") ||
			strings.Contains(err, "broken pipe") ||
			strings.Contains(err, "SQLSTATE 57P01") ||
			strings.Contains(err, "SQLSTATE 57P02") ||
			strings.Contains(err, "SQLSTATE 57P03")
		return !found
	})
	return found
}

// riverJobOutcome is a River record of a job that failed.
func riverJobOutcome(msg string) bool {
	return strings.Contains(msg, "Job errored") || strings.Contains(msg, "Job panicked") || strings.Contains(msg, "Job stopped")
}

func (h riverHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}

func (h riverHandler) WithGroup(name string) slog.Handler {
	h.Handler = h.Handler.WithGroup(name)
	return h
}
