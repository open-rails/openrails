package allowances

import (
	"context"
	"fmt"
	"maps"
	"net/http"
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
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Every write of an allowance grant holds the customer's lock: Consume, a
// reversal and a staff refill under the service's, a fold under the fold
// job's. Intake writes none: synced usage is the event store's.

// LoadBalances reads customers' stored allowance grants, by customer and
// allowance.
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
		out[r.CustomerID][r.AllowanceKey] = Stored{Key: r.AllowanceKey, Balance: r.Remaining, Window: w,
			Terms: Terms{Amount: r.Amount, MaxRollover: r.MaxRolloverAmount, MinRollover: r.MinRolloverAmount, PreserveOverage: r.PreserveOverageAtReset}}
	}
	return out, nil
}

// Saved is an allowance grant to store, with the first-use windows of a
// charge allowance it closed (Settled.Closed): where billing judges usage
// that reaches one after its fold.
type Saved struct {
	Customer uuid.UUID
	Meter    string
	Stored
	Closed []Window
}

// savedOf is s settled for def, to store.
func savedOf(customer uuid.UUID, def Definition, s Settled) Saved {
	out := Saved{Customer: customer, Meter: def.Meter, Stored: s.Fold(def)}
	if def.Charge() {
		out.Closed = s.Closed
	}
	return out
}

// SaveBalances stores allowance grants, and the windows they closed, in a
// statement each. A window not open is stored ending where it starts.
func SaveBalances(ctx context.Context, q *gen.Queries, merchant uuid.UUID, saved []Saved) error {
	if len(saved) == 0 {
		return nil
	}
	if err := saveClosed(ctx, q, merchant, saved); err != nil {
		return err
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
		p.Amounts = append(p.Amounts, s.Terms.Amount)
		p.MaxRolloverAmounts = append(p.MaxRolloverAmounts, s.Terms.MaxRollover)
		p.MinRolloverAmounts = append(p.MinRolloverAmounts, s.Terms.MinRollover)
		p.PreserveOverages = append(p.PreserveOverages, s.Terms.PreserveOverage)
		p.WindowStartsAts = append(p.WindowStartsAts, s.Window.StartsAt)
		p.WindowEndsAts = append(p.WindowEndsAts, end)
	}
	return q.SaveAllowanceBalances(ctx, p)
}

// saveClosed records the first-use windows of charge allowances that grants
// closed.
func saveClosed(ctx context.Context, q *gen.Queries, merchant uuid.UUID, saved []Saved) error {
	p := gen.SaveAllowanceWindowsParams{MerchantID: merchant}
	for _, s := range saved {
		for _, w := range s.Closed {
			if w.EndsAt == nil || !w.EndsAt.After(w.StartsAt) {
				continue
			}
			p.CustomerIds, p.AllowanceKeys = append(p.CustomerIds, s.Customer), append(p.AllowanceKeys, s.Key)
			p.StartsAts, p.EndsAts = append(p.StartsAts, w.StartsAt), append(p.EndsAts, *w.EndsAt)
		}
	}
	if len(p.CustomerIds) == 0 {
		return nil
	}
	return q.SaveAllowanceWindows(ctx, p)
}

// ClosedWindows are customers' first-use windows of charge allowances that
// folds closed and that end after since, by customer and allowance, by
// start.
func ClosedWindows(ctx context.Context, q *gen.Queries, merchant uuid.UUID, customers []uuid.UUID, since time.Time) (map[uuid.UUID]map[string][]Window, error) {
	out := make(map[uuid.UUID]map[string][]Window, len(customers))
	if len(customers) == 0 {
		return out, nil
	}
	rows, err := q.ListAllowanceWindows(ctx, gen.ListAllowanceWindowsParams{MerchantID: merchant, CustomerIds: customers, EndedAfter: since})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if out[r.CustomerID] == nil {
			out[r.CustomerID] = map[string][]Window{}
		}
		end := r.EndsAt.UTC()
		out[r.CustomerID][r.AllowanceKey] = append(out[r.CustomerID][r.AllowanceKey], Window{StartsAt: r.StartsAt.UTC(), EndsAt: &end, Open: true})
	}
	return out, nil
}

// UsageStore reads the event store's allowance usage: eventstore.Store.
type UsageStore interface {
	AllowanceUsage(ctx context.Context, floors map[billing.CustomerID]time.Time) ([]eventstore.LimitRow, error)
}

