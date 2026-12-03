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

// The operations, by task. Each names the route that serves it and the
// service call its handler makes; in process the call is direct.

const (
	routeApplyCatalog     = "POST /v1/catalog/apply"
	routeProducts         = "GET /v1/catalog/products"
	routePrices           = "GET /v1/catalog/prices"
	routeMigrate          = "POST /v1/catalog/price-migrations"
	routePreviewMigration = "POST /v1/catalog/price-migrations/preview"
	routeCheck            = "POST /v1/app/entitlements/check"
	routeEntitlements     = "GET /v1/admin/entitlements"
	routeGrant            = "POST /v1/admin/product-access"
	routeRevoke           = "POST /v1/admin/product-access/{id}/revoke"
	routeGrants           = "GET /v1/admin/product-access"
	routeCustomer         = "GET /v1/admin/customers/{customer_id}"
	routeEnsureCustomers  = "POST /v1/admin/customers"
	routeUpdateCustomer   = "PATCH /v1/admin/customers/{customer_id}"
	routeDeleteCustomer   = "DELETE /v1/admin/customers/{customer_id}"
	routeCredit           = "POST /v1/admin/credit-grants"
	routeSubscriptions    = "GET /v1/admin/subscriptions"
	routeSubscription     = "GET /v1/admin/subscriptions/{id}"
	routeCancel           = "POST /v1/admin/subscriptions/{id}/cancel"
	routePreviewCheckout  = "POST /v1/app/checkout-sessions/preview"
	routeCreateCheckout   = "POST /v1/app/checkout-sessions"
	routeCheckout         = "GET /v1/admin/checkout-sessions/{id}"
	routeCreateInvoice    = "POST /v1/app/invoices"
	routeInvoice          = "GET /v1/admin/invoices/{id}"
	routePayment          = "GET /v1/admin/payments/{id}"
	routeRefund           = "POST /v1/admin/payments/{id}/refunds"
	routeStartCharge      = "POST /v1/app/running-charges"
	routeStopCharge       = "POST /v1/app/running-charges/{reference}/stop"
	routeCharge           = "GET /v1/app/running-charges/{reference}"
	routeCharges          = "GET /v1/app/running-charges"
	routeConfiguration    = "GET /v1/merchant/configuration"
	routeConfigure        = "PATCH /v1/merchant/configuration"
	routeImport           = "POST /v1/merchant/billing-import"
	routeEvents           = "GET /v1/app/events"
	routeSyncUsage        = "POST /v1/app/usage/sync"
	routeLimits           = "GET /v1/app/limits"
	routeConsume          = "POST /v1/app/consumptions"
	routeReverse          = "POST /v1/app/consumptions/{id}/reverse"
)

// Catalog is the merchant's catalog: what it sells, and moving subscribers
// between prices.
type Catalog struct{ c *Client }

// Catalog is the handle's catalog operations.
func (c *Client) Catalog() Catalog { return Catalog{c} }

// Apply applies a catalog document. Documents merge: an object the document
// omits is unchanged, so a one-product document edits one product. A field
// a console edit changed last is not overwritten; the receipt reports it.
func (g Catalog) Apply(ctx context.Context, doc *catalog.Application) (*billing.CatalogApplicationReceipt, error) {
	if doc == nil {
		doc = &catalog.Application{}
	}
	return call(ctx, g.c, routeApplyCatalog, nil, "", doc, func(ctx context.Context, s *service.Service) (*billing.CatalogApplicationReceipt, error) {
		return s.ApplyCatalog(ctx, *doc)
	})
}

// ListProducts lists products, newest first, each with its current prices;
// params.Keys or IDs read named ones. Reads are answered from memory under
// the handle's read cache (billing.ReadCatalog).
func (g Catalog) ListProducts(ctx context.Context, params billing.ProductListParams) iter.Seq2[billing.Product, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.Product], error) { return g.c.products(ctx, params) })
}

// ListPrices lists prices, archived versions included when asked: what a
// line's or a subscription's price was.
func (g Catalog) ListPrices(ctx context.Context, params billing.PriceListParams) iter.Seq2[billing.Price, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.Price], error) {
		return cachedRead[billing.ListPage[billing.Price]](ctx, g.c, readPrices, params)
	})
}

