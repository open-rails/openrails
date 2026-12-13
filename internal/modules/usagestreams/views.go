package usagestreams

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/delinquency"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/ledger"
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
	spendRates map[string]float64
}

// viewing is what one sync's views read, in their snapshot: every read but
// the event store's runs once for all the views' customers, never once a
// view.
type viewing struct {
	run    *syncRun
	ctx    context.Context
	db     *db.DB
	q      *gen.Queries
	ledger *ledger.Service
	usage  *storeUsage
	defs   []allowances.Definition
	meters map[string]allowances.Meter
	// customers are the customers of the views that may be answered, each
	// once, in the order asked.
	customers []uuid.UUID
	builds    map[viewKey]*viewBuild
	rates     map[viewKey]int64
	spends    map[uuid.UUID]allowances.SpendFunc
	// ownLimits are the viewed customers' own amounts on the merchant's
	// limits, entitled what their allowances' levels read, suspended those
	// whose usage is suspended, and delinquency their overdue accounts' states
	// (undecided, those whose policy did not read), each read once.
	ownLimits   map[uuid.UUID]map[string]int64
	entitled    map[uuid.UUID]allowances.Entitled
	suspended   map[uuid.UUID]bool
	delinquency map[delinquency.Key]delinquency.Status
	undecided   map[delinquency.Key]error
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
	v := &viewing{run: r, builds: map[viewKey]*viewBuild{}}
	v.usage = &storeUsage{v: v, admission: r.Ledger.Admission()}
	var prices *ledger.PricesInForce
	// Phase 1: read all PostgreSQL state in one short ReadSnapshot transaction,
	// then immediately release the connection before calling ClickHouse or Redis.
	err := r.DB.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		d := r.DB.NewWithPgxTx(tx)
		v.ctx, v.db, v.q, v.ledger = ctx, d, q, r.Ledger.WithDatabase(d)
		var err error
		if v.defs, err = allowances.Definitions(ctx, v.q, r.merchant); err != nil {
			return err
		}
		limits, err := v.ledger.MerchantLimits(ctx)
		if err != nil {
			return err
		}
		v.defs = slices.Concat(v.defs, limits)
		if len(v.defs) > 0 {
			if v.meters, err = allowances.Meters(ctx, v.q, r.merchant); err != nil {
				return err
			}
		}
		var keys []viewKey
		seen, named := map[viewKey]bool{}, map[uuid.UUID]bool{}
		for _, vp := range r.p.Views {
			if r.checkView(vp) != nil {
				continue
			}
			k := viewKey{vp.CustomerID.UUID(), ledger.NormalizeCurrency(string(vp.Currency))}
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
			if !named[k.customer] {
				named[k.customer] = true
				v.customers = append(v.customers, k.customer)
			}
		}
		if err := v.usage.prefetchStandings(ctx, keys); err != nil {
			return err
		}
		if err := v.loadRates(); err != nil {
			return err
		}
		if err := v.loadCustomers(keys, len(limits) > 0); err != nil {
			return err
		}
		if prices, err = v.prices(); err != nil {
			return err
		}
		if len(v.customers) > 0 && slices.ContainsFunc(v.defs, func(d allowances.Definition) bool { return !d.Credit() }) {
			if v.usage.balances, err = allowances.LoadBalances(ctx, v.q, r.merchant, v.customers); err != nil {
				return err
			}
		}
		if v.usage.chargeSnap, err = v.ledger.ReadChargeSnapshot(ctx, v.q, r.merchant, v.defs, v.customers, r.now); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Phase 2: ReadSnapshot is closed and no PostgreSQL connection is held.
	// Resolve ClickHouse pending/allowance usage, Redis holds, and build views.
	// Any rare fallback (uncached immutable price version or pricing period
	// anchor lookup) uses short auto-commit reads via r.DB.Gen(ctx).
	v.ctx, v.db, v.q, v.ledger = ctx, r.DB, r.DB.Gen(ctx), r.Ledger
	if err := v.usage.resolvePending(ctx); err != nil {
		return err
	}
	v.usage.readHolds(ctx)
	return v.answer(prices)
}

// storeDown notes an admission store out of reach: views answer without
// other streams' holds or rate allowances' counts.
func (r *syncRun) storeDown(ctx context.Context, err error) {
	if r.DB.Log != nil {
		r.DB.Log.WarnContext(ctx, "usage sync: the admission store is out of reach; views read no holds", logx.Err(err))
	}
}

