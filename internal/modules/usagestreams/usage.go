package usagestreams

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// UsageReader is every read of what usage used that a view makes beyond
// the allowances it reads: the customer's money standing (with its pending
// usage) and what other streams hold of it. Views read nothing of usage
// but through it and allowances.Customer.
type UsageReader interface {
	// Capacity is the customer's money in a currency: its balance, pending
	// usage and running-charge accrual.
	Capacity(ctx context.Context, customer uuid.UUID, currency string) (ledger.AdmissionCapacity, error)
	// BalanceHeld is what other live streams' usage holds claim of the
	// customer's balance in a currency.
	BalanceHeld(customer uuid.UUID, currency string) int64
}

// viewAllowanceStore adapts eventstore.Store so view reads use the
// pre-aggregated limit_usage_tail instead of scanning raw usage_events.
type viewAllowanceStore struct{ *eventstore.Store }

func (s viewAllowanceStore) AllowanceUsage(ctx context.Context, floors map[billing.CustomerID]time.Time) ([]eventstore.LimitRow, error) {
	return s.Store.AllowanceUsageForView(ctx, floors)
}

// storeUsage answers a sync's views in two phases: Phase 1 reads all
// PostgreSQL state inside a short ReadSnapshot transaction (standings,
// cold posted positions, and stored allowance grants), then releases the
// transaction; Phase 2 resolves ClickHouse pending usage, Redis holds, and
// unfolded allowance usage without holding any PostgreSQL connection.
type storeUsage struct {
	v          *viewing
	currencies []string
	standings  map[string]*ledger.ViewStandings
	chargeSnap *ledger.ChargeSnapshot
	caps       map[viewKey]ledger.AdmissionCapacity
	failed     map[viewKey]error
	// admission is the admission store, nil once it did not answer; reads
	// are what it answered of each viewed customer.
	admission *admissionstate.Store
	reads     map[uuid.UUID]admissionstate.Read
	balances  map[uuid.UUID]map[string]allowances.Stored
	uses      map[uuid.UUID]map[string][]allowances.Use
	// charges are where viewed customers' allowances with overage charge
	// stand now, as billing's walk reaches it.
	charges map[uuid.UUID]map[string]allowances.ChargeStanding
}

// prefetchStandings reads the PostgreSQL money standings (and posted positions
// for cold accounts) of every customer and currency the views name inside the
// views' ReadSnapshot transaction, without calling ClickHouse.
func (u *storeUsage) prefetchStandings(ctx context.Context, keys []viewKey) error {
	u.standings = map[string]*ledger.ViewStandings{}
	u.currencies = nil
	if len(keys) == 0 {
		return nil
	}
	v := u.v
	byCurrency := map[string][]uuid.UUID{}
	for _, k := range keys {
		if _, ok := byCurrency[k.currency]; !ok {
			u.currencies = append(u.currencies, k.currency)
		}
		byCurrency[k.currency] = append(byCurrency[k.currency], k.customer)
	}
	for _, cur := range u.currencies {
		st, err := v.ledger.ReadViewStandings(ctx, v.q, byCurrency[cur], cur)
		if err != nil {
			return err
		}
		u.standings[cur] = st
	}
	return nil
}

// resolvePending fills pending usage from viewPending and ClickHouse after the
// ReadSnapshot transaction has closed.
func (u *storeUsage) resolvePending(ctx context.Context) error {
	u.caps, u.failed = map[viewKey]ledger.AdmissionCapacity{}, map[viewKey]error{}
	v := u.v
	for _, cur := range u.currencies {
		caps, failed, err := v.ledger.ResolveViewPending(ctx, v.q, u.standings[cur], u.chargeSnap)
		if err != nil {
			return err
		}
		for c, capacity := range caps {
			u.caps[viewKey{c, cur}] = capacity
		}
		for c, err := range failed {
			u.failed[viewKey{c, cur}] = err
		}
	}
	return nil
}

func (u *storeUsage) Capacity(_ context.Context, customer uuid.UUID, currency string) (ledger.AdmissionCapacity, error) {
	k := viewKey{customer, currency}
	return u.caps[k], u.failed[k]
}

// readHolds reads, in one call to the admission store, what other live
// streams hold of every viewed customer. A store out of reach leaves the
// views without them.
func (u *storeUsage) readHolds(ctx context.Context) {
	if u.admission == nil {
		return
	}
	v := u.v
	customers := v.customers
	reqs := make([]admissionstate.ReadRequest, len(customers))
	for i, c := range customers {
		reqs[i] = admissionstate.ReadRequest{Merchant: v.run.merchant, Customer: c, Except: v.run.stream.ID}
	}
	reads, err := u.admission.Read(ctx, v.run.now, reqs)
	if err != nil {
		v.run.storeDown(ctx, err)
		u.admission = nil
		return
	}
	u.reads = make(map[uuid.UUID]admissionstate.Read, len(customers))
	for i, c := range customers {
		u.reads[c] = reads[i]
	}
}

func (u *storeUsage) BalanceHeld(customer uuid.UUID, currency string) int64 {
	return u.reads[customer].Held[admissionstate.HoldKey{Allowance: catalog.BalanceAllowance, Unit: currency}]
}

// holds are what other live streams hold of each of a viewed customer's
// allowances; none when the admission store did not answer.
func (u *storeUsage) holds(customer uuid.UUID) map[string]int64 {
	return allowances.HoldsByAllowance(u.reads[customer])
}

// allowances are a viewed customer's stored allowance grants (preloaded in the
// views' PostgreSQL snapshot) and the event store's unfolded usage (read once
// via AllowanceUsageForView after the snapshot closed).
func (u *storeUsage) allowances(ctx context.Context, customer uuid.UUID) (map[string]allowances.Stored, map[string][]allowances.Use, error) {
	if u.uses != nil {
		return u.balances[customer], u.uses[customer], nil
	}
	r := u.v.run
	ids := u.v.customers
	if u.balances == nil {
		balances, err := allowances.LoadBalances(ctx, u.v.q, r.merchant, ids)
		if err != nil {
			return nil, nil, err
		}
		u.balances = balances
	}
	var store allowances.UsageStore
	if s := r.DB.EventStore(); s != nil {
		store = viewAllowanceStore{s}
	}
	uses, err := allowances.LoadUses(ctx, store, u.balances, ids, allowances.BalancedKeys(u.v.defs), r.now)
	if err != nil {
		return nil, nil, err
	}
	u.uses = uses
	return u.balances[customer], u.uses[customer], nil
}

// chargeStandings are where a viewed customer's allowances with overage
// charge stand now, by key: billing's own walk of their meters, every viewed
// customer's read at once, so a gate prices what billing bills.
func (u *storeUsage) chargeStandings(ctx context.Context, customer uuid.UUID) (map[string]allowances.ChargeStanding, error) {
	if u.charges != nil {
		return u.charges[customer], nil
	}
	charges, err := u.v.ledger.ChargeStandingsFromSnapshot(ctx, u.v.q, u.chargeSnap, u.v.customers)
	if err != nil {
		return nil, err
	}
	u.charges = charges
	return charges[customer], nil
}
