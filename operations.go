package openrails

import (
	"context"
	"errors"
	"iter"

	"github.com/google/uuid"
	"github.com/open-rails/helpers/eventlog"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/service"
)

// The operations, by task. Each names its route and, in process, the
// service call that route's handler makes.

const (
	routeProducts      = "GET /v1/products"
	routePrices        = "GET /v1/prices"
	routeCheck         = "POST /v1/entitlements/check"
	routeConfiguration = "GET /v1/configuration"
	routeStartCharge   = "POST /v1/usage-sessions"
	routeStopCharge    = "POST /v1/usage-sessions/{reference}/stop"
)

// paged pages a list route for *params, each page read by direct in
// process.
func paged[P, T any](ctx context.Context, c *Client, route string, params *P, cursor *string, direct func(*service.Service, context.Context, P) (billing.ListPage[T], error)) iter.Seq2[T, error] {
	return pages(cursor, func() (billing.ListPage[T], error) {
		return call(ctx, c, route, nil, "", *params, func(ctx context.Context, s *service.Service) (billing.ListPage[T], error) {
			return direct(s, ctx, *params)
		})
	})
}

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
	receipt, err := call(ctx, g.c, "POST /v1/catalog/apply", nil, key, doc, func(ctx context.Context, s *service.Service) (*billing.CatalogApplicationReceipt, error) {
		return s.ApplyCatalogWithKey(ctx, key, *doc)
	})
	var failed *billing.StatusError
	if errors.As(err, &failed) && failed.CatalogReceipt != nil {
		receipt = failed.CatalogReceipt
	}
	return receipt, err
}

// GetDocument reads the merchant's live catalog as the document Apply takes.
func (g Catalog) GetDocument(ctx context.Context) (*catalog.Application, error) {
	return call(ctx, g.c, "GET /v1/catalog/document", nil, "", nil, func(ctx context.Context, s *service.Service) (*catalog.Application, error) {
		return s.CatalogDocument(ctx)
	})
}

// CreateProduct creates a product.
func (g Catalog) CreateProduct(ctx context.Context, params billing.CreateProductParams) (*billing.Product, error) {
	return call(ctx, g.c, "POST /v1/products", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.Product, error) {
		return s.CreateProduct(ctx, params)
	})
}

// GetProduct reads a product with its current prices.
func (g Catalog) GetProduct(ctx context.Context, id billing.ProductID) (*billing.Product, error) {
	return call(ctx, g.c, "GET /v1/products/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Product, error) {
		return s.GetProduct(ctx, id)
	})
}

// ListProducts lists products, newest first, with their current prices;
// params.Keys or IDs read named ones. The handle's read cache may answer
// (billing.ReadCatalog).
func (g Catalog) ListProducts(ctx context.Context, params billing.ProductListParams) iter.Seq2[billing.Product, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.Product], error) { return g.c.products(ctx, params) })
}

// UpdateProduct changes a product's fields; omitted ones keep their values.
func (g Catalog) UpdateProduct(ctx context.Context, id billing.ProductID, params billing.UpdateProductParams) (*billing.Product, error) {
	return call(ctx, g.c, "PATCH /v1/products/{id}", []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (*billing.Product, error) {
		return s.UpdateProduct(ctx, id, params)
	})
}

// DeleteProduct deletes a product nothing ever referred to, with its prices.
func (g Catalog) DeleteProduct(ctx context.Context, id billing.ProductID, params billing.DeleteProductParams) (*billing.DeleteResult, error) {
	return call(ctx, g.c, "DELETE /v1/products/{id}", []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (*billing.DeleteResult, error) {
		if err := s.DeleteProduct(ctx, id, params); err != nil {
			return nil, err
		}
		return &billing.DeleteResult{ID: id.String(), Deleted: true}, nil
	})
}

// CreatePrice creates a fixed or metered price on a product.
func (g Catalog) CreatePrice(ctx context.Context, params billing.CreatePriceParams) (*billing.Price, error) {
	return call(ctx, g.c, "POST /v1/prices", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.Price, error) {
		return s.CreatePrice(ctx, params)
	})
}

// GetPrice reads a price.
func (g Catalog) GetPrice(ctx context.Context, id billing.PriceID) (*billing.Price, error) {
	return call(ctx, g.c, "GET /v1/prices/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Price, error) {
		return s.GetPrice(ctx, id)
	})
}

// ListPrices lists prices, archived versions when asked: what a line's or a
// subscription's price was.
func (g Catalog) ListPrices(ctx context.Context, params billing.PriceListParams) iter.Seq2[billing.Price, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.Price], error) {
		return cachedRead[billing.ListPage[billing.Price]](ctx, g.c, readPrices, params)
	})
}

