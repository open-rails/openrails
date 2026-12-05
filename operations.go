package openrails

import (
	"context"
	"errors"
	"iter"

	"github.com/open-rails/helpers/eventlog"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/service"
)

// The operations, by task. Each names its route and, in process, the
// service call that route's handler makes.

const (
	routeProducts      = "GET /v1/catalog/products"
	routePrices        = "GET /v1/catalog/prices"
	routeCheck         = "POST /v1/app/entitlements/check"
	routeConfiguration = "GET /v1/merchant/configuration"
	routeStartCharge   = "POST /v1/app/running-charges"
	routeStopCharge    = "POST /v1/app/running-charges/{reference}/stop"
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

// none adapts an operation that answers nothing.
func none(err error) (struct{}, error) { return struct{}{}, err }

// Catalog is what the merchant sells, and moving subscribers between prices.
type Catalog struct{ c *Client }

// Catalog is the handle's catalog operations.
func (c *Client) Catalog() Catalog { return Catalog{c} }

// Apply makes the merchant's catalog the document: each object it declares
// matches its declaration, whole, and each product and price key it does not
// declare is archived; applying it again changes nothing. When objects fail,
// the others still apply and Apply answers the receipt with a
// catalog_apply_failed *billing.StatusError whose CatalogReceipt it is. A
// merchant whose catalog source is the dashboard refuses it
// (catalog_managed_by_dashboard).
func (g Catalog) Apply(ctx context.Context, doc *catalog.Application) (*billing.CatalogApplicationReceipt, error) {
	if doc == nil {
		doc = &catalog.Application{}
	}
	receipt, err := call(ctx, g.c, "POST /v1/catalog/apply", nil, "", doc, func(ctx context.Context, s *service.Service) (*billing.CatalogApplicationReceipt, error) {
		return s.ApplyCatalog(ctx, *doc)
	})
	var failed *billing.StatusError
	if errors.As(err, &failed) && failed.CatalogReceipt != nil {
		receipt = failed.CatalogReceipt
	}
	return receipt, err
}

// ListProducts lists products, newest first, with their current prices;
// params.Keys or IDs read named ones. The handle's read cache may answer
// (billing.ReadCatalog).
func (g Catalog) ListProducts(ctx context.Context, params billing.ProductListParams) iter.Seq2[billing.Product, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.Product], error) { return g.c.products(ctx, params) })
}

// ListPrices lists prices, archived versions when asked: what a line's or a
// subscription's price was.
func (g Catalog) ListPrices(ctx context.Context, params billing.PriceListParams) iter.Seq2[billing.Price, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.Price], error) {
		return cachedRead[billing.ListPage[billing.Price]](ctx, g.c, readPrices, params)
	})
}

// PreviewMigration is what Migrate would do, writing nothing.
func (g Catalog) PreviewMigration(ctx context.Context, params billing.CreatePriceMigrationParams) (*billing.PriceMigrationPreview, error) {
	return call(ctx, g.c, "POST /v1/catalog/price-migrations/preview", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.PriceMigrationPreview, error) {
		return s.PreviewPriceMigration(ctx, params)
	})
}

// Migrate moves the subscribers of a price, or of every version of a price
// key, to another price at their renewals.
func (g Catalog) Migrate(ctx context.Context, params billing.CreatePriceMigrationParams) (*billing.PriceMigration, error) {
	return call(ctx, g.c, "POST /v1/catalog/price-migrations", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.PriceMigration, error) {
		return s.CreatePriceMigration(ctx, params)
	})
}

// Access is what customers may use: the content gate and comps.
type Access struct{ c *Client }

// Access is the handle's access operations.
func (c *Client) Access() Access { return Access{c} }

// Check is the content gate: which of params.Entitlements the customer
// holds, the keys it holds under params.Prefixes, at params.At (zero: now),
// and with params.Tenure each key's elapsed access. A remote APIKey handle
// answers a current exact-key check from its entitlement cache when every
// key is allowed there (EntitlementCheckCacheOptions), unless Uncached.
func (g Access) Check(ctx context.Context, params billing.CheckEntitlementsParams) (*billing.EntitlementCheck, error) {
	if g.c != nil && g.c.engine == nil {
		return g.c.checkEntitlements(ctx, params, !g.c.uncached)
	}
	return call(ctx, g.c, routeCheck, nil, "", params, func(ctx context.Context, s *service.Service) (*billing.EntitlementCheck, error) {
		return s.CheckEntitlements(ctx, params)
	})
}

