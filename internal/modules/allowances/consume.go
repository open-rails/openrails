package allowances

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Every write of an allowance balance holds the customer's lock: Consume, a
// reversal and a staff refill under the service's, synced usage under the
// intake's.

// LoadBalances reads customers' stored allowance balances, by customer and
// meter.
func LoadBalances(ctx context.Context, q *gen.Queries, merchant uuid.UUID, customers []uuid.UUID) (map[uuid.UUID]map[string]Stored, error) {
	rows, err := q.ListAllowanceBalances(ctx, gen.ListAllowanceBalancesParams{MerchantID: merchant, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]map[string]Stored, len(customers))
	for _, c := range customers {
		out[c] = map[string]Stored{}
	}
	for _, r := range rows {
		out[r.CustomerID][r.MeterKey] = Stored{Key: r.AllowanceKey, Balance: r.Balance, Amount: r.IssueAfterResetAmount, RefilledAt: r.RefilledAt.UTC()}
	}
	return out, nil
}

// Saved is an allowance balance to store.
type Saved struct {
	Customer uuid.UUID
	Meter    string
	Stored
}

// SaveBalances stores allowance balances in one statement.
func SaveBalances(ctx context.Context, q *gen.Queries, merchant uuid.UUID, saved []Saved) error {
	if len(saved) == 0 {
		return nil
	}
	p := gen.SaveAllowanceBalancesParams{MerchantID: merchant}
	for _, s := range saved {
		p.CustomerIds = append(p.CustomerIds, s.Customer)
		p.MeterKeys = append(p.MeterKeys, s.Meter)
		p.AllowanceKeys = append(p.AllowanceKeys, s.Key)
		p.Balances = append(p.Balances, s.Balance)
		p.IssueAfterResetAmounts = append(p.IssueAfterResetAmounts, s.Amount)
		p.RefilledAts = append(p.RefilledAts, s.RefilledAt)
	}
	return q.SaveAllowanceBalances(ctx, p)
}

// balances are the customer's stored allowance balances by meter.
func (c Customer) balances(ctx context.Context) (map[string]Stored, error) {
	if c.Balances != nil {
		return c.Balances, nil
	}
	all, err := LoadBalances(ctx, c.Q, c.MerchantID, []uuid.UUID{c.CustomerID})
	return all[c.CustomerID], err
}

// settle is where allowance def stands on its meter now; defs are every
// declared allowance, which name the one that refilled the stored balance.
func (c Customer) settle(ctx context.Context, defs []Definition, def Definition, stored map[string]Stored) (Settled, Anchors, error) {
	anchors, err := c.anchors(ctx, def, defs)
	if err != nil {
		return Settled{}, anchors, err
	}
	var prior *Stored
	var was *Definition
	if s, ok := stored[def.Meter]; ok {
		prior = &s
		if i := slices.IndexFunc(defs, func(d Definition) bool { return d.Key == s.Key }); i >= 0 && s.Key != def.Key {
			was = &defs[i]
		}
	}
	from, err := c.appliesFrom(ctx, defs, def, prior)
	if err != nil {
		return Settled{}, anchors, err
	}
	s, err := Settle(def, prior, was, anchors, c.Now, from)
	return s, anchors, err
}

// appliesFrom is when allowance def began to apply to the customer: the
// later of its record's start and the allowance's declaration. Nil when
// unknown.
func (c Customer) appliesFrom(ctx context.Context, defs []Definition, def Definition, _ *Stored) (*time.Time, error) {
	g, err := c.grants(ctx, defs)
	return g.since[def.Key], err
}

