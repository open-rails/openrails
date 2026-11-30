package reconcile

import (
	"context"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
)

// declaredReads is what a book's facts read that its landing does not
// change, read once for the batch: the products and price bindings they
// name, and which of their provider ids no row held when it began.
type declaredReads struct {
	q        *gen.Queries
	merchant uuid.UUID
	products map[uuid.UUID]gen.BillingProduct
	bindings map[bindingKey]int
	held     map[providerKey]bool
	// asked are the provider ids a fact of the batch has looked up: one may
	// have landed a row since.
	asked map[providerKey]bool
}

type bindingKey struct{ price, psp uuid.UUID }

type providerKey struct {
	psp       uuid.UUID
	rail, key string
}

func providerKeyOf(f *DeclaredSubscriptionFact) providerKey {
	return providerKey{f.PspID, f.Rail, rails.SubscriptionKey(f.Rail, f.RailSubscriptionID)}
}

func readDeclared(ctx context.Context, q *gen.Queries, merchant uuid.UUID, facts []DeclaredSubscriptionFact) (*declaredReads, error) {
	r := &declaredReads{q: q, merchant: merchant, products: map[uuid.UUID]gen.BillingProduct{}, bindings: map[bindingKey]int{},
		held: map[providerKey]bool{}, asked: map[providerKey]bool{}}
	var products, prices []uuid.UUID
	subs := gen.ListSubscriptionsByPSPSubIDsParams{MerchantID: merchant}
	for i := range facts {
		f := &facts[i]
		if f.ProductID != uuid.Nil {
			products = append(products, f.ProductID)
		}
		if f.PriceID != uuid.Nil {
			prices = append(prices, f.PriceID)
		}
		if f.PspID != uuid.Nil && f.Rail != "" && f.RailSubscriptionID != "" {
			subs.PspIds, subs.Rails, subs.Refs = append(subs.PspIds, f.PspID), append(subs.Rails, f.Rail), append(subs.Refs, f.RailSubscriptionID)
		}
	}
	if products = compactIDs(products); len(products) > 0 {
		rows, err := q.ListProductsByIDs(ctx, gen.ListProductsByIDsParams{MerchantID: merchant, Ids: products})
		if err != nil {
			return nil, err
		}
		for _, p := range rows {
			r.products[p.ID] = p
		}
	}
	if prices = compactIDs(prices); len(prices) > 0 {
		rows, err := q.ListPricePSPBindings(ctx, gen.ListPricePSPBindingsParams{MerchantID: merchant, PriceIds: prices})
		if err != nil {
			return nil, err
		}
		for _, b := range rows {
			r.bindings[bindingKey{b.PriceID, b.PspID}]++
		}
	}
	if len(subs.Refs) > 0 {
		rows, err := q.ListSubscriptionsByPSPSubIDs(ctx, subs)
		if err != nil {
			return nil, err
		}
		for _, s := range rows {
			r.held[providerKey{s.AskedPspID, s.AskedRail, rails.SubscriptionKey(s.AskedRail, s.AskedRef)}] = true
		}
	}
	return r, nil
}

func compactIDs(ids []uuid.UUID) []uuid.UUID {
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	return slices.Compact(ids)
}

// product is GetProductByID.
func (r *declaredReads) product(id uuid.UUID) (gen.BillingProduct, error) {
	p, ok := r.products[id]
	if !ok {
		return p, pgx.ErrNoRows
	}
	return p, nil
}

// bound is how many bindings price has on psp.
func (r *declaredReads) bound(price, psp uuid.UUID) int { return r.bindings[bindingKey{price, psp}] }

// subscription is GetSubscriptionByPSPSubID for f: read only when a row held
// f's provider id at the start, or a fact of the batch may have landed one.
func (r *declaredReads) subscription(ctx context.Context, f *DeclaredSubscriptionFact) (gen.BillingSubscription, error) {
	k := providerKeyOf(f)
	if !r.held[k] && !r.asked[k] {
		r.asked[k] = true
		return gen.BillingSubscription{}, pgx.ErrNoRows
	}
	r.asked[k] = true
	return r.q.GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{MerchantID: r.merchant, PspID: f.PspID, Rail: f.Rail, RailSubscriptionID: f.RailSubscriptionID})
}