// List lists the keys customers hold at params.At: those params.CustomerIDs
// names, or the holders of the one key params.Entitlements names.
func (g Access) List(ctx context.Context, params billing.EntitlementListParams) iter.Seq2[billing.CustomerEntitlement, error] {
	return paged(ctx, g.c, "GET /v1/admin/entitlements", &params, &params.Cursor, (*service.Service).ListEntitlements)
}

// Grant grants products free (comps and trials), across customers, all or
// none. A retry with idempotencyKey answers the same grants.
func (g Access) Grant(ctx context.Context, idempotencyKey string, grants []billing.CreateProductAccessParams) ([]billing.ProductAccessGrant, error) {
	out, err := call(ctx, g.c, "POST /v1/admin/product-access", nil, idempotencyKey, billing.CreateProductAccessBatchParams{Items: grants}, func(ctx context.Context, s *service.Service) (billing.CreateProductAccessBatchResult, error) {
		granted, err := s.GrantProductAccess(ctx, idempotencyKey, grants)
		return billing.CreateProductAccessBatchResult{Items: granted}, err
	})
	return out.Items, err
}

// Revoke ends a grant; one not yet started is removed. Again changes nothing.
func (g Access) Revoke(ctx context.Context, id billing.ProductAccessID, params billing.RevokeProductAccessParams) error {
	_, err := call(ctx, g.c, "POST /v1/admin/product-access/{id}/revoke", []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (struct{}, error) {
		return none(s.RevokeProductAccess(ctx, id, params))
	})
	return err
}

// ListGrants lists grants, newest first: the one to revoke.
func (g Access) ListGrants(ctx context.Context, params billing.ProductAccessListParams) iter.Seq2[billing.ProductAccessGrant, error] {
	return paged(ctx, g.c, "GET /v1/admin/product-access", &params, &params.Cursor, (*service.Service).ListProductAccess)
}

// Customers is the merchant's customers: their accounts and credit.
type Customers struct{ c *Client }

// Customers is the handle's customer operations.
func (c *Client) Customers() Customers { return Customers{c} }

// Get reads a customer: key, contact, settings, default card and, per
// currency, balance and trust level.
func (g Customers) Get(ctx context.Context, id billing.CustomerID) (*billing.Customer, error) {
	return call(ctx, g.c, "GET /v1/admin/customers/{customer_id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Customer, error) {
		return s.GetCustomer(ctx, id)
	})
}

// Ensure makes the customers OpenRails has not billed yet, so they are
// listed and read like any other. Again changes nothing.
func (g Customers) Ensure(ctx context.Context, ids []billing.CustomerID) error {
	_, err := call(ctx, g.c, "POST /v1/admin/customers", nil, "", billing.EnsureCustomersParams{CustomerIDs: ids}, func(ctx context.Context, s *service.Service) (struct{}, error) {
		return none(s.EnsureCustomers(ctx, ids))
	})
	return err
}

// Update changes the key and settings params names, making a customer not
// billed yet.
func (g Customers) Update(ctx context.Context, id billing.CustomerID, params billing.UpdateCustomerParams) (*billing.CustomerSettingsResult, error) {
	return call(ctx, g.c, "PATCH /v1/admin/customers/{customer_id}", []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (*billing.CustomerSettingsResult, error) {
		return s.UpdateCustomer(ctx, id, params)
	})
}

// Delete is the customer's account deletion: its live subscriptions are
// canceled as an account deletion, then its personal data is erased. Its
// billing records stay.
func (g Customers) Delete(ctx context.Context, id billing.CustomerID) error {
	_, err := call(ctx, g.c, "DELETE /v1/admin/customers/{customer_id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (struct{}, error) {
		return none(s.DeleteCustomer(ctx, id))
	})
	return err
}

