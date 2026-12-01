package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/http/handlers"
)

// Error codes of the catalog's nouns.
var (
	productErrors = []billing.ErrorCode{"catalog_benefit_overlap", "product_not_found", "product_tier_group_conflict", "product_tier_group_in_use", "resource_conflict", "revision_mismatch"}
	priceErrors   = []billing.ErrorCode{"catalog_benefit_overlap", "price_key_cadence_conflict", "price_key_not_found", "price_not_found", "price_not_sellable", "product_not_found", "resource_conflict", "revision_mismatch", "trial_unsupported_on_rail"}
	meterErrors   = []billing.ErrorCode{
		"default_rate_card_not_found", "invalid_param", "meter_in_use", "meter_rate_card_conflict", "rate_card_product_not_found",
		"revision_mismatch", "usage_meter_invalid", "usage_meter_not_found", "usage_rate_card_invalid",
	}
)

// catalogRoutes is what a merchant sells: products, prices, meters and their
// rate cards. A document compares object revisions before changing them.
var catalogRoutes = []Route{
	{Method: POST, Path: "/v1/catalog/apply", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ApplyCatalog", Level: LevelUpdate,
		Doc: "ApplyCatalog creates absent objects and applies changes to existing objects only at their expected_revision. " +
			"Equal declarations do nothing. Stale changes are reported in Conflicts. The rest of the document applies. " +
			"Entitlement replacements compare expected_catalog_revision as a group. Omitted objects are preserved. " +
			"Completed changes replay by their content hash. Applying a catalog is an operator action.",
		Request: &catalog.Application{}, Responses: []Reply{{200, billing.CatalogApplicationReceipt{}}}, Errors: codes(append([]billing.ErrorCode{"catalog_revision_conflict", "currency_unsupported", "event_store_required", "meter_in_use", "price_not_sellable"}, productErrors...)...), Handler: h(handlers.ApplyCatalog)},
	{Method: GET, Path: "/v1/catalog/document", Group: CatalogAdmin, Auth: AuthMerchant, Name: "GetCatalogDocument", Level: LevelRead,
		Doc: "GetCatalogDocument reads the merchant's catalog as the document ApplyCatalog takes, so applying it " +
			"changes nothing. Each product, price key, meter and limit is there with the fields that are not empty; a " +
			"price key is its current version, and an archived key with earlier versions names that version by id. Each declaration carries its current expected_revision. " +
			"Without the event store it leaves out meters, limits and rate cards.",
		Responses: []Reply{{200, catalog.Application{}}}, Handler: h(handlers.GetCatalogDocument)},

	{Method: GET, Path: "/v1/catalog/meters", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ListMeters", Level: LevelRead,
		Cache: billing.ReadMeters,
		Doc:   "ListMeters returns one page of the merchant's meters, by key.",
		Query: billing.PageRequest{}, Responses: []Reply{{200, billing.ListPage[billing.Meter]{}}}, Handler: h(handlers.ListMeters)},
	{Method: GET, Path: "/v1/catalog/meters/{key}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "GetMeter", Level: LevelRead,
		Args:      []any{""},
		Cache:     billing.ReadMeters,
		Doc:       "GetMeter reads one meter with its rate card.",
		Responses: []Reply{{200, billing.Meter{}}}, Errors: codes(meterErrors...), Handler: h(handlers.GetMeter)},
	{Method: PUT, Path: "/v1/catalog/meters/{key}", EventStore: true, Group: CatalogAdmin, Auth: AuthMerchant, Name: "SetMeter", Level: LevelUpdate,
		Args: []any{""},
		Doc: "SetMeter declares the meter under key, creating it or changing its definition, and with " +
			"params.RateCard sets or (null) removes the rate card that prices its usage. A meter with recorded " +
			"usage keeps its definition (billing.ErrConflict, code meter_in_use).",
		Request: billing.SetMeterParams{}, Responses: []Reply{{200, billing.Meter{}}}, Errors: codes(append([]billing.ErrorCode{"currency_unsupported"}, meterErrors...)...), Handler: h(handlers.SetMeter)},

	{Method: POST, Path: "/v1/catalog/products", Group: CatalogAdmin, Auth: AuthMerchant, Name: "CreateProduct", Level: LevelUpdate,
		Doc:     "CreateProduct creates a product.",
		Request: billing.CreateProductParams{}, Responses: []Reply{{201, billing.Product{}}}, Errors: codes(append([]billing.ErrorCode{"currency_unsupported"}, productErrors...)...), Handler: h(handlers.CreateProduct)},
	{Method: GET, Path: "/v1/catalog/products", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ListProducts", Level: LevelRead,
		Cache:  billing.ReadCatalog,
		Client: HandWritten,
		Doc: "ListProducts returns one page of products, newest first, each with its current prices. params.Keys " +
			"reads products by key.",
		Query: billing.ProductListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Product]{}}}, Errors: codes(productErrors...), Handler: h(handlers.ListProducts)},
	{Method: GET, Path: "/v1/catalog/products/{id}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "GetProduct", Level: LevelRead,
		Args:      []any{billing.ProductID{}},
		Cache:     billing.ReadCatalog,
		Doc:       "GetProduct reads a product with its current prices.",
		Responses: []Reply{{200, billing.Product{}}}, Errors: codes(productErrors...), Handler: h(handlers.GetProduct)},
	{Method: PATCH, Path: "/v1/catalog/products/{id}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "UpdateProduct", Level: LevelUpdate,
		Args:    []any{billing.ProductID{}},
		Doc:     "UpdateProduct changes a product's fields; omitted ones keep their values.",
		Request: billing.UpdateProductParams{}, Responses: []Reply{{200, billing.Product{}}}, Errors: codes(append([]billing.ErrorCode{"currency_unsupported"}, productErrors...)...), Handler: h(handlers.UpdateProduct)},
	{Method: DELETE, Path: "/v1/catalog/products/{id}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "DeleteProduct", Level: LevelUpdate,
		Args: []any{billing.ProductID{}},
		Doc: "DeleteProduct deletes a product nothing ever referred to, with its prices: reads leave it out, and " +
			"creating its key again revives it. A product a purchase, subscription, grant, access, purchase, " +
			"migration, provider write, PSP link or rate card refers to is refused (billing.ErrConflict, code " +
			"product_in_use): archive it with UpdateProduct instead. A stale ExpectedRevision is refused with " +
			"revision_mismatch.",
		Query: billing.DeleteProductParams{}, Responses: []Reply{{204, nil}}, Errors: codes(billing.CodeProductInUse, "product_not_found", "revision_mismatch"), Handler: h(handlers.DeleteProduct)},
	{Method: POST, Path: "/v1/catalog/prices", Group: CatalogAdmin, Auth: AuthMerchant, Name: "CreatePrice", Level: LevelUpdate,
		Doc: "CreatePrice creates a price on the product named by exactly one of ProductID, ProductKey and " +
			"ProductData. A price's terms never change; selling on other terms means another price.",
		Request: billing.CreatePriceParams{}, Responses: []Reply{{201, billing.Price{}}}, Errors: codes(append([]billing.ErrorCode{"currency_unsupported"}, priceErrors...)...), Handler: h(handlers.CreatePrice)},
	{Method: POST, Path: "/v1/catalog/provider-prices", Group: CatalogAdmin, Auth: AuthMerchant, Name: "CreateProviderPrice", Level: LevelUpdate,
		Doc: "CreateProviderPrice links a price a provider owns and runs to a product (a legacy NMI plan, a Stripe " +
			"price, a CCBill FlexForm). Its terms are read from the provider, declared for CCBill, and for an " +
			"NMI plan NMI does not answer for until it does; nothing is written to the provider.",
		Request: billing.CreateProviderPriceParams{}, Responses: []Reply{{201, billing.Price{}}}, Errors: codes(append([]billing.ErrorCode{"provider_price_unreadable"}, priceErrors...)...), Handler: h(handlers.CreateProviderPrice)},
	{Method: GET, Path: "/v1/catalog/prices", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ListPrices", Level: LevelRead,
		Cache: billing.ReadCatalog,
		Doc: "ListPrices returns one page of prices, newest first. params.ProductKey and params.Key read prices by " +
			"key: a key's current price is its one not archived.",
		Query: billing.PriceListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Price]{}}}, Errors: codes(priceErrors...), Handler: h(handlers.ListPrices)},
	{Method: GET, Path: "/v1/catalog/prices/{id}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "GetPrice", Level: LevelRead,
		Args:      []any{billing.PriceID("")},
		Cache:     billing.ReadCatalog,
		Doc:       "GetPrice reads a price.",
		Responses: []Reply{{200, billing.Price{}}}, Errors: codes(priceErrors...), Handler: h(handlers.GetPrice)},
	{Method: GET, Path: "/v1/catalog/prices/{id}/verification", Group: CatalogAdmin, Auth: AuthMerchant, Name: "VerifyPrice", Level: LevelRead,
		Args: []any{billing.PriceID("")},
		Doc: "VerifyPrice reads a price and, for a provider price, its terms at its provider: Provider.SyncStatus " +
			"and Drift say whether they still match. It never writes, and is never answered from memory.",
		Responses: []Reply{{200, billing.Price{}}}, Errors: codes(priceErrors...), Handler: h(handlers.VerifyPrice)},
	{Method: GET, Path: "/v1/catalog/prices/{id}/history", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ListPriceHistory", Level: LevelRead,
		Args: []any{billing.PriceID("")},
		Doc: "ListPriceHistory returns one page of the history of a price's key, most recent first: when the key " +
			"moved to which price, or was retired.",
		Query: billing.PageRequest{}, Responses: []Reply{{200, billing.ListPage[billing.PriceKeyMovement]{}}}, Errors: codes(priceErrors...), Handler: h(handlers.ListPriceHistory)},
	{Method: PATCH, Path: "/v1/catalog/prices/{id}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "UpdatePrice", Level: LevelUpdate,
		Args: []any{billing.PriceID("")},
		Doc: "UpdatePrice archives or restores a price, or changes its PSP links. Omitted fields keep their " +
			"values; the key and financial terms are immutable.",
		Request: billing.UpdatePriceParams{}, Responses: []Reply{{200, billing.Price{}}}, Errors: codes(priceErrors...), Handler: h(handlers.UpdatePrice)},
}
