package openrails

import (
	"context"
	"errors"
	"iter"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/sdktransport"
)

// Catalog is what the merchant sells, and moving subscribers between prices.
type Catalog struct{ c *Client }

// Catalog is the handle's catalog operations.
func (c *Client) Catalog() Catalog { return Catalog{c} }

// Apply makes the merchant's catalog the document: each object it declares
// matches its declaration, whole, and each product and price key it does not
// declare is archived; applying it again changes nothing. Pass
// WithIdempotencyKey to replay a receipt across retries. When objects fail,
// the others still apply and Apply answers the receipt with a
// catalog_apply_failed *billing.StatusError whose CatalogReceipt it is. A
// merchant whose catalog source is the dashboard refuses it
// (catalog_managed_by_dashboard).
func (g Catalog) Apply(ctx context.Context, doc *catalog.Application, opts ...CallOption) (*billing.CatalogApplicationReceipt, error) {
	if doc == nil {
		doc = &catalog.Application{}
	}
	key := resolveCallOptions(opts).idempotencyKey
	receipt, err := call[*billing.CatalogApplicationReceipt](ctx, g.c, "POST /v1/catalog/apply", nil, key, doc)
	var failed *billing.StatusError
	if errors.As(err, &failed) && failed.CatalogReceipt != nil {
		receipt = failed.CatalogReceipt
	}
	return receipt, err
}

// GetDocument reads the merchant's live catalog as the document Apply takes.
func (g Catalog) GetDocument(ctx context.Context) (*catalog.Application, error) {
	return call[*catalog.Application](ctx, g.c, "GET /v1/catalog/document", nil, "", nil)
}

// CreateProduct creates a product.
func (g Catalog) CreateProduct(ctx context.Context, params billing.CreateProductParams) (*billing.Product, error) {
	return call[*billing.Product](ctx, g.c, "POST /v1/products", nil, "", params)
}

// GetProduct reads a product with its current prices.
func (g Catalog) GetProduct(ctx context.Context, id billing.ProductID) (*billing.Product, error) {
	return call[*billing.Product](ctx, g.c, "GET /v1/products/{id}", []string{id.String()}, "", nil)
}

// ListProducts lists products, newest first, with their current prices;
// params.Keys or IDs read named ones. The handle's read cache may answer
// (billing.ReadCatalog).
func (g Catalog) ListProducts(ctx context.Context, params billing.ProductListParams) iter.Seq2[billing.Product, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.Product], error) { return g.c.products(ctx, params) })
}

// UpdateProduct changes a product's fields; omitted ones keep their values.
func (g Catalog) UpdateProduct(ctx context.Context, id billing.ProductID, params billing.UpdateProductParams) (*billing.Product, error) {
	return call[*billing.Product](ctx, g.c, "PATCH /v1/products/{id}", []string{id.String()}, "", params)
}

// DeleteProduct deletes a product nothing ever referred to, with its prices.
func (g Catalog) DeleteProduct(ctx context.Context, id billing.ProductID, params billing.DeleteProductParams) (*billing.DeleteResult, error) {
	return call[*billing.DeleteResult](ctx, g.c, "DELETE /v1/products/{id}", []string{id.String()}, "", params)
}

// CreatePrice creates a fixed or metered price on a product.
func (g Catalog) CreatePrice(ctx context.Context, params billing.CreatePriceParams) (*billing.Price, error) {
	return call[*billing.Price](ctx, g.c, "POST /v1/prices", nil, "", params)
}

// GetPrice reads a price.
func (g Catalog) GetPrice(ctx context.Context, id billing.PriceID) (*billing.Price, error) {
	return call[*billing.Price](ctx, g.c, "GET /v1/prices/{id}", []string{id.String()}, "", nil)
}

// ListPrices lists prices, archived versions when asked: what a line's or a
// subscription's price was.
func (g Catalog) ListPrices(ctx context.Context, params billing.PriceListParams) iter.Seq2[billing.Price, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.Price], error) {
		return cachedRead[billing.ListPage[billing.Price]](ctx, g.c, billing.ReadCatalog, sdktransport.RoutePrices, params)
	})
}

// UpdatePrice changes a price's fields; omitted ones keep their values.
func (g Catalog) UpdatePrice(ctx context.Context, id billing.PriceID, params billing.UpdatePriceParams) (*billing.Price, error) {
	return call[*billing.Price](ctx, g.c, "PATCH /v1/prices/{id}", []string{id.String()}, "", params)
}

// PreviewMigration is what Migrate would do, writing nothing.
func (g Catalog) PreviewMigration(ctx context.Context, params billing.CreatePriceMigrationParams) (*billing.PriceMigrationPreview, error) {
	return call[*billing.PriceMigrationPreview](ctx, g.c, "POST /v1/price-migrations/preview", nil, "", params)
}

