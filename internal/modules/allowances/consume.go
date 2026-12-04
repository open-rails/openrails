package allowances

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
)

// Every write of an allowance grant holds the customer's lock: Consume, a
// reversal and a staff refill under the service's, a fold under the fold
// job's. Intake writes none: synced usage is the event store's.

// LoadBalances reads customers' stored allowance grants, by customer and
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
		w := Window{StartsAt: r.WindowStartsAt.UTC(), Open: true}
		if r.WindowEndsAt != nil {
			end := r.WindowEndsAt.UTC()
			w.EndsAt, w.Open = &end, end.After(w.StartsAt)
		}
		out[r.CustomerID][r.MeterKey] = Stored{Key: r.AllowanceKey, Balance: r.Remaining, Amount: r.IssueAfterResetAmount, Window: w}
	}
	return out, nil
}

// Saved is an allowance grant to store.
type Saved struct {
	Customer uuid.UUID
	Meter    string
	Stored
}

// SaveBalances stores allowance grants in one statement. A window not open
// is stored ending where it starts.
func SaveBalances(ctx context.Context, q *gen.Queries, merchant uuid.UUID, saved []Saved) error {
	if len(saved) == 0 {
		return nil
	}
	p := gen.SaveAllowanceBalancesParams{MerchantID: merchant}
	for _, s := range saved {
		end := Epoch
		switch {
		case !s.Window.Open:
			end = s.Window.StartsAt
		case s.Window.EndsAt != nil:
			end = *s.Window.EndsAt
		}
		p.CustomerIds = append(p.CustomerIds, s.Customer)
		p.MeterKeys = append(p.MeterKeys, s.Meter)
		p.AllowanceKeys = append(p.AllowanceKeys, s.Key)
		p.Remainings = append(p.Remainings, s.Balance)
		p.IssueAfterResetAmounts = append(p.IssueAfterResetAmounts, s.Amount)
		p.WindowStartsAts = append(p.WindowStartsAts, s.Window.StartsAt)
		p.WindowEndsAts = append(p.WindowEndsAts, end)
	}
	return q.SaveAllowanceBalances(ctx, p)
}

// UsageStore reads the event store's allowance usage: eventstore.Store.
type UsageStore interface {
	AllowanceUsage(ctx context.Context, floors map[billing.CustomerID]time.Time) ([]eventstore.LimitRow, error)
}

// LoadUses reads the customers' unfolded allowance usage from store, by
// customer and meter, in one read: the rows of windows ending after the
// earliest of a customer's stored grants' windows when it has one on every
// meter of meters, else of every window the store still keeps (it keeps a
// window's rows eventstore.AllowanceRowsKept past its end). Settle drops what
// a grant has folded. A nil store has none.
func LoadUses(ctx context.Context, store UsageStore, stored map[uuid.UUID]map[string]Stored, customers []uuid.UUID, meters []string, now time.Time) (map[uuid.UUID]map[string][]Use, error) {
	out := make(map[uuid.UUID]map[string][]Use, len(customers))
	floors := make(map[billing.CustomerID]time.Time, len(customers))
	for _, c := range customers {
		out[c] = map[string][]Use{}
		floor := now.UTC().Add(-eventstore.AllowanceRowsKept)
		if have := stored[c]; len(meters) > 0 && !slices.ContainsFunc(meters, func(m string) bool { _, ok := have[m]; return !ok }) {
			floor = now.UTC()
			for _, s := range have {
				floor = minTime(floor, s.Window.StartsAt)
			}
		}
		floors[billing.CustomerID(c)] = floor
	}
	if store == nil || len(customers) == 0 || len(meters) == 0 {
		return out, nil
	}
	rows, err := store.AllowanceUsage(ctx, floors)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		meter, ok := strings.CutPrefix(r.Key, eventstore.AllowancePrefix)
		if m := out[r.CustomerID.UUID()]; ok && m != nil {
			m[meter] = append(m[meter], Use{Start: r.WindowStartsAt, Units: r.Units})
		}
	}
	return out, nil
}

