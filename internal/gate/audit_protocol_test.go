package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

type spyOutbox struct {
	mu      sync.Mutex
	items   map[string]billing.OutboxItem
	puts    int
	acks    int
	failPut error
	failAck error
}

func newSpyOutbox() *spyOutbox {
	return &spyOutbox{items: map[string]billing.OutboxItem{}}
}

func (o *spyOutbox) key(r billing.UsageEventRef) string {
	return r.SessionID.String() + "\x00" + r.Source + "\x00" + r.ID
}

func (o *spyOutbox) Put(_ context.Context, items []billing.OutboxItem) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.puts++
	if o.failPut != nil {
		return o.failPut
	}
	for _, it := range items {
		o.items[o.key(it.Ref())] = it
	}
	return nil
}

func (o *spyOutbox) Pending(_ context.Context) ([]billing.OutboxItem, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]billing.OutboxItem, 0, len(o.items))
	for _, it := range o.items {
		out = append(out, it)
	}
	return out, nil
}

func (o *spyOutbox) Ack(_ context.Context, refs []billing.UsageEventRef) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.acks++
	if o.failAck != nil {
		return o.failAck
	}
	for _, r := range refs {
		delete(o.items, o.key(r))
	}
	return nil
}

func (o *spyOutbox) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.items)
}

type session404Backend struct {
	*fakeViews
	mu        sync.Mutex
	forgotten map[billing.GateSessionID]bool
	calls     []billing.SyncUsageParams
}

func (b *session404Backend) SyncUsage(ctx context.Context, p billing.SyncUsageParams) (*billing.SyncUsageResult, error) {
	b.mu.Lock()
	b.calls = append(b.calls, p)
	forgot := b.forgotten[p.SessionID]
	b.mu.Unlock()
	if forgot {
		param := "session_id"
		return nil, &billing.StatusError{
			Status: http.StatusNotFound,
			ErrorDetails: billing.ErrorDetails{
				Type:    billing.ErrorTypeInvalidRequest,
				Code:    billing.CodeResourceNotFound,
				Message: "the gate session is older than the replay horizon and no longer kept",
				Param:   &param,
			},
		}
	}
	return b.fakeViews.SyncUsage(ctx, p)
}

func TestGatePreValidatesWireJSONAndEventSize(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 100}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		box := newSpyOutbox()
		g := newTestGate(t, f, GateDeps{Outbox: box})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())

		badProps := []struct {
			name  string
			props billing.UsageProperties
		}{
			{"nan", billing.UsageProperties{"units": math.NaN()}},
			{"pos_inf", billing.UsageProperties{"units": math.Inf(1)}},
			{"neg_inf", billing.UsageProperties{"units": math.Inf(-1)}},
			{"float32_nan", billing.UsageProperties{"units": float32(math.NaN())}},
			{"invalid_json_number", billing.UsageProperties{"units": json.Number("not-a-number")}},
			{"unencodable_chan", billing.UsageProperties{"bad": make(chan int)}},
			{"nested_inf", billing.UsageProperties{"nested": map[string]any{"x": math.Inf(1)}}},
			{"oversized_event", billing.UsageProperties{"blob": strings.Repeat("a", billing.MaxUsageEventBytes)}},
		}

		// Record rejects every bad payload synchronously before queuing or outbox.Put.
		for _, tc := range badProps {
			err := g.Record(t.Context(), billing.UsageEvent{
				ID:         "bad-" + tc.name,
				Source:     "test",
				CustomerID: customer,
				Currency:   "USD",
				EventType:  "work",
				Properties: tc.props,
			})
			if !hasCode(err, billing.CodeInvalidParam) {
				t.Fatalf("Record(%s) = %v, want invalid_param", tc.name, err)
			}
		}
		box.mu.Lock()
		putsAfterBadRecord := box.puts
		box.mu.Unlock()
		if putsAfterBadRecord != 0 {
			t.Fatalf("bad Record calls wrote to outbox %d times, want 0", putsAfterBadRecord)
		}

		// Valid event still flushes cleanly (no head-of-line block).
		if err := g.Record(t.Context(), billing.UsageEvent{
			ID:         "good-after-bad",
			Source:     "test",
			CustomerID: customer,
			Currency:   "USD",
			EventType:  "work",
			Properties: billing.UsageProperties{"units": 2, "num": json.Number("42")},
		}); err != nil {
			t.Fatalf("valid Record failed: %v", err)
		}
		flush(t, g)
		if got := f.settledOf(customer, "quota"); got != 2*catalog.Unit {
			t.Fatalf("settled = %d, want 2 units", got)
		}

		// Failed Capture rejects synchronously before outbox.Put AND leaves the ticket open and usable.
		tk := mustAdmit(t, g, work(customer, "cap-retry", 3))
		box.mu.Lock()
		putsBeforeCap := box.puts
		box.mu.Unlock()
		for _, tc := range badProps {
			u := billing.CaptureUsage{EventType: "work", Properties: tc.props}
			if err := tk.Capture(t.Context(), &u); !hasCode(err, billing.CodeInvalidParam) {
				t.Fatalf("Capture(%s) = %v, want invalid_param", tc.name, err)
			}
		}
		box.mu.Lock()
		putsAfterBadCap := box.puts
		box.mu.Unlock()
		if putsAfterBadCap != putsBeforeCap {
			t.Fatalf("bad Capture calls wrote to outbox (%d -> %d)", putsBeforeCap, putsAfterBadCap)
		}
		// Ticket is still open: capturing with valid usage succeeds and settles.
		valid := billing.CaptureUsage{EventType: "work", Properties: billing.UsageProperties{"units": 3}}
		if err := tk.Capture(t.Context(), &valid); err != nil {
			t.Fatalf("valid Capture after failed Capture returned error: %v", err)
		}
		flush(t, g)
		if got := f.settledOf(customer, "quota"); got != 5*catalog.Unit {
			t.Fatalf("settled after recovered Capture = %d, want 5 units", got)
		}
	})
}

