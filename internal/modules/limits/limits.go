package limits

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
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
	ProductID uuid.UUID
	Product   string
	Tier      string
	Meter     string
	Capacity  int64
	Unit      string
	Reset     catalog.LimitReset
	Overrun   catalog.Overrun
	Revision  int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Row is a stored limit's columns.
type Row struct {
	Key           string
	ProductID     uuid.UUID
	ProductKey    string
	Tier          string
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
	d := Definition{Key: r.Key, ProductID: r.ProductID, Product: r.ProductKey, Tier: r.Tier, Meter: r.MeterKey, Capacity: r.Capacity, Unit: r.Unit, Overrun: catalog.Overrun(r.Overrun), Revision: r.Revision, CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC()}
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

// Customer reads one customer's limits: what usage took of them from the
// event store (Events, else the one bound to Q's transaction; Loaded when
// already read), the rest from PostgreSQL. ExceptLease leaves one lease's
// in-flight report out of what it reads as held.
type Customer struct {
	Q               *gen.Queries
	Events          *eventstore.Store
	Loaded          []eventstore.LimitRow
	MerchantID      uuid.UUID
	CustomerID      uuid.UUID
	Tiers           []string
	CurrencyTiers   map[string]string
	RequestCurrency string
	Period          PeriodFunc
	Now             time.Time
	ExceptLease     *uuid.UUID
}

// capacities are the customer's allowances from live products.
func (c Customer) capacities(ctx context.Context) (map[string]int64, error) {
	out := map[string]int64{}
	products, err := c.Q.ListCustomerLimitCapacities(ctx, gen.ListCustomerLimitCapacitiesParams{MerchantID: c.MerchantID, CustomerID: c.CustomerID, At: c.Now, Tiers: c.Tiers})
	if err != nil {
		return nil, err
	}
	for _, p := range products {
		out[p.LimitKey] = p.Capacity
	}
	return out, nil
}

// allowance chooses the tier in the metered currency for rated spend.
// Named-unit limits use the request's tier when a request currency is known.
func (c Customer) allowance(def Definition, capacities map[string]int64) (int64, bool) {
	capacity, granted := capacities[def.Key]
	if !granted || def.Tier == "" || c.CurrencyTiers == nil {
		return capacity, granted
	}
	currency := c.RequestCurrency
	if def.Meter == catalog.RatedSpendMeter {
		currency = def.Unit
	}
	if currency != "" && cmp.Or(c.CurrencyTiers[currency], merchantconfig.DefaultTrustLevel) != def.Tier {
		return 0, false
	}
	return capacity, granted
}

// Granted are the limits a live product or a tier grants the customer.
func (c Customer) Granted(ctx context.Context) (map[string]bool, error) {
	capacities, err := c.capacities(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(capacities))
	for key := range capacities {
		out[key] = true
	}
	return out, nil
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

// List is the customer's standing on every declared limit it is subject
// to, by key.
func (c Customer) List(ctx context.Context) ([]billing.CustomerLimit, error) {
	defs, err := Definitions(ctx, c.Q, c.MerchantID)
	if err != nil {
		return nil, err
	}
	return c.read(ctx, defs, true)
}

// One is the customer's standing on one limit, with zero capacity when no
// live product grants it.
func (c Customer) One(ctx context.Context, def Definition) (billing.CustomerLimit, error) {
	out, err := c.read(ctx, []Definition{def}, false)
	if err != nil {
		return billing.CustomerLimit{}, err
	}
	return out[0], nil
}

// read returns the customer's lines for defs; subject filters to the limits
// granted by a live product.
func (c Customer) read(ctx context.Context, defs []Definition, subject bool) ([]billing.CustomerLimit, error) {
	c.Now = c.Now.UTC()
	capacities, err := c.capacities(ctx)
	if err != nil {
		return nil, err
	}
	latest, err := c.latest(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]billing.CustomerLimit, 0, len(defs))
	for _, def := range defs {
		capacity, granted := c.allowance(def, capacities)
		if subject && !granted {
			continue
		}
		line, err := c.standing(ctx, def, capacity, newestOf(latest, def.Key))
		if err != nil {
			return nil, err
		}
		out = append(out, line)
	}
	return out, nil
}

func newestOf(latest map[string]Stored, key string) *Stored {
	if s, ok := latest[key]; ok {
		return &s
	}
	return nil
}

// window is where the limit's current window is. newest is the limit's
// newest stored start: a first-use window tiles from it, and a calendar
// window restarts at a staff reset inside it.
func (c Customer) window(ctx context.Context, def Definition, newest *Stored) (Window, error) {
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
		started, err := c.Q.GetLimitSubscriptionAnchor(ctx, gen.GetLimitSubscriptionAnchorParams{LimitKey: def.Key, MerchantID: c.MerchantID, CustomerID: c.CustomerID})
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
	start, err := c.Q.LatestLimitWindowStart(ctx, gen.LatestLimitWindowStartParams{
		MerchantID: c.MerchantID, CustomerID: c.CustomerID, LimitKey: def.Key, After: w.StartsAt, At: c.Now,
	})
	switch {
	case err == nil:
		w.StartsAt = start.UTC()
	case errors.Is(err, pgx.ErrNoRows):
		err = nil
	}
	return w, err
}

// stored reports whether first-use window w has its start stored.
func (c Customer) stored(ctx context.Context, key string, w Window, newest *Stored) (bool, error) {
	if newest != nil && newest.StartsAt.Equal(w.StartsAt) {
		return true, nil
	}
	if newest == nil || newest.StartsAt.Before(w.StartsAt) {
		return false, nil
	}
	_, err := c.Q.GetLimitWindow(ctx, gen.GetLimitWindowParams{MerchantID: c.MerchantID, CustomerID: c.CustomerID, LimitKey: key, WindowStartsAt: w.StartsAt})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// standing is the customer's allowance, usage and holds for one limit.
func (c Customer) standing(ctx context.Context, def Definition, base int64, newest *Stored) (billing.CustomerLimit, error) {
	line := billing.CustomerLimit{CustomerID: billing.CustomerID(c.CustomerID), Limit: def.Key, Unit: def.Unit, Capacity: base}
	w, err := c.window(ctx, def, newest)
	if err != nil {
		return line, err
	}
	if !w.Open && def.Reset.Kind != catalog.ResetRolling {
		line.Remaining = base
		return line, nil
	}
	claim := Claim{Key: def.Key, Unit: def.Unit, Reset: def.Reset, Window: w, Capacity: base, Overrun: def.Overrun}
	h := c.holder()
	s, err := h.standing(ctx, claim)
	if err != nil {
		return line, err
	}
	line.Capacity, line.Used, line.Held = s.Capacity, s.Settled, s.Held
	switch def.Reset.Kind {
	case catalog.ResetRolling:
		line.WindowStartsAt = ptr(RollingFrom(def.Reset.WindowSeconds, c.Now))
		line.ResetsAt = h.rollingResetsAt(ctx, def.Key, def.Reset)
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
	return Holder{Q: c.Q, Events: c.Events, Loaded: c.Loaded, MerchantID: c.MerchantID, CustomerID: c.CustomerID, Now: c.Now, ExceptLease: c.ExceptLease}
}

// Applies reports whether def counts a request in currency of eventType
// ("" for a host-stated request): a limit in the currency counts every one,
// a named-unit limit those its counts read. A live product grants the customer's allowance.
func Applies(def Definition, meters map[string]Meter, currency, eventType string) bool {
	if def.Meter == catalog.RatedSpendMeter {
		return moneyutil.ValidateCurrency(currency) == nil
	}
	return eventType != "" && Counts(def, meters, eventType)
}

// CurrentWindows are the claims of the limits granted now, a staff reset
// of a calendar limit applied.
func (c Customer) CurrentWindows(ctx context.Context, defs []Definition) (map[string]Claim, error) {
	c.Now = c.Now.UTC()
	capacities, err := c.capacities(ctx)
	if err != nil {
		return nil, err
	}
	latest, err := c.latest(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Claim, len(defs))
	for _, def := range defs {
		capacity, granted := c.allowance(def, capacities)
		if !granted {
			continue
		}
		w, err := c.window(ctx, def, newestOf(latest, def.Key))
		if err != nil {
			return nil, err
		}
		claim := Claim{Key: def.Key, Unit: def.Unit, Reset: def.Reset, Window: w, Capacity: capacity, Overrun: def.Overrun}
		if !w.Open {
			claim.Window, claim.Opens = Opening(def.Reset, c.Now), true
		}
		out[def.Key] = claim
	}
	return out, nil
}

// Windows places usage in its limit windows: a granted limit's; a calendar
// limit's granted or not, so a later upgrade sees the usage already
// incurred; and, while the customer does not hold it, a limit's window a
// grant of it reached: a first-use window the grant opened, or one its
// product's access overlapped. The intake applies calendar resets at each
// admitted instant.
func (c Customer) Windows(ctx context.Context, defs []Definition) (map[string]Claim, error) {
	c.Now = c.Now.UTC()
	capacities, err := c.capacities(ctx)
	if err != nil {
		return nil, err
	}
	latest, err := c.latest(ctx)
	if err != nil {
		return nil, err
	}
	var held map[string]heldUntil
	out := make(map[string]Claim, len(defs))
	for _, def := range defs {
		capacity, granted := c.allowance(def, capacities)
		claim := Claim{Key: def.Key, Unit: def.Unit, Reset: def.Reset, Capacity: capacity, Overrun: def.Overrun, Ungranted: !granted}
		newest := newestOf(latest, def.Key)
		switch {
		case def.Reset.Kind.Calendar():
			if claim.Window, err = Locate(def.Reset, nil, Anchors{}, c.Now); err != nil {
				return nil, err
			}
		case FirstUse(def.Reset):
			if !granted && newest == nil {
				continue
			}
			w, err := c.window(ctx, def, newest)
			if err != nil {
				return nil, err
			}
			if w.Open {
				if claim.Stored, err = c.stored(ctx, def.Key, w, newest); err != nil {
					return nil, err
				}
			}
			if !granted && !claim.Stored {
				continue
			}
			claim.Window = w
			if !w.Open {
				claim.Window, claim.Opens = Opening(def.Reset, c.Now), true
			}
		default:
			if !granted {
				if held == nil {
					if held, err = c.held(ctx); err != nil {
						return nil, err
					}
				}
				if _, ok := held[def.Key]; !ok {
					continue
				}
			}
			if claim.Window, err = c.window(ctx, def, nil); err != nil {
				return nil, err
			}
			if !granted && !held[def.Key].reaches(def.Reset, claim.Window, c.Now) {
				continue
			}
		}
		out[def.Key] = claim
	}
	return out, nil
}

// heldUntil is when the customer's access to a limit's product ended, among
// its access started by now.
type heldUntil struct {
	indefinite bool
	at         time.Time
}

// held is how long the customer held each product limit's product.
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
		next, err := at.window(ctx, def, nil)
		return &next, err
	}
	return nil, nil
}

// MaxUnits bounds the units one usage item can count toward a limit and
// one in-flight report can hold.
const MaxUnits = int64(1) << 53