// PreviewMigration is what Migrate would do with params, writing nothing:
// each rail's subscribers that would move, and those that cannot.
func (g Catalog) PreviewMigration(ctx context.Context, params billing.CreatePriceMigrationParams) (*billing.PriceMigrationPreview, error) {
	return call(ctx, g.c, routePreviewMigration, nil, "", params, func(ctx context.Context, s *service.Service) (*billing.PriceMigrationPreview, error) {
		return s.PreviewPriceMigration(ctx, params)
	})
}

// Migrate moves the subscribers of one price, or of every version of a price
// key, to another at their renewals.
func (g Catalog) Migrate(ctx context.Context, params billing.CreatePriceMigrationParams) (*billing.PriceMigration, error) {
	return call(ctx, g.c, routeMigrate, nil, "", params, func(ctx context.Context, s *service.Service) (*billing.PriceMigration, error) {
		return s.CreatePriceMigration(ctx, params)
	})
}

// Access is what customers may use: the content gate and comps.
type Access struct{ c *Client }

// Access is the handle's access operations.
func (c *Client) Access() Access { return Access{c} }

// Check is the content gate: which of params.Entitlements params.CustomerID
// holds, the keys it holds under each of params.Prefixes, at params.At
// (zero: now), and with params.Tenure each key's elapsed access. One call
// checks at most billing.MaxEntitlementChecks keys. A remote APIKey handle
// answers a current exact-key check from its entitlement cache when every key
// is allowed there (EntitlementCheckCacheOptions), unless the handle is
// Uncached; a denial always asks OpenRails.
func (g Access) Check(ctx context.Context, params billing.CheckEntitlementsParams) (*billing.EntitlementCheck, error) {
	if g.c != nil && g.c.engine == nil {
		return g.c.checkEntitlements(ctx, params, !g.c.uncached)
	}
	return call(ctx, g.c, routeCheck, nil, "", params, func(ctx context.Context, s *service.Service) (*billing.EntitlementCheck, error) {
		return s.CheckEntitlements(ctx, params)
	})
}

// List lists the keys customers hold at params.At: of the customers
// params.CustomerIDs names, or the holders of the one key params.Entitlements
// names.
func (g Access) List(ctx context.Context, params billing.EntitlementListParams) iter.Seq2[billing.CustomerEntitlement, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.CustomerEntitlement], error) {
		return call(ctx, g.c, routeEntitlements, nil, "", params, func(ctx context.Context, s *service.Service) (billing.ListPage[billing.CustomerEntitlement], error) {
			return s.ListEntitlements(ctx, params)
		})
	})
}

// Grant grants products free (comps and trials), across any customers, all
// or none. A retry with idempotencyKey answers the same grants.
func (g Access) Grant(ctx context.Context, idempotencyKey string, grants []billing.CreateProductAccessParams) ([]billing.ProductAccessGrant, error) {
	in := billing.CreateProductAccessBatchParams{Items: grants}
	out, err := call(ctx, g.c, routeGrant, nil, idempotencyKey, in, func(ctx context.Context, s *service.Service) (billing.CreateProductAccessBatchResult, error) {
		granted, err := s.GrantProductAccess(ctx, idempotencyKey, grants)
		return billing.CreateProductAccessBatchResult{Items: granted}, err
	})
	return out.Items, err
}

// Revoke ends a grant for params.Reason; one not yet started is removed.
// Revoking again changes nothing.
func (g Access) Revoke(ctx context.Context, id billing.ProductAccessID, params billing.RevokeProductAccessParams) error {
	_, err := call(ctx, g.c, routeRevoke, []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (struct{}, error) {
		return struct{}{}, s.RevokeProductAccess(ctx, id, params)
	})
	return err
}

// ListGrants lists grants, newest first: the grant to revoke.
func (g Access) ListGrants(ctx context.Context, params billing.ProductAccessListParams) iter.Seq2[billing.ProductAccessGrant, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.ProductAccessGrant], error) {
		return call(ctx, g.c, routeGrants, nil, "", params, func(ctx context.Context, s *service.Service) (billing.ListPage[billing.ProductAccessGrant], error) {
			return s.ListProductAccess(ctx, params)
		})
	})
}