func TestGateLazyStreamAndForgottenSessionRecovery(t *testing.T) {
	t.Run("dormant gate does not mint stream until first sync or event", func(t *testing.T) {
		f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 100}})
		f.pool(t, 1)
		synctest.Test(t, func(t *testing.T) {
			box := newSpyOutbox()
			g := newTestGate(t, f, GateDeps{Outbox: box})
			time.Sleep(5 * time.Second)
			synctest.Wait()

			g.g.mu.Lock()
			dormantStream := g.g.stream
			g.g.mu.Unlock()
			if !dormantStream.IsZero() {
				t.Fatalf("dormant gate eagerly minted stream %s", dormantStream)
			}
			f.mu.Lock()
			syncCount := len(f.syncs)
			f.mu.Unlock()
			if syncCount != 0 {
				t.Fatalf("dormant gate issued %d syncs, want 0", syncCount)
			}

			// First Admit mints a fresh session id lazily.
			customer := billing.CustomerID(uuid.New())
			tk := mustAdmit(t, g, work(customer, "after-dormant", 1))
			if err := tk.Release(t.Context()); err != nil {
				t.Fatal(err)
			}
			g.g.mu.Lock()
			liveStream := g.g.stream
			g.g.mu.Unlock()
			if liveStream.IsZero() {
				t.Fatal("expected stream id to be minted on first sync")
			}
			closeGate(t, g)
		})
	})

	t.Run("earlier outbox stream 404 session_id rotates and settles", func(t *testing.T) {
		f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 100}})
		f.pool(t, 1)
		b := &session404Backend{fakeViews: f, forgotten: map[billing.GateSessionID]bool{}}
		synctest.Test(t, func(t *testing.T) {
			customer := billing.CustomerID(uuid.New())
			earlier := newStreamID()
			b.forgotten[earlier] = true

			box := newSpyOutbox()
			ev := billing.UsageEvent{
				ID:         "old-ev-1",
				Source:     "test",
				CustomerID: customer,
				Currency:   "USD",
				EventType:  "work",
				Properties: billing.UsageProperties{"units": 4},
				Timestamp:  time.Now().UTC(),
			}
			_ = box.Put(t.Context(), []billing.OutboxItem{{SessionID: earlier, Event: ev}})

			g := New(b, box)
			defer closeGate(t, g)
			time.Sleep(2 * time.Second)
			flush(t, g)

			if got := f.settledOf(customer, "quota"); got != 4*catalog.Unit {
				t.Fatalf("settled = %d, want 4 units", got)
			}
			if rem := box.count(); rem != 0 {
				t.Fatalf("outbox still has %d unacked items, want 0", rem)
			}
		})
	})

	t.Run("live queue 404 session_id rotates stream preserving identity and outbox durability", func(t *testing.T) {
		f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 100}})
		f.pool(t, 1)
		b := &session404Backend{fakeViews: f, forgotten: map[billing.GateSessionID]bool{}}
		synctest.Test(t, func(t *testing.T) {
			customer := billing.CustomerID(uuid.New())
			box := newSpyOutbox()
			g := New(b, box)
			defer closeGate(t, g)

			// Warm once so the gate has an active live stream, then simulate
			// that session aging past the server's replay horizon.
			warm(t, g, customer)
			g.g.mu.Lock()
			oldStream := g.g.stream
			g.g.mu.Unlock()
			b.mu.Lock()
			b.forgotten[oldStream] = true
			b.mu.Unlock()

			if err := g.Record(t.Context(), billing.UsageEvent{
				ID:         "survives-rotation",
				Source:     "test",
				CustomerID: customer,
				Currency:   "USD",
				EventType:  "work",
				Properties: billing.UsageProperties{"units": 6},
				Timestamp:  time.Now().UTC(),
			}); err != nil {
				t.Fatal(err)
			}
			flush(t, g)

			g.g.mu.Lock()
			newStream := g.g.stream
			g.g.mu.Unlock()
			if newStream == oldStream || newStream.IsZero() {
				t.Fatalf("stream did not rotate: old=%s new=%s", oldStream, newStream)
			}
			if got := f.settledOf(customer, "quota"); got != 7*catalog.Unit {
				t.Fatalf("settled = %d, want 7 units (1 warm + 6 rotated)", got)
			}
			if rem := box.count(); rem != 0 {
				t.Fatalf("outbox still has %d unacked items after rotation, want 0", rem)
			}
			// Verify original event identity was preserved across rotation.
			b.mu.Lock()
			var sawNewWithID bool
			for _, c := range b.calls {
				if c.SessionID == newStream {
					for _, e := range c.Events {
						if e.ID == "survives-rotation" && e.Source == "test" {
							sawNewWithID = true
						}
					}
				}
			}
			b.mu.Unlock()
			if !sawNewWithID {
				t.Fatal("rotated sync did not preserve original event ID and Source")
			}
		})
	})
}