func (v *viewing) answer(prices *ledger.PricesInForce) error {
	r := v.run
	// The envelope is counted first and sent whole: views take what it
	// leaves of the reply.
	out := newReply(r.result)
	answered := map[viewKey]bool{}
	priced := map[pricingKey]bool{}
	failed := map[viewKey]error{}
	// refuse answers view i with err, unless the refusal does not fit.
	refuse := func(i int, err error) bool {
		status, details := Details(err)
		if _, coded := asCoded(err); !coded {
			details.Message = "the view could not be resolved"
		}
		refusal := billing.ViewRefusal{Index: i, Status: status, Error: &details}
		if !out.take(jsonSize(refusal) + 1) {
			return false
		}
		r.result.RefusedViews = append(r.result.RefusedViews, refusal)
		return true
	}
	// The views past the work budget or the reply's are answered null and
	// asked again.
	for i, vp := range r.p.Views {
		if time.Since(r.began) > workBudget {
			break
		}
		if err := r.checkView(vp); err != nil {
			if !refuse(i, prefixParam(err, fmt.Sprintf("views[%d]", i))) {
				break
			}
			continue
		}
		k := viewKey{vp.CustomerID.UUID(), ledger.NormalizeCurrency(string(vp.Currency))}
		if err := failed[k]; err != nil {
			if !refuse(i, err) {
				break
			}
			continue
		}
		b, err := v.build(k)
		if err != nil {
			if !isolated(err) {
				return err
			}
			failed[k] = err
			if !refuse(i, err) {
				break
			}
			continue
		}
		eventType := strings.TrimSpace(deref(vp.EventType))
		set, err := v.allowanceSet(b, vp, eventType)
		if err != nil {
			if !isolated(err) {
				return err
			}
			if !refuse(i, err) {
				break
			}
			continue
		}
		// The set takes the place of its null; the customer's view and
		// pricing come with its first answer.
		size := jsonSize(set) - len("null")
		var scales map[string]int
		if !answered[k] {
			size += jsonSize(b.view) + 1
			scales = r.unitScales(b.view)
			size += jsonSize(scales)
		}
		p := pricingKey{k.customer, k.currency, eventType}
		var pricing *billing.ViewPricing
		if eventType != "" && !priced[p] {
			pr, err := v.pricing(prices, p)
			if err != nil {
				return err
			}
			pricing = &pr
			size += jsonSize(pr) + 1
		}
		if !out.take(size) {
			break
		}
		r.result.AllowanceSets[i] = set
		if !answered[k] {
			answered[k] = true
			r.result.Views = append(r.result.Views, b.view)
			for code, scale := range scales {
				if r.result.UnitScales == nil {
					r.result.UnitScales = map[string]int{}
				}
				r.result.UnitScales[code] = scale
			}
		}
		if pricing != nil {
			priced[p] = true
			r.result.Pricing = append(r.result.Pricing, *pricing)
		}
	}
	return nil
}

// unitScales are the scales of the merchant's units view names that the
// answer does not carry yet: a gate reads their amounts at them.
func (r *syncRun) unitScales(view billing.View) map[string]int {
	out := map[string]int{}
	add := func(code string) {
		if u, ok := r.reg.Unit(code); ok {
			if _, sent := r.result.UnitScales[u.Code]; !sent {
				out[u.Code] = u.Decimals
			}
		}
	}
	add(string(view.Currency))
	for _, a := range view.Allowances {
		add(a.Unit)
	}
	return out
}

// prices are the cards in force for every customer and event type the views
// ask for, read once before any is answered.
func (v *viewing) prices() (*ledger.PricesInForce, error) {
	var eventTypes []string
	for _, vp := range v.run.p.Views {
		if et := strings.TrimSpace(deref(vp.EventType)); et != "" && !slices.Contains(eventTypes, et) {
			eventTypes = append(eventTypes, et)
		}
	}
	if len(v.customers) == 0 || len(eventTypes) == 0 {
		return nil, nil
	}
	return v.ledger.PricesInForce(v.ctx, v.q, v.customers, eventTypes)
}

// reply is what a sync's answer takes of billing.MaxSyncResponseBytes: its
// envelope (stream, gates, the events' refusals and a null for each view
// asked), counted whole whatever its length, then each view answered while
// it fits. A value's length is its JSON as it stands, never shorter than the
// wire form the route writes.
type reply struct{ used int }

func newReply(envelope *billing.SyncUsageResult) *reply {
	return &reply{used: jsonSize(envelope) + 1}
}

// take counts n more bytes when they fit.
func (p *reply) take(n int) bool {
	if p.used+n > billing.MaxSyncResponseBytes {
		return false
	}
	p.used += n
	return true
}

type countWriter int

func (w *countWriter) Write(p []byte) (int, error) {
	*w += countWriter(len(p))
	return len(p), nil
}