// Customers is the merchant's customers: their accounts and credit.
type Customers struct{ c *Client }

// Customers is the handle's customer operations.
func (c *Client) Customers() Customers { return Customers{c} }

// Get reads a customer: its contact, settings, default card and, per
// currency, its balance and trust level.
func (g Customers) Get(ctx context.Context, id billing.CustomerID) (*billing.Customer, error) {
	return call(ctx, g.c, routeCustomer, []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Customer, error) {
		return s.GetCustomer(ctx, id)
	})
}

// Ensure makes the customers the ids name, those OpenRails has not billed
// yet, so they are listed and read like any other. Ensuring one again
// changes nothing.
func (g Customers) Ensure(ctx context.Context, ids []billing.CustomerID) error {
	_, err := call(ctx, g.c, routeEnsureCustomers, nil, "", billing.EnsureCustomersParams{CustomerIDs: ids}, func(ctx context.Context, s *service.Service) (struct{}, error) {
		return struct{}{}, s.EnsureCustomers(ctx, ids)
	})
	return err
}

// Update changes the settings params names for a customer, making one not
// billed yet.
func (g Customers) Update(ctx context.Context, id billing.CustomerID, params billing.UpdateCustomerParams) (*billing.CustomerSettingsResult, error) {
	return call(ctx, g.c, routeUpdateCustomer, []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (*billing.CustomerSettingsResult, error) {
		return s.UpdateCustomer(ctx, id, params)
	})
}

// Delete is the customer's account deletion: its live subscriptions are
// canceled as an account deletion, then its personal data is erased. Its
// billing records stay.
func (g Customers) Delete(ctx context.Context, id billing.CustomerID) error {
	_, err := call(ctx, g.c, routeDeleteCustomer, []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (struct{}, error) {
		return struct{}{}, s.DeleteCustomer(ctx, id)
	})
	return err
}

// Credit grants prepaid credit across customers, all or none: top-ups the
// host sells itself. A grant's SourceID makes its retry answer the same
// grant.
func (g Customers) Credit(ctx context.Context, grants []billing.CreateCreditGrantParams) ([]billing.CreditGrant, error) {
	in := billing.CreateCreditGrantBatchParams{Items: grants}
	out, err := call(ctx, g.c, routeCredit, nil, "", in, func(ctx context.Context, s *service.Service) (billing.CreateCreditGrantBatchResult, error) {
		credited, err := s.CreateCreditGrants(ctx, grants)
		return billing.CreateCreditGrantBatchResult{Items: credited}, err
	})
	return out.Items, err
}

// CreateToken mints an access token for params.CustomerID as the merchant's
// customer, for the host's frontend to send to the customer routes
// (billing-ui). It signs an assertion with the credential's Assertion key and
// redeems it at its TokenURL. A remote handle's only; an in-process host
// mints with its own AuthKit. A refusal is a *billing.StatusError carrying
// the token endpoint's status and its OAuth error as the message.
func (g Customers) CreateToken(ctx context.Context, params billing.CustomerTokenParams) (*billing.CustomerToken, error) {
	return g.c.customerToken(ctx, params)
}

// Subscriptions is the merchant's subscriptions.
type Subscriptions struct{ c *Client }

// Subscriptions is the handle's subscription operations.
func (c *Client) Subscriptions() Subscriptions { return Subscriptions{c} }

// List lists subscriptions, newest first.
func (g Subscriptions) List(ctx context.Context, params billing.SubscriptionListParams) iter.Seq2[billing.Subscription, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.Subscription], error) {
		return call(ctx, g.c, routeSubscriptions, nil, "", params, func(ctx context.Context, s *service.Service) (billing.ListPage[billing.Subscription], error) {
			return s.ListSubscriptions(ctx, params)
		})
	})
}

// Get reads a subscription.
func (g Subscriptions) Get(ctx context.Context, id billing.SubscriptionID) (*billing.Subscription, error) {
	return call(ctx, g.c, routeSubscription, []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Subscription, error) {
		return s.GetSubscription(ctx, id)
	})
}