func TestGateFlushAndCloseTrackOutboxAckErrorsWithoutResending(t *testing.T) {
	ackBoom := errors.New("outbox disk full")

	t.Run("Flush fails on Ack error then retries Ack only on recovery", func(t *testing.T) {
		f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 100}})
		f.pool(t, 1)
		synctest.Test(t, func(t *testing.T) {
			customer := billing.CustomerID(uuid.New())
			box := newSpyOutbox()
			box.failAck = ackBoom
			g := newTestGate(t, f, GateDeps{Outbox: box})
			defer closeGate(t, g)

			if err := g.Record(t.Context(), billing.UsageEvent{
				ID:         "ack-ev-1",
				Source:     "test",
				CustomerID: customer,
				Currency:   "USD",
				EventType:  "work",
				Properties: billing.UsageProperties{"units": 5},
				Timestamp:  time.Now().UTC(),
			}); err != nil {
				t.Fatal(err)
			}

			err := g.Flush(t.Context())
			if !errors.Is(err, ackBoom) {
				t.Fatalf("Flush with failing Ack = %v, want wrapped %v", err, ackBoom)
			}
			if got := f.settledOf(customer, "quota"); got != 5*catalog.Unit {
				t.Fatalf("settled = %d, want 5 units", got)
			}
			if rem := box.count(); rem != 1 {
				t.Fatalf("outbox count while Ack failing = %d, want 1", rem)
			}
			f.mu.Lock()
			eventSyncsBefore := 0
			for _, s := range f.syncs {
				if len(s.Events) > 0 {
					eventSyncsBefore++
				}
			}
			f.mu.Unlock()

			// Recover outbox Ack: Flush must retry Ack ONLY and never resend the settled event.
			box.mu.Lock()
			box.failAck = nil
			box.mu.Unlock()

			if err := g.Flush(t.Context()); err != nil {
				t.Fatalf("Flush after Ack recovery = %v, want nil", err)
			}
			if rem := box.count(); rem != 0 {
				t.Fatalf("outbox count after Ack recovery = %d, want 0", rem)
			}
			f.mu.Lock()
			eventSyncsAfter := 0
			for _, s := range f.syncs {
				if len(s.Events) > 0 {
					eventSyncsAfter++
				}
			}
			f.mu.Unlock()
			if eventSyncsAfter != eventSyncsBefore {
				t.Fatalf("already-settled events were resent during Ack retry: %d -> %d", eventSyncsBefore, eventSyncsAfter)
			}
		})
	})

	t.Run("Close returns Ack error when Ack stays broken past deadline", func(t *testing.T) {
		f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 100}})
		f.pool(t, 1)
		synctest.Test(t, func(t *testing.T) {
			customer := billing.CustomerID(uuid.New())
			box := newSpyOutbox()
			box.failAck = ackBoom
			g := newTestGate(t, f, GateDeps{Outbox: box})

			if err := g.Record(t.Context(), billing.UsageEvent{
				ID:         "close-ack-ev",
				Source:     "test",
				CustomerID: customer,
				Currency:   "USD",
				EventType:  "work",
				Properties: billing.UsageProperties{"units": 2},
				Timestamp:  time.Now().UTC(),
			}); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 2500*time.Millisecond)
			defer cancel()
			err := g.Close(ctx)
			if !errors.Is(err, ackBoom) {
				t.Fatalf("Close with persistent Ack failure = %v, want wrapped %v", err, ackBoom)
			}
		})
	})
}

