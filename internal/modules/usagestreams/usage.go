package usagestreams

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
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

// storeUsage answers a sync's views in batches: every viewed customer's
// money is read at once (prefetch, PostgreSQL alone), other streams' holds
// on it at once (readHolds, the admission store), and their allowance
// grants at once on the first allowance read (PostgreSQL, in the views'
// snapshot, then the event store's usage the grants have not folded).
type storeUsage struct {
	v      *viewing
	caps   map[viewKey]ledger.AdmissionCapacity
	failed map[viewKey]error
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

// prefetch reads the money of every customer and currency the views name in
// the views' snapshot.
func (u *storeUsage) prefetch(ctx context.Context, keys []viewKey) error {
	u.caps, u.failed = map[viewKey]ledger.AdmissionCapacity{}, map[viewKey]error{}
	ids := make([]uuid.UUID, 0, len(keys))
	for _, k := range keys {
		ids = append(ids, k.customer)
	}
	if len(ids) == 0 {
		return nil
	}
	v := u.v
	byCurrency := map[string][]uuid.UUID{}
	var currencies []string
	for _, k := range keys {
		if _, ok := byCurrency[k.currency]; !ok {
			currencies = append(currencies, k.currency)
		}
		byCurrency[k.currency] = append(byCurrency[k.currency], k.customer)
	}
	for _, currency := range currencies {
		caps, failed, err := v.ledger.ViewCapacities(ctx, v.q, byCurrency[currency], currency)
		if err != nil {
			return err
		}
		for c, capacity := range caps {
			u.caps[viewKey{c, currency}] = capacity
		}
		for c, err := range failed {
			u.failed[viewKey{c, currency}] = err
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
func (u *storeUsage) readHolds(ctx context.Context, keys []viewKey) {
	if u.admission == nil {
		return
	}
	v := u.v
	var customers []uuid.UUID
	for _, k := range keys {
		if !slices.Contains(customers, k.customer) {
			customers = append(customers, k.customer)
		}
	}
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

// allowances are a viewed customer's stored allowance grants and the event
// store's usage they have not folded: every viewed customer's, read at once
// (PostgreSQL in the views' snapshot, then the event store).
func (u *storeUsage) allowances(ctx context.Context, customer uuid.UUID) (map[string]allowances.Stored, map[string][]allowances.Use, error) {
	if u.balances != nil {
		return u.balances[customer], u.uses[customer], nil
	}
	r := u.v.run
	ids := u.viewed(customer)
	balances, err := allowances.LoadBalances(ctx, u.v.q, r.merchant, ids)
	if err != nil {
		return nil, nil, err
	}
	var store allowances.UsageStore
	if s := r.DB.EventStore(); s != nil {
		store = s
	}
	uses, err := allowances.LoadUses(ctx, store, balances, ids, allowances.BalancedKeys(u.v.defs), r.now)
	if err != nil {
		return nil, nil, err
	}
	u.balances, u.uses = balances, uses
	return balances[customer], uses[customer], nil
}

// viewed are the customers the sync's views name that it may read, and
// customer.
func (u *storeUsage) viewed(customer uuid.UUID) []uuid.UUID {
	r := u.v.run
	var ids []uuid.UUID
	for _, vp := range r.p.Views {
		if c := vp.CustomerID.UUID(); !vp.CustomerID.IsZero() && (r.Allows == nil || r.Allows(vp.CustomerID)) && !slices.Contains(ids, c) {
			ids = append(ids, c)
		}
	}
	if !slices.Contains(ids, customer) {
		ids = append(ids, customer)
	}
	return ids
}

// chargeStandings are where a viewed customer's allowances with overage
// charge stand now, by key: billing's own walk of their meters, every viewed
// customer's read at once, so a gate prices what billing bills.
func (u *storeUsage) chargeStandings(ctx context.Context, customer uuid.UUID) (map[string]allowances.ChargeStanding, error) {
	if u.charges != nil {
		return u.charges[customer], nil
	}
	r := u.v.run
	charges, err := u.v.ledger.ChargeStandings(ctx, u.v.q, r.merchant, u.viewed(customer), r.now)
	if err != nil {
		return nil, err
	}
	u.charges = charges
	return charges[customer], nil
}