// UpdatePrice changes a price's fields; omitted ones keep their values.
func (g Catalog) UpdatePrice(ctx context.Context, id billing.PriceID, params billing.UpdatePriceParams) (*billing.Price, error) {
	return call(ctx, g.c, "PATCH /v1/prices/{id}", []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (*billing.Price, error) {
		return s.UpdatePrice(ctx, id, params)
	})
}

// PreviewMigration is what Migrate would do, writing nothing.
func (g Catalog) PreviewMigration(ctx context.Context, params billing.CreatePriceMigrationParams) (*billing.PriceMigrationPreview, error) {
	return call(ctx, g.c, "POST /v1/price-migrations/preview", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.PriceMigrationPreview, error) {
		return s.PreviewPriceMigration(ctx, params)
	})
}

// Migrate moves the subscribers of a price, or of every version of a price
// key, to another price at their renewals.
func (g Catalog) Migrate(ctx context.Context, params billing.CreatePriceMigrationParams) (*billing.PriceMigration, error) {
	return call(ctx, g.c, "POST /v1/price-migrations", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.PriceMigration, error) {
		return s.CreatePriceMigration(ctx, params)
	})
}

// ListMigrations lists the merchant's price migrations, newest first.
func (g Catalog) ListMigrations(ctx context.Context, params billing.PriceMigrationListParams) iter.Seq2[billing.PriceMigration, error] {
	return paged(ctx, g.c, "GET /v1/price-migrations", &params, &params.Cursor, (*service.Service).ListPriceMigrations)
}

// GetMigration reads one price migration with its moves counted.
func (g Catalog) GetMigration(ctx context.Context, id billing.PriceMigrationID) (*billing.PriceMigration, error) {
	return call(ctx, g.c, "GET /v1/price-migrations/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.PriceMigration, error) {
		return s.GetPriceMigration(ctx, id)
	})
}

// CancelMigration stops a migration's moves not yet applied or pushed.
func (g Catalog) CancelMigration(ctx context.Context, id billing.PriceMigrationID) (*billing.PriceMigrationCancel, error) {
	return call(ctx, g.c, "POST /v1/price-migrations/{id}/cancel", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.PriceMigrationCancel, error) {
		return s.CancelPriceMigration(ctx, id)
	})
}

// Entitlements is what customers may use: the content gate and comps.
type Entitlements struct{ c *Client }

// Entitlements is the handle's entitlement operations.
func (c *Client) Entitlements() Entitlements { return Entitlements{c} }

// Check is the content gate: which of params.Entitlements the customer
// holds, the keys it holds under params.Prefixes, at params.At (zero: now),
// and with params.Tenure each key's elapsed access. A remote APIKey handle
// answers a current exact-key check from its entitlement cache when every
// key is allowed there (EntitlementCheckCacheOptions), unless Uncached.
func (g Entitlements) Check(ctx context.Context, params billing.CheckEntitlementsParams) (*billing.EntitlementCheck, error) {
	if g.c != nil && g.c.engine == nil {
		return g.c.checkEntitlements(ctx, params, !g.c.uncached)
	}
	return call(ctx, g.c, routeCheck, nil, "", params, func(ctx context.Context, s *service.Service) (*billing.EntitlementCheck, error) {
		return s.CheckEntitlements(ctx, params)
	})
}

// List lists the keys customers hold at params.At: those params.CustomerIDs
// names, or the holders of the one key params.Entitlements names.
func (g Entitlements) List(ctx context.Context, params billing.EntitlementListParams) iter.Seq2[billing.CustomerEntitlement, error] {
	return paged(ctx, g.c, "GET /v1/entitlements", &params, &params.Cursor, (*service.Service).ListEntitlements)
}

// CreateGrant grants one product free to one customer. Pass WithIdempotencyKey
// (required) so retries replay the same grant.
func (g Entitlements) CreateGrant(ctx context.Context, params billing.CreateEntitlementGrantParams, opts ...CallOption) (*billing.EntitlementGrant, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call(ctx, g.c, "POST /v1/entitlement-grants", nil, key, params, func(ctx context.Context, s *service.Service) (*billing.EntitlementGrant, error) {
		return s.CreateProductAccess(ctx, key, params)
	})
}

// Grant grants products free (comps and trials), across customers, all or
// none. Pass WithIdempotencyKey (required) so retries replay the same grants.
func (g Entitlements) Grant(ctx context.Context, grants []billing.CreateEntitlementGrantParams, opts ...CallOption) ([]billing.EntitlementGrant, error) {
	key := resolveCallOptions(opts).idempotencyKey
	out, err := call(ctx, g.c, "POST /v1/entitlement-grants/batch", nil, key, billing.CreateEntitlementGrantBatchParams{Items: grants}, func(ctx context.Context, s *service.Service) (billing.CreateEntitlementGrantBatchResult, error) {
		granted, err := s.GrantProductAccess(ctx, key, grants)
		return billing.CreateEntitlementGrantBatchResult{Items: granted}, err
	})
	return out.Items, err
}

