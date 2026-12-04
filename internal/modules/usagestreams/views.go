package usagestreams

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/admission"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// A view is where one customer stands on every allowance its requests in one
// currency may claim, read after the sync committed and leaving out the
// syncing stream's own usage holds, which its gate counts itself.
// It reserves nothing and takes no lock. Usage is read only through
// UsageReader.
//
// Views are read once the sync's transaction committed and its events were
// inserted, in one read-only snapshot taken before any event store read:
// they cover every item whose receipt the sync answers, unless the store
// never took it. An item another sync settles meanwhile is counted at worst
// twice (its events and its usage hold), and not at all only between
// that sync's commit and its insert. What other gates settled since is what
// the gate measures as others' additions.

type viewKey struct {
	customer uuid.UUID
	currency string
}

// viewBuild is one view as the sync builds it.
type viewBuild struct {
	key   viewKey
	cap   ledger.AdmissionCapacity
	view  billing.View
	lines map[string]bool
	// none are the lines whose amount is 0 for the customer: they refuse
	// what they count.
	none       map[string]bool
	tier       billing.EffectiveTrustLevel
	spendRates map[string]float64
}

// viewing is what one sync's views read, in their snapshot.
type viewing struct {
	run    *syncRun
	ctx    context.Context
	q      *gen.Queries
	ledger *ledger.Service
	usage  *storeUsage
	defs   []allowances.Definition
	// leveled: an allowance has levels, which read the tiers customers
	// qualify on in every currency (qualifying) and the merchant's order.
	leveled    bool
	tierOrder  []string
	qualifying map[uuid.UUID]map[string][]string
	meters     map[string]allowances.Meter
	builds     map[viewKey]*viewBuild
	order      []viewKey
	rates      map[viewKey]int64
	tiers      map[viewKey]billing.EffectiveTrustLevel
	spends     map[uuid.UUID]allowances.SpendFunc
}

// spend is how a viewed customer's rated-spend allowances price its usage, one
// reader per customer so its windows' history is read once.
func (v *viewing) spend(customer uuid.UUID) allowances.SpendFunc {
	if f, ok := v.spends[customer]; ok {
		return f
	}
	if v.spends == nil {
		v.spends = map[uuid.UUID]allowances.SpendFunc{}
	}
	f := v.ledger.RatedSpend(customer, v.run.FX.Convert)
	v.spends[customer] = f
	return f
}

// views answers each ViewParams with its allowance set (null once the sync is
// past its work budget), each customer and currency named with its view, and
// each currency and event type named with its pricing, after the sync
// committed. A request it cannot answer (malformed, out of the credential's
// scope, or one whose customer's view or policy fails to resolve) is refused
// alone.
func (r *syncRun) views(ctx context.Context) error {
	if len(r.p.Views) == 0 {
		return nil
	}
	// What the views may be asked in is read before the snapshot.
	currencies := r.Ledger.UsageCurrencies()
	r.viewable = map[string]bool{}
	for _, vp := range r.p.Views {
		code := ledger.NormalizeCurrency(string(vp.Currency))
		r.viewable[code] = currencies.Supported(ctx, code)
	}
	return r.DB.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// The snapshot is taken here, before any event store read.
		q := gen.New(tx)
		if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: db.MerchantGUC, Value: r.merchant.String(), IsLocal: true}); err != nil {
			return err
		}
		d := r.DB.NewWithPgxTx(tx)
		v := &viewing{run: r, ctx: ctx, q: q, ledger: r.Ledger.WithDatabase(d),
			builds: map[viewKey]*viewBuild{}, tiers: map[viewKey]billing.EffectiveTrustLevel{}}
		v.usage = &storeUsage{v: v, admission: r.Ledger.Admission()}
		return v.answer()
	})
}

// storeDown notes an admission store out of reach: views answer without
// other streams' holds or rate allowances' counts.
func (r *syncRun) storeDown(ctx context.Context, err error) {
	if r.DB.Log != nil {
		r.DB.Log.WarnContext(ctx, "usage sync: the admission store is out of reach; views read no holds", logx.Err(err))
	}
}

