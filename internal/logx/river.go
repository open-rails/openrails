package logx

import (
	"context"
	"log/slog"
	"strings"
)

// riverErrorLimit bounds the error a River job record carries; the job row
// keeps it whole.
const riverErrorLimit = 2000

// River is l for a River client OpenRails runs: River's routine INFO records
// (producer counts, maintenance runs, a periodic job its lease skipped) at
// Debug, a job's failure at Info as River logs it, with its error cut to
// riverErrorLimit bytes.
func River(l *slog.Logger) *slog.Logger {
	return slog.New(riverHandler{Or(l).Handler()})
}

type riverHandler struct{ slog.Handler }

func (h riverHandler) Handle(ctx context.Context, r slog.Record) error {
	level := r.Level
	if level == slog.LevelInfo && !riverJobOutcome(r.Message) {
		level = slog.LevelDebug
	}
	if !h.Handler.Enabled(ctx, level) {
		return nil
	}
	out := slog.NewRecord(r.Time, level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "error" && a.Value.Kind() == slog.KindString && len(a.Value.String()) > riverErrorLimit {
			a = slog.String("error", a.Value.String()[:riverErrorLimit]+"…")
		}
		out.AddAttrs(a)
		return true
	})
	return h.Handler.Handle(ctx, out)
}

// riverJobOutcome is a River record of a job that failed.
func riverJobOutcome(msg string) bool {
	return strings.Contains(msg, "Job errored") || strings.Contains(msg, "Job panicked") || strings.Contains(msg, "Job stopped")
}

func (h riverHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return riverHandler{h.Handler.WithAttrs(attrs)}
}

func (h riverHandler) WithGroup(name string) slog.Handler {
	return riverHandler{h.Handler.WithGroup(name)}
}