// Revoke ends a grant; one not yet started is removed. Again changes nothing.
func (g Entitlements) Revoke(ctx context.Context, id billing.EntitlementGrantID, params billing.RevokeEntitlementGrantParams) (*billing.DeleteResult, error) {
	return call(ctx, g.c, "POST /v1/entitlement-grants/{id}/revoke", []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (*billing.DeleteResult, error) {
		if err := s.RevokeProductAccess(ctx, id, params); err != nil {
			return nil, err
		}
		return &billing.DeleteResult{ID: id.String(), Deleted: true}, nil
	})
}

// ListGrants lists grants, newest first: the one to revoke.
func (g Entitlements) ListGrants(ctx context.Context, params billing.EntitlementGrantListParams) iter.Seq2[billing.EntitlementGrant, error] {
	return paged(ctx, g.c, "GET /v1/entitlement-grants", &params, &params.Cursor, (*service.Service).ListProductAccess)
}

// Customers is the merchant's customers: their accounts and credit.
type Customers struct{ c *Client }

// Customers is the handle's customer operations.
func (c *Client) Customers() Customers { return Customers{c} }

// List lists the merchant's customers, newest first.
func (g Customers) List(ctx context.Context, params billing.CustomerListParams) iter.Seq2[billing.Customer, error] {
	return paged(ctx, g.c, "GET /v1/customers", &params, &params.Cursor, (*service.Service).ListCustomers)
}

// Get reads a customer: key, contact, settings, default card and, per
// currency, balance and payment summary.
func (g Customers) Get(ctx context.Context, id billing.CustomerID) (*billing.Customer, error) {
	return call(ctx, g.c, "GET /v1/customers/{customer_id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Customer, error) {
		return s.GetCustomer(ctx, id)
	})
}

// Create makes one customer OpenRails has not billed yet and returns its
// customer record.
func (g Customers) Create(ctx context.Context, params billing.CreateCustomerParams) (*billing.Customer, error) {
	return call(ctx, g.c, "POST /v1/customers", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.Customer, error) {
		return s.CreateCustomer(ctx, params)
	})
}

// Ensure makes the customers OpenRails has not billed yet, so they are
// listed and read like any other. Again changes nothing.
func (g Customers) Ensure(ctx context.Context, ids []billing.CustomerID) error {
	_, err := call(ctx, g.c, "POST /v1/customers/batch", nil, "", billing.EnsureCustomersParams{CustomerIDs: ids}, func(ctx context.Context, s *service.Service) (billing.EnsureCustomersResult, error) {
		if err := s.EnsureCustomers(ctx, ids); err != nil {
			return billing.EnsureCustomersResult{}, err
		}
		return billing.EnsureCustomersResult{CustomerIDs: ids}, nil
	})
	return err
}

// Update changes the key and settings params names, making a customer not
// billed yet.
func (g Customers) Update(ctx context.Context, id billing.CustomerID, params billing.UpdateCustomerParams) (*billing.CustomerSettingsResult, error) {
	return call(ctx, g.c, "PATCH /v1/customers/{customer_id}", []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (*billing.CustomerSettingsResult, error) {
		return s.UpdateCustomer(ctx, id, params)
	})
}

// Delete is the customer's account deletion: its live subscriptions are
// canceled as an account deletion, then its personal data is erased. Its
// billing records stay.
func (g Customers) Delete(ctx context.Context, id billing.CustomerID) (*billing.DeleteResult, error) {
	return call(ctx, g.c, "DELETE /v1/customers/{customer_id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.DeleteResult, error) {
		if err := s.DeleteCustomer(ctx, id); err != nil {
			return nil, err
		}
		return &billing.DeleteResult{ID: id.String(), Deleted: true}, nil
	})
}

// CreateSession mints a short-lived opaque browser session (csess_) scoped
// strictly to /v1/me/* routes for one existing customer. ClientSecret is
// returned only once.
func (g Customers) CreateSession(ctx context.Context, params billing.CreateCustomerSessionParams) (*billing.CustomerSession, error) {
	return call(ctx, g.c, "POST /v1/customer-sessions", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.CustomerSession, error) {
		return s.CreateCustomerSession(ctx, params)
	})
}

// RevokeSession immediately revokes an active customer session so its bearer
// secret is rejected on subsequent /v1/me/* calls.
func (g Customers) RevokeSession(ctx context.Context, id billing.CustomerSessionID) (*billing.DeleteResult, error) {
	return call(ctx, g.c, "DELETE /v1/customer-sessions/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.DeleteResult, error) {
		return s.RevokeCustomerSession(ctx, id)
	})
}

// CreateCreditGrant grants prepaid credit to one customer. SourceID makes its
// retry answer the same grant.
func (g Customers) CreateCreditGrant(ctx context.Context, params billing.CreateCreditGrantParams) (*billing.CreditGrant, error) {
	return call(ctx, g.c, "POST /v1/credit-grants", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.CreditGrant, error) {
		return s.CreateWalletGrant(ctx, params)
	})
}

