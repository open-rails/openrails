package billingimport

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
)

// bookNames is what the book's subscriptions, comps and purchases name, read
// for all of them at once before any lands.
type bookNames struct {
	prices   map[billing.PriceID]*gen.BillingPrice
	bindings map[[2]uuid.UUID]bool
	products map[uuid.UUID]bool
}

func (n bookNames) price(id billing.PriceID) (*gen.BillingPrice, bool) {
	p, ok := n.prices[id]
	return p, ok
}

// bound reports whether the price binds exactly the PSP.
func (n bookNames) bound(price, psp uuid.UUID) bool { return n.bindings[[2]uuid.UUID{price, psp}] }

func (n bookNames) product(id uuid.UUID) bool { return n.products[id] }

// readNames reads the prices, their PSP bindings and the products the book
// names.
func (l *landing) readNames(ctx context.Context) (bookNames, error) {
	names := bookNames{prices: map[billing.PriceID]*gen.BillingPrice{}, bindings: map[[2]uuid.UUID]bool{}, products: map[uuid.UUID]bool{}}
	var publics []string
	asked := map[billing.PriceID]bool{}
	products := map[uuid.UUID]bool{}
	for _, s := range l.book.Subscriptions {
		if !s.Price.IsZero() && !asked[s.Price] {
			asked[s.Price] = true
			publics = append(publics, s.Price.String())
		}
		if !s.Product.IsZero() {
			products[s.Product.UUID()] = true
		}
	}
	for _, g := range l.book.AdminGrants {
		if !g.Product.IsZero() {
			products[g.Product.UUID()] = true
		}
	}
	for _, p := range l.book.Purchases {
		for _, line := range p.Lines {
			if !line.Product.IsZero() {
				products[line.Product.UUID()] = true
			}
		}
	}
	if len(publics) > 0 {
		rows, err := l.q.ListPriceStorageIDs(ctx, gen.ListPriceStorageIDsParams{MerchantID: l.merchant, Ids: publics})
		if err != nil {
			return names, fmt.Errorf("resolve the book's prices: %w", err)
		}
		ids := make([]uuid.UUID, 0, len(rows))
		for _, r := range rows {
			p, err := l.q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: l.merchant, ID: r.ID})
			if err != nil {
				return names, fmt.Errorf("read price %s: %w", r.PublicID, err)
			}
			if p.Kind != string(catalog.PriceFixed) {
				continue
			}
			names.prices[billing.PriceID(r.PublicID)] = &p
			ids = append(ids, r.ID)
		}
		if len(ids) > 0 {
			bindings, err := l.q.ListPricePSPBindings(ctx, gen.ListPricePSPBindingsParams{MerchantID: l.merchant, PriceIds: ids})
			if err != nil {
				return names, fmt.Errorf("read the book's price bindings: %w", err)
			}
			for _, b := range bindings {
				names.bindings[[2]uuid.UUID{b.PriceID, b.PspID}] = true
			}
		}
	}
	if len(products) > 0 {
		ids := make([]uuid.UUID, 0, len(products))
		for id := range products {
			ids = append(ids, id)
		}
		rows, err := l.q.ListProductsByIDs(ctx, gen.ListProductsByIDsParams{MerchantID: l.merchant, Ids: ids})
		if err != nil {
			return names, fmt.Errorf("read the book's products: %w", err)
		}
		for _, r := range rows {
			names.products[r.ID] = true
		}
	}
	return names, nil
}

// recordsOf reads what earlier runs recorded of these source ids.
func (l *landing) recordsOf(ctx context.Context, kind string, sources []string) (map[string]gen.BillingImportRecord, error) {
	out := map[string]gen.BillingImportRecord{}
	if len(sources) == 0 {
		return out, nil
	}
	rows, err := l.q.ListImportRecordsBySource(ctx, gen.ListImportRecordsBySourceParams{MerchantID: l.merchant, Kind: kind, SourceIds: sources})
	if err != nil {
		return nil, fmt.Errorf("read the book's %s records: %w", kind, err)
	}
	for _, r := range rows {
		out[r.SourceID] = r
	}
	return out, nil
}
