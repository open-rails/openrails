package guide

import (
	"context"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// Post is one post a site sells.
type Post struct{ Slug, Title string }

// SellPosts puts the site's posts on sale from code: one catalog document
// holding every product. A post left out is archived.
func SellPosts(ctx context.Context, shop *openrails.Client, posts []Post) (*billing.CatalogApplicationReceipt, error) {
	// guide:create-price
	products := map[string]catalog.ApplyProduct{}
	for _, post := range posts {
		products["post-"+post.Slug] = catalog.ApplyProduct{
			DisplayName: catalog.Value(post.Title),
			Prices: map[string]catalog.ApplyPrice{"usd": { // the price key; the id becomes post-<slug>:usd:v1
				Kind:            catalog.PriceFixed,
				Currency:        catalog.Value(catalog.Currency("USD")),
				ApplyFixedPrice: &catalog.ApplyFixedPrice{UnitAmount: catalog.Value(int64(4_990_000))}, // $4.99 in USD micros
			}},
		}
	}
	return shop.Catalog().Apply(ctx, &catalog.Application{SchemaVersion: catalog.ApplicationSchemaVersion, Products: products})
	// guide:end
}
