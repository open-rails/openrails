package leases

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/modules/money"
)

// UsageReader is every read of what usage used that a view makes: the
// customer's money standing (with its pending usage) and a limit's use in a
// window. Views read nothing of usage but through it.
type UsageReader interface {
	// Capacity is the customer's money in a currency: its balance, pending
	// usage and running-charge accrual.
	Capacity(ctx context.Context, customer uuid.UUID, currency string) (money.AdmissionCapacity, error)
	// Limit is where a claim's limit stands in its window and, were it
	// refused now, when it resets.
	Limit(ctx context.Context, customer uuid.UUID, c limits.Claim) (limits.Standing, *time.Time, error)
}

// storeUsage answers a sync's views in batches: every viewed customer's
// money is read at once (prefetch, PostgreSQL alone), and their limit rows at
// once on the first limit read (PostgreSQL in the views' snapshot, then the
// event store).
type storeUsage struct {
	v       *viewing
	store   *eventstore.Store
	caps    map[viewKey]money.AdmissionCapacity
	failed  map[viewKey]error
	loaded  map[uuid.UUID][]eventstore.LimitRow
	pending map[uuid.UUID]bool
}

// prefetch reads the money of every customer and currency the views name.
func (u *storeUsage) prefetch(ctx context.Context, keys []viewKey) error {
	u.caps, u.failed = map[viewKey]money.AdmissionCapacity{}, map[viewKey]error{}
	ids := make([]uuid.UUID, 0, len(keys))
	for _, k := range keys {
		ids = append(ids, k.customer)
	}
	if len(ids) == 0 {
		return nil
	}
	v := u.v
	pending, err := v.q.PendingUsageDeliveryCustomers(ctx, gen.PendingUsageDeliveryCustomersParams{
		MerchantID: v.run.merchant, CustomerIds: ids,
	})
	if err != nil {
		return err
	}
	u.pending = make(map[uuid.UUID]bool, len(pending))
	for _, customer := range pending {
		u.pending[customer] = true
	}
	byCurrency := map[string][]uuid.UUID{}
	var currencies []string
	for _, k := range keys {
		if u.pending[k.customer] {
			continue
		}
		if _, ok := byCurrency[k.currency]; !ok {
			currencies = append(currencies, k.currency)
		}
		byCurrency[k.currency] = append(byCurrency[k.currency], k.customer)
	}
	for _, currency := range currencies {
		caps, failed, err := v.money.ViewCapacities(ctx, v.q, byCurrency[currency], currency)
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

func (u *storeUsage) Capacity(_ context.Context, customer uuid.UUID, currency string) (money.AdmissionCapacity, error) {
	k := viewKey{customer, currency}
	return u.caps[k], u.failed[k]
}

func (u *storeUsage) Limit(ctx context.Context, customer uuid.UUID, c limits.Claim) (limits.Standing, *time.Time, error) {
	v := u.v
	rows, err := u.rows(ctx, customer)
	if err != nil {
		return limits.Standing{}, nil, err
	}
	h := limits.Holder{Q: v.q, Events: u.store, Loaded: rows, MerchantID: v.run.merchant, CustomerID: customer, Now: v.run.now, ExceptLease: &v.run.lease.ID}
	s, err := h.Standing(ctx, c)
	if err != nil {
		return s, nil, err
	}
	return s, h.ResetsAt(ctx, c, s), nil
}

// rows are a viewed customer's limit rows, its consumptions' and the event
// store's: every viewed customer's, read at once, back as far as the longest
// rolling or rate limit counts. The consumptions are read in the views'
// snapshot, before the store.
func (u *storeUsage) rows(ctx context.Context, customer uuid.UUID) ([]eventstore.LimitRow, error) {
	if u.loaded != nil {
		return u.loaded[customer], nil
	}
	if u.store == nil {
		return nil, eventstore.Required("a view")
	}
	v := u.v
	r := v.run
	since := r.now
	for _, def := range v.defs {
		switch def.Reset.Kind {
		case catalog.ResetRolling:
			since = earliest(since, limits.RollingFrom(def.Reset.WindowSeconds, r.now))
		case catalog.ResetRate:
			since = earliest(since, limits.RateFrom(def.Reset.WindowSeconds, r.now))
		}
	}
	var customers []billing.CustomerID
	for _, vp := range r.p.Views {
		if !vp.CustomerID.IsZero() && !u.pending[vp.CustomerID.UUID()] && (r.Allows == nil || r.Allows(vp.CustomerID)) {
			customers = append(customers, vp.CustomerID)
		}
	}
	ids := make([]uuid.UUID, len(customers))
	for i, c := range customers {
		ids[i] = c.UUID()
	}
	consumed, err := v.q.ListConsumedUnits(ctx, gen.ListConsumedUnitsParams{MerchantID: r.merchant, CustomerIds: ids, Since: since})
	if err != nil {
		return nil, err
	}
	rows, err := u.store.LimitUsage(ctx, customers, since)
	if err != nil {
		return nil, err
	}
	for _, c := range consumed {
		rows = append(rows, eventstore.LimitRow{CustomerID: billing.CustomerID(c.CustomerID), Key: c.LimitKey, WindowStartsAt: c.WindowStartsAt.UTC(), Units: c.Units})
	}
	rows = limits.MergeRows(rows)
	u.loaded = map[uuid.UUID][]eventstore.LimitRow{}
	for _, c := range customers {
		u.loaded[c.UUID()] = []eventstore.LimitRow{}
	}
	for _, row := range rows {
		u.loaded[row.CustomerID.UUID()] = append(u.loaded[row.CustomerID.UUID()], row)
	}
	return u.loaded[customer], nil
}

func earliest(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
