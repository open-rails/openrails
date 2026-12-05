//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

// census counts what every world's logger takes at Info and above over the
// whole run, by level and message, with the bytes each record takes as JSON:
// the log budget of a selection, written to the report directory as
// log-census.json. It changes nothing a world logs.
var census = &logCensus{counts: map[censusKey]*censusCount{}}

type censusKey struct{ Level, Msg string }

type censusCount struct{ Records, Bytes int64 }

type logCensus struct {
	mu     sync.Mutex
	counts map[censusKey]*censusCount
}

// logger is l, or slog.Default(), also counted.
func (c *logCensus) logger(l *slog.Logger) *slog.Logger {
	if l == nil {
		l = slog.Default()
	}
	return slog.New(censusHandler{census: c, next: l.Handler()})
}

func (c *logCensus) add(level slog.Level, msg string, size int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := censusKey{level.String(), msg}
	if c.counts[k] == nil {
		c.counts[k] = &censusCount{}
	}
	c.counts[k].Records++
	c.counts[k].Bytes += int64(size)
}

// write records the census in dir; nothing without one.
func (c *logCensus) write(dir string) error {
	if dir == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	type line struct {
		Level   string `json:"level"`
		Msg     string `json:"msg"`
		Records int64  `json:"records"`
		Bytes   int64  `json:"bytes"`
	}
	out := struct {
		Records int64  `json:"records"`
		Bytes   int64  `json:"bytes"`
		Lines   []line `json:"by_message"`
	}{}
	for k, n := range c.counts {
		out.Records += n.Records
		out.Bytes += n.Bytes
		out.Lines = append(out.Lines, line{k.Level, k.Msg, n.Records, n.Bytes})
	}
	slices.SortFunc(out.Lines, func(a, b line) int { return int(b.Bytes - a.Bytes) })
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "log-census.json"), raw, 0o644)
}

type censusHandler struct {
	census *logCensus
	next   slog.Handler
	attrs  []slog.Attr
	groups []string
}

func (h censusHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo || h.next.Enabled(ctx, level)
}

func (h censusHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelInfo {
		var buf bytes.Buffer
		var sized slog.Handler = slog.NewJSONHandler(&buf, nil)
		if len(h.attrs) > 0 {
			sized = sized.WithAttrs(h.attrs)
		}
		for _, g := range h.groups {
			sized = sized.WithGroup(g)
		}
		_ = sized.Handle(ctx, r)
		h.census.add(r.Level, r.Message, buf.Len())
	}
	if !h.next.Enabled(ctx, r.Level) {
		return nil
	}
	return h.next.Handle(ctx, r)
}

func (h censusHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.attrs = append(slices.Clone(h.attrs), attrs...)
	h.next = h.next.WithAttrs(attrs)
	return h
}

func (h censusHandler) WithGroup(name string) slog.Handler {
	h.groups = append(slices.Clone(h.groups), name)
	h.next = h.next.WithGroup(name)
	return h
}

func TestMain(m *testing.M) {
	// Critical scenarios deliver notifications and event notices to local
	// httptest servers on loopback; opt in here while keeping production strict.
	config.EndpointPolicy = httpx.Policy{Allow: func(ip net.IP) bool { return ip.IsLoopback() }}
	code := m.Run()
	if err := census.write(os.Getenv("OPENRAILS_CRITICAL_REPORT_DIR")); err != nil {
		slog.Error("log census not written", "error", err)
	}
	os.Exit(code)
}
