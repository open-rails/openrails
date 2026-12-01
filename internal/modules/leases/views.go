package leases

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/admission"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/modules/money"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// A view is where one customer stands on every limit its requests in one
// currency may claim, read after the sync committed and leaving out the
// syncing lease's own in-flight report, which its gate counts itself. It
// reserves nothing and takes no lock. Usage is read only through
// UsageReader.
//
// Views are read once the sync's transaction committed and its events were
// inserted, in one read-only snapshot taken before any event store read:
// they cover every item whose receipt the sync answers, unless the store
// never took it. An item another sync settles meanwhile is counted at worst
// twice (its events and its in-flight line), and not at all only between
// that sync's commit and its insert. What other gates settled since is what
// the gate measures as others' additions.

type viewKey struct {
	customer uuid.UUID
	currency string
}

// viewBuild is one view as the sync builds it.
type viewBuild struct {
	key        viewKey
	cap        money.AdmissionCapacity
	view       billing.View
	lines      map[string]bool
	tier       billing.EffectiveTrustLevel
	spendRates map[string]float64
}

// viewing is what one sync's views read, in their snapshot.
type viewing struct {
	run    *syncRun
	ctx    context.Context
	q      *gen.Queries
	money  *money.MoneyService
	usage  *storeUsage
	defs   []limits.Definition
	meters map[string]limits.Meter
	builds map[viewKey]*viewBuild
	order  []viewKey
	rates  map[viewKey]int64
	tiers  map[viewKey]billing.EffectiveTrustLevel
}

// views answers each ViewParams with its limit set (null once the sync is
// past its work budget), each customer and currency named with its view, and
// each currency and event type named with its pricing, after the sync
// committed. A request it cannot answer (malformed, out of the credential's
// scope, or one whose customer's view or policy fails to resolve) is refused
// alone. A window found at capacity is recorded after the snapshot.
func (r *syncRun) views(ctx context.Context) error {
	if len(r.p.Views) == 0 {
		return nil
	}
	// What the views may be asked in is read before the snapshot.
	currencies := r.Money.UsageCurrencies()
	r.viewable = map[string]bool{}
	for _, vp := range r.p.Views {
		code := money.NormalizeCurrency(string(vp.Currency))
		r.viewable[code] = currencies.Supported(ctx, code)
	}
	var reached []reachedWindow
	err := r.DB.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// The snapshot is taken here, before any event store read.
		if _, err := gen.New(tx).SetConfig(ctx, gen.SetConfigParams{Setting: db.MerchantGUC, Value: r.merchant.String(), IsLocal: true}); err != nil {
			return err
		}
		d := r.DB.NewWithPgxTx(tx)
		v := &viewing{run: r, ctx: ctx, q: gen.New(tx), money: r.Money.WithDatabase(d),
			builds: map[viewKey]*viewBuild{}, tiers: map[viewKey]billing.EffectiveTrustLevel{}}
		v.usage = &storeUsage{v: v, store: r.DB.EventStore()}
		if err := v.answer(); err != nil {
			return err
		}
		reached = v.usage.reached
		return nil
	})
	if err != nil {
		return err
	}
	q := r.DB.Gen(ctx)
	for _, w := range reached {
		h := limits.Holder{Q: q, MerchantID: r.merchant, CustomerID: w.customer, Now: r.now}
		if err := h.Reach(ctx, w.claim, w.standing, nil); err != nil {
			return err
		}
	}
	return nil
}