// jsonSize is v's length as JSON without allocating a marshaled byte slice.
func jsonSize(v any) int {
	var w countWriter
	if err := json.NewEncoder(&w).Encode(v); err != nil {
		return billing.MaxSyncResponseBytes + 1
	}
	// json.Encoder.Encode appends one trailing newline.
	return max(int(w)-1, 0)
}

// pricingKey is a customer's requests of one event type in one currency: a
// customer's plans decide its metered prices.
type pricingKey struct {
	customer            uuid.UUID
	currency, eventType string
}

// rates are what the viewed customers' running charges accrue per hour, by
// currency.
func (v *viewing) loadRates() error {
	if len(v.customers) == 0 {
		return nil
	}
	rows, err := v.q.ListRunningRatesOf(v.ctx, gen.ListRunningRatesOfParams{MerchantID: v.run.merchant, CustomerIds: v.customers})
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
	case !r.viewable[ledger.NormalizeCurrency(string(vp.Currency))]:
		return apperr.New(http.StatusBadRequest, billing.CodeCurrencyUnsupported, "currency is not supported").WithParam("currency")
	}
	return nil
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
	// Spent for sure is what the balance has not taken (and, prepaid, what
	// is owed); held is what other live streams' usage holds claim of it.
	available, _, _ := admissionBalance(capacity)
	held := v.usage.BalanceHeld(k.customer, k.currency)
	w := moneyutil.Wire{Reg: r.reg}
	b := &viewBuild{key: k, cap: capacity, lines: map[string]bool{}, none: map[string]bool{}, spendRates: map[string]float64{}, view: billing.View{CustomerID: billing.CustomerID(k.customer),
		Currency: catalog.Currency(k.currency), AsOf: r.now, Allowances: []billing.ViewAllowance{{Allowance: catalog.BalanceAllowance, Unit: k.currency,
			Overage: catalog.OverageRefuse, Overrun: catalog.OverrunRequireEstimate,
			Capacity: w.Amount(capacity.Balance, k.currency), Used: w.Amount(subSat(capacity.Balance, available), k.currency),
			Held: w.Amount(held, k.currency), Remaining: w.Amount(subSat(available, held), k.currency),
			DrainPerHour: w.Amount(v.rates[k], k.currency)}}}}
	if w.Err != nil {
		return nil, w.Err
	}
	b.lines[catalog.BalanceAllowance] = true
	var eligible []allowances.Definition
	for _, def := range v.defs {
		// A credit allowance makes no line: its credit is in the balance
		// line, read for every customer at once.
		if def.Credit() || def.Restriction() && moneyutil.ValidateCurrency(k.currency) != nil {
			continue
		}
		eligible = append(eligible, def)
	}
	if len(eligible) > 0 {
		balances, uses, err := v.usage.allowances(ctx, k.customer)
		if err != nil {
			return nil, err
		}
		entitled := v.entitled[k.customer]
		reader := allowances.Customer{Q: v.q, MerchantID: r.merchant, CustomerID: k.customer, Entitled: &entitled,
			Now: r.now, ExceptStream: &r.stream.ID, Spend: v.spend(k.customer),
			Admission: v.usage.admission, Holds: v.usage.holds(k.customer), Levels: v.usage.throttleLevels(k.customer), Balances: balances, Uses: uses, OwnLimits: v.ownLimits[k.customer],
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
			line, err := viewLine(r.reg, l)
			if err != nil {
				return nil, err
			}
			b.view.Allowances = append(b.view.Allowances, line)
			b.lines[l.Allowance] = true
			if l.Def.Amount == 0 {
				b.none[l.Allowance] = true
			}
		}
	}

	v.builds[k] = b
	return b, nil
}

// viewLine is where one allowance stands, as a view line. A window that ends is
// the gate's to switch at its end; one that never ends, or a session not yet
// open, has none.
func viewLine(reg currency.Registry, l allowances.Line) (billing.ViewAllowance, error) {
	next, err := l.Next.View(reg, l.Unit)
	if err != nil {
		return billing.ViewAllowance{}, err
	}
	w := moneyutil.Wire{Reg: reg}
	out := billing.ViewAllowance{Allowance: l.Allowance, Meter: l.Meter, Unit: l.Unit, Overage: cmp.Or(l.Def.Overage, catalog.OverageRefuse),
		Overrun:      cmp.Or(l.Def.Overrun, catalog.OverrunRequireEstimate),
		Capacity:     w.Line(l.Capacity, l.Unit),
		Used:         w.Line(l.Used, l.Unit),
		Held:         w.Line(l.Held, l.Unit),
		Remaining:    w.Line(l.Remaining, l.Unit),
		DrainPerHour: w.Line(0, l.Unit),
		ResetsAt:     l.ResetsAt, Next: next}
	if period := l.Def.UsagePeriod; !allowances.Never(period) {
		out.UsagePeriod = &period
	}
	if l.WindowEndsAt != nil && l.WindowStartsAt != nil {
		out.WindowStartsAt, out.WindowEndsAt = l.WindowStartsAt, l.WindowEndsAt
	}
	return out, w.Err
}