// Credit grants prepaid credit across customers, all or none: top-ups the
// host sells itself. A grant's SourceID makes its retry answer it again.
func (g Customers) Credit(ctx context.Context, grants []billing.CreateCreditGrantParams) ([]billing.CreditGrant, error) {
	out, err := call(ctx, g.c, "POST /v1/credit-grants/batch", nil, "", billing.CreateCreditGrantBatchParams{Items: grants}, func(ctx context.Context, s *service.Service) (billing.CreateCreditGrantBatchResult, error) {
		credited, err := s.CreateWalletGrants(ctx, grants)
		return billing.CreateCreditGrantBatchResult{Items: credited}, err
	})
	return out.Items, err
}

// GetCreditGrant reads one credit grant.
func (g Customers) GetCreditGrant(ctx context.Context, id billing.CreditGrantID) (*billing.CreditGrant, error) {
	return call(ctx, g.c, "GET /v1/credit-grants/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.CreditGrant, error) {
		return s.GetWalletGrant(ctx, id)
	})
}

// ListCreditGrants lists credit grants, newest first.
func (g Customers) ListCreditGrants(ctx context.Context, params billing.CreditGrantListParams) iter.Seq2[billing.CreditGrant, error] {
	return paged(ctx, g.c, "GET /v1/credit-grants", &params, &params.Cursor, (*service.Service).ListWalletGrants)
}

// GetCreditBalance reads a customer's credit balance in params.Currency.
func (g Customers) GetCreditBalance(ctx context.Context, id billing.CustomerID, params billing.GetCreditBalanceParams) (*billing.CreditBalance, error) {
	return call(ctx, g.c, "GET /v1/customers/{customer_id}/credit-balance", []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (*billing.CreditBalance, error) {
		return s.GetWallet(ctx, id, string(params.Currency))
	})
}

// ListCreditTransactions lists a customer's credit transactions in one
// currency, newest first.
func (g Customers) ListCreditTransactions(ctx context.Context, id billing.CustomerID, params billing.CreditTransactionListParams) iter.Seq2[billing.CreditTransaction, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.CreditTransaction], error) {
		return call(ctx, g.c, "GET /v1/customers/{customer_id}/credit-transactions", []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (billing.ListPage[billing.CreditTransaction], error) {
			return s.ListWalletTransactions(ctx, id, params)
		})
	})
}

// CreateToken mints an access token for params.CustomerID as the merchant's
// customer, for the host's frontend to send to the customer routes
// (billing-ui): it signs an assertion with the credential's Assertion key
// and redeems it at its TokenURL. A remote handle's only: an in-process host
// mints with its own AuthKit. A refusal carries the token endpoint's status
// and OAuth error.
func (g Customers) CreateToken(ctx context.Context, params billing.CustomerTokenParams) (*billing.CustomerToken, error) {
	return g.c.customerToken(ctx, params)
}

// Subscriptions is the merchant's subscriptions.
type Subscriptions struct{ c *Client }

// Subscriptions is the handle's subscription operations.
func (c *Client) Subscriptions() Subscriptions { return Subscriptions{c} }

// List lists subscriptions, newest first.
func (g Subscriptions) List(ctx context.Context, params billing.SubscriptionListParams) iter.Seq2[billing.Subscription, error] {
	return paged(ctx, g.c, "GET /v1/subscriptions", &params, &params.Cursor, (*service.Service).ListSubscriptions)
}

// Get reads a subscription.
func (g Subscriptions) Get(ctx context.Context, id billing.SubscriptionID) (*billing.Subscription, error) {
	return call(ctx, g.c, "GET /v1/subscriptions/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Subscription, error) {
		return s.GetSubscription(ctx, id)
	})
}

// Cancel ends a subscription from the server side (a ban, fraud): at period
// end, at once with params.RevokeAccess; params.StopDunning ends one in
// dunning.
func (g Subscriptions) Cancel(ctx context.Context, id billing.SubscriptionID, params billing.CancelSubscriptionParams) (*billing.Subscription, error) {
	return call(ctx, g.c, "POST /v1/subscriptions/{id}/cancel", []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (*billing.Subscription, error) {
		return s.CancelSubscription(ctx, id, params)
	})
}

// Checkouts is purchases the host prepares for its customers to pay.
type Checkouts struct{ c *Client }

// Checkouts is the handle's checkout operations.
func (c *Client) Checkouts() Checkouts { return Checkouts{c} }

// List lists checkout sessions, newest first.
func (g Checkouts) List(ctx context.Context, params billing.CheckoutSessionListParams) iter.Seq2[billing.CheckoutSession, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.CheckoutSession], error) {
		return call(ctx, g.c, "GET /v1/checkout-sessions", nil, "", params, func(ctx context.Context, s *service.Service) (billing.ListPage[billing.CheckoutSession], error) {
			return s.ListCheckoutSessions(ctx, billing.CustomerID{}, params)
		})
	})
}

