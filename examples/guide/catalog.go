package guide

import (
	"context"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// SellPost puts one post on sale from code: a one-product catalog document.
func SellPost(ctx context.Context, shop *openrails.Client, slug, title string) (*billing.CatalogApplicationReceipt, error) {
	// guide:create-price
	return shop.Catalog().Apply(ctx, &catalog.Application{
		SchemaVersion: catalog.ApplicationSchemaVersion,
		Products: map[string]catalog.ApplyProduct{"post-" + slug: { // documents merge: other products stay as they are
			DisplayName: catalog.Value(title),
			Prices: map[string]catalog.ApplyPrice{"usd": { // the price key; the id becomes post-<slug>:usd:v1
				Kind:            catalog.PriceFixed,
				Currency:        catalog.Value(catalog.Currency("USD")),
				ApplyFixedPrice: &catalog.ApplyFixedPrice{UnitAmount: catalog.Value(int64(4_990_000))}, // $4.99 in USD micros
			}},
		}},
	})
	// guide:end
}