// Credit grants prepaid credit across customers, all or none: top-ups the
// host sells itself. A grant's SourceID makes its retry answer it again.
func (g Customers) Credit(ctx context.Context, grants []billing.CreateWalletGrantParams) ([]billing.WalletGrant, error) {
	out, err := call(ctx, g.c, "POST /v1/admin/wallet-grants", nil, "", billing.CreateWalletGrantBatchParams{Items: grants}, func(ctx context.Context, s *service.Service) (billing.CreateWalletGrantBatchResult, error) {
		credited, err := s.CreateWalletGrants(ctx, grants)
		return billing.CreateWalletGrantBatchResult{Items: credited}, err
	})
	return out.Items, err
}

// CreateToken mints an access token for params.CustomerID as the merchant's
// customer, for the host's frontend to send to the customer routes
// (billing-ui): it signs an assertion with the credential's Assertion key
// and redeems it at its TokenURL. A remote handle's only: an in-process host
// mints with its own authenticator. A refusal carries the token endpoint's status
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
	return paged(ctx, g.c, "GET /v1/admin/subscriptions", &params, &params.Cursor, (*service.Service).ListSubscriptions)
}

// Get reads a subscription.
func (g Subscriptions) Get(ctx context.Context, id billing.SubscriptionID) (*billing.Subscription, error) {
	return call(ctx, g.c, "GET /v1/admin/subscriptions/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Subscription, error) {
		return s.GetSubscription(ctx, id)
	})
}

// Cancel ends a subscription from the server side (a ban, fraud): at period
// end, at once with params.RevokeAccess; params.StopDunning ends one in
// dunning.
func (g Subscriptions) Cancel(ctx context.Context, id billing.SubscriptionID, params billing.CancelSubscriptionParams) (*billing.Subscription, error) {
	return call(ctx, g.c, "POST /v1/admin/subscriptions/{id}/cancel", []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (*billing.Subscription, error) {
		return s.CancelSubscription(ctx, id, params)
	})
}

// Checkouts is purchases the host prepares for its customers to pay.
type Checkouts struct{ c *Client }

// Checkouts is the handle's checkout operations.
func (c *Client) Checkouts() Checkouts { return Checkouts{c} }

// Preview prices a purchase for one customer: per-line refusals, the total
// and what can pay it.
func (g Checkouts) Preview(ctx context.Context, params billing.PreviewParams) (*billing.Preview, error) {
	return call(ctx, g.c, "POST /v1/app/checkout-sessions/preview", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.Preview, error) {
		return s.PreviewMerchantCheckoutSession(ctx, params)
	})
}

// Create prepares a purchase with its PayURL. A retry with idempotencyKey
// answers the same session.
func (g Checkouts) Create(ctx context.Context, idempotencyKey string, params billing.CreateCheckoutSessionParams) (*billing.CheckoutSession, error) {
	return call(ctx, g.c, "POST /v1/app/checkout-sessions", nil, idempotencyKey, params, func(ctx context.Context, s *service.Service) (*billing.CheckoutSession, error) {
		out, _, err := s.CreateMerchantCheckoutSession(ctx, params, idempotencyKey)
		return out, err
	})
}

// Get reads a purchase: verify it at success_url before fulfilling.
func (g Checkouts) Get(ctx context.Context, id billing.CheckoutSessionID) (*billing.CheckoutSession, error) {
	return call(ctx, g.c, "GET /v1/admin/checkout-sessions/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.CheckoutSession, error) {
		return s.GetMerchantCheckoutSession(ctx, id)
	})
}

// Invoices is the merchant's invoices.
type Invoices struct{ c *Client }

// Invoices is the handle's invoice operations.
func (c *Client) Invoices() Invoices { return Invoices{c} }

// Create creates an unpaid invoice for one customer, paid later on the
// host's site, or with CollectionMethod charge_automatically charged to their
// default card and retried on the dunning policy; one in the merchant's own
// units is paid from the balance at once. A retry with idempotencyKey answers
// it.
func (g Invoices) Create(ctx context.Context, idempotencyKey string, params billing.CreateInvoiceParams) (*billing.Invoice, error) {
	return call(ctx, g.c, "POST /v1/app/invoices", nil, idempotencyKey, params, func(ctx context.Context, s *service.Service) (*billing.Invoice, error) {
		out, _, err := s.CreateMerchantInvoice(ctx, params, idempotencyKey)
		return out, err
	})
}

