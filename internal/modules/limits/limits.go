package limits

import (
	"cmp"
	"context"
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
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Definition is a declared limit as stored.
type Definition struct {
	Key       string
	Meter     string
	Capacity  int64
	Unit      string
	Reset     catalog.LimitReset
	Overrun   catalog.Overrun
	Revision  int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Restriction reports a rated-spend limit: every one the customer holds
// applies, where an allowance on a named meter is chosen among others.
func (d Definition) Restriction() bool { return d.Meter == catalog.RatedSpendMeter }

// Row is a stored limit's columns.
type Row struct {
	Key           string
	MeterKey      string
	Capacity      int64
	Unit          string
	ResetKind     string
	WindowSeconds *int32
	ResetAnchor   *string
	Overrun       string
	Revision      int64
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Decode reads a stored limit.
func (r Row) Decode() (Definition, error) {
	d := Definition{Key: r.Key, Meter: r.MeterKey, Capacity: r.Capacity, Unit: r.Unit, Overrun: catalog.Overrun(r.Overrun), Revision: r.Revision, CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC()}
	d.Reset.Kind = catalog.ResetKind(r.ResetKind)
	if r.WindowSeconds != nil {
		d.Reset.WindowSeconds = int(*r.WindowSeconds)
	}
	if r.ResetAnchor != nil {
		d.Reset.Anchor = catalog.ResetAnchor(*r.ResetAnchor)
	}
	return d, nil
}

// ErrNotFound is a limit the catalog does not declare.
var ErrNotFound = apperr.New(http.StatusNotFound, billing.CodeLimitNotFound, "the catalog declares no such limit")

func notFound(key string) error {
	return apperr.New(http.StatusNotFound, billing.CodeLimitNotFound, fmt.Sprintf("the catalog declares no limit %q", key))
}

// Definitions are the merchant's declared limits, by key.
func Definitions(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) ([]Definition, error) {
	rows, err := q.ListCatalogLimits(ctx, merchantID)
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

// Get is one declared limit, or ErrNotFound.
func Get(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, key string) (Definition, error) {
	row, err := q.GetCatalogLimit(ctx, gen.GetCatalogLimitParams{MerchantID: merchantID, LimitKey: key})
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

// Customer reads one customer's limits: what usage took of them from its
// consumptions and the event store (Events, else the one bound to Q's
// transaction; Loaded when already read), the rest from PostgreSQL.
// ExceptStream leaves one stream's usage holds out of what it reads as held.
// Exact reads the store with Pending, the customer's usage awaiting
// delivery under the caller's lock, instead of refusing while it waits.
// Tiers are the customer's trust tiers in every currency, the default
// always; CurrencyTiers each currency's.
type Customer struct {
	Q             *gen.Queries
	Events        *eventstore.Store
	Loaded        []eventstore.LimitRow
	Exact         bool
	Pending       []eventstore.LimitRow
	MerchantID    uuid.UUID
	CustomerID    uuid.UUID
	Tiers         []string
	CurrencyTiers map[string]string
	Period        PeriodFunc
	Now           time.Time
	ExceptStream  *uuid.UUID
	// Spend prices a rated-spend limit's usage (Holder.Spend).
	Spend SpendFunc
	// Admission counts throttles and keeps synced holds (Holder.Admission).
	Admission *admissionstate.Store
	// holds are the synced holds read once for a read of many lines.
	holds map[string]int64
}

// group is where a limit's line is chosen: the limits on one named meter
// with one reset. A restriction is a group of its own.
type group struct {
	meter, key string
	reset      catalog.LimitReset
}

func groupOf(d Definition) group {
	if d.Restriction() {
		return group{key: d.Key}
	}
	return group{meter: d.Meter, reset: d.Reset}
}

// groups are defs by group, in the order of each group's first key.
func groups(defs []Definition) ([]group, map[group][]Definition) {
	var order []group
	out := map[group][]Definition{}
	for _, def := range defs {
		g := groupOf(def)
		if _, ok := out[g]; !ok {
			order = append(order, g)
		}
		out[g] = append(out[g], def)
	}
	return order, out
}

// Members are the keys of each limit's group, by key: the limits that count
// its usage alike.
func Members(defs []Definition) map[string][]string {
	_, members := groups(defs)
	out := make(map[string][]string, len(defs))
	for _, group := range members {
		keys := keysOf(group)
		for _, key := range keys {
			out[key] = keys
		}
	}
	return out
}

func keysOf(defs []Definition) []string {
	out := make([]string, len(defs))
	for i, d := range defs {
		out[i] = d.Key
	}
	return out
}

// grants is what the customer holds: every limit granted it, and its lines,
// the limits that bind: on each named meter and reset the largest capacity
// held (ties: the lowest key), and every restriction held.
type grants struct {
	held, lines map[string]bool
}

// grants reads which of defs the customer holds now: granted every
// customer, by a live window's product, or by its tier (a rated-spend limit
// the tier in its own currency, a named-meter limit, which has none, its
// tier in any).
func (c Customer) grants(ctx context.Context, defs []Definition) (grants, error) {
	out := grants{held: map[string]bool{}, lines: map[string]bool{}}
	if len(defs) == 0 {
		return out, nil
	}
	tiers := c.Tiers
	if tiers == nil {
		tiers = []string{}
	}
	rows, err := c.Q.ListCustomerHeldLimits(ctx, gen.ListCustomerHeldLimitsParams{MerchantID: c.MerchantID, CustomerID: c.CustomerID, At: c.Now, Tiers: tiers})
	if err != nil {
		return out, err
	}
	byKey := make(map[string]Definition, len(defs))
	for _, d := range defs {
		byKey[d.Key] = d
	}
	for _, r := range rows {
		if def, ok := byKey[r.LimitKey]; ok && (r.Tier == "" || c.tierHolds(def, r.Tier)) {
			out.held[r.LimitKey] = true
		}
	}
	best := map[group]Definition{}
	for _, def := range defs {
		if !out.held[def.Key] {
			continue
		}
		if b, ok := best[groupOf(def)]; !ok || def.Capacity > b.Capacity {
			best[groupOf(def)] = def
		}
	}
	for _, def := range best {
		out.lines[def.Key] = true
	}
	return out, nil
}

// tierHolds reports a tier grant of def the customer's tier meets: for
// rated spend the tier in def's currency; for a named meter any of Tiers,
// which the read already selected.
func (c Customer) tierHolds(def Definition, tier string) bool {
	if !def.Restriction() || c.CurrencyTiers == nil {
		return true
	}
	return cmp.Or(c.CurrencyTiers[def.Unit], merchantconfig.DefaultTrustLevel) == tier
}

// Held are the limits granted the customer now, lines or not.
func (c Customer) Held(ctx context.Context, defs []Definition) (map[string]bool, error) {
	g, err := c.grants(ctx, defs)
	return g.held, err
}

// latest is each limit's newest stored start.
func (c Customer) latest(ctx context.Context) (map[string]Stored, error) {
	rows, err := c.Q.ListLatestLimitWindows(ctx, gen.ListLatestLimitWindowsParams{MerchantID: c.MerchantID, CustomerID: c.CustomerID})
	if err != nil {
		return nil, err
	}
	out := make(map[string]Stored, len(rows))
	for _, r := range rows {
		out[r.LimitKey] = Stored{StartsAt: r.WindowStartsAt.UTC(), EndsAt: r.WindowEndsAt.UTC()}
	}
	return out, nil
}

// newestOf is the newest start stored for any of a group's members: they
// open together and a reset of one restarts them all.
func newestOf(latest map[string]Stored, members []Definition) *Stored {
	var out *Stored
	for _, m := range members {
		if s, ok := latest[m.Key]; ok && (out == nil || s.StartsAt.After(out.StartsAt)) {
			out = &s
		}
	}
	return out
}

// List is the customer's standing on each of its lines, by key.
func (c Customer) List(ctx context.Context) ([]billing.CustomerLimit, error) {
	defs, err := Definitions(ctx, c.Q, c.MerchantID)
	if err != nil {
		return nil, err
	}
	return c.Lines(ctx, defs)
}

// Lines is the customer's standing on each of its lines among defs.
func (c Customer) Lines(ctx context.Context, defs []Definition) ([]billing.CustomerLimit, error) {
	g, err := c.grants(ctx, defs)
	if err != nil {
		return nil, err
	}
	return c.read(ctx, defs, func(def Definition) (int64, bool) { return def.Capacity, g.lines[def.Key] })
}

// One is the customer's standing on one limit, with zero capacity when it
// is not granted the customer.
func (c Customer) One(ctx context.Context, def Definition) (billing.CustomerLimit, error) {
	defs, err := Definitions(ctx, c.Q, c.MerchantID)
	if err != nil {
		return billing.CustomerLimit{}, err
	}
	g, err := c.grants(ctx, defs)
	if err != nil {
		return billing.CustomerLimit{}, err
	}
	members := []Definition{def}
	for _, d := range defs {
		if d.Key != def.Key && groupOf(d) == groupOf(def) {
			members = append(members, d)
		}
	}
	out, err := c.read(ctx, members, func(d Definition) (int64, bool) {
		if d.Key != def.Key {
			return 0, false
		}
		if g.held[d.Key] {
			return d.Capacity, true
		}
		return 0, true
	})
	if err != nil {
		return billing.CustomerLimit{}, err
	}
	return out[0], nil
}

// read is the customer's lines among defs: capacity says which, at what
// capacity.
func (c Customer) read(ctx context.Context, defs []Definition, capacity func(Definition) (int64, bool)) ([]billing.CustomerLimit, error) {
	c.Now = c.Now.UTC()
	holds, err := c.holder().holds(ctx)
	if err != nil {
		return nil, err
	}
	c.holds = holds
	latest, err := c.latest(ctx)
	if err != nil {
		return nil, err
	}
	order, members := groups(defs)
	out := make([]billing.CustomerLimit, 0, len(defs))
	for _, g := range order {
		for _, def := range members[g] {
			base, ok := capacity(def)
			if !ok {
				continue
			}
			line, err := c.standing(ctx, def, members[g], base, newestOf(latest, members[g]))
			if err != nil {
				return nil, err
			}
			out = append(out, line)
		}
	}
	slices.SortFunc(out, func(a, b billing.CustomerLimit) int { return cmp.Compare(a.Limit, b.Limit) })
	return out, nil
}

// window is where the limit's current window is. members are its group's,
// and newest the group's newest stored start: a first-use window tiles from
// it, and a calendar window restarts at a staff reset inside it.
func (c Customer) window(ctx context.Context, def Definition, members []Definition, newest *Stored) (Window, error) {
	anchors := Anchors{Period: func(at time.Time) (time.Time, time.Time, error) {
		if c.Period == nil {
			return time.Time{}, time.Time{}, fmt.Errorf("limit %q: no pricing period", def.Key)
		}
		unit := ""
		if syntax.LimitUnitCurrency(def.Unit) {
			unit = def.Unit
		}
		return c.Period(ctx, unit, at)
	}}
	if def.Reset.Kind == catalog.ResetFixed && def.Reset.Anchor == catalog.AnchorSubscription {
		started, err := c.Q.GetLimitSubscriptionAnchor(ctx, gen.GetLimitSubscriptionAnchorParams{LimitKeys: keysOf(members), MerchantID: c.MerchantID, CustomerID: c.CustomerID})
		switch {
		case err == nil:
			anchors.Subscription = ptr(started.UTC())
		case !errors.Is(err, pgx.ErrNoRows):
			return Window{}, err
		}
	}
	w, err := Locate(def.Reset, newest, anchors, c.Now)
	if err != nil || !def.Reset.Kind.Calendar() || newest == nil || !newest.StartsAt.After(w.StartsAt) {
		return w, err
	}
	if !newest.StartsAt.After(c.Now) {
		w.StartsAt = newest.StartsAt
		return w, nil
	}
	// A reset after now: the one before it, if any.
	for _, m := range members {
		start, err := c.Q.LatestLimitWindowStart(ctx, gen.LatestLimitWindowStartParams{
			MerchantID: c.MerchantID, CustomerID: c.CustomerID, LimitKey: m.Key, After: w.StartsAt, At: c.Now,
		})
		switch {
		case err == nil && start.After(w.StartsAt):
			w.StartsAt = start.UTC()
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return w, err
		}
	}
	return w, nil
}

// stored reports whether first-use window w has its start stored for one
// of the group's members.
func (c Customer) stored(ctx context.Context, members []Definition, w Window, newest *Stored) (bool, error) {
	if newest != nil && newest.StartsAt.Equal(w.StartsAt) {
		return true, nil
	}
	if newest == nil || newest.StartsAt.Before(w.StartsAt) {
		return false, nil
	}
	for _, m := range members {
		_, err := c.Q.GetLimitWindow(ctx, gen.GetLimitWindowParams{MerchantID: c.MerchantID, CustomerID: c.CustomerID, LimitKey: m.Key, WindowStartsAt: w.StartsAt})
		switch {
		case err == nil:
			return true, nil
		case !errors.Is(err, pgx.ErrNoRows):
			return false, err
		}
	}
	return false, nil
}

// standing is the customer's allowance, usage and holds for one limit.
func (c Customer) standing(ctx context.Context, def Definition, members []Definition, base int64, newest *Stored) (billing.CustomerLimit, error) {
	line := billing.CustomerLimit{CustomerID: billing.CustomerID(c.CustomerID), Limit: def.Key, Meter: def.Meter, Unit: def.Unit, Capacity: base}
	w, err := c.window(ctx, def, members, newest)
	if err != nil {
		return line, err
	}
	if !w.Open && def.Reset.Kind != catalog.ResetRolling {
		line.Remaining = base
		return line, nil
	}
	claim := Claim{Key: def.Key, Meter: def.Meter, Unit: def.Unit, Reset: def.Reset, Window: w, Capacity: base, Overrun: def.Overrun, Members: keysOf(members), Rated: def.Restriction()}
	h := c.holder()
	s, err := h.standing(ctx, claim)
	if err != nil {
		return line, err
	}
	line.Capacity, line.Used, line.Held = s.Capacity, s.Settled, s.Held
	switch def.Reset.Kind {
	case catalog.ResetRolling:
		line.WindowStartsAt = ptr(RollingFrom(def.Reset.WindowSeconds, c.Now))
		line.ResetsAt = h.rollingResetsAt(ctx, claim)
	case catalog.ResetRate:
		line.ResetsAt = RateRefilledAt(line.Used, base, def.Reset.WindowSeconds, c.Now)
	case catalog.ResetLifetime:
	default:
		line.WindowStartsAt, line.ResetsAt = ptr(w.StartsAt), w.EndsAt
	}
	line.Remaining = subSat(subSat(line.Capacity, line.Used), line.Held)
	return line, nil
}

func (c Customer) holder() Holder {
	return Holder{Q: c.Q, Events: c.Events, Loaded: c.Loaded, Exact: c.Exact, Pending: c.Pending, MerchantID: c.MerchantID, CustomerID: c.CustomerID, Now: c.Now,
		ExceptStream: c.ExceptStream, Spend: c.Spend, Admission: c.Admission, Holds: c.holds}
}

// Applies reports whether def counts a request in currency of eventType
// ("" for a host-stated request): a limit in the currency counts every one,
// a named-unit limit those its counts read.
func Applies(def Definition, meters map[string]Meter, currency, eventType string) bool {
	if def.Restriction() {
		return moneyutil.ValidateCurrency(currency) == nil
	}
	return eventType != "" && Counts(def, meters, eventType)
}

// CurrentWindows are the claims of the customer's lines now, a staff reset
// of a calendar limit applied.
func (c Customer) CurrentWindows(ctx context.Context, defs []Definition) (map[string]Claim, error) {
	c.Now = c.Now.UTC()
	g, err := c.grants(ctx, defs)
	if err != nil {
		return nil, err
	}
	latest, err := c.latest(ctx)
	if err != nil {
		return nil, err
	}
	order, members := groups(defs)
	out := make(map[string]Claim, len(g.lines))
	for _, gk := range order {
		for _, def := range members[gk] {
			if !g.lines[def.Key] {
				continue
			}
			w, err := c.window(ctx, def, members[gk], newestOf(latest, members[gk]))
			if err != nil {
				return nil, err
			}
			claim := Claim{Key: def.Key, Meter: def.Meter, Unit: def.Unit, Reset: def.Reset, Window: w, Capacity: def.Capacity, Overrun: def.Overrun, Members: keysOf(members[gk]), Rated: def.Restriction()}
			if !w.Open {
				claim.Window, claim.Opens = Opening(def.Reset, c.Now), true
			}
			out[def.Key] = claim
		}
	}
	return out, nil
}

// Windows places usage in its limit windows, a group at a time: every
// member of a group counts it alike, in one window, so a line chosen later
// reads what its group already used. A group counts usage while the
// customer holds a member; a calendar group always, so a later upgrade sees
// the usage already incurred; and, while the customer holds none, in a
// window a grant reached: a first-use window the grant opened, or one its
// product's access overlapped. A calendar window applies a staff reset of
// any member as of now; the intake applies them at each admitted instant.
func (c Customer) Windows(ctx context.Context, defs []Definition) (map[string]Claim, error) {
	c.Now = c.Now.UTC()
	g, err := c.grants(ctx, defs)
	if err != nil {
		return nil, err
	}
	latest, err := c.latest(ctx)
	if err != nil {
		return nil, err
	}
	var held map[string]heldUntil
	order, members := groups(defs)
	out := make(map[string]Claim, len(defs))
	for _, gk := range order {
		group := members[gk]
		lead, granted := group[0], false
		for _, def := range group {
			if g.lines[def.Key] {
				lead, granted = def, true
				break
			}
		}
		newest := newestOf(latest, group)
		var w Window
		opens, stored := false, false
		switch {
		case lead.Reset.Kind.Calendar():
			if w, err = c.window(ctx, lead, group, newest); err != nil {
				return nil, err
			}
		case FirstUse(lead.Reset):
			if !granted && newest == nil {
				continue
			}
			if w, err = c.window(ctx, lead, group, newest); err != nil {
				return nil, err
			}
			if w.Open {
				if stored, err = c.stored(ctx, group, w, newest); err != nil {
					return nil, err
				}
			}
			if !granted && !stored {
				continue
			}
			if !w.Open {
				w, opens = Opening(lead.Reset, c.Now), true
			}
		default:
			if !granted {
				if held == nil {
					if held, err = c.held(ctx); err != nil {
						return nil, err
					}
				}
				if _, ok := heldOf(held, group); !ok {
					continue
				}
			}
			if w, err = c.window(ctx, lead, group, nil); err != nil {
				return nil, err
			}
			if until, _ := heldOf(held, group); !granted && !until.reaches(lead.Reset, w, c.Now) {
				continue
			}
		}
		for _, def := range group {
			capacity := int64(0)
			if g.held[def.Key] {
				capacity = def.Capacity
			}
			out[def.Key] = Claim{Key: def.Key, Meter: def.Meter, Unit: def.Unit, Reset: def.Reset, Window: w, Opens: opens, Capacity: capacity, Rated: def.Restriction(),
				Overrun: def.Overrun, Ungranted: !granted, Stored: stored, Members: keysOf(group)}
		}
	}
	return out, nil
}

// heldUntil is when the customer's access to a limit's product ended, among
// its access started by now.
type heldUntil struct {
	indefinite bool
	at         time.Time
}

// held is how long the customer held a product granting each limit.
func (c Customer) held(ctx context.Context) (map[string]heldUntil, error) {
	rows, err := c.Q.ListLimitGrantEnds(ctx, gen.ListLimitGrantEndsParams{MerchantID: c.MerchantID, CustomerID: c.CustomerID, At: c.Now})
	if err != nil {
		return nil, err
	}
	out := make(map[string]heldUntil, len(rows))
	for _, r := range rows {
		out[r.LimitKey] = heldUntil{indefinite: r.Indefinite, at: r.HeldUntil.UTC()}
	}
	return out, nil
}

// heldOf is the latest any member of a group was held until.
func heldOf(held map[string]heldUntil, group []Definition) (heldUntil, bool) {
	var out heldUntil
	found := false
	for _, def := range group {
		h, ok := held[def.Key]
		if !ok {
			continue
		}
		found = true
		out.indefinite = out.indefinite || h.indefinite
		if h.at.After(out.at) {
			out.at = h.at
		}
	}
	return out, found
}

// reaches reports access that overlapped window w: for a rolling or rate
// limit, the span its standing reads at now.
func (h heldUntil) reaches(reset catalog.LimitReset, w Window, now time.Time) bool {
	from := w.StartsAt
	switch reset.Kind {
	case catalog.ResetRolling:
		from = RollingFrom(reset.WindowSeconds, now)
	case catalog.ResetRate:
		from = RateFrom(reset.WindowSeconds, now)
	}
	return h.indefinite || h.at.After(from)
}

// Next is the window after w of a limit whose windows end: the next tile of
// a fixed (or first-use) or billing-period limit, and for a session one that
// opens at the first use after w (no start). Nil for a limit whose window
// never ends.
func (c Customer) Next(ctx context.Context, def Definition, w Window) (*Window, error) {
	if w.EndsAt == nil {
		return nil, nil
	}
	width := time.Duration(def.Reset.WindowSeconds) * time.Second
	switch def.Reset.Kind {
	case catalog.ResetFixed:
		next := span(*w.EndsAt, width)
		return &next, nil
	case catalog.ResetSession:
		return &Window{}, nil
	case catalog.ResetWeek, catalog.ResetMonth, catalog.ResetBillingPeriod:
		at := c
		at.Now = *w.EndsAt
		next, err := at.window(ctx, def, []Definition{def}, nil)
		return &next, err
	}
	return nil, nil
}

// MaxUnits bounds the units one usage item can count toward a limit and
// one usage hold can claim.
const MaxUnits = int64(1) << 53