// Stamp is the window usage admitted at Now counts toward def in.
func (c Customer) Stamp(ctx context.Context, defs []Definition, def Definition) (Window, error) {
	anchors, err := c.anchors(ctx, def, defs)
	if err != nil {
		return Window{}, err
	}
	return Stamp(def, anchors, c.Now)
}

// balances are the customer's stored allowance grants by meter.
func (c Customer) balances(ctx context.Context) (map[string]Stored, error) {
	if c.Balances != nil {
		return c.Balances, nil
	}
	all, err := LoadBalances(ctx, c.Q, c.MerchantID, []uuid.UUID{c.CustomerID})
	return all[c.CustomerID], err
}

// uses are the customer's unfolded allowance usage by meter: Uses, else read
// from Store.
func (c Customer) uses(ctx context.Context, defs []Definition, stored map[string]Stored) (map[string][]Use, error) {
	if c.Uses != nil {
		return c.Uses, nil
	}
	all, err := LoadUses(ctx, c.Store, map[uuid.UUID]map[string]Stored{c.CustomerID: stored}, []uuid.UUID{c.CustomerID}, BalancedMeters(defs), c.Now)
	return all[c.CustomerID], err
}

// BalancedMeters are the meters defs keep grants on.
func BalancedMeters(defs []Definition) []string {
	var out []string
	for _, d := range defs {
		if d.Balanced() && !slices.Contains(out, d.Meter) {
			out = append(out, d.Meter)
		}
	}
	return out
}

// loaded is c with its grants and their unfolded usage read once.
func (c Customer) loaded(ctx context.Context, defs []Definition) (Customer, error) {
	stored, err := c.balances(ctx)
	if err != nil {
		return c, err
	}
	uses, err := c.uses(ctx, defs, stored)
	if err != nil {
		return c, err
	}
	c.Balances, c.Uses = stored, uses
	return c, nil
}

// settle is where allowance def stands on its meter now; defs are every
// declared allowance, which name the one that issued the stored grant.
func (c Customer) settle(ctx context.Context, defs []Definition, def Definition, stored map[string]Stored, uses map[string][]Use) (Settled, Anchors, error) {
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
	s, err := Settle(def, prior, was, anchors, c.Now, from, uses[def.Meter])
	return s, anchors, err
}

// appliesFrom is when allowance def began to apply to the customer: its
// grant's start, or, when it replaced a stored grant's allowance the
// customer no longer holds, that grant's end if later. Nil when unknown.
func (c Customer) appliesFrom(ctx context.Context, defs []Definition, def Definition, prior *Stored) (*time.Time, error) {
	g, err := c.grants(ctx, defs)
	if err != nil {
		return nil, err
	}
	from := g.since[def.Key]
	if prior == nil || prior.Key == def.Key || g.held[prior.Key] {
		return from, nil
	}
	ends, err := c.Q.ListAllowanceGrantEnds(ctx, gen.ListAllowanceGrantEndsParams{MerchantID: c.MerchantID, CustomerID: c.CustomerID, At: c.Now})
	if err != nil {
		return nil, err
	}
	for _, e := range ends {
		if e.AllowanceKey == prior.Key && (from == nil || e.EndedAt.After(*from)) {
			end := e.EndedAt.UTC()
			from = &end
		}
	}
	return from, nil
}

// balanceLine is where the customer stands on allowance def: Capacity is
// the most a reset leaves it, Remaining its balance less what live streams
// hold of it.
func (c Customer) balanceLine(ctx context.Context, defs []Definition, def Definition, stored map[string]Stored) (Line, error) {
	uses, err := c.uses(ctx, defs, stored)
	if err != nil {
		return Line{}, err
	}
	s, anchors, err := c.settle(ctx, defs, def, stored, uses)
	if err != nil {
		return Line{}, err
	}
	most := def.Most()
	line := Line{Def: def, CustomerAllowance: billing.CustomerAllowance{CustomerID: billing.CustomerID(c.CustomerID), Allowance: def.Key, Meter: def.Meter, Unit: def.Unit,
		Capacity: most, Used: subSat(most, s.Balance), Held: c.Holds[def.Key]}}
	line.Remaining = subSat(s.Balance, line.Held)
	if !s.Window.Open || def.UsagePeriod.Kind == catalog.PeriodLifetime {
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
		if opened(def) {
			line.Next.EndsAt = ptr(start.Add(time.Duration(def.UsagePeriod.WindowSeconds) * time.Second))
		} else if w, err := clockWindow(def, anchors, *start); err != nil {
			return line, err
		} else if w != nil {
			line.Next.EndsAt = w.EndsAt
		}
	}
	return line, nil
}