// Cancel ends a subscription server-side (a ban, fraud): at period end, or
// with params.RevokeAccess at once; params.StopDunning ends one in dunning.
func (g Subscriptions) Cancel(ctx context.Context, id billing.SubscriptionID, params billing.CancelSubscriptionParams) (*billing.Subscription, error) {
	return call(ctx, g.c, routeCancel, []string{id.String()}, "", params, func(ctx context.Context, s *service.Service) (*billing.Subscription, error) {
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
	return call(ctx, g.c, routePreviewCheckout, nil, "", params, func(ctx context.Context, s *service.Service) (*billing.Preview, error) {
		return s.PreviewMerchantCheckoutSession(ctx, params)
	})
}

// Create prepares a purchase, with its PayURL. A retry with idempotencyKey
// answers the same session.
func (g Checkouts) Create(ctx context.Context, idempotencyKey string, params billing.CreateCheckoutSessionParams) (*billing.CheckoutSession, error) {
	return call(ctx, g.c, routeCreateCheckout, nil, idempotencyKey, params, func(ctx context.Context, s *service.Service) (*billing.CheckoutSession, error) {
		out, _, err := s.CreateMerchantCheckoutSession(ctx, params, idempotencyKey)
		return out, err
	})
}

// Get reads a purchase: verify it at success_url before fulfilling.
func (g Checkouts) Get(ctx context.Context, id billing.CheckoutSessionID) (*billing.CheckoutSession, error) {
	return call(ctx, g.c, routeCheckout, []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.CheckoutSession, error) {
		return s.GetMerchantCheckoutSession(ctx, id)
	})
}

// Invoices is the merchant's invoices.
type Invoices struct{ c *Client }

// Invoices is the handle's invoice operations.
func (c *Client) Invoices() Invoices { return Invoices{c} }

// Create creates an unpaid invoice for one customer, paid later on the
// host's site; one in the merchant's own units is paid from the customer's
// balance as it is created. It never charges a card. A retry with
// idempotencyKey answers the same invoice.
func (g Invoices) Create(ctx context.Context, idempotencyKey string, params billing.CreateInvoiceParams) (*billing.Invoice, error) {
	return call(ctx, g.c, routeCreateInvoice, nil, idempotencyKey, params, func(ctx context.Context, s *service.Service) (*billing.Invoice, error) {
		out, _, err := s.CreateMerchantInvoice(ctx, params, idempotencyKey)
		return out, err
	})
}

// Get reads an invoice.
func (g Invoices) Get(ctx context.Context, id billing.InvoiceID) (*billing.Invoice, error) {
	return call(ctx, g.c, routeInvoice, []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Invoice, error) {
		return s.GetMerchantInvoice(ctx, id)
	})
}

// Payments is money received and refunded.
type Payments struct{ c *Client }

// Payments is the handle's payment operations.
func (c *Client) Payments() Payments { return Payments{c} }

// Get reads a payment with its refunds.
func (g Payments) Get(ctx context.Context, id billing.PaymentID) (*billing.Payment, error) {
	return call(ctx, g.c, routePayment, []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Payment, error) {
		return s.GetPayment(ctx, id)
	})
}

