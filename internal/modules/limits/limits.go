// Package limits is the usage-limit model: declared limits, which of them a
// customer holds, and where it stands on each. A limit on a named meter is a
// metered entitlement whose balance refills (allowance.go), unless its reset
// is rolling or rate: then it is a rate limit, counted in the admission
// store. A rated-spend limit caps what usage cost in its window, priced from
// history when read.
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
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Definition is a declared limit as stored.
type Definition struct {
	Key      string
	Meter    string
	Capacity int64
	Unit     string
	Reset    catalog.LimitReset
	Overrun  catalog.Overrun
	// Rollover: a metered entitlement's refill adds Capacity up to
	// MaxBalance, else it resets the balance to Capacity.
	Rollover   bool
	MaxBalance int64
	Revision   int64
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Restriction reports a rated-spend limit: every one the customer holds
// applies, where an allowance on a named meter is chosen among others.
func (d Definition) Restriction() bool { return d.Meter == catalog.RatedSpendMeter }

// Throttle reports a rate limit: a rolling or rate reset on a named meter,
// counted in the admission store.
func (d Definition) Throttle() bool { return !d.Restriction() && IsThrottle(d.Reset) }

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
	Rollover      bool
	MaxBalance    *int64
	Revision      int64
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Decode reads a stored limit.
func (r Row) Decode() (Definition, error) {
	d := Definition{Key: r.Key, Meter: r.MeterKey, Capacity: r.Capacity, Unit: r.Unit, Overrun: catalog.Overrun(r.Overrun), Rollover: r.Rollover,
		Revision: r.Revision, CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC()}
	d.Reset.Kind = catalog.ResetKind(r.ResetKind)
	if r.WindowSeconds != nil {
		d.Reset.WindowSeconds = int(*r.WindowSeconds)
	}
	if r.ResetAnchor != nil {
		d.Reset.Anchor = catalog.ResetAnchor(*r.ResetAnchor)
	}
	if r.MaxBalance != nil {
		d.MaxBalance = *r.MaxBalance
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

// Customer reads and moves one customer's limits: its allowance balances in
// PostgreSQL, its rate limits' counters and its streams' holds in the
// admission store (Holds, when set, already read), and its rated spend
// priced by Spend. ExceptStream leaves one stream's holds out of what it
// reads as held. Tiers are the customer's trust tiers in every currency, the
// default always; CurrencyTiers each currency's.
type Customer struct {
	Q             *gen.Queries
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
	// Holds are the synced holds by limit, when already read.
	Holds map[string]int64
	// Grants are the customer's grants, when already read (LoadGrants).
	Grants []Grant
	// granted are the grants an operation read once for its reads.
	granted *grants
	// Balances are the customer's stored allowance balances by meter, when
	// already read.
	Balances map[string]Stored
	// Subscriptions are the customer's live subscriptions that grant a
	// limit, when already read (LoadSubscriptions).
	Subscriptions []Subscription
}

// Subscription is a live subscription that grants limits: what its product
// grants and the instant its subscription-anchored windows tile from.
type Subscription struct {
	Entitlements []string
	AnchorAt     time.Time
}

// LoadSubscriptions reads, in one statement, the customers' live
// subscriptions to products granting any of keys, each customer listed.
func LoadSubscriptions(ctx context.Context, q *gen.Queries, merchant uuid.UUID, customers []uuid.UUID, keys []string) (map[uuid.UUID][]Subscription, error) {
	out := make(map[uuid.UUID][]Subscription, len(customers))
	for _, c := range customers {
		out[c] = []Subscription{}
	}
	if len(customers) == 0 || len(keys) == 0 {
		return out, nil
	}
	rows, err := q.ListLimitSubscriptionAnchors(ctx, gen.ListLimitSubscriptionAnchorsParams{MerchantID: merchant, CustomerIds: customers, LimitKeys: keys})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.CustomerID] = append(out[r.CustomerID], Subscription{Entitlements: r.Entitlements, AnchorAt: r.AnchorAt.UTC()})
	}
	return out, nil
}

// SubscriptionAnchored are the keys LoadSubscriptions reads for defs: every
// limit of a group whose windows tile from a subscription.
func SubscriptionAnchored(defs []Definition) []string {
	anchored := map[group]bool{}
	for _, d := range defs {
		if d.Reset.Kind == catalog.ResetFixed && d.Reset.Anchor == catalog.AnchorSubscription {
			anchored[groupOf(d)] = true
		}
	}
	var keys []string
	for _, d := range defs {
		if anchored[groupOf(d)] {
			keys = append(keys, d.Key)
		}
	}
	return keys
}

// group is where a limit's line is chosen: the allowances on one meter, the
// rate limits on one meter with one reset. A restriction is a group of its
// own.
type group struct {
	meter, key string
	reset      catalog.LimitReset
}

func groupOf(d Definition) group {
	switch {
	case d.Restriction():
		return group{key: d.Key}
	case d.Allowance():
		return group{meter: d.Meter}
	}
	return group{meter: d.Meter, reset: d.Reset}
}

// applies reports whether d is chosen over o in their group.
func (d Definition) applies(o Definition) bool {
	if d.Allowance() {
		return d.larger(o)
	}
	return d.Capacity > o.Capacity || d.Capacity == o.Capacity && d.Key < o.Key
}

// grants is what the customer holds: every limit granted it, since when
// (nil: unknown), and its lines, the limits that bind: in each group the one
// that applies (an allowance's largest, a rate limit's largest capacity;
// ties the lowest key), and every restriction held.
type grants struct {
	held, lines map[string]bool
	since       map[string]*time.Time
}

// Grant is one grant of a limit to a customer: the trust tier a catalog
// grant names ("" for none) and when it began (nil: unknown).
type Grant struct {
	Key       string
	Tier      string
	GrantedAt *time.Time
}

// LoadGrants reads, in one statement, the grants customers hold at at;
// tiers are each customer's trust tiers.
func LoadGrants(ctx context.Context, q *gen.Queries, merchant uuid.UUID, at time.Time, customers []uuid.UUID, tiers map[uuid.UUID][]string) (map[uuid.UUID][]Grant, error) {
	p := gen.ListCustomersHeldLimitsParams{MerchantID: merchant, CustomerIds: customers, At: at, TierCustomerIds: []uuid.UUID{}, Tiers: []string{}}
	for _, c := range customers {
		for _, t := range tiers[c] {
			p.TierCustomerIds, p.Tiers = append(p.TierCustomerIds, c), append(p.Tiers, t)
		}
	}
	rows, err := q.ListCustomersHeldLimits(ctx, p)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID][]Grant, len(customers))
	for _, c := range customers {
		out[c] = []Grant{}
	}
	for _, r := range rows {
		g := Grant{Key: r.LimitKey, Tier: r.Tier}
		if r.GrantedAt.After(Epoch) {
			at := r.GrantedAt.UTC()
			g.GrantedAt = &at
		}
		out[r.CustomerID] = append(out[r.CustomerID], g)
	}
	return out, nil
}

