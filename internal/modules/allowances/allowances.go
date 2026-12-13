// Package allowances is the metered-entitlement model: declared allowances,
// the amount each gives a customer (its base, or the last level the
// customer qualifies for), and where it stands on each. An allowance on a
// named meter is a balance that refills (balance.go), unless it is a
// counter: a rolling or rate period, or a fixed window of a day or less,
// counted in the admission store. Every fixed window is the customer's own
// (phase.go). A rated-spend allowance caps what usage
// cost in its window, priced from history when read. A credit allowance (a
// declared unit's amount, no meter) is declared here and issued by wallets.
package allowances

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/metering"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Level raises an allowance's amount for a customer holding Entitlement:
// amounts in native units, rollover amounts nil to keep the base's.
type Level = metering.Level

// Definition is a declared allowance as stored, or as resolved for one
// customer: Amount and the rollover amounts its winning level's.
type Definition = metering.Definition

// Never reports a usage period that never resets.
func Never(p catalog.UsagePeriod) bool { return metering.Never(p) }

// MeterUnit is the unit a meter allowance's lines and holds name: its
// meter's key in lower case, anything but letters, digits and _ as _,
// starting with a letter, at most 64 bytes.
func MeterUnit(meter string) string { return metering.MeterUnit(meter) }

// Row is a stored allowance's columns.
type Row struct {
	Key                    string
	MeterKey               string
	Currency               *string
	Amount                 int64
	Levels                 []byte
	UsagePeriodInterval    *string
	UsagePeriodKind        *string
	Overage                string
	Overrun                string
	MaxRolloverAmount      int64
	MinRolloverAmount      int64
	PreserveOverageAtReset bool
	Revision               int64
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// Decode reads a stored allowance.
func (r Row) Decode() (Definition, error) {
	d := Definition{Key: r.Key, Meter: r.MeterKey, Amount: r.Amount, Overage: catalog.Overage(r.Overage), Overrun: catalog.Overrun(r.Overrun),
		MaxRolloverAmount: r.MaxRolloverAmount, MinRolloverAmount: r.MinRolloverAmount, PreserveOverageAtReset: r.PreserveOverageAtReset,
		Revision: r.Revision, CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC()}
	if r.Currency != nil {
		d.Currency = *r.Currency
	}
	d.Unit = cmp.Or(d.Currency, MeterUnit(d.Meter))
	if r.UsagePeriodInterval != nil {
		d.UsagePeriod.Interval = *r.UsagePeriodInterval
	}
	if r.UsagePeriodKind != nil {
		d.UsagePeriod.Kind = catalog.UsagePeriodKind(*r.UsagePeriodKind)
	}
	if err := json.Unmarshal(r.Levels, &d.Levels); err != nil {
		return d, fmt.Errorf("decode allowance %q levels: %w", r.Key, err)
	}
	return d, nil
}

// ErrNotFound is an allowance the catalog does not declare.
var ErrNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "the catalog declares no such allowance").WithParam("allowance")

func notFound(key string) error {
	return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, fmt.Sprintf("the catalog declares no allowance %q", key)).WithParam("allowance")
}