// Get reads an invoice.
func (g Invoices) Get(ctx context.Context, id billing.InvoiceID) (*billing.Invoice, error) {
	return call(ctx, g.c, "GET /v1/admin/invoices/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Invoice, error) {
		return s.GetMerchantInvoice(ctx, id)
	})
}

// Payments is money received and refunded.
type Payments struct{ c *Client }

// Payments is the handle's payment operations.
func (c *Client) Payments() Payments { return Payments{c} }

// Get reads a payment with its refunds.
func (g Payments) Get(ctx context.Context, id billing.PaymentID) (*billing.Payment, error) {
	return call(ctx, g.c, "GET /v1/admin/payments/{id}", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Payment, error) {
		return s.GetPayment(ctx, id)
	})
}

// Refund refunds a charge through its rail: "succeeded" once the provider
// confirmed it, "pending" while it settles on its own. A retry with
// idempotencyKey answers the same refund.
func (g Payments) Refund(ctx context.Context, idempotencyKey string, id billing.PaymentID, params billing.RefundPaymentParams) (*billing.Payment, error) {
	return call(ctx, g.c, "POST /v1/admin/payments/{id}/refunds", []string{id.String()}, idempotencyKey, params, func(ctx context.Context, s *service.Service) (*billing.Payment, error) {
		out, _, err := s.RefundPayment(ctx, idempotencyKey, id, params)
		return out, err
	})
}

// Charges is usage billed by time: charges that run at a rate until
// stopped, named by the host's reference.
type Charges struct{ c *Client }

// Charges is the handle's running-charge operations.
func (c *Client) Charges() Charges { return Charges{c} }

// Start starts a charge, or answers the one its reference names with the
// same terms. On a WithTx handle it joins the host's transaction.
func (g Charges) Start(ctx context.Context, params billing.StartRunningChargeParams) (*billing.RunningCharge, error) {
	return call(ctx, g.c, routeStartCharge, nil, "", params, func(ctx context.Context, s *service.Service) (out *billing.RunningCharge, err error) {
		if tx := g.c.tx; tx != nil {
			out, _, err = s.StartRunningChargeTx(ctx, tx, params)
		} else {
			out, _, err = s.StartRunningCharge(ctx, params)
		}
		return out, err
	})
}

// Stop stops a charge and posts the rest of it. On a WithTx handle it joins
// the host's transaction.
func (g Charges) Stop(ctx context.Context, reference string, params billing.StopRunningChargeParams) (*billing.RunningCharge, error) {
	return call(ctx, g.c, routeStopCharge, []string{reference}, "", params, func(ctx context.Context, s *service.Service) (*billing.RunningCharge, error) {
		if tx := g.c.tx; tx != nil {
			return s.StopRunningChargeTx(ctx, tx, reference, params)
		}
		return s.StopRunningCharge(ctx, reference, params)
	})
}

// Get reads a charge: what it has charged so far.
func (g Charges) Get(ctx context.Context, reference string) (*billing.RunningCharge, error) {
	return call(ctx, g.c, "GET /v1/app/running-charges/{reference}", []string{reference}, "", nil, func(ctx context.Context, s *service.Service) (*billing.RunningCharge, error) {
		return s.GetRunningCharge(ctx, reference)
	})
}

// List lists charges, newest first: params.Depleted finds those to stop.
func (g Charges) List(ctx context.Context, params billing.RunningChargeListParams) iter.Seq2[billing.RunningCharge, error] {
	return paged(ctx, g.c, "GET /v1/app/running-charges", &params, &params.Cursor, (*service.Service).ListRunningCharges)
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
	return call(ctx, g.c, "POST /v1/app/usage/events", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.CreateUsageEventsResult, error) {
		return s.CreateUsageEvents(ctx, params, func(billing.CustomerID) bool { return true })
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
	return call(ctx, g.c, "PATCH /v1/merchant/configuration", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.MerchantConfigurationState, error) {
		return s.UpdateMerchantConfiguration(ctx, params)
	})
}