// Refund refunds a charge through its rail: the refund is "succeeded" once
// the provider confirmed it, or "pending" while it settles on its own. A
// retry with idempotencyKey answers the same refund.
func (g Payments) Refund(ctx context.Context, idempotencyKey string, id billing.PaymentID, params billing.RefundPaymentParams) (*billing.Payment, error) {
	return call(ctx, g.c, routeRefund, []string{id.String()}, idempotencyKey, params, func(ctx context.Context, s *service.Service) (*billing.Payment, error) {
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
	return call(ctx, g.c, routeStartCharge, nil, "", params, func(ctx context.Context, s *service.Service) (*billing.RunningCharge, error) {
		var out *billing.RunningCharge
		var err error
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
	return call(ctx, g.c, routeCharge, []string{reference}, "", nil, func(ctx context.Context, s *service.Service) (*billing.RunningCharge, error) {
		return s.GetRunningCharge(ctx, reference)
	})
}

// List lists charges, newest first: params.Depleted finds those to stop.
func (g Charges) List(ctx context.Context, params billing.RunningChargeListParams) iter.Seq2[billing.RunningCharge, error] {
	return pages(&params.Cursor, func() (billing.ListPage[billing.RunningCharge], error) {
		return call(ctx, g.c, routeCharges, nil, "", params, func(ctx context.Context, s *service.Service) (billing.ListPage[billing.RunningCharge], error) {
			page, err := s.ListRunningCharges(ctx, params)
			if err != nil {
				return billing.ListPage[billing.RunningCharge]{}, err
			}
			return *page, nil
		})
	})
}

// Merchant is the merchant's own configuration.
type Merchant struct{ c *Client }

// Merchant is the handle's merchant configuration operations.
func (c *Client) Merchant() Merchant { return Merchant{c} }

// Get reads the merchant's configuration and where each setting comes from.
func (g Merchant) Get(ctx context.Context) (*billing.MerchantConfigurationState, error) {
	return cachedRead[*billing.MerchantConfigurationState](ctx, g.c, readConfiguration, nil)
}

// Update changes the settings params names.
func (g Merchant) Update(ctx context.Context, params billing.UpdateMerchantConfigurationParams) (*billing.MerchantConfigurationState, error) {
	return call(ctx, g.c, routeConfigure, nil, "", params, func(ctx context.Context, s *service.Service) (*billing.MerchantConfigurationState, error) {
		return s.UpdateMerchantConfiguration(ctx, params)
	})
}

// Import lands a book declared from the host's legacy billing: its
// customers, subscriptions, comps and balances, keyed by their source ids,
// so a retry changes nothing.
func (g Merchant) Import(ctx context.Context, book billing.DeclaredBilling) (*billing.BillingImportResult, error) {
	return call(ctx, g.c, routeImport, nil, "", book, func(ctx context.Context, s *service.Service) (*billing.BillingImportResult, error) {
		return s.ImportBilling(ctx, book, false)
	})
}

// Events is the merchant's event log, read by cursor: fulfillment and sync.
func (c *Client) Events() eventlog.Reader {
	return eventlog.ReaderFunc(func(ctx context.Context, q eventlog.Query) (eventlog.Page, error) {
		normalized, err := eventlog.Normalize(q)
		if err != nil {
			return eventlog.Page{}, err
		}
		params := billing.EventListParams{After: normalized.After, Types: normalized.Types, Limit: normalized.Limit}
		p, err := call(ctx, c, routeEvents, nil, "", params, func(ctx context.Context, s *service.Service) (billing.EventPage, error) {
			return s.ListEvents(ctx, params)
		})
		switch {
		case isCode(err, billing.CodeInvalidCursor):
			return eventlog.Page{}, errors.Join(eventlog.ErrInvalidCursor, err)
		case isCode(err, billing.CodeEventCursorExpired):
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

// isCode reports a refusal with code.
func isCode(err error, code billing.ErrorCode) bool {
	var status *billing.StatusError
	return errors.As(err, &status) && status.Code == code
}

// The gate's own operations.

func (c *Client) syncUsage(ctx context.Context, params billing.SyncUsageParams) (*billing.SyncUsageResult, error) {
	return call(ctx, c, routeSyncUsage, nil, "", params, func(ctx context.Context, s *service.Service) (*billing.SyncUsageResult, error) {
		return s.SyncUsage(ctx, params, func(billing.CustomerID) bool { return true })
	})
}

func (c *Client) customerLimits(ctx context.Context, customer billing.CustomerID) (billing.ListPage[billing.CustomerLimit], error) {
	return call(ctx, c, routeLimits, nil, "", billing.CustomerLimitListParams{CustomerID: customer}, func(ctx context.Context, s *service.Service) (billing.ListPage[billing.CustomerLimit], error) {
		return s.ListCustomerLimits(ctx, customer)
	})
}

func (c *Client) consume(ctx context.Context, params billing.AdmitParams) (*billing.Consumption, error) {
	return call(ctx, c, routeConsume, nil, params.RequestID, params, func(ctx context.Context, s *service.Service) (*billing.Consumption, error) {
		out, _, err := s.Consume(ctx, params.RequestID, params)
		return out, err
	})
}

func (c *Client) reverseConsumption(ctx context.Context, id billing.ConsumptionID) (*billing.Consumption, error) {
	return call(ctx, c, routeReverse, []string{id.String()}, "", nil, func(ctx context.Context, s *service.Service) (*billing.Consumption, error) {
		return s.ReverseConsumption(ctx, id)
	})
}