// balanceLine is where the customer stands on allowance def: Capacity is
// the most a refill leaves it, Remaining its balance less what live
// streams hold of it.
func (c Customer) balanceLine(ctx context.Context, defs []Definition, def Definition, stored map[string]Stored) (Line, error) {
	s, anchors, err := c.settle(ctx, defs, def, stored)
	if err != nil {
		return Line{}, err
	}
	most := def.Most()
	line := Line{Def: def, CustomerAllowance: billing.CustomerAllowance{CustomerID: billing.CustomerID(c.CustomerID), Allowance: def.Key, Meter: def.Meter, Unit: def.Unit,
		Capacity: most, Used: subSat(most, s.Balance), Held: c.Holds[def.Key]}}
	line.Remaining = subSat(s.Balance, line.Held)
	if !s.Window.Open || Never(def.UsagePeriod) {
		return line, nil
	}
	line.WindowStartsAt, line.WindowEndsAt, line.ResetsAt = ptr(s.Window.StartsAt), s.Window.EndsAt, s.Window.EndsAt
	start, balance, ok := s.Next(def)
	if !ok {
		return line, nil
	}
	line.Next = &billing.ViewWindow{Remaining: balance}
	if start != nil {
		line.Next.StartsAt = start
		if FirstUse(def.UsagePeriod) {
			line.Next.EndsAt = ptr(start.Add(time.Duration(def.UsagePeriod.Seconds()) * time.Second))
		} else if w, err := clockWindow(def, anchors, *start); err != nil {
			return line, err
		} else if w != nil {
			line.Next.EndsAt = w.EndsAt
		}
	}
	return line, nil
}

// Consumed is what an exact consumption decided: the customer's lines on
// its meters after it, or as they refused it, and the refusal.
type Consumed struct {
	Lines   []billing.CustomerAllowance
	Refusal *billing.Refusal
}

// Consume takes units[meter] of each named meter from the customer's
// allowances exactly, all or none, logged under id and idempotencyKey. The
// caller holds the customer's lock. No line on the meters, or one whose
// amount is 0 for the customer, is refused allowance_not_granted; a line its
// meter's units do not fit allowance_exhausted. Counters decide in the
// admission store, in one step that takes from every counter or none less
// live holds, recorded under id, before the transaction commits; a rollback
// gives the take back, and a store that cannot answer refuses
// (ErrAdmissionUnavailable). Every meter taken is logged.
func (c Customer) Consume(ctx context.Context, defs []Definition, units map[string]int64, id uuid.UUID, idempotencyKey string) (Consumed, error) {
	c.Now = c.Now.UTC()
	var counting []Definition
	for _, def := range defs {
		if !def.Restriction() && units[def.Meter] > 0 {
			counting = append(counting, def)
		}
	}
	stored, err := c.balances(ctx)
	if err != nil {
		return Consumed{}, err
	}
	c.Balances = stored
	if c, defs, err = c.Resolved(ctx, defs); err != nil {
		return Consumed{}, err
	}
	lines, err := c.Standings(ctx, counting)
	if err != nil {
		return Consumed{}, err
	}
	if len(lines) == 0 {
		return Consumed{Lines: []billing.CustomerAllowance{}, Refusal: &billing.Refusal{DenyCode: billing.DenyAllowanceNotGranted}}, nil
	}
	h := c.holder()
	settled := map[string]Settled{}
	var takes []admissionstate.Take
	var taking []Line
	for _, line := range lines {
		def, want := line.Def, units[line.Def.Meter]
		if def.Amount == 0 {
			// An allowance that gives the customer none refuses what it counts.
			key := def.Key
			return Consumed{Lines: customerAllowances(lines), Refusal: &billing.Refusal{DenyCode: billing.DenyAllowanceNotGranted, Allowance: &key}}, nil
		}
		if def.Balanced() {
			s, _, err := c.settle(ctx, defs, def, stored)
			if err != nil {
				return Consumed{}, err
			}
			settled[def.Meter] = s
		}
		awp := def.Overrun == catalog.OverrunAdmitWhilePositive
		if def.Throttle() {
			// A counter decides in the admission store, with its take.
			takes = append(takes, admissionstate.Take{Throttle: Counter(def.Meter, def.UsagePeriod), Allowance: def.Key, Capacity: def.Amount, Units: want, AdmitWhilePositive: awp})
			taking = append(taking, line)
			continue
		}
		// Remaining is what is left less what live streams hold.
		if awp && line.Remaining > 0 || !awp && line.Remaining >= want {
			continue
		}
		return Consumed{Lines: customerAllowances(lines), Refusal: c.exhausted(ctx, h, line)}, nil
	}
	if len(takes) > 0 && c.Admission != nil {
		// Registered first: a take whose answer was lost is given back too.
		store, merchant, customer, now, takeID := c.Admission, c.MerchantID, c.CustomerID, c.Now, id.String()
		db.AfterRollback(c.Q, func(ctx context.Context) { _, _ = store.Release(ctx, merchant, customer, now, takeID, false) })
		refused, err := c.Admission.Take(ctx, c.MerchantID, c.CustomerID, c.Now, id.String(), takes)
		if err != nil {
			return Consumed{}, fmt.Errorf("%w: %w", ErrAdmissionUnavailable, err)
		}
		if refused >= 0 {
			return Consumed{Lines: customerAllowances(lines), Refusal: c.exhausted(ctx, h, taking[refused])}, nil
		}
	}
	// One log row per meter, a balance's key where it has one: a replay, a
	// read and a reversal find counters' takes by it too.
	var saved []Saved
	log := gen.InsertAllowanceLogParams{MerchantID: c.MerchantID, ID: id, CustomerID: c.CustomerID, Type: "consume", IdempotencyKey: &idempotencyKey, CreatedAt: c.Now}
	logged := map[string]bool{}
	for _, balanced := range []bool{true, false} {
		for _, line := range lines {
			def, n := line.Def, units[line.Def.Meter]
			if def.Balanced() != balanced || logged[def.Meter] {
				continue
			}
			logged[def.Meter] = true
			if balanced {
				s := settled[def.Meter].Spent(def, n, c.Now)
				saved = append(saved, Saved{Customer: c.CustomerID, Meter: def.Meter, Stored: Stored{Key: def.Key, Balance: s.Balance, Amount: def.Amount, RefilledAt: s.Window.StartsAt}})
				stored[def.Meter] = saved[len(saved)-1].Stored
			}
			log.MeterKeys, log.AllowanceKeys, log.Units = append(log.MeterKeys, def.Meter), append(log.AllowanceKeys, def.Key), append(log.Units, -n)
		}
	}
	if err := SaveBalances(ctx, c.Q, c.MerchantID, saved); err != nil {
		return Consumed{}, err
	}
	if len(log.MeterKeys) > 0 {
		if err := c.Q.InsertAllowanceLog(ctx, log); err != nil {
			return Consumed{}, err
		}
	}
	after, err := c.Lines(ctx, counting)
	return Consumed{Lines: after}, err
}