// Preview prices a purchase for one customer: per-line refusals, the total
// and what can pay it.
func (g Checkouts) Preview(ctx context.Context, params billing.PreviewParams) (*billing.Preview, error) {
	return call(ctx, g.c, "POST /v1/checkout-sessions/preview", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.Preview, error) {
		return s.PreviewMerchantCheckoutSession(ctx, params)
	})
}

// Create prepares a purchase with its PayURL. Pass WithIdempotencyKey
// (required) so retries replay the same session.
func (g Checkouts) Create(ctx context.Context, params billing.CreateCheckoutSessionParams, opts ...CallOption) (*billing.CheckoutSession, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call(ctx, g.c, "POST /v1/checkout-sessions", nil, key, params, func(ctx context.Context, s *service.Service) (*billing.CheckoutSession, error) {
		out, _, err := s.CreateMerchantCheckoutSession(ctx, params, key)
		return out, err
	})
}

// Get reads a purchase: verify it at success_url before fulfilling.
func (g Checkouts) Get(ctx context.Context, id billing.CheckoutSessionID) (*billing.CheckoutSession, error) {
	return call(ctx, g.c, "GET /v1/checkout-sessions/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.CheckoutSession, error) {
		return s.GetMerchantCheckoutSession(ctx, id)
	})
}

// Expire abandons an open checkout session.
func (g Checkouts) Expire(ctx context.Context, id billing.CheckoutSessionID) (*billing.CheckoutSession, error) {
	return call(ctx, g.c, "POST /v1/checkout-sessions/{id}/expire", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.CheckoutSession, error) {
		return s.ExpireCheckoutSession(ctx, id, uuid.Nil)
	})
}

// Invoices is the merchant's invoices.
type Invoices struct{ c *Client }

// Invoices is the handle's invoice operations.
func (c *Client) Invoices() Invoices { return Invoices{c} }

// List lists invoices, newest first.
func (g Invoices) List(ctx context.Context, params billing.InvoiceListParams) iter.Seq2[billing.Invoice, error] {
	return paged(ctx, g.c, "GET /v1/invoices", &params, &params.Cursor, (*service.Service).ListMerchantInvoices)
}

// Preview prices lines for one customer as a merchant invoice would freeze
// them.
func (g Invoices) Preview(ctx context.Context, params billing.PreviewParams) (*billing.Preview, error) {
	return call(ctx, g.c, "POST /v1/invoices/preview", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.Preview, error) {
		return s.PreviewMerchantInvoice(ctx, params)
	})
}

// Create creates an unpaid invoice for one customer, paid later on the
// host's site, or with CollectionMethod charge_automatically charged to their
// default card and retried on the dunning policy; one in the merchant's own
// units is paid from the balance at once. Pass WithIdempotencyKey (required)
// so retries replay the same invoice.
func (g Invoices) Create(ctx context.Context, params billing.CreateInvoiceParams, opts ...CallOption) (*billing.Invoice, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call(ctx, g.c, "POST /v1/invoices", nil, key, params, func(ctx context.Context, s *service.Service) (*billing.Invoice, error) {
		out, _, err := s.CreateMerchantInvoice(ctx, params, key)
		return out, err
	})
}

// Get reads an invoice.
func (g Invoices) Get(ctx context.Context, id billing.InvoiceID) (*billing.Invoice, error) {
	return call(ctx, g.c, "GET /v1/invoices/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Invoice, error) {
		return s.GetMerchantInvoice(ctx, id)
	})
}

// Void voids an open merchant invoice.
func (g Invoices) Void(ctx context.Context, id billing.InvoiceID) (*billing.Invoice, error) {
	return call(ctx, g.c, "POST /v1/invoices/{id}/void", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Invoice, error) {
		return s.VoidMerchantInvoice(ctx, id)
	})
}

// Payments is money received and refunded.
type Payments struct{ c *Client }

// Payments is the handle's payment operations.
func (c *Client) Payments() Payments { return Payments{c} }

// List lists payments, newest first.
func (g Payments) List(ctx context.Context, params billing.PaymentListParams) iter.Seq2[billing.Payment, error] {
	return paged(ctx, g.c, "GET /v1/payments", &params, &params.Cursor, (*service.Service).ListPayments)
}

// Create records money the merchant received outside OpenRails for one invoice.
func (g Payments) Create(ctx context.Context, params billing.RecordExternalPaymentParams) (*billing.Payment, error) {
	return call(ctx, g.c, "POST /v1/payments", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.Payment, error) {
		return s.RecordExternalPaymentView(ctx, params)
	})
}

// Get reads a payment with its refunds.
func (g Payments) Get(ctx context.Context, id billing.PaymentID) (*billing.Payment, error) {
	return call(ctx, g.c, "GET /v1/payments/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Payment, error) {
		return s.GetPayment(ctx, id)
	})
}