// Migrate moves the subscribers of a price, or of every version of a price
// key, to another price at their renewals.
func (g Catalog) Migrate(ctx context.Context, params billing.CreatePriceMigrationParams) (*billing.PriceMigration, error) {
	return call[*billing.PriceMigration](ctx, g.c, "POST /v1/price-migrations", nil, "", params)
}

// ListMigrations lists the merchant's price migrations, newest first.
func (g Catalog) ListMigrations(ctx context.Context, params billing.PriceMigrationListParams) iter.Seq2[billing.PriceMigration, error] {
	return paged[billing.PriceMigrationListParams, billing.PriceMigration](ctx, g.c, "GET /v1/price-migrations", &params, &params.Cursor)
}

// GetMigration reads one price migration with its moves counted.
func (g Catalog) GetMigration(ctx context.Context, id billing.PriceMigrationID) (*billing.PriceMigration, error) {
	return call[*billing.PriceMigration](ctx, g.c, "GET /v1/price-migrations/{id}", []string{id.String()}, "", nil)
}

// CancelMigration stops a migration's moves not yet applied or pushed.
func (g Catalog) CancelMigration(ctx context.Context, id billing.PriceMigrationID) (*billing.PriceMigrationCancel, error) {
	return call[*billing.PriceMigrationCancel](ctx, g.c, "POST /v1/price-migrations/{id}/cancel", []string{id.String()}, "", nil)
}

// Merchant is the merchant's own configuration and operator controls.
type Merchant struct{ c *Client }

// Merchant is the handle's merchant configuration operations.
func (c *Client) Merchant() Merchant { return Merchant{c} }

// Get reads the merchant's configuration and where each setting comes from.
func (g Merchant) Get(ctx context.Context) (*billing.MerchantConfigurationState, error) {
	return cachedRead[*billing.MerchantConfigurationState](ctx, g.c, billing.ReadMerchantConfiguration, sdktransport.RouteConfiguration, nil)
}

// Update changes the settings params names.
func (g Merchant) Update(ctx context.Context, params billing.UpdateMerchantConfigurationParams) (*billing.MerchantConfigurationState, error) {
	return call[*billing.MerchantConfigurationState](ctx, g.c, "PATCH /v1/configuration", nil, "", params)
}

// GetControls reads the merchant's operator controls, never from a cache:
// its provider writes, whether its destructive actions are armed, and the
// last change.
func (g Merchant) GetControls(ctx context.Context) (*ops.MerchantControls, error) {
	return call[*ops.MerchantControls](ctx, g.c, "GET /v1/controls", nil, "", nil)
}

// UpdateControls changes the controls params names at once and records the
// change with params.Reason; the next operation runs under them. Over HTTP
// only a person's credential changes them (person_required otherwise); in
// process, the host or the person it acts for.
func (g Merchant) UpdateControls(ctx context.Context, params ops.UpdateMerchantControlsParams) (*ops.MerchantControls, error) {
	return call[*ops.MerchantControls](ctx, g.c, "PATCH /v1/controls", nil, "", params)
}

// GetPendingActions returns the merchant's concrete staged/held actions across
// billing.actions and held customer notice jobs (while readonly), along with
// controls and totals.
func (g Merchant) GetPendingActions(ctx context.Context, params billing.PendingActionsParams) (*billing.PendingActions, error) {
	return call[*billing.PendingActions](ctx, g.c, "GET /v1/pending-actions", nil, "", params)
}

// ApprovePendingActions records operator approval on named waiting system
// actions. Per-action approval never bypasses readonly writes or a disarmed
// book; under limited writes it wakes only the approved actions immediately.
func (g Merchant) ApprovePendingActions(ctx context.Context, params billing.ApprovePendingActionsParams) (*billing.ApprovePendingActionsResult, error) {
	return call[*billing.ApprovePendingActionsResult](ctx, g.c, "POST /v1/pending-actions/approve", nil, "", params)
}

// DiscardPendingActions permanently discards named unsubmitted staged actions
// or held customer notice jobs under any write posture including readonly.
func (g Merchant) DiscardPendingActions(ctx context.Context, params billing.DiscardPendingActionsParams) (*billing.DiscardPendingActionsResult, error) {
	return call[*billing.DiscardPendingActionsResult](ctx, g.c, "POST /v1/pending-actions/discard", nil, "", params)
}

// Import lands a book declared from the host's legacy billing, keyed by its
// source ids, so a retry changes nothing. In-process calls land directly with
// no HTTP body cap; over HTTP, books past a single request's budget are paged
// transparently and their results merged.
func (g Merchant) Import(ctx context.Context, book billing.DeclaredBilling) (*billing.BillingImportResult, error) {
	if g.c == nil || g.c.transport != nil {
		return call[*billing.BillingImportResult](ctx, g.c, "POST /v1/billing-import", nil, "", book)
	}
	return g.importHTTP(ctx, book)
}
