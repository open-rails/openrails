package ledger

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/allowances"
)

// StampUsageItemTx validates and stamps a single usage event inside the
// caller's transaction using the exact same pricing, period, meter-cell, and
// allowance-window logic as normal usage intake, without writing to ClickHouse.
// It returns both the stamped event and its throttle counts.
func (s *Service) StampUsageItemTx(ctx context.Context, q *gen.Queries, item UsageItem) (*eventstore.UsageEvent, []admissionstate.Count, error) {
	settled := NewUsageSettlement(s.eventStore(q))
	in, err := s.PrepareUsageTx(ctx, q, settled, []UsageItem{item})
	if err != nil {
		return nil, nil, err
	}
	if len(in.Results) > 0 && in.Results[0].Err != nil {
		return nil, nil, in.Results[0].Err
	}
	return in.events[0], in.stamped[0].throttles, nil
}

// CounterCountsTx computes the non-rate throttle counts (fixed <=1d and
// rolling) that an event snapshot contributes to admissionstate.
func (s *Service) CounterCountsTx(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, eventType string, props map[string]any, at time.Time) ([]admissionstate.Count, error) {
	defs, err := allowances.Definitions(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}
	limits, err := s.MerchantLimits(ctx)
	if err != nil {
		return nil, err
	}
	defs = slices.Concat(defs, limits)
	if len(defs) == 0 {
		return nil, nil
	}
	meters, err := allowances.Meters(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}
	usage := allowances.Usage{EventType: eventType, Properties: props}
	var out []admissionstate.Count
	for _, def := range defs {
		if !def.Throttle() || def.UsagePeriod.Rate() || !allowances.Counts(def, meters, eventType) {
			continue
		}
		units, err := allowances.Units(def, meters, usage)
		if err != nil || units == 0 {
			continue
		}
		out = admissionstate.AddCount(out, admissionstate.Count{
			Throttle: allowances.Counter(def.Meter, def.UsagePeriod, customerID),
			At:       at.UTC(),
			Units:    units,
		})
	}
	return out, nil
}

// ApplyCorrectionThrottles applies idempotent per-revision counter deltas
// between before and after for active fixed (<=1d) and rolling counters in
// admissionstate, leaving rate counters self-draining.
func (s *Service) ApplyCorrectionThrottles(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, now time.Time, revisionID string, before, after []admissionstate.Count) {
	if s.admission == nil {
		return
	}
	counts := correctionThrottleDeltas(now, revisionID, before, after)
	if len(counts) == 0 {
		return
	}
	store := s.admission
	var once sync.Once
	apply := func(ctx context.Context) {
		once.Do(func() {
			req := []admissionstate.CountRequest{{Merchant: merchantID, Customer: customerID, Counts: counts}}
			if err := store.CountBatch(ctx, now, req); err != nil && s.db.Log != nil {
				s.db.Log.WarnContext(ctx, "usage correction: throttle counter deltas were not written", "customer_id", customerID, logx.Err(err))
			}
		})
	}
	if db.AfterCommit(q, apply) {
		db.AfterRollback(q, apply)
		return
	}
	apply(ctx)
}

func correctionThrottleDeltas(now time.Time, revisionID string, before, after []admissionstate.Count) []admissionstate.Count {
	type throttleBucket struct {
		throttle admissionstate.Throttle
		bucket   int64
	}
	deltas := map[throttleBucket]int64{}
	var order []throttleBucket
	add := func(cs []admissionstate.Count, sign int64) {
		for _, c := range cs {
			if c.Rate || c.Units == 0 {
				continue
			}
			start := c.BucketStart(c.At)
			if c.Fixed {
				if start != c.BucketStart(now) {
					continue
				}
			} else if start+c.BucketSeconds()+int64(c.WindowSeconds) <= now.Unix() {
				continue
			}
			k := throttleBucket{throttle: c.Throttle, bucket: start}
			if _, ok := deltas[k]; !ok {
				order = append(order, k)
			}
			deltas[k] = addSat(deltas[k], sign*c.Units)
		}
	}
	add(before, -1)
	add(after, 1)
	var out []admissionstate.Count
	for _, k := range order {
		if d := deltas[k]; d != 0 {
			out = append(out, admissionstate.Count{
				Throttle: k.throttle,
				At:       time.Unix(k.bucket, 0).UTC(),
				Units:    d,
				ID:       revisionID,
			})
		}
	}
	return out
}

// PeriodEndFor resolves the end instant of the pricing period containing at
// for (customer, currency).
func (s *Service) PeriodEndFor(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string, at time.Time) (time.Time, error) {
	anchor, err := s.periodAnchorFor(ctx, q, merchantID, customerID, currency)
	if err != nil {
		return time.Time{}, err
	}
	_, end, err := anchor.period(at)
	return end, err
}

// InvalidateViewPending forces this replica's in-memory pending usage view
// cache to reload (customer, currency) after q's transaction commits.
func (s *Service) InvalidateViewPending(q *gen.Queries, merchantID, customerID uuid.UUID, currency string) {
	s.viewPendingPosted(q, merchantID, customerID, currency)
}

// FilterEvents invokes check for each prepared event in b; when check returns
// a non-nil error, the event is excluded from CommitUsageTx and its error is
// recorded in b.Results[i].Err.
func (b *UsageIntake) FilterEvents(check func(i int, ev *eventstore.UsageEvent) error) {
	b.PartitionEvents(func(i int, ev *eventstore.UsageEvent) (bool, error) {
		return false, check(i, ev)
	})
}

// PartitionEvents invokes check for each prepared event in b. When check
// returns a non-nil error, the event is excluded from CommitUsageTx and its
// error is recorded in b.Results[i].Err. When check returns stage=true and
// err=nil, the event is withheld from CommitUsageTx (and throttles) without
// recording a refusal so closed-period preview mode can stage it safely.
func (b *UsageIntake) PartitionEvents(check func(i int, ev *eventstore.UsageEvent) (stage bool, err error)) {
	if b == nil {
		return
	}
	dropped := false
	for i, ev := range b.events {
		if ev == nil || b.Results[i].Err != nil {
			continue
		}
		stage, err := check(i, ev)
		if err != nil {
			b.events[i] = nil
			b.Results[i].Err = err
			dropped = true
		} else if stage {
			b.events[i] = nil
			dropped = true
		}
	}
	if dropped && len(b.throttled) > 0 {
		// Rebuild throttled counts excluding dropped or staged items.
		b.throttled = map[uuid.UUID][]admissionstate.Count{}
		for i, it := range b.items {
			if b.events[i] != nil && b.Results[i].Err == nil && len(b.stamped[i].throttles) > 0 {
				b.throttled[it.Customer.UUID()] = append(b.throttled[it.Customer.UUID()], b.stamped[i].throttles...)
			}
		}
	}
}