// Refund refunds a charge through its rail: "succeeded" once the provider
// confirmed it, "pending" while it settles on its own. Pass WithIdempotencyKey
// (required) so retries replay the same refund.
func (g Payments) Refund(ctx context.Context, id billing.PaymentID, params billing.RefundPaymentParams, opts ...CallOption) (*billing.Payment, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call(ctx, g.c, "POST /v1/payments/{id}/refunds", []string{id.String()}, key, params, func(ctx context.Context, s *service.Service) (*billing.Payment, error) {
		out, _, err := s.RefundPayment(ctx, key, id, params)
		return out, err
	})
}

// UsageSessions is usage billed by time: sessions that run at a rate until
// stopped, named by the host's reference.
type UsageSessions struct{ c *Client }

// UsageSessions is the handle's usage-session operations.
func (c *Client) UsageSessions() UsageSessions { return UsageSessions{c} }

// Start starts a usage session, or answers the one its reference names with the
// same terms. On a WithTx handle it joins the host's transaction.
func (g UsageSessions) Start(ctx context.Context, params billing.StartUsageSessionParams) (*billing.UsageSession, error) {
	return call(ctx, g.c, routeStartCharge, nil, "", params, func(ctx context.Context, s *service.Service) (out *billing.UsageSession, err error) {
		if tx := g.c.tx; tx != nil {
			out, _, err = s.StartRunningChargeTx(ctx, tx, params)
		} else {
			out, _, err = s.StartRunningCharge(ctx, params)
		}
		return out, err
	})
}

// Stop stops a usage session and posts the rest of it. On a WithTx handle it joins
// the host's transaction.
func (g UsageSessions) Stop(ctx context.Context, reference string, params billing.StopUsageSessionParams) (*billing.UsageSession, error) {
	return call(ctx, g.c, routeStopCharge, []string{reference}, "", params, func(ctx context.Context, s *service.Service) (*billing.UsageSession, error) {
		if tx := g.c.tx; tx != nil {
			return s.StopRunningChargeTx(ctx, tx, reference, params)
		}
		return s.StopRunningCharge(ctx, reference, params)
	})
}

// Get reads a usage session: what it has charged so far.
func (g UsageSessions) Get(ctx context.Context, reference string) (*billing.UsageSession, error) {
	return call(ctx, g.c, "GET /v1/usage-sessions/{reference}", []string{reference}, "", nil, func(ctx context.Context, s *service.Service) (*billing.UsageSession, error) {
		return s.GetRunningCharge(ctx, reference)
	})
}

// List lists usage sessions, newest first: params.Depleted finds those to stop.
func (g UsageSessions) List(ctx context.Context, params billing.UsageSessionListParams) iter.Seq2[billing.UsageSession, error] {
	return paged(ctx, g.c, "GET /v1/usage-sessions", &params, &params.Cursor, (*service.Service).ListRunningCharges)
}

// Usage is the merchant's usage events, sent in batches. A Gate sends its
// own, with its decisions; this is for usage no gate admits.
type Usage struct{ c *Client }

// Usage is the handle's usage event operations.
func (c *Client) Usage() Usage { return Usage{c} }

// Create sends a batch of usage events (billing.UsageEvent), all of them or
// none, answering the refused ones by index. An event is its source and id:
// one sent again counts once and is answered as its first copy was, so a
// retry of a batch whose answer was lost is safe; an event with no id is
// given one, and its retry counts again.
func (g Usage) Create(ctx context.Context, params billing.CreateUsageEventsParams) (*billing.CreateUsageEventsResult, error) {
	return call(ctx, g.c, "POST /v1/usage/events", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.CreateUsageEventsResult, error) {
		return s.CreateUsageEvents(ctx, params, func(billing.CustomerID) bool { return true })
	})
}

// QueryMeter aggregates a meter's deduplicated raw usage events over
// [params.From, params.To), grouped by declared dimensions (and optionally
// "customer_id"), filtered on declared dimensions or customer, and optionally
// bucketed by params.Interval in params.Timezone.
func (g Usage) QueryMeter(ctx context.Context, key string, params billing.QueryMeterParams) (*billing.MeterQueryResult, error) {
	return call(ctx, g.c, "POST /v1/meters/{key}/query", []string{key}, "", params, func(ctx context.Context, s *service.Service) (*billing.MeterQueryResult, error) {
		return s.QueryMeter(ctx, key, params)
	})
}

// Merchant is the merchant's own configuration and operator controls.
type Merchant struct{ c *Client }

// Merchant is the handle's merchant configuration operations.
func (c *Client) Merchant() Merchant { return Merchant{c} }

// Get reads the merchant's configuration and where each setting comes from.
func (g Merchant) Get(ctx context.Context) (*billing.MerchantConfigurationState, error) {
	return cachedRead[*billing.MerchantConfigurationState](ctx, g.c, readConfiguration, nil)
}