func customerAllowances(lines []Line) []billing.CustomerAllowance {
	out := make([]billing.CustomerAllowance, len(lines))
	for i, l := range lines {
		out[i] = l.CustomerAllowance
	}
	return out
}

// Taken is one consumption row: units taken of a meter at an instant.
type Taken struct {
	Meter string
	Units int64
	At    time.Time
}

// Reverse gives back a consumption's units, logged under its id: each
// meter's units return to the balance they were taken from while its window
// lasts, never past what a refill leaves it, and none once it has refilled
// since; and to each fixed-window counter the take recorded while that
// window lasts, once the reversal commits. The caller holds the customer's
// lock and has found no reversal yet.
func (c Customer) Reverse(ctx context.Context, defs []Definition, id uuid.UUID, taken []Taken) error {
	c.Now = c.Now.UTC()
	stored, err := c.balances(ctx)
	if err != nil {
		return err
	}
	c.Balances = stored
	if c, defs, err = c.Resolved(ctx, defs); err != nil {
		return err
	}
	applying, _, err := c.Applying(ctx, defs)
	if err != nil {
		return err
	}
	// A fixed window's counter gets its take back, as the take recorded it,
	// while the window lasts, once the reversal commits; a rate counter
	// drains by itself.
	released := map[string]bool{}
	if c.Admission != nil {
		store, merchant, customer, now, takeID := c.Admission, c.MerchantID, c.CustomerID, c.Now, id.String()
		gave, err := store.Releasable(ctx, merchant, customer, now, takeID, true)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrAdmissionUnavailable, err)
		}
		for _, meter := range gave {
			released[meter] = true
		}
		release := func(ctx context.Context) { _, _ = store.Release(ctx, merchant, customer, now, takeID, true) }
		if len(gave) > 0 && !db.AfterCommit(c.Q, release) {
			release(ctx)
		}
	}
	var saved []Saved
	log := gen.InsertAllowanceLogParams{MerchantID: c.MerchantID, ID: id, CustomerID: c.CustomerID, Type: "reversal", CreatedAt: c.Now}
	for _, t := range taken {
		def, ok := applying[t.Meter]
		back := int64(0)
		key := ""
		if ok {
			key = def.Key
			s, _, err := c.settle(ctx, defs, def, stored)
			if err != nil {
				return err
			}
			if s.Window.Open && !t.At.Before(s.Window.StartsAt) {
				// Never past what a refill leaves it: a staff refill since
				// gave the units back already.
				back = min(t.Units, max(subSat(def.Most(), s.Balance), 0))
				saved = append(saved, Saved{Customer: c.CustomerID, Meter: t.Meter, Stored: Stored{Key: def.Key, Balance: addSat(s.Balance, back), Amount: def.Amount, RefilledAt: s.Window.StartsAt}})
			}
		} else if s, ok := stored[t.Meter]; ok {
			key = s.Key
		}
		if i := slices.IndexFunc(defs, func(d Definition) bool { return d.Throttle() && d.Meter == t.Meter }); key == "" && i >= 0 {
			key = defs[i].Key
			if released[t.Meter] {
				back = t.Units
			}
		}
		if key == "" {
			continue
		}
		log.MeterKeys, log.AllowanceKeys, log.Units = append(log.MeterKeys, t.Meter), append(log.AllowanceKeys, key), append(log.Units, back)
	}
	if err := SaveBalances(ctx, c.Q, c.MerchantID, saved); err != nil {
		return err
	}
	if len(log.MeterKeys) == 0 {
		return nil
	}
	return c.Q.InsertAllowanceLog(ctx, log)
}

