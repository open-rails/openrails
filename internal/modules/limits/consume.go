package limits

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// Consumed is what an exact consumption decided: the customer's lines on
// its meters after it, or as they refused it, and the refusal.
type Consumed struct {
	Lines   []billing.CustomerLimit
	Refusal *billing.Refusal
}

// Consume takes units[meter] of each named meter from the customer's lines
// exactly, all or none. The caller holds the customer's lock, which every
// consumption, capture and reset of it takes, and reads Exact: each window's
// standing is whole (its consumptions, settled and delivering usage, and
// live gates' reports). A customer holding no line on the meters is refused
// allowance_not_granted, a line its meter's units do not fit limit_reached;
// otherwise every limit counting a meter records a row of the consumption id
// under idempotencyKey, but a rate limit, which counts in the admission store
// once the transaction commits; a reversal leaves its count to its window.
func (c Customer) Consume(ctx context.Context, defs []Definition, units map[string]int64, id uuid.UUID, idempotencyKey string) (Consumed, error) {
	c.Now = c.Now.UTC()
	var counting []Definition
	meterOf := map[string]string{}
	for _, def := range defs {
		if !def.Restriction() && units[def.Meter] > 0 {
			counting = append(counting, def)
			meterOf[def.Key] = def.Meter
		}
	}
	lines, err := c.Lines(ctx, counting)
	if err != nil {
		return Consumed{}, err
	}
	if len(lines) == 0 {
		return Consumed{Lines: lines, Refusal: &billing.Refusal{DenyCode: billing.DenyAllowanceNotGranted}}, nil
	}
	claims, err := c.Windows(ctx, counting)
	if err != nil {
		return Consumed{}, err
	}
	h := c.holder()
	for i, line := range lines {
		claim := claims[line.Limit]
		awp := claim.Overrun == catalog.OverrunAdmitWhilePositive
		if awp && line.Remaining > 0 || !awp && line.Remaining >= units[meterOf[line.Limit]] {
			continue
		}
		s := Standing{Capacity: line.Capacity, Settled: line.Used, Held: line.Held}
		key := lines[i].Limit
		refusal := &billing.Refusal{DenyCode: billing.DenyLimitReached, Limit: &key, ResetsAt: h.ResetsAt(ctx, claim, s)}
		if refusal.ResetsAt != nil {
			retry := max(int64(refusal.ResetsAt.Sub(c.Now)+time.Second-1)/int64(time.Second), 0)
			refusal.RetryAfterSeconds = &retry
		}
		return Consumed{Lines: lines, Refusal: refusal}, nil
	}
	var throttled []admissionstate.Count
	for _, def := range counting {
		claim, ok := claims[def.Key]
		if !ok {
			continue
		}
		if claim.Throttle() {
			throttled = admissionstate.AddCount(throttled, admissionstate.Count{Throttle: Counter(def.Meter, def.Reset), Capacity: claim.Capacity, At: c.Now, Units: units[def.Meter]})
			continue
		}
		w := claim.Window
		switch {
		case claim.Opens:
			w = Opening(def.Reset, c.Now)
			fallthrough
		case !claim.Ungranted && !claim.Stored && FirstUse(def.Reset):
			if err := c.Q.EnsureLimitWindow(ctx, gen.EnsureLimitWindowParams{MerchantID: c.MerchantID, CustomerID: c.CustomerID, LimitKey: def.Key,
				WindowStartsAt: w.StartsAt, WindowEndsAt: *w.EndsAt, AsOf: c.Now}); err != nil {
				return Consumed{}, err
			}
		}
		w = Bucketed(def.Reset, w, c.Now)
		if err := c.Q.InsertConsumption(ctx, gen.InsertConsumptionParams{MerchantID: c.MerchantID, ID: id, LimitKey: def.Key, CustomerID: c.CustomerID,
			MeterKey: def.Meter, Units: units[def.Meter], IdempotencyKey: idempotencyKey, WindowStartsAt: w.StartsAt, WindowEndsAt: CountsUntil(def.Reset, w),
			CreatedAt: c.Now}); err != nil {
			return Consumed{}, err
		}
	}
	if err := c.count(ctx, throttled); err != nil {
		return Consumed{}, err
	}
	lines, err = c.Lines(ctx, counting)
	return Consumed{Lines: lines}, err
}

// count adds counts to the customer's rate limits once the transaction
// commits, or at once outside one OpenRails commits.
func (c Customer) count(ctx context.Context, counts []admissionstate.Count) error {
	if len(counts) == 0 || c.Admission == nil {
		return nil
	}
	store, merchant, customer, now := c.Admission, c.MerchantID, c.CustomerID, c.Now
	if db.AfterCommit(c.Q, func(ctx context.Context) { _ = store.Count(ctx, merchant, customer, now, counts) }) {
		return nil
	}
	return store.Count(ctx, merchant, customer, now, counts)
}

// Bucketed is where a limit counts usage at at in window w: a rolling or
// rate limit's bucket of the instant.
func Bucketed(reset catalog.LimitReset, w Window, at time.Time) Window {
	if reset.Kind != catalog.ResetRolling && reset.Kind != catalog.ResetRate {
		return w
	}
	return BucketAt(reset.WindowSeconds, at)
}

// CountsUntil is when usage counted in window w stops counting: the
// window's end, a rolling bucket's once the window no longer reaches it, a
// rate bucket's once the level no longer reads it; nil for one that never
// ends.
func CountsUntil(reset catalog.LimitReset, w Window) *time.Time {
	if w.EndsAt == nil {
		return nil
	}
	switch reset.Kind {
	case catalog.ResetRolling:
		return ptr(w.EndsAt.Add(time.Duration(reset.WindowSeconds) * time.Second))
	case catalog.ResetRate:
		return ptr(w.EndsAt.Add(RateBuckets * BucketWidth(reset.WindowSeconds)))
	}
	return w.EndsAt
}