// Update changes the settings params names.
func (g Merchant) Update(ctx context.Context, params billing.UpdateMerchantConfigurationParams) (*billing.MerchantConfigurationState, error) {
	return call(ctx, g.c, "PATCH /v1/configuration", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.MerchantConfigurationState, error) {
		return s.UpdateMerchantConfiguration(ctx, params)
	})
}

// GetControls reads the merchant's operator controls, never from a cache:
// its provider writes, whether its rebills are held, whether its
// destructive actions are armed, and the last change.
func (g Merchant) GetControls(ctx context.Context) (*ops.MerchantControls, error) {
	return call(ctx, g.c, "GET /v1/controls", nil, "", nil, func(ctx context.Context, s *service.Service) (*ops.MerchantControls, error) {
		return s.MerchantControls(ctx)
	})
}

// UpdateControls changes the controls params names at once and records the
// change with params.Reason; the next operation runs under them. Over HTTP
// only a person's credential changes them (person_required otherwise); in
// process, the host or the person it acts for.
func (g Merchant) UpdateControls(ctx context.Context, params ops.UpdateMerchantControlsParams) (*ops.MerchantControls, error) {
	return call(ctx, g.c, "PATCH /v1/controls", nil, "", params, func(ctx context.Context, s *service.Service) (*ops.MerchantControls, error) {
		return s.UpdateMerchantControls(ctx, params)
	})
}

// Import lands a book declared from the host's legacy billing, keyed by its
// source ids, so a retry changes nothing.
func (g Merchant) Import(ctx context.Context, book billing.DeclaredBilling) (*billing.BillingImportResult, error) {
	return call(ctx, g.c, "POST /v1/billing-import", nil, "", book, func(ctx context.Context, s *service.Service) (*billing.BillingImportResult, error) {
		return s.ImportBilling(ctx, book, false)
	})
}

// WebhookEndpoints manages a merchant's typed outbound webhook endpoints and
// their Vault-backed signing secrets.
type WebhookEndpoints struct{ c *Client }

// WebhookEndpoints is the handle's outbound webhook endpoint operations.
func (c *Client) WebhookEndpoints() WebhookEndpoints { return WebhookEndpoints{c} }

// Create registers a new outbound webhook endpoint and returns its signing
// secret once.
func (g WebhookEndpoints) Create(ctx context.Context, params billing.CreateWebhookEndpointParams) (*billing.WebhookEndpointWithSecret, error) {
	return call(ctx, g.c, "POST /v1/webhook-endpoints", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.WebhookEndpointWithSecret, error) {
		return s.CreateWebhookEndpoint(ctx, params)
	})
}

// List lists the merchant's active outbound webhook endpoints, newest first.
func (g WebhookEndpoints) List(ctx context.Context, params billing.WebhookEndpointListParams) iter.Seq2[billing.WebhookEndpoint, error] {
	return paged(ctx, g.c, "GET /v1/webhook-endpoints", &params, &params.Cursor, (*service.Service).ListWebhookEndpoints)
}

// Get reads one active outbound webhook endpoint without secret material.
func (g WebhookEndpoints) Get(ctx context.Context, id billing.WebhookEndpointID) (*billing.WebhookEndpoint, error) {
	return call(ctx, g.c, "GET /v1/webhook-endpoints/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.WebhookEndpoint, error) {
		return s.GetWebhookEndpoint(ctx, id)
	})
}

// Update changes mutable fields on an outbound webhook endpoint.
func (g WebhookEndpoints) Update(ctx context.Context, id billing.WebhookEndpointID, params billing.UpdateWebhookEndpointParams) (*billing.WebhookEndpoint, error) {
	return call(ctx, g.c, "PATCH /v1/webhook-endpoints/{id}", []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (*billing.WebhookEndpoint, error) {
		return s.UpdateWebhookEndpoint(ctx, id, params)
	})
}

// Delete soft-deletes an outbound webhook endpoint and deletes its signing
// secret from Vault.
func (g WebhookEndpoints) Delete(ctx context.Context, id billing.WebhookEndpointID) (*billing.DeleteResult, error) {
	return call(ctx, g.c, "DELETE /v1/webhook-endpoints/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.DeleteResult, error) {
		return s.DeleteWebhookEndpoint(ctx, id)
	})
}

// RotateSecret mints a new signing secret and returns it once, keeping the
// previous secret valid for dual-key signing during the configured grace period.
func (g WebhookEndpoints) RotateSecret(ctx context.Context, id billing.WebhookEndpointID, params billing.RotateWebhookSecretParams) (*billing.WebhookEndpointWithSecret, error) {
	return call(ctx, g.c, "POST /v1/webhook-endpoints/{id}/rotate-secret", []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (*billing.WebhookEndpointWithSecret, error) {
		return s.RotateWebhookSecret(ctx, id, params)
	})
}