// Folded is what a fold moved of one customer's grant on one meter.
type Folded struct {
	Customer   uuid.UUID
	Meter, Key string
	Units      int64
}

// folded is the fold of prior into s: what it moved of the grant (from its
// amount when never stored), or false when s moved nothing.
func folded(customer uuid.UUID, meter string, def Definition, prior *Stored, s Settled) (Folded, bool) {
	if !s.Moved {
		return Folded{}, false
	}
	was := def.Amount
	if prior != nil {
		was = prior.Balance
	}
	return Folded{Customer: customer, Meter: meter, Key: def.Key, Units: subSat(s.Start, was)}, true
}

// LogFolds records folds in one statement, each with its own id.
func LogFolds(ctx context.Context, q *gen.Queries, merchant uuid.UUID, at time.Time, folds []Folded) error {
	if len(folds) == 0 {
		return nil
	}
	p := gen.InsertAllowanceFoldsParams{MerchantID: merchant, CreatedAt: at}
	for _, f := range folds {
		p.Ids = append(p.Ids, uuid.Must(uuid.NewV7()))
		p.CustomerIds = append(p.CustomerIds, f.Customer)
		p.MeterKeys = append(p.MeterKeys, f.Meter)
		p.AllowanceKeys = append(p.AllowanceKeys, f.Key)
		p.Units = append(p.Units, f.Units)
	}
	return q.InsertAllowanceFolds(ctx, p)
}

// Fold burns the customer's closed windows into its grants: on each meter,
// the grant of the allowance that applies, folded through the window now
// falls in. The caller holds the customer's lock and stores what it
// answers. A grant no window of which closed is answered unchanged.
func (c Customer) Fold(ctx context.Context, defs []Definition) ([]Saved, []Folded, error) {
	c.Now = c.Now.UTC()
	c, err := c.loaded(ctx, defs)
	if err != nil {
		return nil, nil, err
	}
	if c, _, err = c.once(ctx, defs); err != nil {
		return nil, nil, err
	}
	applying, _, err := c.Applying(ctx, defs)
	if err != nil {
		return nil, nil, err
	}
	var saved []Saved
	var folds []Folded
	for _, meter := range slices.Sorted(maps.Keys(applying)) {
		def := applying[meter]
		s, _, err := c.settle(ctx, defs, def, c.Balances, c.Uses)
		if err != nil {
			return nil, nil, err
		}
		if !s.Moved {
			continue
		}
		var prior *Stored
		if p, ok := c.Balances[meter]; ok {
			prior = &p
		}
		saved = append(saved, Saved{Customer: c.CustomerID, Meter: meter, Stored: s.Fold(def)})
		if f, ok := folded(c.CustomerID, meter, def, prior, s); ok {
			folds = append(folds, f)
		}
	}
	return saved, folds, nil
}

// Consumed is what an exact consumption decided: the customer's lines on
// its meters after it, or as they refused it, and the refusal.
type Consumed struct {
	Lines   []billing.CustomerAllowance
	Refusal *billing.Refusal
}