func (v *viewing) answer() error {
	r, ctx := v.run, v.ctx
	var err error
	if v.defs, err = limits.Definitions(ctx, v.q, r.merchant); err != nil {
		return err
	}
	if len(v.defs) > 0 {
		if v.meters, err = limits.Meters(ctx, v.q, r.merchant); err != nil {
			return err
		}
	}
	var keys []viewKey
	for _, vp := range r.p.Views {
		if r.checkView(vp) == nil {
			if k := (viewKey{vp.CustomerID.UUID(), money.NormalizeCurrency(string(vp.Currency))}); !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
	}
	if err := v.usage.prefetch(ctx, keys); err != nil {
		return err
	}
	if err := v.loadRates(keys); err != nil {
		return err
	}
	type pricingKey struct{ currency, eventType string }
	var priced []pricingKey
	failed := map[viewKey]error{}
	refuse := func(i int, err error) {
		status, details := Details(err)
		if _, coded := asCoded(err); !coded {
			details.Message = "the view could not be resolved"
		}
		r.result.RefusedViews = append(r.result.RefusedViews, billing.ViewRefusal{Index: i, Status: status, Error: &details})
	}
	for i, vp := range r.p.Views {
		if time.Since(r.began) > workBudget {
			// The rest are answered null and asked again.
			break
		}
		if err := r.checkView(vp); err != nil {
			refuse(i, prefixParam(err, fmt.Sprintf("views[%d]", i)))
			continue
		}
		k := viewKey{vp.CustomerID.UUID(), money.NormalizeCurrency(string(vp.Currency))}
		if v.usage.pending[k.customer] {
			// Keep the previous view's age while its quota is incomplete.
			continue
		}
		if err := failed[k]; err != nil {
			refuse(i, err)
			continue
		}
		b, err := v.build(k)
		if err != nil {
			if !isolated(err) {
				return err
			}
			failed[k] = err
			refuse(i, err)
			continue
		}
		eventType := strings.TrimSpace(deref(vp.EventType))
		set, err := v.limitSet(b, vp, eventType)
		if err != nil {
			if !isolated(err) {
				return err
			}
			refuse(i, err)
			continue
		}
		r.result.LimitSets[i] = set
		if p := (pricingKey{k.currency, eventType}); eventType != "" && !slices.Contains(priced, p) {
			priced = append(priced, p)
		}
	}
	for _, k := range v.order {
		r.result.Views = append(r.result.Views, v.builds[k].view)
	}
	for _, p := range priced {
		out, err := v.pricing(p.currency, p.eventType)
		if err != nil {
			return err
		}
		r.result.Pricing = append(r.result.Pricing, out)
	}
	return nil
}

// rates are what the viewed customers' running charges accrue per hour, by
// currency.
func (v *viewing) loadRates(keys []viewKey) error {
	var customers []uuid.UUID
	for _, k := range keys {
		if !slices.Contains(customers, k.customer) {
			customers = append(customers, k.customer)
		}
	}
	if len(customers) == 0 {
		return nil
	}
	rows, err := v.q.ListRunningRatesOf(v.ctx, gen.ListRunningRatesOfParams{MerchantID: v.run.merchant, CustomerIds: customers})
	if err != nil {
		return err
	}
	v.rates = map[viewKey]int64{}
	for _, r := range rows {
		v.rates[viewKey{r.CustomerID, r.Currency}] = r.RatePerHour
	}
	return nil
}

// checkView refuses a view request no request of its attributes could be
// decided on: a currency, or a unit the merchant declares.
func (r *syncRun) checkView(vp billing.ViewParams) error {
	switch {
	case vp.CustomerID.IsZero():
		return invalid("customer_id", "customer_id is required")
	case r.Allows != nil && !r.Allows(vp.CustomerID):
		return apperr.New(http.StatusForbidden, billing.CodeServiceCredentialCustomerScopeDenied, "the credential's customer scope does not include the customer").WithParam("customer_id")
	case vp.InvokerType != "" && vp.InvokerType != billing.InvokerTypeCustomer && vp.InvokerType != billing.InvokerTypeDelegated:
		return invalid("invoker_type", `invoker_type must be "customer" or "delegated"`)
	case !r.viewable[money.NormalizeCurrency(string(vp.Currency))]:
		return apperr.New(http.StatusBadRequest, billing.CodeCurrencyUnsupported, "currency is not supported").WithParam("currency")
	}
	return nil
}

func (v *viewing) tier(key viewKey) (billing.EffectiveTrustLevel, error) {
	if tier, ok := v.tiers[key]; ok {
		return tier, nil
	}
	tier, err := v.money.TrustLevel(v.ctx, identity.CustomerID(key.customer), key.currency)
	if err == nil {
		v.tiers[key] = tier
	}
	return tier, err
}

// build reads one balance and the metered limits its customer is granted.
func (v *viewing) build(k viewKey) (*viewBuild, error) {
	if b := v.builds[k]; b != nil {
		return b, nil
	}
	r, ctx := v.run, v.ctx
	capacity, err := v.usage.Capacity(ctx, k.customer, k.currency)
	if err != nil {
		return nil, err
	}
	tier, err := v.tier(k)
	if err != nil {
		return nil, err
	}
	available, _, _ := admission.Balance(capacity)
	b := &viewBuild{key: k, cap: capacity, tier: tier, lines: map[string]bool{}, spendRates: map[string]float64{}, view: billing.View{CustomerID: billing.CustomerID(k.customer),
		Currency: catalog.Currency(k.currency), AsOf: r.now, Limits: []billing.ViewLimit{{Limit: catalog.BalanceLimit, Unit: k.currency,
			Overrun: catalog.OverrunRequireEstimate, Capacity: capacity.Balance, Held: capacity.Unposted(), Remaining: available,
			DrainPerHour: v.rates[k]}}}}
	b.lines[catalog.BalanceLimit] = true
	var eligible []limits.Definition
	var tierNames []string
	for _, def := range v.defs {
		selected := tier
		if def.Meter == catalog.RatedSpendMeter {
			if moneyutil.ValidateCurrency(k.currency) != nil {
				continue
			}
			if def.Tier != "" {
				selected, err = v.tier(viewKey{customer: k.customer, currency: def.Unit})
				if err != nil {
					return nil, err
				}
			}
		}
		if def.Tier != "" && def.Tier != selected.TrustLevel {
			continue
		}
		if def.Tier != "" && !slices.Contains(tierNames, def.Tier) {
			tierNames = append(tierNames, def.Tier)
		}
		eligible = append(eligible, def)
	}
	if len(eligible) > 0 {
		reader := limits.Customer{Q: v.q, Events: r.DB.EventStore(), MerchantID: r.merchant, CustomerID: k.customer,
			Tiers: tierNames, Now: r.now, ExceptLease: &r.lease.ID,
			Period: func(ctx context.Context, unit string, at time.Time) (time.Time, time.Time, error) {
				return v.money.PricingPeriod(ctx, v.q, r.merchant, k.customer, unit, at)
			}}
		claims, err := reader.CurrentWindows(ctx, eligible)
		if err != nil {
			return nil, err
		}
		for _, def := range eligible {
			c, ok := claims[def.Key]
			if !ok || c.Ungranted {
				continue
			}
			next, err := reader.Next(ctx, def, c.Window)
			if err != nil {
				return nil, err
			}
			if c.Opens {
				next = nil
			}
			line, err := v.line(k.customer, c, next)
			if err != nil {
				return nil, err
			}
			line.Meter = def.Meter
			b.view.Limits = append(b.view.Limits, line)
			b.lines[def.Key] = true
		}
	}

	v.builds[k] = b
	v.order = append(v.order, k)
	return b, nil
}

// line is where one claim's limit stands, as a view line.
func (v *viewing) line(customer uuid.UUID, c limits.Claim, next *limits.Window) (billing.ViewLimit, error) {
	s, resets, err := v.usage.Limit(v.ctx, customer, c)
	if err != nil {
		return billing.ViewLimit{}, err
	}
	reset := c.Reset
	out := billing.ViewLimit{Limit: c.Key, Unit: c.Unit, Reset: &reset, Overrun: cmp.Or(c.Overrun, catalog.OverrunRequireEstimate),
		Capacity: s.Capacity, Used: s.Settled, Held: s.Held, Remaining: s.Remaining(), ResetsAt: resets}
	// A window that ends is the gate's to switch at its end; one that never
	// ends, or a session not yet open, has none.
	if c.Window.EndsAt != nil && !c.Opens && c.Reset.Kind != catalog.ResetRolling {
		start, end := c.Window.StartsAt, *c.Window.EndsAt
		out.WindowStartsAt, out.WindowEndsAt = &start, &end
	}
	if next != nil {
		out.Next = &billing.ViewWindow{Remaining: c.Capacity}
		if !next.StartsAt.IsZero() {
			start := next.StartsAt
			out.Next.StartsAt, out.Next.EndsAt = &start, next.EndsAt
		}
	}
	return out, nil
}

// limitSet selects the built view's limits which measure this request.
func (v *viewing) limitSet(b *viewBuild, vp billing.ViewParams, eventType string) (*billing.LimitSet, error) {
	refusal, err := v.run.Admitter.Check(v.ctx, identity.CustomerID(vp.CustomerID), strings.TrimSpace(vp.Invoker),
		cmp.Or(vp.InvokerType, billing.InvokerTypeCustomer), b.key.currency)
	if err != nil {
		return nil, err
	}
	out := &billing.LimitSet{CustomerID: vp.CustomerID, Currency: catalog.Currency(b.key.currency),
		TrustLevel: b.tier.TrustLevel, TrustLevelSource: b.tier.Source, Refusal: refusal,
		Limits: []string{catalog.BalanceLimit}, SpendRates: map[string]float64{}}
	if refusal != nil {
		return out, nil
	}
	_, out.CreditLine, out.BalanceDenyCode = admission.Balance(b.cap)
	for _, def := range v.defs {
		if !b.lines[def.Key] || !limits.Applies(def, v.meters, b.key.currency, eventType) {
			continue
		}
		if def.Meter == catalog.RatedSpendMeter && def.Unit != b.key.currency {
			rate, ok := b.spendRates[def.Unit]
			if !ok {
				if v.run.FX == nil {
					return nil, fmt.Errorf("FX conversion required for %s -> %s", b.key.currency, def.Unit)
				}
				q, err := v.run.FX.Quote(v.ctx, b.key.currency, def.Unit)
				if err != nil {
					return nil, err
				}
				rate, b.spendRates[def.Unit] = q.Rate, q.Rate
			}
			out.SpendRates[def.Unit] = rate
		}
		out.Limits = append(out.Limits, def.Key)
	}
	return out, nil
}

// pricing is how a gate costs a request of eventType in currency: how each
// named-unit limit counts it, and the money cards in force with their price
// bounds.
func (v *viewing) pricing(currency, eventType string) (billing.ViewPricing, error) {
	pinned, err := v.money.CardsInForce(v.ctx, v.q, eventType, currency)
	if err != nil {
		return billing.ViewPricing{}, err
	}
	cards, bounds, err := money.ViewCards(pinned)
	if err != nil {
		return billing.ViewPricing{}, err
	}
	out := billing.ViewPricing{Currency: catalog.Currency(currency), EventType: eventType, Counts: []billing.ViewCount{}, MeteredPrices: cards, PriceBounds: bounds}
	for _, def := range v.defs {
		if def.Meter == catalog.RatedSpendMeter || !limits.Counts(def, v.meters, eventType) {
			continue
		}
		m := v.meters[def.Meter]
		out.Counts = append(out.Counts, billing.ViewCount{Limit: def.Key, Meter: def.Meter, EventType: m.EventType,
			ValueProperty: m.ValueProperty, Aggregation: m.Aggregation})
	}
	return out, nil
}