// loadCustomers reads, once for every viewed customer, whose usage is
// suspended, which accounts are delinquent and, with allowances that make
// lines, what their levels read and their own amounts on the limits.
func (v *viewing) loadCustomers(keys []viewKey, limits bool) error {
	v.suspended = map[uuid.UUID]bool{}
	customers := v.customers
	if len(customers) == 0 {
		return nil
	}
	rows, err := v.q.ListCustomersUsageSuspension(v.ctx, gen.ListCustomersUsageSuspensionParams{MerchantID: v.run.merchant, CustomerIds: customers})
	if err != nil {
		return err
	}
	for _, r := range rows {
		v.suspended[r.CustomerID] = true
	}
	accounts := make([]delinquency.Key, len(keys))
	for i, k := range keys {
		accounts[i] = delinquency.Key{CustomerID: k.customer, Currency: k.currency}
	}
	if v.delinquency, v.undecided, err = delinquency.Statuses(v.ctx, v.db, accounts, v.run.now); err != nil {
		return err
	}
	if !slices.ContainsFunc(v.defs, func(d allowances.Definition) bool { return !d.Credit() }) {
		return nil
	}
	policy, err := entitlements.LoadDunningAccessPolicy(v.ctx, v.db)
	if err != nil {
		return err
	}
	if v.entitled, err = allowances.LoadEntitled(v.ctx, v.q, v.run.merchant, v.run.now, customers, allowances.AccessPolicy{
		SuspendDuringDunning: policy.SuspendDuringDunning,
		SuspendWhenHeld:      policy.SuspendWhenHeld,
	}); err != nil {
		return err
	}
	if limits {
		v.ownLimits, err = allowances.LoadOwnLimits(v.ctx, v.q, v.run.merchant, customers)
	}
	return err
}

// allowanceSet selects the built view's allowances which measure this request.
func (v *viewing) allowanceSet(b *viewBuild, vp billing.ViewParams, eventType string) (*billing.AllowanceSet, error) {
	var refusal *billing.Refusal
	account := delinquency.Key{CustomerID: b.key.customer, Currency: b.key.currency}
	switch {
	case v.suspended[vp.CustomerID.UUID()]:
		refusal = &billing.Refusal{DenyCode: billing.DenyUsageSuspended}
	case v.undecided[account] != nil:
		return nil, v.undecided[account]
	case v.delinquency[account].State == delinquency.StateDelinquent:
		refusal = &billing.Refusal{DenyCode: billing.DenyDelinquentUnpaidInvoice}
	}
	out := &billing.AllowanceSet{CustomerID: vp.CustomerID, Currency: catalog.Currency(b.key.currency),
		Refusal: refusal, Allowances: []string{catalog.BalanceAllowance}, SpendRates: map[string]float64{}, CreditLine: "0"}
	if refusal != nil {
		return out, nil
	}
	if eventType != "" {
		if granted, none := v.granted(b, eventType); !granted {
			out.Refusal = &billing.Refusal{DenyCode: billing.DenyAllowanceNotGranted, Allowance: none}
			return out, nil
		}
	}
	var creditLine int64
	_, creditLine, out.BalanceDenyCode = admissionBalance(b.cap)
	var err error
	if out.CreditLine, err = moneyutil.FormatWire(v.run.reg, creditLine, b.key.currency); err != nil {
		return out, err
	}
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
	cards, bounds, unpriced, err := prices.ViewCards(v.run.reg, k.customer, eventType, currency)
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

// admissionBalance gives a view's available funds, remaining credit line and
// the corresponding refusal code if a request cannot afford its estimated cost.
func admissionBalance(c ledger.AdmissionCapacity) (available, creditLine int64, deny billing.DenyCode) {
	creditLine = c.CreditLine()
	available = c.Standing() - creditLine - c.Pending
	deny = billing.DenyInsufficientBalance
	if creditLine > 0 {
		deny = billing.DenyInsufficientCredit
	} else if available <= 0 && c.OutstandingOwed > 0 {
		deny = billing.DenyOutstandingCapReached
	}
	return available, creditLine, deny
}