// grants reads which of defs the customer holds now: granted every
// customer, by a live window's product, or by its tier (a rated-spend limit
// the tier in its own currency, a named-meter limit, which has none, its
// tier in any).
func (c Customer) grants(ctx context.Context, defs []Definition) (grants, error) {
	if c.granted != nil {
		return *c.granted, nil
	}
	out := grants{held: map[string]bool{}, lines: map[string]bool{}, since: map[string]*time.Time{}}
	if len(defs) == 0 {
		return out, nil
	}
	rows := c.Grants
	if rows == nil {
		all, err := LoadGrants(ctx, c.Q, c.MerchantID, c.Now, []uuid.UUID{c.CustomerID}, map[uuid.UUID][]string{c.CustomerID: c.Tiers})
		if err != nil {
			return out, err
		}
		rows = all[c.CustomerID]
	}
	byKey := make(map[string]Definition, len(defs))
	for _, d := range defs {
		byKey[d.Key] = d
	}
	unknown := map[string]bool{}
	for _, r := range rows {
		def, ok := byKey[r.Key]
		if !ok || r.Tier != "" && !c.tierHolds(def, r.Tier) {
			continue
		}
		out.held[r.Key] = true
		switch since := out.since[r.Key]; {
		case r.GrantedAt == nil:
			unknown[r.Key] = true
		case since == nil || r.GrantedAt.Before(*since):
			out.since[r.Key] = r.GrantedAt
		}
	}
	for key := range unknown {
		delete(out.since, key)
	}
	best := map[group]Definition{}
	for _, def := range defs {
		if !out.held[def.Key] {
			continue
		}
		if b, ok := best[groupOf(def)]; !ok || def.applies(b) {
			best[groupOf(def)] = def
		}
	}
	for _, def := range best {
		out.lines[def.Key] = true
	}
	return out, nil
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

// LineKeys are the keys of the customer's lines among defs: the limits
// that bind it now.
func (c Customer) LineKeys(ctx context.Context, defs []Definition) (map[string]bool, error) {
	g, err := c.grants(ctx, defs)
	return g.lines, err
}

// Applying is the allowance that applies to the customer on each meter
// among defs: the largest it holds (held), else the one that last refilled
// its stored balance there, for synced usage and reversals after the grant
// lapsed.
func (c Customer) Applying(ctx context.Context, defs []Definition) (applying map[string]Definition, held map[string]bool, err error) {
	c, g, err := c.once(ctx, defs)
	if err != nil {
		return nil, nil, err
	}
	applying, held = map[string]Definition{}, map[string]bool{}
	for _, def := range defs {
		if def.Allowance() && g.lines[def.Key] {
			applying[def.Meter], held[def.Meter] = def, true
		}
	}
	stored, err := c.balances(ctx)
	if err != nil {
		return nil, nil, err
	}
	for meter, s := range stored {
		if _, ok := applying[meter]; ok {
			continue
		}
		if i := slices.IndexFunc(defs, func(d Definition) bool { return d.Key == s.Key && d.Allowance() }); i >= 0 {
			applying[meter] = defs[i]
		}
	}
	return applying, held, nil
}

// Line is where the customer stands on one limit, with what a gate needs
// to carry it forward: the reset, overrun, the window's end and the window
// after it.
type Line struct {
	Def Definition
	billing.CustomerLimit
	WindowEndsAt *time.Time
	// Next is the window after WindowEndsAt; nil when there is none a gate
	// switches to.
	Next *billing.ViewWindow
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
	lines, err := c.Standings(ctx, defs)
	out := make([]billing.CustomerLimit, len(lines))
	for i, l := range lines {
		out[i] = l.CustomerLimit
	}
	return out, err
}

// Standings is the customer's standing on each of its lines among defs, by
// key.
func (c Customer) Standings(ctx context.Context, defs []Definition) ([]Line, error) {
	c, g, err := c.once(ctx, defs)
	if err != nil {
		return nil, err
	}
	var lines []Definition
	for _, def := range defs {
		if g.lines[def.Key] {
			lines = append(lines, def)
		}
	}
	return c.read(ctx, defs, lines)
}

// One is the customer's standing on one limit, with zero capacity when it
// is not granted the customer.
func (c Customer) One(ctx context.Context, def Definition) (billing.CustomerLimit, error) {
	defs, err := Definitions(ctx, c.Q, c.MerchantID)
	if err != nil {
		return billing.CustomerLimit{}, err
	}
	c, g, err := c.once(ctx, defs)
	if err != nil {
		return billing.CustomerLimit{}, err
	}
	if !g.held[def.Key] {
		def.Capacity, def.MaxBalance = 0, 0
	}
	out, err := c.read(ctx, defs, []Definition{def})
	if err != nil {
		return billing.CustomerLimit{}, err
	}
	return out[0].CustomerLimit, nil
}

// read is the customer's standing on lines; defs are every declared limit.
func (c Customer) read(ctx context.Context, defs, lines []Definition) ([]Line, error) {
	c.Now = c.Now.UTC()
	if c.Holds == nil {
		holds, err := c.holder().holds(ctx)
		if err != nil {
			return nil, err
		}
		c.Holds = holds
	}
	var stored map[string]Stored
	if slices.ContainsFunc(lines, Definition.Allowance) {
		var err error
		if stored, err = c.balances(ctx); err != nil {
			return nil, err
		}
	}
	out := make([]Line, 0, len(lines))
	for _, def := range lines {
		var line Line
		var err error
		if def.Allowance() {
			line, err = c.allowanceLine(ctx, defs, def, stored)
		} else {
			line, err = c.limitLine(ctx, def)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, line)
	}
	slices.SortFunc(out, func(a, b Line) int { return cmp.Compare(a.Limit, b.Limit) })
	return out, nil
}

// limitLine is where the customer stands on a rate limit or a rated-spend
// limit.
func (c Customer) limitLine(ctx context.Context, def Definition) (Line, error) {
	line := Line{Def: def, CustomerLimit: billing.CustomerLimit{CustomerID: billing.CustomerID(c.CustomerID), Limit: def.Key, Meter: def.Meter, Unit: def.Unit, Capacity: def.Capacity}}
	w, err := c.window(ctx, def)
	if err != nil {
		return line, err
	}
	claim := Claim{Key: def.Key, Meter: def.Meter, Unit: def.Unit, Reset: def.Reset, Window: w, Capacity: def.Capacity, Overrun: def.Overrun, Rated: def.Restriction()}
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
		line.ResetsAt = RateRefilledAt(line.Used, def.Capacity, def.Reset.WindowSeconds, c.Now)
	case catalog.ResetLifetime:
	default:
		line.WindowStartsAt, line.ResetsAt, line.WindowEndsAt = ptr(w.StartsAt), w.EndsAt, w.EndsAt
		if next, err := c.next(ctx, def, w); err == nil && next != nil {
			start := next.StartsAt
			line.Next = &billing.ViewWindow{StartsAt: &start, EndsAt: next.EndsAt, Remaining: def.Capacity}
		} else if err != nil {
			return line, err
		}
	}
	line.Remaining = subSat(subSat(line.Capacity, line.Used), line.Held)
	return line, nil
}