// Refill refills the customer's allowance on def's meter now, as a staff
// action under sourceID: without rollover to its capacity, with rollover by
// one refill; a first-use window, or one that never resets, restarts now. The
// caller holds the customer's lock and has found no refill under sourceID.
// It answers the balance allowance on def's meter, at its levels' amount;
// ok is false when none gives the customer more than 0.
func (c Customer) Refill(ctx context.Context, defs []Definition, def Definition, id uuid.UUID, sourceID string) (applied Definition, ok bool, err error) {
	c.Now = c.Now.UTC()
	stored, err := c.balances(ctx)
	if err != nil {
		return def, false, err
	}
	c.Balances = stored
	c, defs, err = c.Resolved(ctx, defs)
	if err != nil {
		return def, false, err
	}
	g, err := c.grants(ctx, defs)
	if err != nil {
		return def, false, err
	}
	i := slices.IndexFunc(defs, func(d Definition) bool { return d.Balanced() && d.Meter == def.Meter && g.lines[d.Key] && d.Amount > 0 })
	if i < 0 {
		return def, false, nil
	}
	applied = defs[i]
	s, anchors, err := c.settle(ctx, defs, applied, stored)
	if err != nil {
		return applied, false, err
	}
	balance := max(s.Balance, applied.Amount)
	if applied.MaxRolloverAmount > 0 {
		balance = applied.refilled(s.Balance, 1)
	}
	at := s.Window.StartsAt
	if w, err := clockWindow(applied, anchors, c.Now); err != nil {
		return applied, false, err
	} else if w == nil {
		at = c.Now.Truncate(time.Second)
	}
	if err := SaveBalances(ctx, c.Q, c.MerchantID, []Saved{{Customer: c.CustomerID, Meter: applied.Meter, Stored: Stored{Key: applied.Key, Balance: balance, Amount: applied.Amount, RefilledAt: at}}}); err != nil {
		return applied, false, err
	}
	return applied, true, c.Q.InsertAllowanceLog(ctx, gen.InsertAllowanceLogParams{MerchantID: c.MerchantID, ID: id, CustomerID: c.CustomerID, Type: "refill",
		SourceID: &sourceID, CreatedAt: c.Now, MeterKeys: []string{applied.Meter}, AllowanceKeys: []string{applied.Key}, Units: []int64{max(subSat(balance, s.Balance), 0)}})
}