func (v *viewing) answer() error {
	r, ctx := v.run, v.ctx
	var err error
	if v.defs, err = allowances.Definitions(ctx, v.q, r.merchant); err != nil {
		return err
	}
	if len(v.defs) > 0 {
		if v.meters, err = allowances.Meters(ctx, v.q, r.merchant); err != nil {
			return err
		}
		if v.leveled = allowances.Leveled(v.defs); v.leveled {
			if v.tierOrder, err = v.ledger.TierOrder(ctx); err != nil {
				return err
			}
		}
	}
	var keys []viewKey
	for _, vp := range r.p.Views {
		if r.checkView(vp) == nil {
			if k := (viewKey{vp.CustomerID.UUID(), ledger.NormalizeCurrency(string(vp.Currency))}); !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
	}
	if err := v.usage.prefetch(ctx, keys); err != nil {
		return err
	}
	if v.leveled {
		// A tier level reads the customer's highest tier in any currency.
		var customers []uuid.UUID
		for _, k := range keys {
			if !slices.Contains(customers, k.customer) {
				customers = append(customers, k.customer)
			}
		}
		if v.qualifying, err = v.ledger.CustomersQualifyingTiers(ctx, customers); err != nil {
			return err
		}
	}
	if err := v.loadRates(keys); err != nil {
		return err
	}
	v.usage.readHolds(ctx, keys)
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
		k := viewKey{vp.CustomerID.UUID(), ledger.NormalizeCurrency(string(vp.Currency))}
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
		set, err := v.allowanceSet(b, vp, eventType)
		if err != nil {
			if !isolated(err) {
				return err
			}
			refuse(i, err)
			continue
		}
		r.result.AllowanceSets[i] = set
		if p := (pricingKey{k.customer, k.currency, eventType}); eventType != "" && !slices.Contains(priced, p) {
			priced = append(priced, p)
		}
	}
	for _, k := range v.order {
		r.result.Views = append(r.result.Views, v.builds[k].view)
	}
	if len(priced) == 0 {
		return nil
	}
	var customers []uuid.UUID
	var eventTypes []string
	for _, p := range priced {
		if !slices.Contains(customers, p.customer) {
			customers = append(customers, p.customer)
		}
		if !slices.Contains(eventTypes, p.eventType) {
			eventTypes = append(eventTypes, p.eventType)
		}
	}
	prices, err := v.ledger.PricesInForce(ctx, v.q, customers, eventTypes)
	if err != nil {
		return err
	}
	for _, p := range priced {
		out, err := v.pricing(prices, p)
		if err != nil {
			return err
		}
		r.result.Pricing = append(r.result.Pricing, out)
	}
	return nil
}

// pricingKey is a customer's requests of one event type in one currency: a
// customer's plans decide its metered prices.
type pricingKey struct {
	customer            uuid.UUID
	currency, eventType string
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
	case !r.viewable[ledger.NormalizeCurrency(string(vp.Currency))]:
		return apperr.New(http.StatusBadRequest, billing.CodeCurrencyUnsupported, "currency is not supported").WithParam("currency")
	}
	return nil
}

func (v *viewing) tier(key viewKey) (billing.EffectiveTrustLevel, error) {
	if tier, ok := v.tiers[key]; ok {
		return tier, nil
	}
	tier, err := v.ledger.TrustLevel(v.ctx, billing.CustomerID(key.customer), key.currency)
	if err == nil {
		v.tiers[key] = tier
	}
	return tier, err
}