// Test enqueues a single-attempt webhook.test delivery for an enabled outbound
// webhook endpoint.
func (g WebhookEndpoints) Test(ctx context.Context, id billing.WebhookEndpointID) (*billing.WebhookDelivery, error) {
	return call(ctx, g.c, "POST /v1/webhook-endpoints/{id}/test", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.WebhookDelivery, error) {
		return s.TestWebhookEndpoint(ctx, id)
	})
}

// ListDeliveries lists outbound webhook deliveries for an active endpoint,
// newest first.
func (g WebhookEndpoints) ListDeliveries(ctx context.Context, id billing.WebhookEndpointID, params billing.WebhookDeliveryListParams) iter.Seq2[billing.WebhookDelivery, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.WebhookDelivery], error) {
		return call(ctx, g.c, "GET /v1/webhook-endpoints/{id}/deliveries", []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (billing.ListPage[billing.WebhookDelivery], error) {
			return s.ListWebhookEndpointDeliveries(ctx, id, params)
		})
	})
}

// ReplayDelivery creates a new pending delivery for the same event as an
// existing delivery on an enabled outbound webhook endpoint.
func (g WebhookEndpoints) ReplayDelivery(ctx context.Context, id billing.WebhookEndpointID, deliveryID billing.WebhookDeliveryID) (*billing.WebhookDelivery, error) {
	return call(ctx, g.c, "POST /v1/webhook-endpoints/{id}/deliveries/{delivery_id}/replay", []string{id.String(), deliveryID.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.WebhookDelivery, error) {
		return s.ReplayWebhookDelivery(ctx, id, deliveryID)
	})
}

// Events is the merchant's event log, read by cursor: fulfillment and sync.
func (c *Client) Events() eventlog.Reader {
	return eventlog.ReaderFunc(func(ctx context.Context, q eventlog.Query) (eventlog.Page, error) {
		q, err := eventlog.Normalize(q)
		if err != nil {
			return eventlog.Page{}, err
		}
		params := billing.EventListParams{Cursor: q.After, Types: q.Types, Limit: q.Limit}
		p, err := call(ctx, c, "GET /v1/events", nil, "", params, func(ctx context.Context, s *service.Service) (billing.EventPage, error) {
			return s.ListEvents(ctx, params)
		})
		var status *billing.StatusError
		switch {
		case errors.As(err, &status) && status.Code == billing.CodeInvalidCursor:
			return eventlog.Page{}, errors.Join(eventlog.ErrInvalidCursor, err)
		case errors.As(err, &status) && status.Code == billing.CodeEventCursorExpired:
			return eventlog.Page{}, errors.Join(eventlog.ErrExpiredCursor, err)
		case err != nil:
			return eventlog.Page{}, err
		}
		out := eventlog.Page{Events: []eventlog.Event{}, NextCursor: p.NextCursor, HasMore: p.HasMore, RetentionSeconds: p.RetentionSeconds}
		for _, e := range p.Data {
			out.Events = append(out.Events, eventlog.Event{ID: e.ID, Source: e.Source, Scope: e.MerchantID.String(), Type: e.Type, Version: e.Version, OccurredAt: e.OccurredAt, RecordedAt: e.RecordedAt, Subject: eventlog.Subject{Type: e.Subject.Type, ID: e.Subject.ID}, Data: e.Data})
		}
		return out, nil
	})
}

// The gate's own calls.

func (c *Client) syncUsage(ctx context.Context, params billing.SyncUsageParams) (*billing.SyncUsageResult, error) {
	return call(ctx, c, "POST /v1/usage/sync", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.SyncUsageResult, error) {
		return s.SyncUsage(ctx, params, func(billing.CustomerID) bool { return true })
	})
}

func (c *Client) customerAllowances(ctx context.Context, customer billing.CustomerID) (billing.ListPage[billing.CustomerAllowance], error) {
	return call(ctx, c, "GET /v1/customers/{customer_id}/allowances", []string{customer.String()}, "", nil, func(ctx context.Context, s *service.Service) (billing.ListPage[billing.CustomerAllowance], error) {
		return s.ListCustomerAllowances(ctx, customer)
	})
}

func (c *Client) consume(ctx context.Context, params billing.AdmitParams) (*billing.Reservation, error) {
	return call(ctx, c, "POST /v1/reservations", nil, params.RequestID, params, func(ctx context.Context, s *service.Service) (*billing.Reservation, error) {
		out, _, err := s.Consume(ctx, params.RequestID, params)
		return out, err
	})
}

func (c *Client) reverseConsumption(ctx context.Context, id billing.ReservationID) (*billing.Reservation, error) {
	return call(ctx, c, "POST /v1/reservations/{id}/reverse", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Reservation, error) {
		return s.ReverseConsumption(ctx, id)
	})
}