// GetControls reads the merchant's operator controls, never from a cache:
// its provider writes, whether its rebills are held, whether its
// destructive actions are armed, and the last change.
func (g Merchant) GetControls(ctx context.Context) (*billing.MerchantControls, error) {
	return call(ctx, g.c, "GET /v1/merchant/controls", nil, "", nil, func(ctx context.Context, s *service.Service) (*billing.MerchantControls, error) {
		return s.MerchantControls(ctx)
	})
}

// UpdateControls changes the controls params names at once and records the
// change with params.Reason; the next operation runs under them. Over HTTP
// only a person's credential changes them (person_required otherwise); in
// process, the host or the person it acts for.
func (g Merchant) UpdateControls(ctx context.Context, params billing.UpdateMerchantControlsParams) (*billing.MerchantControls, error) {
	return call(ctx, g.c, "PATCH /v1/merchant/controls", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.MerchantControls, error) {
		return s.UpdateMerchantControls(ctx, params)
	})
}

// Import lands a book declared from the host's legacy billing, keyed by its
// source ids, so a retry changes nothing.
func (g Merchant) Import(ctx context.Context, book billing.DeclaredBilling) (*billing.BillingImportResult, error) {
	return call(ctx, g.c, "POST /v1/merchant/billing-import", nil, "", book, func(ctx context.Context, s *service.Service) (*billing.BillingImportResult, error) {
		return s.ImportBilling(ctx, book, false)
	})
}

// Events is the merchant's event log, read by cursor: fulfillment and sync.
func (c *Client) Events() eventlog.Reader {
	return eventlog.ReaderFunc(func(ctx context.Context, q eventlog.Query) (eventlog.Page, error) {
		q, err := eventlog.Normalize(q)
		if err != nil {
			return eventlog.Page{}, err
		}
		params := billing.EventListParams{After: q.After, Types: q.Types, Limit: q.Limit}
		p, err := call(ctx, c, "GET /v1/app/events", nil, "", params, func(ctx context.Context, s *service.Service) (billing.EventPage, error) {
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
		for _, e := range p.Events {
			out.Events = append(out.Events, eventlog.Event{ID: e.ID, Source: e.Source, Scope: e.MerchantID.String(), Type: e.Type, Version: e.Version, OccurredAt: e.OccurredAt, RecordedAt: e.RecordedAt, Subject: eventlog.Subject{Type: e.Subject.Type, ID: e.Subject.ID}, Data: e.Data})
		}
		return out, nil
	})
}

// The gate's own calls.

func (c *Client) syncUsage(ctx context.Context, params billing.SyncUsageParams) (*billing.SyncUsageResult, error) {
	return call(ctx, c, "POST /v1/app/usage/sync", nil, "", params, func(ctx context.Context, s *service.Service) (*billing.SyncUsageResult, error) {
		return s.SyncUsage(ctx, params, func(billing.CustomerID) bool { return true })
	})
}

func (c *Client) customerAllowances(ctx context.Context, customer billing.CustomerID) (billing.ListPage[billing.CustomerAllowance], error) {
	return call(ctx, c, "GET /v1/app/allowances", nil, "", billing.CustomerAllowanceListParams{CustomerID: customer}, func(ctx context.Context, s *service.Service) (billing.ListPage[billing.CustomerAllowance], error) {
		return s.ListCustomerAllowances(ctx, customer)
	})
}

func (c *Client) consume(ctx context.Context, params billing.AdmitParams) (*billing.Consumption, error) {
	return call(ctx, c, "POST /v1/app/consumptions", nil, params.RequestID, params, func(ctx context.Context, s *service.Service) (*billing.Consumption, error) {
		out, _, err := s.Consume(ctx, params.RequestID, params)
		return out, err
	})
}

func (c *Client) reverseConsumption(ctx context.Context, id billing.ConsumptionID) (*billing.Consumption, error) {
	return call(ctx, c, "POST /v1/app/consumptions/{id}/reverse", []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Consumption, error) {
		return s.ReverseConsumption(ctx, id)
	})
}