// build reads one balance and the metered allowances its customer is granted.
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
	// Spent for sure is what the balance has not taken (and, prepaid, what
	// is owed); held is what other live streams' usage holds claim of it.
	available, _, _ := admission.Balance(capacity)
	held := v.usage.BalanceHeld(k.customer, k.currency)
	b := &viewBuild{key: k, cap: capacity, tier: tier, lines: map[string]bool{}, none: map[string]bool{}, spendRates: map[string]float64{}, view: billing.View{CustomerID: billing.CustomerID(k.customer),
		Currency: catalog.Currency(k.currency), AsOf: r.now, Allowances: []billing.ViewAllowance{{Allowance: catalog.BalanceAllowance, Unit: k.currency,
			Overage: catalog.OverageRefuse, Overrun: catalog.OverrunRequireEstimate, Capacity: capacity.Balance, Used: subSat(capacity.Balance, available), Held: held,
			Remaining: subSat(available, held), DrainPerHour: v.rates[k]}}}}
	b.lines[catalog.BalanceAllowance] = true
	// A tier level reads the tiers the customer qualifies on in every
	// currency; a rated-spend allowance's those in the allowance's own.
	currencyTiers := maps.Clone(v.qualifying[k.customer])
	if currencyTiers == nil {
		currencyTiers = map[string][]string{}
	}
	if _, ok := currencyTiers[k.currency]; !ok {
		currencyTiers[k.currency] = []string{tier.TrustLevel}
	}
	tiers := []string{merchantconfig.DefaultTrustLevel}
	for _, set := range currencyTiers {
		for _, t := range set {
			if !slices.Contains(tiers, t) {
				tiers = append(tiers, t)
			}
		}
	}
	var eligible []allowances.Definition
	for _, def := range v.defs {
		if def.Restriction() {
			if moneyutil.ValidateCurrency(k.currency) != nil {
				continue
			}
			if _, read := currencyTiers[def.Currency]; len(def.Levels) > 0 && !read {
				selected, err := v.tier(viewKey{customer: k.customer, currency: def.Currency})
				if err != nil {
					return nil, err
				}
				currencyTiers[def.Currency] = []string{selected.TrustLevel}
			}
		}
		eligible = append(eligible, def)
	}
	if len(eligible) > 0 {
		balances, uses, err := v.usage.allowances(ctx, k.customer)
		if err != nil {
			return nil, err
		}
		reader := allowances.Customer{Q: v.q, MerchantID: r.merchant, CustomerID: k.customer,
			Tiers: tiers, CurrencyTiers: currencyTiers, TierOrder: v.tierOrder, Now: r.now, ExceptStream: &r.stream.ID, Spend: v.spend(k.customer),
			Admission: v.usage.admission, Holds: v.usage.holds(k.customer), Balances: balances, Uses: uses,
			Charges: func(ctx context.Context) (map[string]allowances.ChargeStanding, error) {
				return v.usage.chargeStandings(ctx, k.customer)
			},
			Period: func(ctx context.Context, unit string, at time.Time) (time.Time, time.Time, error) {
				return v.ledger.PricingPeriod(ctx, v.q, r.merchant, k.customer, unit, at)
			}}
		lines, err := reader.Standings(ctx, eligible)
		if err != nil {
			return nil, err
		}
		for _, l := range lines {
			b.view.Allowances = append(b.view.Allowances, viewLine(l))
			b.lines[l.Allowance] = true
			if l.Def.Amount == 0 {
				b.none[l.Allowance] = true
			}
		}
	}

	v.builds[k] = b
	v.order = append(v.order, k)
	return b, nil
}

// viewLine is where one allowance stands, as a view line. A window that ends is
// the gate's to switch at its end; one that never ends, or a session not yet
// open, has none.
func viewLine(l allowances.Line) billing.ViewAllowance {
	out := billing.ViewAllowance{Allowance: l.Allowance, Meter: l.Meter, Unit: l.Unit, Overage: cmp.Or(l.Def.Overage, catalog.OverageRefuse),
		Overrun:  cmp.Or(l.Def.Overrun, catalog.OverrunRequireEstimate),
		Capacity: l.Capacity, Used: l.Used, Held: l.Held, Remaining: l.Remaining, ResetsAt: l.ResetsAt, Next: l.Next}
	if period := l.Def.UsagePeriod; !allowances.Never(period) {
		out.UsagePeriod = &period
	}
	if l.WindowEndsAt != nil && l.WindowStartsAt != nil {
		out.WindowStartsAt, out.WindowEndsAt = l.WindowStartsAt, l.WindowEndsAt
	}
	return out
}