// anchors place the customer's windows of def: its pricing period, and the
// start of its subscription to a product granting def's group.
func (c Customer) anchors(ctx context.Context, def Definition, defs []Definition) (Anchors, error) {
	out := Anchors{Period: func(at time.Time) (time.Time, time.Time, error) {
		if c.Period == nil {
			return time.Time{}, time.Time{}, fmt.Errorf("limit %q: no pricing period", def.Key)
		}
		unit := ""
		if syntax.LimitUnitCurrency(def.Unit) {
			unit = def.Unit
		}
		return c.Period(ctx, unit, at)
	}}
	if def.Reset.Kind != catalog.ResetFixed || def.Reset.Anchor != catalog.AnchorSubscription {
		return out, nil
	}
	keys := []string{def.Key}
	for _, d := range defs {
		if d.Key != def.Key && groupOf(d) == groupOf(def) {
			keys = append(keys, d.Key)
		}
	}
	if c.Subscriptions != nil {
		for _, s := range c.Subscriptions {
			if slices.ContainsFunc(s.Entitlements, func(e string) bool { return slices.Contains(keys, e) }) &&
				(out.Subscription == nil || s.AnchorAt.Before(*out.Subscription)) {
				out.Subscription = ptr(s.AnchorAt)
			}
		}
		return out, nil
	}
	started, err := c.Q.GetLimitSubscriptionAnchor(ctx, gen.GetLimitSubscriptionAnchorParams{LimitKeys: keys, MerchantID: c.MerchantID, CustomerID: c.CustomerID})
	switch {
	case err == nil:
		out.Subscription = ptr(started.UTC())
	case !errors.Is(err, pgx.ErrNoRows):
		return out, err
	}
	return out, nil
}

// window is the current window of a rate limit or a rated-spend limit.
func (c Customer) window(ctx context.Context, def Definition) (Window, error) {
	anchors, err := c.anchors(ctx, def, []Definition{def})
	if err != nil {
		return Window{}, err
	}
	return Locate(def.Reset, anchors, c.Now)
}

// next is the window after w of a rated-spend limit whose windows end.
func (c Customer) next(ctx context.Context, def Definition, w Window) (*Window, error) {
	if w.EndsAt == nil || !def.Restriction() {
		return nil, nil
	}
	at := c
	at.Now = *w.EndsAt
	next, err := at.window(ctx, def)
	return &next, err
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

// MaxUnits bounds the units one usage item can count toward a limit and
// one usage hold can claim.
const MaxUnits = int64(1) << 53