func TestGateHoldTruncationIsDeterministicAndLogsWarning(t *testing.T) {
	const extra = 5
	total := billing.MaxSyncHolds + extra

	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	g := newGateState(f, nil)
	stream := g.ensureStreamLocked()

	// Create total distinct customer holds across two builds and varying amounts:
	// - First 10 holds are at build 1 (oldest -> MUST always be kept)
	// - Remaining holds are at build 2 with distinct amounts (largest -> MUST be kept; smallest 5 -> MUST be dropped)
	oldestIDs := make([]billing.CustomerID, 10)
	droppedIDs := make(map[billing.CustomerID]bool, extra)
	for i := range total {
		cid := billing.CustomerID(uuid.New())
		cv := newCustomerViews(cid)
		v := cv.view(viewKey{cid, "USD"})
		build := int64(2)
		cost := int64((i + 1) * 100)
		if i < 10 {
			build = 1
			cost = 1 // tiny amount, but oldest build -> must still be kept!
			oldestIDs[i] = cid
		} else if i < 10+extra {
			droppedIDs[cid] = true
		}
		tk := &Ticket{
			view:  v,
			takes: []take{{allowance: "quota", unit: "calls", cost: cost, scale: catalog.UnitScale}},
			build: build,
		}
		sh := g.admitShard(cid)
		sh.tickets[tk] = struct{}{}
	}

	g.mu.Lock()
	first, dropped1 := g.rawHoldsLocked(stream, nil, 10)
	second, dropped2 := g.rawHoldsLocked(stream, nil, 10)
	g.mu.Unlock()

	if len(first) != billing.MaxSyncHolds || dropped1 != extra || dropped2 != extra {
		t.Fatalf("len=%d dropped=(%d,%d), want len=%d dropped=%d", len(first), dropped1, dropped2, billing.MaxSyncHolds, extra)
	}
	if !slices.Equal(first, second) {
		t.Fatal("rawHoldsLocked truncation was not deterministic across repeated calls")
	}

	kept := make(map[billing.CustomerID]bool, len(first))
	for _, h := range first {
		kept[h.customer] = true
	}
	for _, cid := range oldestIDs {
		if !kept[cid] {
			t.Fatalf("oldest hold %s was dropped", cid)
		}
	}
	for cid := range droppedIDs {
		if kept[cid] {
			t.Fatalf("smallest newer hold %s should have been dropped", cid)
		}
	}

	// Verify syncOnce logs a warning when truncating.
	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(prev)

	g.builds.Store(11)
	_ = g.syncOnce()
	if !strings.Contains(logBuf.String(), "usage holds truncated at sync limit") ||
		!strings.Contains(logBuf.String(), fmt.Sprintf("dropped=%d", extra)) {
		t.Fatalf("expected truncation warning log, got: %q", logBuf.String())
	}
}