// LoadUses reads the customers' unfolded allowance usage from store, by
// customer and allowance, in one read: the rows of windows ending after the
// earliest of a customer's stored grants' windows when it has one for every
// allowance of keys, else of every window the store still keeps (it keeps a
// window's rows eventstore.AllowanceRowsKept past its end). Settle drops what
// a grant has folded. A nil store has none.
func LoadUses(ctx context.Context, store UsageStore, stored map[uuid.UUID]map[string]Stored, customers []uuid.UUID, keys []string, now time.Time) (map[uuid.UUID]map[string][]Use, error) {
	out := make(map[uuid.UUID]map[string][]Use, len(customers))
	floors := make(map[billing.CustomerID]time.Time, len(customers))
	for _, c := range customers {
		out[c] = map[string][]Use{}
		floor := now.UTC().Add(-eventstore.AllowanceRowsKept)
		if have := stored[c]; len(keys) > 0 && !slices.ContainsFunc(keys, func(k string) bool { _, ok := have[k]; return !ok }) {
			floor = now.UTC()
			for _, s := range have {
				floor = minTime(floor, s.Window.StartsAt)
			}
		}
		floors[billing.CustomerID(c)] = floor
	}
	if store == nil || len(customers) == 0 || len(keys) == 0 {
		return out, nil
	}
	rows, err := store.AllowanceUsage(ctx, floors)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		key, ok := strings.CutPrefix(r.Key, eventstore.AllowancePrefix)
		if m := out[r.CustomerID.UUID()]; ok && m != nil {
			m[key] = append(m[key], Use{Start: r.WindowStartsAt, Units: r.Units})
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

// balances are the customer's stored allowance grants by allowance.
func (c Customer) balances(ctx context.Context) (map[string]Stored, error) {
	if c.Balances != nil {
		return c.Balances, nil
	}
	all, err := LoadBalances(ctx, c.Q, c.MerchantID, []uuid.UUID{c.CustomerID})
	return all[c.CustomerID], err
}

// uses are the customer's unfolded allowance usage by allowance: Uses, else
// read from Store.
func (c Customer) uses(ctx context.Context, defs []Definition, stored map[string]Stored) (map[string][]Use, error) {
	if c.Uses != nil {
		return c.Uses, nil
	}
	all, err := LoadUses(ctx, c.Store, map[uuid.UUID]map[string]Stored{c.CustomerID: stored}, []uuid.UUID{c.CustomerID}, BalancedKeys(defs), c.Now)
	return all[c.CustomerID], err
}

// BalancedKeys are the allowances among defs kept as grants.
func BalancedKeys(defs []Definition) []string {
	var out []string
	for _, d := range defs {
		if d.Balanced() {
			out = append(out, d.Key)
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

// settle is where allowance def, at the amount its levels give the
// customer, stands now.
func (c Customer) settle(ctx context.Context, defs []Definition, def Definition, stored map[string]Stored, uses map[string][]Use) (Settled, Anchors, error) {
	anchors, err := c.anchors(ctx, def, defs)
	if err != nil {
		return Settled{}, anchors, err
	}
	var prior *Stored
	if s, ok := stored[def.Key]; ok {
		prior = &s
	}
	s, err := Settle(def, prior, anchors, c.Now, uses[def.Key])
	return s, anchors, err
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
			line.Next.EndsAt = ptr(start.Add(def.width()))
		} else if w, err := clockWindow(def, anchors, *start); err != nil {
			return line, err
		} else if w != nil {
			line.Next.EndsAt = w.EndsAt
		}
	}
	return line, nil
}

// chargeLine is where the customer stands on a charge allowance, as
// billing's walk stands for a use now (s): Capacity is the most it gives in
// now's bucket, Used the meter's usage of the window a use now counts in,
// Remaining what it still includes less what live streams hold. A first-use
// window none is open has no window: the next use opens it.
func (c Customer) chargeLine(ctx context.Context, defs []Definition, def Definition, s ChargeStanding) (Line, error) {
	line := Line{Def: def, CustomerAllowance: billing.CustomerAllowance{CustomerID: billing.CustomerID(c.CustomerID), Allowance: def.Key, Meter: def.Meter, Unit: def.Unit,
		Capacity: s.Amount, Used: s.Used, Held: c.Holds[def.Key]}}
	if s.Allowance == "" {
		line.Capacity = def.Amount
	}
	line.Remaining = subSat(subSat(line.Capacity, line.Used), line.Held)
	if s.Window == nil || s.Window.EndsAt == nil {
		return line, nil
	}
	line.WindowStartsAt, line.WindowEndsAt, line.ResetsAt = ptr(s.Window.StartsAt), s.Window.EndsAt, s.Window.EndsAt
	line.Next = &billing.ViewWindow{Remaining: def.Amount}
	if FirstUse(def.UsagePeriod) {
		return line, nil
	}
	anchors, err := c.anchors(ctx, def, defs)
	if err != nil {
		return line, err
	}
	next, err := clockWindow(def, anchors, *s.Window.EndsAt)
	if err != nil || next == nil {
		return line, err
	}
	line.Next.StartsAt, line.Next.EndsAt = s.Window.EndsAt, next.EndsAt
	return line, nil
}

// Folded is what a fold moved of one customer's grant of one allowance.
type Folded struct {
	Customer   uuid.UUID
	Meter, Key string
	Units      int64
}

// folded is the fold of prior into s: what it moved of the grant (from its
// amount when never stored), or false when s moved nothing.
func folded(customer uuid.UUID, def Definition, prior *Stored, s Settled) (Folded, bool) {
	if !s.Moved {
		return Folded{}, false
	}
	was := def.Amount
	if prior != nil {
		was = prior.Balance
	}
	return Folded{Customer: customer, Meter: def.Meter, Key: def.Key, Units: subSat(s.Start, was)}, true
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

// Fold burns the customer's closed windows into its grants: each balance
// allowance it holds or has a grant of, folded through the window now falls
// in. The caller holds the customer's lock and stores what it answers. A
// grant no window of which closed is answered unchanged.
func (c Customer) Fold(ctx context.Context, defs []Definition) ([]Saved, []Folded, error) {
	c.Now = c.Now.UTC()
	c, err := c.loaded(ctx, defs)
	if err != nil {
		return nil, nil, err
	}
	applying, _, err := c.Applying(ctx, defs)
	if err != nil {
		return nil, nil, err
	}
	var saved []Saved
	var folds []Folded
	for _, key := range slices.Sorted(maps.Keys(applying)) {
		def := applying[key]
		s, _, err := c.settle(ctx, defs, def, c.Balances, c.Uses)
		if err != nil {
			return nil, nil, err
		}
		if !s.Moved {
			continue
		}
		var prior *Stored
		if p, ok := c.Balances[key]; ok {
			prior = &p
		}
		saved = append(saved, savedOf(c.CustomerID, def, s))
		if f, ok := folded(c.CustomerID, def, prior, s); ok {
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
// allowances exactly, all or none, logged under id and idempotencyKey. Each
// grant it takes from is first folded through now, its balance derived from
// the event store's usage. The caller holds the customer's lock. No line on
// the meters, or one whose amount is 0 for the customer, is refused
// allowance_not_granted; a line its meter's units do not fit
// allowance_exhausted. A charge allowance refuses neither: what does not fit
// it continues, its balance below zero. Counters decide in the admission
// store, in one step that takes from every counter or none less live holds,
// recorded under id, before the transaction commits; a rollback gives the
// take back, and a store that cannot answer refuses
// (ErrAdmissionUnavailable). Every grant taken from, and every meter only
// counters count, is logged.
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
		if def.Amount == 0 && !def.Charge() {
			// An allowance that gives the customer none refuses what it counts.
			key := def.Key
			return Consumed{Lines: customerAllowances(lines), Refusal: &billing.Refusal{DenyCode: billing.DenyAllowanceNotGranted, Allowance: &key}}, nil
		}
		if def.Balanced() {
			s, _, err := c.settle(ctx, defs, def, stored, c.Uses)
			if err != nil {
				return Consumed{}, err
			}
			settled[def.Key] = s
		}
		if def.Charge() {
			continue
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
	var saved []Saved
	var folds []Folded
	log := gen.InsertAllowanceLogParams{MerchantID: c.MerchantID, ID: id, CustomerID: c.CustomerID, Type: "consume", IdempotencyKey: &idempotencyKey, CreatedAt: c.Now}
	// One log row per grant, and one per meter only counters count: a
	// replay, a read and a reversal find counters' takes by it too.
	balancedMeter := map[string]bool{}
	for _, line := range lines {
		if line.Def.Balanced() {
			balancedMeter[line.Def.Meter] = true
		}
	}
	countedMeter := map[string]bool{}
	for _, line := range lines {
		def, n := line.Def, units[line.Def.Meter]
		if def.Throttle() {
			if !balancedMeter[def.Meter] && !countedMeter[def.Meter] {
				countedMeter[def.Meter] = true
				log.MeterKeys, log.AllowanceKeys, log.Units = append(log.MeterKeys, def.Meter), append(log.AllowanceKeys, def.Key), append(log.Units, -n)
			}
			continue
		}
		var prior *Stored
		if p, ok := stored[def.Key]; ok {
			prior = &p
		}
		if f, ok := folded(c.CustomerID, def, prior, settled[def.Key]); ok && prior != nil {
			folds = append(folds, f)
		}
		s := settled[def.Key].Spent(def, n, c.Now)
		saved = append(saved, savedOf(c.CustomerID, def, s))
		stored[def.Key] = s.Fold(def)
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

// Taken is one consumption row: units taken of an allowance's meter at an
// instant.
type Taken struct {
	Key   string
	Meter string
	Units int64
	At    time.Time
}

// Reverse gives back a consumption's units, logged under its id: each
// allowance's units return to the stored grant they were taken from while
// its window lasts, never past the most a reset leaves it, and none once it
// has reset since; and to each fixed-window counter the take recorded while
// that window lasts, once the reversal commits. A grant's give-back reads no
// usage: the bound counts only the stored grant, which is never less than
// the balance. The caller holds the customer's lock and has found no
// reversal yet.
func (c Customer) Reverse(ctx context.Context, defs []Definition, id uuid.UUID, taken []Taken) error {
	c.Now = c.Now.UTC()
	stored, err := c.balances(ctx)
	if err != nil {
		return err
	}
	c.Balances = stored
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
		back := int64(0)
		if prior, ok := stored[t.Key]; ok {
			w := prior.Window
			lasts := w.Open && !c.Now.Before(w.StartsAt) && (w.EndsAt == nil || c.Now.Before(*w.EndsAt))
			if def, applies := applying[t.Key]; applies && lasts && !t.At.Before(w.StartsAt) {
				back = min(t.Units, max(subSat(def.Most(), prior.Balance), 0))
				prior.Balance = addSat(prior.Balance, back)
				saved = append(saved, Saved{Customer: c.CustomerID, Meter: t.Meter, Stored: prior})
			}
		} else if slices.ContainsFunc(defs, func(d Definition) bool { return d.Throttle() && d.Meter == t.Meter }) {
			if released[t.Meter] {
				back = t.Units
			}
		} else {
			continue
		}
		log.MeterKeys, log.AllowanceKeys, log.Units = append(log.MeterKeys, t.Meter), append(log.AllowanceKeys, t.Key), append(log.Units, back)
	}
	if err := SaveBalances(ctx, c.Q, c.MerchantID, saved); err != nil {
		return err
	}
	if len(log.MeterKeys) == 0 {
		return nil
	}
	return c.Q.InsertAllowanceLog(ctx, log)
}

// Refill refills the customer's allowance def now, as a staff action under
// sourceID, after folding it: without rollover to its amount, with rollover
// by one reset; a first-use window restarts now. The caller holds the
// customer's lock and has found no refill under sourceID. It answers def at
// the amount its levels give the customer; ok is false when they give none.
func (c Customer) Refill(ctx context.Context, defs []Definition, def Definition, id uuid.UUID, sourceID string) (applied Definition, ok bool, err error) {
	c.Now = c.Now.UTC()
	c, err = c.loaded(ctx, defs)
	if err != nil {
		return def, false, err
	}
	c, defs, err = c.Resolved(ctx, defs)
	if err != nil {
		return def, false, err
	}
	g, err := c.grants(ctx, defs)
	if err != nil {
		return def, false, err
	}
	i := slices.IndexFunc(defs, func(d Definition) bool { return d.Key == def.Key && d.Balanced() && g.lines[d.Key] && d.Amount > 0 })
	if i < 0 {
		return def, false, nil
	}
	applied = defs[i]
	s, _, err := c.settle(ctx, defs, applied, c.Balances, c.Uses)
	if err != nil {
		return applied, false, err
	}
	balance := max(s.Balance, applied.Amount)
	if applied.MaxRolloverAmount > 0 {
		balance = applied.refilled(s.Balance, 1)
	}
	window, used := s.Window, s.Used
	if FirstUse(applied.UsagePeriod) {
		window, used = span(useBucket(applied, c.Now), applied.width()), 0
		for _, u := range c.Uses[applied.Key] {
			if !u.Start.Before(window.StartsAt) {
				used = addSat(used, u.Units)
			}
		}
	}
	grant := Stored{Key: applied.Key, Balance: addSat(balance, used), Terms: applied.Terms(), Window: window}
	if err := SaveBalances(ctx, c.Q, c.MerchantID, []Saved{{Customer: c.CustomerID, Meter: applied.Meter, Stored: grant}}); err != nil {
		return applied, false, err
	}
	return applied, true, c.Q.InsertAllowanceLog(ctx, gen.InsertAllowanceLogParams{MerchantID: c.MerchantID, ID: id, CustomerID: c.CustomerID, Type: "refill",
		SourceID: &sourceID, CreatedAt: c.Now, MeterKeys: []string{applied.Meter}, AllowanceKeys: []string{applied.Key}, Units: []int64{max(subSat(balance, s.Balance), 0)}})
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
