package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/http/handlers"
	catalogmanage "github.com/open-rails/openrails/internal/modules/catalog/manage"
)

// Error codes of the catalog's nouns. A dashboard write to a catalog that
// comes from a file is refused with catalog_managed_by_file.
var (
	productErrors = []billing.ErrorCode{"catalog_benefit_overlap", "catalog_managed_by_file", "metered_price_overlap", "product_tier_group_conflict", "product_tier_group_in_use", "resource_conflict", "resource_not_found", "revision_mismatch"}
	priceErrors   = []billing.ErrorCode{"catalog_benefit_overlap", "catalog_managed_by_file", "metered_price_overlap", "price_key_cadence_conflict", "price_not_sellable", "resource_conflict", "resource_not_found", "revision_mismatch"}
	meterErrors   = []billing.ErrorCode{
		"catalog_managed_by_file", "invalid_param", "meter_in_use", "meter_price_conflict",
		"resource_not_found", "revision_mismatch", "usage_meter_invalid",
	}
)

// catalogRoutes is what a merchant sells: products, fixed and metered prices, and meters. Its one writer is a file applied whole or the dashboard's edits, by the merchant's catalog source.
var catalogRoutes = []Route{
	{Method: POST, Path: "/v1/catalog/apply", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ApplyCatalog", Level: LevelUpdate, IdempotencyKey: true,
		Doc: "ApplyCatalog makes the catalog the document: each object it declares matches its declaration, whole " +
			"(an omitted field is its default). Omitted products and fixed offers are archived. Omitted metered offers " +
			"end prospectively after accepted usage clock skew. A metered schedule declares half-open intervals with " +
			"explicit bounds. Null leaves that side open. Established coverage is protected through the accepted clock skew. " +
			"Applying it again changes nothing. Objects apply independently: one that fails answers catalog_apply_failed, " +
			"its error's catalog_receipt naming it in Failed beside what applied. A catalog it would leave letting a customer " +
			"hold two metered prices on one meter is refused whole (metered_price_overlap). A merchant whose catalog source is the " +
			"dashboard refuses it (catalog_managed_by_dashboard). Over HTTP, a retry with the first request's " +
			"Idempotency-Key answers its receipt without applying again. Applying a catalog is an operator action.",
		Request: &catalog.Application{}, Responses: []Reply{{200, billing.CatalogApplicationReceipt{}}}, Errors: codes("catalog_apply_failed", "catalog_managed_by_dashboard", "catalog_revision_conflict", "currency_unsupported", "event_store_required", "idempotency_key_in_use", "idempotency_key_reused", "invalid_param", "meter_price_conflict", "metered_price_overlap", "resource_conflict", "service_unavailable"), Handler: h(handlers.ApplyCatalog), Service: (*catalogmanage.Service).ApplyCatalogWithKey},
	{Method: GET, Path: "/v1/catalog/document", Group: CatalogAdmin, Auth: AuthMerchant, Name: "GetCatalogDocument", Level: LevelRead,
		Doc: "GetCatalogDocument reads the merchant's live catalog as the document ApplyCatalog takes, so applying it " +
			"changes nothing. It includes live products and fixed offers, meters and allowances, plus retained metered " +
			"schedules with explicit bounds, including ended intervals and their products. It reads a catalog of any size, " +
			"past what a submitted document may hold. A document ApplyCatalog would refuse as one file, past a document's " +
			"caps or declaring what needs the event store, carries the reason in the OpenRails-Catalog-Not-Applicable " +
			"header: that catalog cannot be applied back as one file. Without the event store it leaves out metered " +
			"prices, which applying it leaves as they are, and keeps meters and allowances.",
		Responses: []Reply{{200, catalog.Application{}}}, Handler: h(handlers.GetCatalogDocument), Service: (*catalogmanage.Service).CatalogDocument},

	{Method: GET, Path: "/v1/pricing-units", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ListPricingUnits", Level: LevelRead,
		Doc: "ListPricingUnits lists the merchant's own pricing units (its configuration's pricing_units), which its prices, credit grants and " +
			"limits may count: each one's code, name, symbol and scale. One page holds them all.",
		Responses: []Reply{{200, billing.ListPage[billing.PricingUnit]{}}}, Errors: codes("service_unavailable"), Handler: h(handlers.ListUnits)},
	{Method: GET, Path: "/v1/meters", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ListMeters", Level: LevelRead,
		Doc:   "ListMeters returns one page of the merchant's meters, by key.",
		Query: billing.PageRequest{}, Responses: []Reply{{200, billing.ListPage[billing.Meter]{}}}, Handler: h(handlers.ListMeters)},
	{Method: GET, Path: "/v1/meters/{key}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "GetMeter", Level: LevelRead,
		Doc:       "GetMeter reads one meter and the identity of its current metered price.",
		Responses: []Reply{{200, billing.Meter{}}}, Errors: codes(meterErrors...), Handler: h(handlers.GetMeter)},
	{Method: PUT, Path: "/v1/meters/{key}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "SetMeter", Level: LevelUpdate,
		Doc: "SetMeter creates or edits the measurement definition under key. A meter with recorded usage " +
			"keeps its definition (billing.ErrConflict, code meter_in_use).",
		Request: billing.SetMeterParams{}, Responses: []Reply{{200, billing.Meter{}}}, Errors: codes(append([]billing.ErrorCode{"currency_unsupported"}, meterErrors...)...), Handler: h(handlers.SetMeter)},

	{Method: POST, Path: "/v1/products", Group: CatalogAdmin, Auth: AuthMerchant, Name: "CreateProduct", Level: LevelUpdate,
		Doc:     "CreateProduct creates a product.",
		Request: billing.CreateProductParams{}, Responses: []Reply{{201, billing.Product{}}}, Errors: codes(append([]billing.ErrorCode{"currency_unsupported"}, productErrors...)...), Handler: h(handlers.CreateProduct), Service: (*catalogmanage.Service).CreateProduct},
	{Method: GET, Path: "/v1/products", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ListProducts", Level: LevelRead,
		Doc: "ListProducts returns one page of products, newest first, each with its current prices. params.Keys " +
			"reads products by key.",
		Query: billing.ProductListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Product]{}}}, Errors: codes(productErrors...), Handler: h(handlers.ListProducts), Service: (*catalogmanage.Service).ListProducts},
	{Method: GET, Path: "/v1/products/{id}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "GetProduct", Level: LevelRead,
		Doc:       "GetProduct reads a product with its current prices.",
		Responses: []Reply{{200, billing.Product{}}}, Errors: codes(productErrors...), Handler: h(handlers.GetProduct), Service: (*catalogmanage.Service).GetProduct},
	{Method: PATCH, Path: "/v1/products/{id}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "UpdateProduct", Level: LevelUpdate,
		Doc:     "UpdateProduct changes a product's fields; omitted ones keep their values.",
		Request: billing.UpdateProductParams{}, Responses: []Reply{{200, billing.Product{}}}, Errors: codes(append([]billing.ErrorCode{"currency_unsupported"}, productErrors...)...), Handler: h(handlers.UpdateProduct), Service: (*catalogmanage.Service).UpdateProduct},
	{Method: DELETE, Path: "/v1/products/{id}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "DeleteProduct", Level: LevelUpdate,
		Doc: "DeleteProduct deletes a product nothing ever referred to, with its prices: reads leave it out, and " +
			"creating its key again revives it. A product a purchase, subscription, grant, access, purchase, " +
			"migration, provider write or PSP link refers to is refused (billing.ErrConflict, code " +
			"product_in_use): archive it with UpdateProduct instead. A stale ExpectedRevision is refused with " +
			"revision_mismatch.",
		Query: billing.DeleteProductParams{}, Responses: []Reply{{200, billing.DeleteResult{}}}, Errors: codes(billing.CodeProductInUse, "catalog_managed_by_file", "resource_not_found", "revision_mismatch"), Handler: h(handlers.DeleteProduct), Service: (*catalogmanage.Service).DeleteProduct},
	{Method: POST, Path: "/v1/prices", Group: CatalogAdmin, Auth: AuthMerchant, Name: "CreatePrice", Level: LevelUpdate,
		Doc: "CreatePrice creates a price on the product named by exactly one of ProductID, ProductKey and " +
			"ProductData. A fixed price defines checkout or renewal terms. A metered price defines how a meter's usage is charged: " +
			"on a product in a tier group (a plan), its holders' usage; on a product outside any, as the meter's default, " +
			"every other customer's. An undated metered replacement starts at a safe cutover and retains the earlier window. " +
			"One that lets a customer hold two prices on one meter is refused with metered_price_overlap.",
		Request: billing.CreatePriceParams{}, Responses: []Reply{{201, billing.Price{}}}, Errors: codes(append([]billing.ErrorCode{"currency_unsupported", billing.CodeEventStoreRequired, billing.CodeResourceNotFound}, priceErrors...)...), Handler: h(handlers.CreatePrice), Service: (*catalogmanage.Service).CreatePrice},
	{Method: POST, Path: "/v1/provider-prices", Group: CatalogAdmin, Auth: AuthMerchant, Name: "CreateProviderPrice", Level: LevelUpdate,
		Doc: "CreateProviderPrice links a price a provider owns and runs to a product (a legacy NMI plan, a Stripe " +
			"price, a CCBill FlexForm). Its terms are read from the provider, declared for CCBill, and for an " +
			"NMI plan NMI does not answer for until it does; nothing is written to the provider.",
		Request: billing.CreateProviderPriceParams{}, Responses: []Reply{{201, billing.Price{}}}, Errors: codes(append([]billing.ErrorCode{"provider_price_unreadable"}, priceErrors...)...), Handler: h(handlers.CreateProviderPrice)},
	{Method: GET, Path: "/v1/prices", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ListPrices", Level: LevelRead,
		Doc: "ListPrices returns one page of prices, newest first. params.ProductKey and params.Key read prices by " +
			"key: a key's current price is its one not archived.",
		Query: billing.PriceListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Price]{}}}, Errors: codes(priceErrors...), Handler: h(handlers.ListPrices), Service: (*catalogmanage.Service).ListPrices},
	{Method: GET, Path: "/v1/prices/{id}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "GetPrice", Level: LevelRead,
		Doc:       "GetPrice reads a price, including the stored effective_until of a withdrawn metered version.",
		Responses: []Reply{{200, billing.Price{}}}, Errors: codes(priceErrors...), Handler: h(handlers.GetPrice), Service: (*catalogmanage.Service).GetPrice},
	{Method: GET, Path: "/v1/prices/{id}/verification", Group: CatalogAdmin, Auth: AuthMerchant, Name: "VerifyPrice", Level: LevelRead,
		Doc: "VerifyPrice reads a price and, for a provider price, its terms at its provider: Provider.SyncStatus " +
			"and Drift say whether they still match. It never writes, and is never answered from memory.",
		Responses: []Reply{{200, billing.Price{}}}, Errors: codes(priceErrors...), Handler: h(handlers.VerifyPrice)},
	{Method: GET, Path: "/v1/prices/{id}/history", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ListPriceHistory", Level: LevelRead,
		Doc: "ListPriceHistory returns one page of the history of a price's key, most recent first: when the key " +
			"moved to which price, or was retired.",
		Query: billing.PageRequest{}, Responses: []Reply{{200, billing.ListPage[billing.PriceKeyMovement]{}}}, Errors: codes(priceErrors...), Handler: h(handlers.ListPriceHistory)},
	{Method: PATCH, Path: "/v1/prices/{id}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "UpdatePrice", Level: LevelUpdate,
		Doc: "UpdatePrice archives or restores a price, edits its sale methods, or changes a metered version's end. " +
			"Archiving a metered offer withdraws it prospectively. Retained versions return effective_until and archived=false. Omitted fields keep their " +
			"values; the key and financial terms are immutable.",
		Request: billing.UpdatePriceParams{}, Responses: []Reply{{200, billing.Price{}}}, Errors: codes(priceErrors...), Handler: h(handlers.UpdatePrice), Service: (*catalogmanage.Service).UpdatePrice},
}