// Definitions are the merchant's declared allowances, by key.
func Definitions(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) ([]Definition, error) {
	rows, err := q.ListCatalogAllowances(ctx, merchantID)
	if err != nil {
		return nil, err
	}
	out := make([]Definition, 0, len(rows))
	for _, r := range rows {
		d, err := Row(r).Decode()
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// Get is one declared allowance, or ErrNotFound.
func Get(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, key string) (Definition, error) {
	row, err := q.GetCatalogAllowance(ctx, gen.GetCatalogAllowanceParams{MerchantID: merchantID, AllowanceKey: key})
	if errors.Is(err, pgx.ErrNoRows) {
		return Definition{}, notFound(key)
	}
	if err != nil {
		return Definition{}, err
	}
	return Row(row).Decode()
}

// PeriodFunc is a customer's pricing period for a unit (a currency, or a
// named unit's merchant boundary) at an instant.
type PeriodFunc func(ctx context.Context, unit string, at time.Time) (start, end time.Time, err error)

// Customer reads and moves one customer's allowances: its allowance balances in
// PostgreSQL, its counters and its streams' holds in the admission store
// (Holds, when set, already read), and its rated spend priced by Spend.
// ExceptStream leaves one stream's holds out of what it reads as held.
type Customer struct {
	Q            *gen.Queries
	MerchantID   uuid.UUID
	CustomerID   uuid.UUID
	Period       PeriodFunc
	Now          time.Time
	ExceptStream *uuid.UUID
	// Spend prices a rated-spend allowance's usage (Holder.Spend).
	Spend SpendFunc
	// Admission counts throttles and keeps synced holds (Holder.Admission).
	Admission *admissionstate.Store
	// Holds are the synced holds by allowance, when already read.
	Holds map[string]int64
	// Levels are pre-read throttle levels by counter and capacity, when already read.
	Levels map[LevelKey]admissionstate.Level
	// Entitled is what the customer's levels read, when already read
	// (LoadEntitled).
	Entitled *Entitled
	// DunningPolicy controls subscription and grace derivation on read.
	DunningPolicy AccessPolicy
	// MerchantLimits are the merchant's limits (LimitDefinition), which
	// List reads beside the catalog's allowances.
	MerchantLimits []Definition
	// OwnLimits are the customer's own amounts on the merchant's limits,
	// when already read (LoadOwnLimits).
	OwnLimits map[string]int64
	// granted are the grants an operation read once for its reads.
	granted *grants
	// Balances are the customer's stored allowance grants by meter, when
	// already read.
	Balances map[string]Stored
	// Uses are the event store's usage their grants have not folded, by
	// meter, when already read (LoadUses); else Store reads it, and a nil
	// Store has none.
	Uses  map[string][]Use
	Store UsageStore
	// Charges reads where its allowances with overage charge stand now, by
	// key: billing's walk of their meters (ledger.Service.ChargeStandings).
	// Their lines are read from it alone.
	Charges func(ctx context.Context) (map[string]ChargeStanding, error)
	// Units formats merchant-defined unit amounts at their declared scale.
	Units currency.Registry
}

// Entitled is what a customer's levels read: the boolean entitlements the
// allowances' levels name that it holds now, and when its record began
// (nil: it has none).
type Entitled struct {
	Entitlements map[string]bool
	Since        *time.Time
}

// AccessPolicy controls whether subscription access suspends during dunning
// or held engine renewals when deriving entitlements on read.
type AccessPolicy struct {
	SuspendDuringDunning bool
	SuspendWhenHeld      bool
}

// LoadEntitled reads, in one statement, what customers' levels read at at.
func LoadEntitled(ctx context.Context, q *gen.Queries, merchant uuid.UUID, at time.Time, customers []uuid.UUID, policies ...AccessPolicy) (map[uuid.UUID]Entitled, error) {
	out := make(map[uuid.UUID]Entitled, len(customers))
	for _, c := range customers {
		out[c] = Entitled{Entitlements: map[string]bool{}}
	}
	if len(customers) == 0 {
		return out, nil
	}
	var policy AccessPolicy
	if len(policies) > 0 {
		policy = policies[0]
	}
	rows, err := q.ListCustomersLevelEntitlements(ctx, gen.ListCustomersLevelEntitlementsParams{
		MerchantID:           merchant,
		CustomerIds:          customers,
		At:                   at,
		SuspendDuringDunning: policy.SuspendDuringDunning,
		SuspendWhenHeld:      policy.SuspendWhenHeld,
	})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		e := out[r.CustomerID]
		switch {
		case r.Entitlement != "":
			e.Entitlements[r.Entitlement] = true
		case r.Since.After(Epoch):
			since := r.Since.UTC()
			e.Since = &since
		}
		out[r.CustomerID] = e
	}
	return out, nil
}

// grants is what the customer gets: each allowance at the amount its levels
// give it (resolved), since when (nil: unknown), and its lines: every
// allowance on a meter or rated spend, one whose amount is 0 refusing all
// usage it counts. Credit allowances are no lines: wallets issue them.
type grants struct {
	held, lines map[string]bool
	since       map[string]*time.Time
	resolved    map[string]Definition
}

// grants reads the amount each of defs gives the customer now.
func (c Customer) grants(ctx context.Context, defs []Definition) (grants, error) {
	if c.granted != nil {
		return *c.granted, nil
	}
	out := grants{held: map[string]bool{}, lines: map[string]bool{}, since: map[string]*time.Time{}, resolved: map[string]Definition{}}
	if len(defs) == 0 {
		return out, nil
	}
	e := c.Entitled
	if e == nil {
		all, err := LoadEntitled(ctx, c.Q, c.MerchantID, c.Now, []uuid.UUID{c.CustomerID}, c.DunningPolicy)
		if err != nil {
			return out, err
		}
		read := all[c.CustomerID]
		e = &read
	}
	own := c.OwnLimits
	if own == nil && slices.ContainsFunc(defs, func(d Definition) bool { _, ok := d.MerchantLimit(); return ok }) {
		all, err := LoadOwnLimits(ctx, c.Q, c.MerchantID, []uuid.UUID{c.CustomerID})
		if err != nil {
			return out, err
		}
		own = all[c.CustomerID]
	}
	for _, def := range defs {
		r := c.resolve(def, *e)
		if key, ok := def.MerchantLimit(); ok {
			if amount, set := own[key]; set {
				r.Amount = amount
			}
		}
		out.resolved[def.Key] = r
		if e.Since != nil {
			since := *e.Since
			if def.CreatedAt.After(since) {
				since = def.CreatedAt
			}
			out.since[def.Key] = &since
		}
		if !def.Credit() {
			out.held[def.Key], out.lines[def.Key] = true, true
		}
	}
	return out, nil
}

// resolveDefinition is def at the amount its levels and ownLimits give the
// customer: the last level it qualifies for, else the base, overridden by the
// customer's own limit amount when set.
func resolveDefinition(def Definition, e Entitled, ownLimits map[string]int64) Definition {
	out := def
	for _, lv := range def.Levels {
		if lv.Entitlement == "" || !e.Entitlements[lv.Entitlement] {
			continue
		}
		out.Amount, out.MaxRolloverAmount, out.MinRolloverAmount = lv.Amount, def.MaxRolloverAmount, def.MinRolloverAmount
		if lv.MaxRolloverAmount != nil {
			out.MaxRolloverAmount = *lv.MaxRolloverAmount
		}
		if lv.MinRolloverAmount != nil {
			out.MinRolloverAmount = *lv.MinRolloverAmount
		}
	}
	if key, ok := def.MerchantLimit(); ok {
		if amount, set := ownLimits[key]; set {
			out.Amount = amount
		}
	}
	return out
}

// ResolveThrottles returns the distinct (throttle, capacity) pairs that
// customer's throttle allowances among defs read at their resolved amounts.
func ResolveThrottles(defs []Definition, customer uuid.UUID, e Entitled, ownLimits map[string]int64) ([]admissionstate.Throttle, []int64) {
	var throttles []admissionstate.Throttle
	var caps []int64
	seen := map[LevelKey]bool{}
	for _, def := range defs {
		if !def.Throttle() {
			continue
		}
		r := resolveDefinition(def, e, ownLimits)
		k := LevelKey{Throttle: Counter(r.Meter, r.UsagePeriod, customer), Capacity: r.Amount}
		if seen[k] {
			continue
		}
		seen[k] = true
		throttles = append(throttles, k.Throttle)
		caps = append(caps, k.Capacity)
	}
	return throttles, caps
}

// resolve is def at the amount its levels give the customer: the last level
// it qualifies for, else the base. Levels never add up.
func (c Customer) resolve(def Definition, e Entitled) Definition {
	return resolveDefinition(def, e, nil)
}

// once is c with its grants among defs read, for the reads of one
// operation.
func (c Customer) once(ctx context.Context, defs []Definition) (Customer, grants, error) {
	g, err := c.grants(ctx, defs)
	if err == nil {
		c.granted = &g
	}
	return c, g, err
}

// Resolved is c with its grants read once, and defs at the amounts their
// levels give it.
func (c Customer) Resolved(ctx context.Context, defs []Definition) (Customer, []Definition, error) {
	c, g, err := c.once(ctx, defs)
	if err != nil {
		return c, nil, err
	}
	out := make([]Definition, len(defs))
	for i, d := range defs {
		out[i] = d
		if r, ok := g.resolved[d.Key]; ok {
			out[i] = r
		}
	}
	return c, out, nil
}

// Held are the allowances whose amount for the customer is not 0.
func (c Customer) Held(ctx context.Context, defs []Definition) (map[string]bool, error) {
	g, err := c.grants(ctx, defs)
	return g.held, err
}

// LineKeys are the keys of the customer's lines among defs: the allowances
// that bind it now.
func (c Customer) LineKeys(ctx context.Context, defs []Definition) (map[string]bool, error) {
	g, err := c.grants(ctx, defs)
	return g.lines, err
}

// Amounts are what each of defs gives the customer now.
func (c Customer) Amounts(ctx context.Context, defs []Definition) (map[string]int64, error) {
	g, err := c.grants(ctx, defs)
	out := make(map[string]int64, len(g.resolved))
	for k, d := range g.resolved {
		out[k] = d.Amount
	}
	return out, err
}

// Applying are the balance allowances among defs the customer holds, by key,
// at the amount their levels give it, and which it holds (an amount not 0);
// one it no longer holds still applies to its stored grant, for reversals
// and folds.
func (c Customer) Applying(ctx context.Context, defs []Definition) (applying map[string]Definition, held map[string]bool, err error) {
	c, defs, err = c.Resolved(ctx, defs)
	if err != nil {
		return nil, nil, err
	}
	g, err := c.grants(ctx, defs)
	if err != nil {
		return nil, nil, err
	}
	applying, held = map[string]Definition{}, map[string]bool{}
	for _, def := range defs {
		if def.Balanced() && g.lines[def.Key] {
			applying[def.Key], held[def.Key] = def, true
		}
	}
	stored, err := c.balances(ctx)
	if err != nil {
		return nil, nil, err
	}
	for key := range stored {
		if _, ok := applying[key]; ok {
			continue
		}
		if i := slices.IndexFunc(defs, func(d Definition) bool { return d.Key == key && d.Balanced() }); i >= 0 {
			applying[key] = defs[i]
		}
	}
	return applying, held, nil
}

// NextWindow is an allowance's next window and its native remaining units.
type NextWindow struct {
	StartsAt  *time.Time
	EndsAt    *time.Time
	Remaining int64
}

// View is the next window on the wire, at unit's scale in reg.
func (w *NextWindow) View(reg currency.Registry, unit string) (*billing.ViewWindow, error) {
	if w == nil {
		return nil, nil
	}
	remaining, err := moneyutil.FormatLineWire(reg, w.Remaining, unit)
	return &billing.ViewWindow{StartsAt: w.StartsAt, EndsAt: w.EndsAt, Remaining: remaining}, err
}

// Line is where the customer stands on one allowance in internal native units,
// with what a gate needs to carry it forward: the usage period, overrun, the
// window's end and the window after it.
type Line struct {
	Def            Definition
	CustomerID     billing.CustomerID
	Allowance      string
	Meter          string
	Unit           string
	Capacity       int64
	Used           int64
	Held           int64
	Remaining      int64
	WindowStartsAt *time.Time
	WindowEndsAt   *time.Time
	ResetsAt       *time.Time
	// Next is the window after WindowEndsAt; nil when there is none a gate
	// switches to.
	Next *NextWindow
}

// View is the line on the wire, its amounts at its unit's scale in reg.
func (l Line) View(reg currency.Registry) (billing.CustomerAllowance, error) {
	w := moneyutil.Wire{Reg: reg}
	out := billing.CustomerAllowance{
		CustomerID:     l.CustomerID,
		Allowance:      l.Allowance,
		Meter:          l.Meter,
		Unit:           l.Unit,
		Capacity:       w.Line(l.Capacity, l.Unit),
		Used:           w.Line(l.Used, l.Unit),
		Held:           w.Line(l.Held, l.Unit),
		Remaining:      w.Line(l.Remaining, l.Unit),
		WindowStartsAt: l.WindowStartsAt,
		ResetsAt:       l.ResetsAt,
	}
	return out, w.Err
}

// List is the customer's standing on each of its lines, by key.
func (c Customer) List(ctx context.Context) ([]billing.CustomerAllowance, error) {
	defs, err := Definitions(ctx, c.Q, c.MerchantID)
	if err != nil {
		return nil, err
	}
	return c.Lines(ctx, slices.Concat(defs, c.MerchantLimits))
}

// Lines is the customer's standing on each of its lines among defs.
func (c Customer) Lines(ctx context.Context, defs []Definition) ([]billing.CustomerAllowance, error) {
	lines, err := c.Standings(ctx, defs)
	if err != nil {
		return nil, err
	}
	return customerAllowances(c.Units, lines)
}

// Standings is the customer's standing on each of its lines among defs, by
// key, at the amounts their levels give it.
func (c Customer) Standings(ctx context.Context, defs []Definition) ([]Line, error) {
	c, resolved, err := c.Resolved(ctx, defs)
	if err != nil {
		return nil, err
	}
	g, err := c.grants(ctx, defs)
	if err != nil {
		return nil, err
	}
	var lines []Definition
	for _, def := range resolved {
		if g.lines[def.Key] {
			lines = append(lines, def)
		}
	}
	return c.read(ctx, resolved, lines)
}

// One is the customer's standing on one allowance, at the amount its levels
// give it (0 when none).
func (c Customer) One(ctx context.Context, def Definition) (billing.CustomerAllowance, error) {
	defs, err := Definitions(ctx, c.Q, c.MerchantID)
	if err != nil {
		return billing.CustomerAllowance{}, err
	}
	c, defs, err = c.Resolved(ctx, defs)
	if err != nil {
		return billing.CustomerAllowance{}, err
	}
	if i := slices.IndexFunc(defs, func(d Definition) bool { return d.Key == def.Key }); i >= 0 {
		def = defs[i]
	}
	out, err := c.read(ctx, defs, []Definition{def})
	if err != nil {
		return billing.CustomerAllowance{}, err
	}
	return out[0].View(c.Units)
}

// read is the customer's standing on lines; defs are every declared allowance.
func (c Customer) read(ctx context.Context, defs, lines []Definition) ([]Line, error) {
	c.Now = c.Now.UTC()
	if c.Admission != nil {
		var throttles []admissionstate.Throttle
		var caps []int64
		seen := map[LevelKey]bool{}
		for _, def := range lines {
			if !def.Throttle() {
				continue
			}
			k := LevelKey{Throttle: Counter(def.Meter, def.UsagePeriod, c.CustomerID), Capacity: def.Amount}
			if _, ok := c.Levels[k]; ok || seen[k] {
				continue
			}
			seen[k] = true
			throttles = append(throttles, k.Throttle)
			caps = append(caps, k.Capacity)
		}
		if c.Holds == nil || len(throttles) > 0 {
			reads, err := c.Admission.Read(ctx, c.Now, []admissionstate.ReadRequest{{
				Merchant:   c.MerchantID,
				Customer:   c.CustomerID,
				Except:     c.holder().except(),
				SkipHolds:  c.Holds != nil,
				Throttles:  throttles,
				Capacities: caps,
			}})
			if err != nil {
				return nil, err
			}
			if c.Holds == nil {
				c.Holds = HoldsByAllowance(reads[0])
			}
			if len(throttles) > 0 {
				merged := make(map[LevelKey]admissionstate.Level, len(c.Levels)+len(throttles))
				for k, v := range c.Levels {
					merged[k] = v
				}
				for i, th := range throttles {
					merged[LevelKey{Throttle: th, Capacity: caps[i]}] = reads[0].Levels[i]
				}
				c.Levels = merged
			}
		}
	}
	var stored map[string]Stored
	if slices.ContainsFunc(lines, Definition.Balanced) {
		var err error
		if c, err = c.loaded(ctx, defs); err != nil {
			return nil, err
		}
		stored = c.Balances
	}
	var charges map[string]ChargeStanding
	if slices.ContainsFunc(lines, Definition.Charge) {
		if c.Charges == nil {
			return nil, errors.New("allowances: a line with overage charge reads billing's standings")
		}
		var err error
		if charges, err = c.Charges(ctx); err != nil {
			return nil, err
		}
	}
	out := make([]Line, 0, len(lines))
	for _, def := range lines {
		var line Line
		var err error
		switch {
		case def.Charge():
			line, err = c.chargeLine(ctx, def, charges[def.Key])
		case def.Balanced():
			line, err = c.balanceLine(ctx, defs, def, stored)
		default:
			line, err = c.claimLine(ctx, def)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, line)
	}
	slices.SortFunc(out, func(a, b Line) int { return cmp.Compare(a.Allowance, b.Allowance) })
	return out, nil
}

// claimLine is where the customer stands on a rate allowance or a rated-spend
// allowance.
func (c Customer) claimLine(ctx context.Context, def Definition) (Line, error) {
	line := Line{Def: def, CustomerID: billing.CustomerID(c.CustomerID), Allowance: def.Key, Meter: def.Meter, Unit: def.Unit, Capacity: def.Amount}
	w, err := c.window(ctx, def)
	if err != nil {
		return line, err
	}
	claim := Claim{Key: def.Key, Meter: def.Meter, Unit: def.Unit, UsagePeriod: def.UsagePeriod, Window: w, Capacity: def.Amount, Overrun: def.Overrun, Rated: def.Restriction()}
	h := c.holder()
	s, err := h.standing(ctx, claim)
	if err != nil {
		return line, err
	}
	line.Capacity, line.Used, line.Held = s.Capacity, s.Settled, s.Held
	switch p := def.UsagePeriod; {
	case p.Rolling():
		line.WindowStartsAt = ptr(RollingFrom(p.Seconds(), c.Now))
		if claim.Throttle() {
			line.ResetsAt = rollingResetFromOldest(s.Oldest, p.Seconds())
		} else {
			line.ResetsAt = h.rollingResetsAt(ctx, claim, s)
		}
	case p.Rate():
		line.ResetsAt = RateRefilledAt(line.Used, def.Amount, p.Seconds(), c.Now)
	case Never(p):
	default:
		line.WindowStartsAt, line.ResetsAt, line.WindowEndsAt = ptr(w.StartsAt), w.EndsAt, w.EndsAt
		if next, err := c.next(ctx, def, w); err == nil && next != nil {
			start := next.StartsAt
			line.Next = &NextWindow{StartsAt: &start, EndsAt: next.EndsAt, Remaining: def.Amount}
		} else if err != nil {
			return line, err
		}
	}
	line.Remaining = subSat(subSat(line.Capacity, line.Used), line.Held)
	return line, nil
}

// Anchors place the customer's windows of def: its phase, and its pricing
// period (rated spend's in its currency).
func (c Customer) Anchors(ctx context.Context, def Definition) Anchors {
	return Anchors{Customer: c.CustomerID, Period: func(at time.Time) (time.Time, time.Time, error) {
		if c.Period == nil {
			return time.Time{}, time.Time{}, fmt.Errorf("allowance %q: no pricing period", def.Key)
		}
		unit := ""
		if def.Restriction() {
			unit = def.Currency
		}
		return c.Period(ctx, unit, at)
	}}
}

// window is the current window of a rate allowance or a rated-spend allowance.
func (c Customer) window(ctx context.Context, def Definition) (Window, error) {
	return Locate(def.UsagePeriod, c.Anchors(ctx, def), c.Now)
}

// next is the window after w of a rated-spend or counter allowance whose
// windows end.
func (c Customer) next(ctx context.Context, def Definition, w Window) (*Window, error) {
	if w.EndsAt == nil || !def.Restriction() && !def.Throttle() {
		return nil, nil
	}
	at := c
	at.Now = *w.EndsAt
	next, err := at.window(ctx, def)
	return &next, err
}

// Applies reports whether def counts a request in currency of eventType
// ("" for a host-stated request): an allowance in the currency counts every one,
// a named-unit allowance those its counts read.
func Applies(def Definition, meters map[string]Meter, currency, eventType string) bool {
	if def.Restriction() {
		return moneyutil.ValidateCurrency(currency) == nil
	}
	return eventType != "" && Counts(def, meters, eventType)
}