// Use is synced usage of a meter admitted at an instant.
type Use struct {
	Meter string
	Units int64
	At    time.Time
}

// Take takes synced uses from the customer's allowances, in admission
// order: on each meter the one that applies, else the one its stored balance
// was last refilled by, which opens no window. A use counts in the window its
// admission falls in; one admitted before the balance's current window
// counts toward none.
// Usage within the sync lag may overrun a balance below zero. The caller
// holds the customer's lock; it returns the balances to save.
func (c Customer) Take(ctx context.Context, defs []Definition, uses []Use) ([]Saved, error) {
	c.Now = c.Now.UTC()
	stored, err := c.balances(ctx)
	if err != nil {
		return nil, err
	}
	c.Balances = stored
	if c, defs, err = c.Resolved(ctx, defs); err != nil {
		return nil, err
	}
	applying, held, err := c.Applying(ctx, defs)
	if err != nil {
		return nil, err
	}
	uses = slices.Clone(uses)
	slices.SortStableFunc(uses, func(a, b Use) int { return a.At.Compare(b.At) })
	state := maps.Clone(stored)
	taken := map[string]bool{}
	for _, u := range uses {
		def, ok := applying[u.Meter]
		if !ok || u.Units <= 0 {
			continue
		}
		at := u.At.UTC()
		if at.After(c.Now) {
			at = c.Now
		}
		if prior, ok := state[u.Meter]; ok && at.Before(prior.RefilledAt) {
			continue
		}
		reader := c
		reader.Now = at
		s, _, err := reader.settle(ctx, defs, def, state)
		if err != nil {
			return nil, err
		}
		if s.Window.Open && at.Before(s.Window.StartsAt) || !s.Window.Open && !held[u.Meter] {
			continue
		}
		s = s.Spent(def, u.Units, at)
		state[u.Meter] = Stored{Key: def.Key, Balance: s.Balance, Amount: def.Amount, RefilledAt: s.Window.StartsAt}
		taken[u.Meter] = true
	}
	var out []Saved
	for _, meter := range slices.Sorted(maps.Keys(taken)) {
		out = append(out, Saved{Customer: c.CustomerID, Meter: meter, Stored: state[meter]})
	}
	return out, nil
}

// ErrAdmissionUnavailable is an exact consumption the admission store could
// not decide: nothing was taken.
var ErrAdmissionUnavailable = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "the admission store is unavailable: nothing was taken")

// exhausted is the refusal of a line the units do not fit, with its reset.
func (c Customer) exhausted(ctx context.Context, h Holder, line Line) *billing.Refusal {
	def := line.Def
	resets := line.ResetsAt
	if def.Throttle() {
		if w, err := c.window(ctx, def); err == nil {
			claim := Claim{Key: def.Key, Meter: def.Meter, Unit: def.Unit, UsagePeriod: def.UsagePeriod, Window: w, Capacity: def.Amount, Overrun: def.Overrun}
			resets = h.ResetsAt(ctx, claim, Standing{Capacity: line.Capacity, Settled: line.Used, Held: line.Held})
		}
	}
	key := def.Key
	refusal := &billing.Refusal{DenyCode: billing.DenyAllowanceExhausted, Allowance: &key, ResetsAt: resets}
	if resets != nil {
		retry := max(int64(resets.Sub(c.Now)+time.Second-1)/int64(time.Second), 0)
		refusal.RetryAfterSeconds = &retry
	}
	return refusal
}

// holder is the customer's Holder.
func (c Customer) holder() Holder {
	return Holder{Q: c.Q, MerchantID: c.MerchantID, CustomerID: c.CustomerID, Now: c.Now, ExceptStream: c.ExceptStream,
		Spend: c.Spend, Admission: c.Admission, Holds: c.Holds}
}