// Consume takes units[meter] of each named meter from the customer's
// allowances and rate allowances exactly, all or none, logged under id and
// idempotencyKey. Each grant it takes from is first folded through now, its
// balance derived from the event store's usage. The caller holds the
// customer's lock. A customer holding no line on the meters is refused
// allowance_not_granted, a line its meter's units do not fit
// allowance_exhausted. A rate allowance counts in the admission store once
// the transaction commits; a reversal leaves its count to its window.
func (c Customer) Consume(ctx context.Context, defs []Definition, units map[string]int64, id uuid.UUID, idempotencyKey string) (Consumed, error) {
	c.Now = c.Now.UTC()
	var counting []Definition
	for _, def := range defs {
		if !def.Restriction() && units[def.Meter] > 0 {
			counting = append(counting, def)
		}
	}
	c, err := c.loaded(ctx, defs)
	if err != nil {
		return Consumed{}, err
	}
	stored := c.Balances
	if c, _, err = c.once(ctx, defs); err != nil {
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
	for _, line := range lines {
		def, want := line.Def, units[line.Def.Meter]
		if def.Balanced() {
			s, _, err := c.settle(ctx, defs, def, stored, c.Uses)
			if err != nil {
				return Consumed{}, err
			}
			settled[def.Meter] = s
		}
		// Remaining is what is left less what live streams hold.
		awp := def.Overrun == catalog.OverrunAdmitWhilePositive
		if awp && line.Remaining > 0 || !awp && line.Remaining >= want {
			continue
		}
		resets := line.ResetsAt
		if def.Throttle() {
			w, err := c.window(ctx, def)
			if err != nil {
				return Consumed{}, err
			}
			claim := Claim{Key: def.Key, Meter: def.Meter, Unit: def.Unit, UsagePeriod: def.UsagePeriod, Window: w, Capacity: def.Amount, Overrun: def.Overrun}
			resets = h.ResetsAt(ctx, claim, Standing{Capacity: line.Capacity, Settled: line.Used, Held: line.Held})
		}
		key := def.Key
		refusal := &billing.Refusal{DenyCode: billing.DenyAllowanceExhausted, Allowance: &key, ResetsAt: resets}
		if resets != nil {
			retry := max(int64(resets.Sub(c.Now)+time.Second-1)/int64(time.Second), 0)
			refusal.RetryAfterSeconds = &retry
		}
		return Consumed{Lines: customerAllowances(lines), Refusal: refusal}, nil
	}
	var saved []Saved
	var folds []Folded
	var counts []admissionstate.Count
	log := gen.InsertAllowanceLogParams{MerchantID: c.MerchantID, ID: id, CustomerID: c.CustomerID, Type: "consume", IdempotencyKey: &idempotencyKey, CreatedAt: c.Now}
	for _, line := range lines {
		def, n := line.Def, units[line.Def.Meter]
		if def.Throttle() {
			counts = admissionstate.AddCount(counts, admissionstate.Count{Throttle: Counter(def.Meter, def.UsagePeriod), Capacity: def.Amount, At: c.Now, Units: n})
			continue
		}
		var prior *Stored
		if p, ok := stored[def.Meter]; ok {
			prior = &p
		}
		if f, ok := folded(c.CustomerID, def.Meter, def, prior, settled[def.Meter]); ok && prior != nil {
			folds = append(folds, f)
		}
		s := settled[def.Meter].Spent(def, n, c.Now)
		saved = append(saved, Saved{Customer: c.CustomerID, Meter: def.Meter, Stored: s.Fold(def)})
		stored[def.Meter] = s.Fold(def)
		log.MeterKeys, log.AllowanceKeys, log.Units = append(log.MeterKeys, def.Meter), append(log.AllowanceKeys, def.Key), append(log.Units, -n)
	}
	if err := SaveBalances(ctx, c.Q, c.MerchantID, saved); err != nil {
		return Consumed{}, err
	}
	if err := LogFolds(ctx, c.Q, c.MerchantID, c.Now, folds); err != nil {
		return Consumed{}, err
	}
	if len(log.MeterKeys) > 0 {
		if err := c.Q.InsertAllowanceLog(ctx, log); err != nil {
			return Consumed{}, err
		}
	}
	if err := c.count(ctx, counts); err != nil {
		return Consumed{}, err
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
// meter's units return to the stored grant they were taken from while its
// window lasts, never past the most a reset leaves it, and none once it has
// reset since. It reads no usage, so it needs no event store: the bound
// counts only the stored grant, which is never less than the balance. The
// caller holds the customer's lock and has found no reversal yet.
func (c Customer) Reverse(ctx context.Context, defs []Definition, id uuid.UUID, taken []Taken) error {
	c.Now = c.Now.UTC()
	stored, err := c.balances(ctx)
	if err != nil {
		return err
	}
	c.Balances = stored
	if c, _, err = c.once(ctx, defs); err != nil {
		return err
	}
	applying, _, err := c.Applying(ctx, defs)
	if err != nil {
		return err
	}
	var saved []Saved
	log := gen.InsertAllowanceLogParams{MerchantID: c.MerchantID, ID: id, CustomerID: c.CustomerID, Type: "reversal", CreatedAt: c.Now}
	for _, t := range taken {
		prior, ok := stored[t.Meter]
		if !ok {
			continue
		}
		key, back := prior.Key, int64(0)
		def, applies := applying[t.Meter]
		if applies {
			key = def.Key
		}
		w := prior.Window
		lasts := w.Open && !c.Now.Before(w.StartsAt) && (w.EndsAt == nil || c.Now.Before(*w.EndsAt))
		if applies && lasts && !t.At.Before(w.StartsAt) {
			back = min(t.Units, max(subSat(def.Most(), prior.Balance), 0))
			prior.Balance = addSat(prior.Balance, back)
			saved = append(saved, Saved{Customer: c.CustomerID, Meter: t.Meter, Stored: prior})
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
// action under sourceID: without rollover to its amount, with rollover by
// one reset; a first-use or session window restarts now. The grant is
// folded first. The caller holds the customer's lock and has found no
// refill under sourceID. It answers the allowance that applies, which may be
// larger than def; ok is false when the customer holds none on the meter.
func (c Customer) Refill(ctx context.Context, defs []Definition, def Definition, id uuid.UUID, sourceID string) (applied Definition, ok bool, err error) {
	c.Now = c.Now.UTC()
	c, err = c.loaded(ctx, defs)
	if err != nil {
		return def, false, err
	}
	c, g, err := c.once(ctx, defs)
	if err != nil {
		return def, false, err
	}
	i := slices.IndexFunc(defs, func(d Definition) bool { return d.Balanced() && d.Meter == def.Meter && g.lines[d.Key] })
	if i < 0 {
		return def, false, nil
	}
	applied = defs[i]
	s, _, err := c.settle(ctx, defs, applied, c.Balances, c.Uses)
	if err != nil {
		return applied, false, err
	}
	balance := max(s.Balance, applied.Amount)
	if applied.Rollover {
		balance = applied.Terms().Refresh(s.Balance, 1)
	}
	window, used := s.Window, s.Used
	if opened(applied) {
		width := time.Duration(applied.UsagePeriod.WindowSeconds) * time.Second
		window, used = span(useBucket(applied, c.Now), width), 0
		for _, u := range c.Uses[applied.Meter] {
			if !u.Start.Before(window.StartsAt) {
				used = addSat(used, u.Units)
			}
		}
	}
	grant := Stored{Key: applied.Key, Balance: addSat(balance, used), Amount: applied.Amount, Window: window}
	if err := SaveBalances(ctx, c.Q, c.MerchantID, []Saved{{Customer: c.CustomerID, Meter: applied.Meter, Stored: grant}}); err != nil {
		return applied, false, err
	}
	return applied, true, c.Q.InsertAllowanceLog(ctx, gen.InsertAllowanceLogParams{MerchantID: c.MerchantID, ID: id, CustomerID: c.CustomerID, Type: "refill",
		SourceID: &sourceID, CreatedAt: c.Now, MeterKeys: []string{applied.Meter}, AllowanceKeys: []string{applied.Key}, Units: []int64{max(subSat(balance, s.Balance), 0)}})
}

// count adds counts to the customer's rate allowances once the transaction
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

// holder is the customer's Holder.
func (c Customer) holder() Holder {
	return Holder{Q: c.Q, MerchantID: c.MerchantID, CustomerID: c.CustomerID, Now: c.Now, ExceptStream: c.ExceptStream,
		Spend: c.Spend, Admission: c.Admission, Holds: c.Holds}
}