// allowanceSet selects the built view's allowances which measure this request.
func (v *viewing) allowanceSet(b *viewBuild, vp billing.ViewParams, eventType string) (*billing.AllowanceSet, error) {
	refusal, err := v.run.Admitter.Check(v.ctx, billing.CustomerID(vp.CustomerID), strings.TrimSpace(vp.Invoker),
		cmp.Or(vp.InvokerType, billing.InvokerTypeCustomer), b.key.currency)
	if err != nil {
		return nil, err
	}
	out := &billing.AllowanceSet{CustomerID: vp.CustomerID, Currency: catalog.Currency(b.key.currency),
		TrustLevel: b.tier.TrustLevel, TrustLevelSource: b.tier.Source, Refusal: refusal,
		Allowances: []string{catalog.BalanceAllowance}, SpendRates: map[string]float64{}}
	if refusal != nil {
		return out, nil
	}
	if eventType != "" {
		if granted, none := v.granted(b, eventType); !granted {
			out.Refusal = &billing.Refusal{DenyCode: billing.DenyAllowanceNotGranted, Allowance: none}
			return out, nil
		}
	}
	_, out.CreditLine, out.BalanceDenyCode = admission.Balance(b.cap)
	for _, def := range v.defs {
		if !b.lines[def.Key] || !allowances.Applies(def, v.meters, b.key.currency, eventType) {
			continue
		}
		if def.Restriction() && def.Unit != b.key.currency {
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
		out.Allowances = append(out.Allowances, def.Key)
	}
	return out, nil
}

// granted reports whether the customer holds a line on every named meter an
// allowance counting eventType counts, none of them at an amount of 0 for
// it; none names one that is. A charge allowance at 0 includes nothing and
// refuses nothing.
func (v *viewing) granted(b *viewBuild, eventType string) (bool, *string) {
	held := map[string]bool{}
	for _, def := range v.defs {
		if b.lines[def.Key] {
			held[def.Meter] = true
		}
	}
	for _, def := range v.defs {
		if def.Restriction() || def.Charge() || !allowances.Counts(def, v.meters, eventType) {
			continue
		}
		if b.none[def.Key] {
			key := def.Key
			return false, &key
		}
		if !held[def.Meter] {
			return false, nil
		}
	}
	return true, nil
}

// pricing is how a gate costs a customer's request of an event type in a
// currency: how each named-unit allowance counts it, and the money cards in
// force for the customer with their price bounds.
func (v *viewing) pricing(prices *ledger.PricesInForce, k pricingKey) (billing.ViewPricing, error) {
	currency, eventType := k.currency, k.eventType
	pinned, unpriced, err := prices.Cards(k.customer, eventType, currency)
	if err != nil {
		return billing.ViewPricing{}, err
	}
	cards, bounds, err := ledger.ViewCards(pinned)
	if err != nil {
		return billing.ViewPricing{}, err
	}
	out := billing.ViewPricing{CustomerID: billing.CustomerID(k.customer), Currency: catalog.Currency(currency), EventType: eventType, Unpriced: unpriced,
		Counts: []billing.ViewCount{}, MeteredPrices: cards, PriceBounds: bounds}
	for _, def := range v.defs {
		if def.Restriction() || !allowances.Counts(def, v.meters, eventType) {
			continue
		}
		m := v.meters[def.Meter]
		out.Counts = append(out.Counts, billing.ViewCount{Allowance: def.Key, Meter: def.Meter, EventType: m.EventType,
			ValueProperty: m.ValueProperty, Aggregation: m.Aggregation})
	}
	return out, nil
}
