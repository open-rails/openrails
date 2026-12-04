package signals

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// FlushEvery is how often a process adds what it counted.
const FlushEvery = 2 * time.Second

// Counter sums counted signals in memory, by merchant, signal, subject and
// hour, and adds the sums to signal_counts every FlushEvery as one row per
// key: a flood of occurrences costs a counter, not a write each.
type Counter struct {
	db    *db.DB
	clock clockwork.Clock
	log   *slog.Logger
	// exported counts every occurrence by signal alone (Export).
	exported metric.Int64Counter

	mu     sync.Mutex
	sums   map[key]int64
	closed bool
	// noted is the last flush failure logged: an outage logs once.
	noted logx.States
}

type key struct {
	merchant        uuid.UUID
	signal, subject string
	hour            time.Time
}

// NewCounter is a process's counter, adding to d and reporting each
// occurrence to exported (Export) when it is not nil. Run adds its sums.
func NewCounter(d *db.DB, clock clockwork.Clock, log *slog.Logger, exported metric.Int64Counter) *Counter {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Counter{db: d, clock: clock, log: log, exported: exported, sums: map[key]int64{}}
}

// Count records n occurrences of a counted signal about subject, a
// merchant's under the merchant on ctx. A merchant's signal with no merchant
// on ctx has none to be counted under, and is not; nor is any once Run has
// ended.
func (c *Counter) Count(ctx context.Context, signal, subject string, n int64) {
	if c == nil || n <= 0 || subject == "" {
		return
	}
	s, ok := byName[signal]
	if !ok || !s.Counted() {
		c.log.ErrorContext(ctx, "signals: not a counted signal", "signal", signal)
		return
	}
	k := key{signal: signal, subject: subject, hour: timeutil.FirstClock(c.clock).Now().UTC().Truncate(time.Hour)}
	if s.Audience == Merchant {
		id, ok := merchant.FromContext(ctx)
		if !ok {
			return
		}
		k.merchant = id.UUID()
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.sums[k] += n
	c.mu.Unlock()
	if c.exported != nil {
		c.exported.Add(ctx, n, metric.WithAttributeSet(attribute.NewSet(attribute.String("signal", signal))))
	}
}

// Run adds the sums every FlushEvery until ctx ends, then closes the counter
// and adds them once more. Each flush runs to its end on its own deadline: a
// flush canceled after its commit would add its sums again.
func (c *Counter) Run(ctx context.Context) {
	tick := time.NewTicker(FlushEvery)
	defer tick.Stop()
	flush := func() {
		bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = c.Flush(bounded)
	}
	for {
		select {
		case <-ctx.Done():
			c.mu.Lock()
			c.closed = true
			c.mu.Unlock()
			flush()
			return
		case <-tick.C:
			flush()
		}
	}
}

type countRow struct {
	Merchant *uuid.UUID `json:"merchant_id"`
	Signal   string     `json:"signal"`
	Subject  string     `json:"subject"`
	Hour     time.Time  `json:"hour_at"`
	Count    int64      `json:"count"`
}

// Flush adds the sums counted since the last flush in one statement; sums it
// fails to add wait for the next.
func (c *Counter) Flush(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	sums := c.sums
	c.sums = map[key]int64{}
	c.mu.Unlock()
	if len(sums) == 0 {
		return nil
	}
	rows := make([]countRow, 0, len(sums))
	for k, n := range sums {
		r := countRow{Signal: k.signal, Subject: k.subject, Hour: k.hour, Count: n}
		if k.merchant != uuid.Nil {
			r.Merchant = &k.merchant
		}
		rows = append(rows, r)
	}
	raw, err := json.Marshal(rows)
	if err == nil {
		err = c.db.GenDirectory().AddSignalCounts(ctx, raw)
	}
	if err != nil {
		c.mu.Lock()
		for k, n := range sums {
			c.sums[k] += n
		}
		c.mu.Unlock()
		if c.noted.Changed("flush", "failing") {
			c.log.WarnContext(ctx, "signals: adding counts failed; they wait for the next flush", logx.Err(err), "keys", len(sums))
		}
		return err
	}
	if c.noted.Clear("flush") {
		c.log.InfoContext(ctx, "signals: adding counts again")
	}
	return nil
}
